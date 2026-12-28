// Package standin is a GitHub and a GitLab for tests: enough of both to sign
// in, to have a login run out and be renewed, and to push to with real git.
// Nothing outside of tests uses it.
package standin

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Server answers as both. The zero value of a field is the usual case.
type Server struct {
	// Repos is a folder of bare repositories, <owner>/<name>.git, "" for none.
	Repos string
	// ReadOnly are repositories (owner/name) nobody may push to.
	ReadOnly []string
	// Lasts is how long a direct GitLab login's token is good for, 2 h if 0.
	Lasts time.Duration
	// Apps are the application ids the GitLab knows, nil for all.
	Apps []string
	// Old is a GitLab without the sign-in for tools.
	Old bool

	mu      sync.Mutex
	grants  map[string]*grant // by device code
	tokens  map[string]*token
	Renewed int      // how often a login was renewed
	Revoked int      // and ended
	Pushes  []string // "token owner/name", accepted ones
}

type grant struct {
	user, state string
	made        time.Time
}

type token struct {
	user    string
	oauth   bool
	expires time.Time // zero for never
	refresh string
	dead    bool
}

func random(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// AddToken is an access token somebody made on the server's pages.
func (s *Server) AddToken(tok string, expires time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(tok, &token{user: "jane", expires: expires})
}

func (s *Server) put(k string, t *token) {
	if s.tokens == nil {
		s.tokens = map[string]*token{}
	}
	s.tokens[k] = t
}

// Confirm is you, entering the code on the server's page: with yes, or
// declining. It reports whether there was a code to enter.
func (s *Server) Confirm(code string, yes bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.grants {
		if g.user == code && g.state == "" {
			g.state = map[bool]string{true: "yes", false: "no"}[yes]
			return true
		}
	}
	return false
}

// ConfirmAny is Confirm for every code that could be read for that long.
func (s *Server) ConfirmAny(after time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.grants {
		if g.state == "" && time.Since(g.made) > after {
			g.state = "yes"
		}
	}
}

// Counts are what happened so far.
type Counts struct{ Renewed, Revoked int }

// Count is what happened so far, also while requests come in.
func (s *Server) Count() Counts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Counts{s.Renewed, s.Revoked}
}

// Tokens is every token and refresh token there ever was.
func (s *Server) Tokens() (out []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, t := range s.tokens {
		out = append(out, k)
		if t.refresh != "" {
			out = append(out, t.refresh)
		}
	}
	return out
}

// PushesNow are the pushes so far.
func (s *Server) PushesNow() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.Pushes)
}

// EndAll makes every login of the server invalid, as an administrator could.
func (s *Server) EndAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tokens {
		t.dead = true
	}
}

func (s *Server) valid(tok string) *token {
	t := s.tokens[tok]
	if t == nil || t.dead || !t.expires.IsZero() && time.Now().After(t.expires) {
		return nil
	}
	return t
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.Path, ".git/") {
		s.git(w, r)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	refuse := func(what string) { reply(w, http.StatusBadRequest, map[string]string{"error": what}) }
	switch p := r.URL.Path; {
	case p == "/login/device/code" || p == "/oauth/authorize_device":
		if p[1] == 'o' && s.Old {
			http.NotFound(w, r)
			return
		}
		if p[1] == 'o' && s.Apps != nil && !slices.Contains(s.Apps, r.FormValue("client_id")) {
			reply(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
			return
		}
		if s.grants == nil {
			s.grants = map[string]*grant{}
		}
		device, user := random("dev"), strings.ToUpper(random("")[:4]+"-"+random("")[:4])
		s.grants[device] = &grant{user: user, made: time.Now()}
		reply(w, 200, map[string]any{"device_code": device, "user_code": user, "expires_in": 900, "interval": 1,
			"verification_uri": "http://" + r.Host + "/device"})
	case p == "/login/oauth/access_token", p == "/oauth/token" && r.FormValue("grant_type") != "refresh_token":
		g := s.grants[r.FormValue("device_code")]
		switch {
		case g == nil:
			refuse("expired_token")
		case g.state == "no":
			refuse("access_denied")
		case g.state == "":
			refuse("authorization_pending")
		case p[1] == 'l':
			tok := random("gho_")
			s.put(tok, &token{user: "jane", oauth: true})
			reply(w, 200, map[string]string{"access_token": tok, "scope": "repo,workflow"})
		default:
			delete(s.grants, r.FormValue("device_code"))
			s.pair(w)
		}
	case p == "/oauth/token":
		for _, t := range s.tokens {
			if t.refresh != "" && t.refresh == r.FormValue("refresh_token") && !t.dead {
				t.dead = true // GitLab ends the old pair at once
				s.Renewed++
				s.pair(w)
				return
			}
		}
		refuse("invalid_grant")
	case p == "/oauth/revoke":
		for k, t := range s.tokens {
			if k == r.FormValue("token") || t.refresh == r.FormValue("token") {
				t.dead = true
				s.Revoked++
			}
		}
		reply(w, 200, map[string]string{})
	case strings.HasPrefix(p, "/api/v3/"), strings.HasPrefix(p, "/api/v4/"):
		s.api(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) pair(w http.ResponseWriter) {
	lasts := s.Lasts
	if lasts == 0 {
		lasts = 2 * time.Hour
	}
	tok, ref := random("gloas-"), random("ref-")
	s.put(tok, &token{user: "jane", oauth: true, expires: time.Now().Add(lasts), refresh: ref})
	reply(w, 200, map[string]any{"access_token": tok, "refresh_token": ref, "expires_in": int(lasts.Seconds()), "token_type": "Bearer"})
}

func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	own := r.Header.Get("Private-Token")
	t := s.valid(bearer + own)
	// GitLab takes a direct login's token as Bearer only.
	if t == nil || own != "" && t.oauth {
		reply(w, http.StatusUnauthorized, map[string]string{"message": "401 Unauthorized"})
		return
	}
	github, path := strings.HasPrefix(r.URL.Path, "/api/v3/"), r.URL.Path[len("/api/v3"):]
	switch {
	case path == "/user" && github:
		if !t.expires.IsZero() {
			w.Header().Set("GitHub-Authentication-Token-Expiration", t.expires.UTC().Format("2006-01-02 15:04:05 MST"))
		}
		if t.oauth {
			w.Header().Set("X-OAuth-Scopes", "repo, workflow")
		}
		reply(w, 200, map[string]any{"id": 7, "login": t.user, "name": "Jane of the server", "email": t.user + "@hub.example.com"})
	case path == "/user":
		reply(w, 200, map[string]any{"username": t.user, "name": "Jane of the server", "commit_email": t.user + "@lab.example.com"})
	case path == "/personal_access_tokens/self" && !t.oauth:
		reply(w, 200, map[string]any{"scopes": []string{"api"}, "expires_at": t.expires.Format(time.DateOnly)})
	case path == "/user/repos" && github, path == "/projects" && !github:
		out := []map[string]any{}
		dirs, _ := filepath.Glob(filepath.Join(s.Repos, "*", "*.git"))
		for _, d := range dirs {
			name := filepath.Base(filepath.Dir(d)) + "/" + strings.TrimSuffix(filepath.Base(d), ".git")
			push, level := !slices.Contains(s.ReadOnly, name), 40
			if !push {
				level = 20
			}
			at := "http://" + r.Host + "/" + name + ".git"
			out = append(out, map[string]any{"full_name": name, "clone_url": at, "path_with_namespace": name, "http_url_to_repo": at,
				"permissions": map[string]any{"push": push, "project_access": map[string]int{"access_level": level}}})
		}
		reply(w, 200, out)
	default:
		http.NotFound(w, r)
	}
}

// git serves the repositories to a login, through git's own http backend.
func (s *Server) git(w http.ResponseWriter, r *http.Request) {
	name, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), ".git/")
	_, pass, _ := r.BasicAuth()
	push := strings.Contains(r.URL.RawQuery+r.URL.Path, "git-receive-pack")
	s.mu.Lock()
	t := s.valid(pass)
	if t != nil && push && r.Method == http.MethodPost {
		s.Pushes = append(s.Pushes, pass+" "+name)
	}
	readOnly := slices.Contains(s.ReadOnly, name)
	s.mu.Unlock()
	if t == nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		http.Error(w, "who are you?", http.StatusUnauthorized)
		return
	}
	if push && readOnly {
		http.Error(w, "you may only read this", http.StatusForbidden)
		return
	}
	git, err := exec.LookPath("git")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	h := cgi.Handler{Path: git, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + s.Repos, "GIT_HTTP_EXPORT_ALL=1",
		"REMOTE_USER=" + t.user, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*"}, Stderr: io.Discard}
	h.ServeHTTP(w, r)
}

// Install puts a gh and a glab into dir that sign in at a stand-in server and
// say what the real ones say. exe is a program that calls Tool when the
// variable ToolEnv is set: the test binary.
func Install(dir, exe string) error {
	var errs []error
	for _, name := range []string{"gh", "glab"} {
		script := fmt.Sprintf("#!/bin/sh\n%s=%s exec '%s' \"$@\"\n", ToolEnv, name, exe)
		errs = append(errs, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755))
	}
	return errors.Join(errs...)
}

// ToolEnv says which tool the test binary is to be.
const ToolEnv = "FRIDE_STANDIN_TOOL"

// Tool plays gh or glab and returns the exit status.
func Tool(name string, args []string) int {
	say := func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	if args[0] == "version" {
		fmt.Println("glab 1.141.0 (abc1234)")
		return 0
	}
	flag := func(n string) string {
		if i := slices.Index(args, n); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	host := flag("--hostname")
	client := os.Getenv("GITLAB_CLIENT_ID")
	if client == "" {
		client = "built-in"
	}
	ask, token := "/login/device/code", "/login/oauth/access_token"
	if name == "glab" {
		ask, token = "/oauth/authorize_device", "/oauth/token"
	}
	post := func(path string, v url.Values) (out struct {
		Device  string `json:"device_code"`
		User    string `json:"user_code"`
		Page    string `json:"verification_uri"`
		Token   string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Seconds int    `json:"expires_in"`
		Error   string `json:"error"`
	}) {
		v.Set("client_id", client)
		res, err := http.PostForm("http://"+host+path, v)
		if err != nil {
			out.Error = err.Error()
			return out
		}
		defer res.Body.Close()
		if json.NewDecoder(res.Body).Decode(&out) != nil {
			out.Error = res.Status
		}
		return out
	}
	g := post(ask, url.Values{})
	if g.Device == "" {
		say("failed to start device authorization: %s", g.Error)
		return 1
	}
	if name == "gh" {
		say("\n! First copy your one-time code: %s", g.User)
		say("Open this URL to continue in your web browser: %s", g.Page)
	} else {
		say("\nFirst copy your one-time code: %s", g.User)
		say("Then open this URL on any device to authorize: %s\n\nWaiting for authorization...", g.Page)
	}
	for {
		time.Sleep(50 * time.Millisecond)
		t := post(token, url.Values{"device_code": {g.Device}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}})
		if t.Error == "authorization_pending" {
			continue
		}
		if t.Token == "" {
			say("error: device authorization failed: %s", t.Error)
			return 1
		}
		var dir, file, text string
		if name == "gh" {
			dir, file = os.Getenv("GH_CONFIG_DIR"), "hosts.yml"
			text = host + ":\n    users:\n        jane:\n            oauth_token: " + t.Token + "\n    git_protocol: https\n    oauth_token: " + t.Token + "\n    user: jane\n"
		} else {
			dir, file = os.Getenv("GLAB_CONFIG_DIR"), "config.yml"
			text = "# What protocol to use\ngit_protocol: ssh\nhosts:\n    gitlab.com:\n        api_protocol: https\n        token:\n    " + host + ":\n" +
				"        token: " + t.Token + "\n        is_oauth2: \"true\"\n        oauth2_refresh_token: " + t.Refresh +
				"\n        oauth2_expiry_date: \"" + time.Now().Add(time.Duration(t.Seconds)*time.Second).Format(time.RFC3339) + "\"\n"
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			say("%v", err)
			return 1
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
			say("%v", err)
			return 1
		}
		say("✓ Logged in as jane")
		return 0
	}
}
