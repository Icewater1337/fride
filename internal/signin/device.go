package signin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Icewater1337/fride/internal/procgroup"
	"github.com/Icewater1337/fride/internal/settings"
)

// The states of a sign-in.
const (
	Waiting = "waiting" // for you to confirm it at the server
	Done    = "done"
	Failed  = "failed"
)

// lasts is how long a sign-in waits. The servers' codes last 15 minutes.
const lasts = 16 * time.Minute

// Flow is one sign-in under way. The official tool does it, in a folder of its
// own that is gone when the flow is over: your own gh and glab logins are not
// read and not changed.
type Flow struct {
	Server Server

	mu      sync.Mutex
	state   string
	code    string
	url     string
	err     error
	login   Login
	account Account
	cancel  context.CancelFunc
	over    chan struct{}
}

// View is a flow as the UI shows it.
type View struct {
	State   string  `json:"state"`
	Code    string  `json:"code,omitempty"`
	URL     string  `json:"url,omitempty"`
	Error   string  `json:"error,omitempty"`
	Account Account `json:"account"`
}

// Missing is a tool a direct sign-in needs, and how to get it.
type Missing struct {
	Text    string `json:"text"`
	Command string `json:"command,omitempty"`
}

func (m *Missing) Error() string {
	if m.Command != "" {
		return m.Text + " — run: " + m.Command
	}
	return m.Text
}

// NeedsApp is a GitLab server that knows no application to sign in with. Its
// fields are what to enter there to make one.
type NeedsApp struct {
	Page   string   `json:"page"`
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
}

func (n *NeedsApp) Error() string {
	return "this GitLab server needs an application ID for a direct sign-in: make one at " + n.Page +
		" (not confidential, device authorization on, scopes " + strings.Join(n.Scopes, ", ") + ")"
}

// toolPlaces is where tools are looked for beside the PATH, which a FrIDE
// started at login may not have.
var toolPlaces = []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin"}

func find(tool string) string {
	if p, err := exec.LookPath(tool); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, d := range append(slices.Clone(toolPlaces), filepath.Join(home, ".local", "bin")) {
		p := filepath.Join(d, tool)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// get names the command that installs or updates a tool.
func install(verb, tool, page string) string {
	if runtime.GOOS == "darwin" {
		return "brew " + verb + " " + tool
	}
	return "see " + page
}

var toolVersion = regexp.MustCompile(`\b([0-9]+)\.([0-9]+)\.[0-9]+`)

// Start begins a direct sign-in at s. clientID is the application to use at a
// GitLab server that has none of its own.
func Start(ctx context.Context, s Server, clientID string) (*Flow, error) {
	var name string
	var args []string
	switch s.Kind {
	case settings.GitHub:
		name = "gh"
		// workflow: without it GitHub refuses a push that changes a workflow.
		args = []string{"auth", "login", "--hostname", settings.HostKey(s.Host), "--web", "--insecure-storage",
			"--skip-ssh-key", "--git-protocol", "https", "--scopes", "workflow"}
	case settings.GitLab:
		name = "glab"
		args = []string{"auth", "login", "--hostname", settings.HostKey(s.Host), "--device", "--insecure-storage",
			"--git-protocol", "https"}
	default:
		return nil, errors.New("only GitHub and GitLab have a direct sign-in; use an access token")
	}
	bin := find(name)
	if bin == "" {
		page := map[string]string{"gh": "https://cli.github.com", "glab": "https://gitlab.com/gitlab-org/cli"}[name]
		return nil, &Missing{fmt.Sprintf("Signing in with %s needs its tool %s, which is not installed", title(s.Kind), name), install("install", name, page)}
	}
	if s.Kind == settings.GitLab {
		if err := glabReady(ctx, bin, s, clientID); err != nil {
			return nil, err
		}
	}

	dir, err := os.MkdirTemp("", "fride-signin-")
	if err != nil {
		return nil, err
	}
	run, cancel := context.WithTimeout(context.Background(), lasts)
	cmd := exec.CommandContext(run, bin, args...)
	cmd.Dir, cmd.Env = dir, toolEnv(dir, clientID)
	procgroup.Contain(cmd)
	out, w := io.Pipe()
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		cancel()
		_ = os.RemoveAll(dir)
		return nil, err
	}
	f := &Flow{Server: s, state: Waiting, cancel: cancel, over: make(chan struct{})}
	last := make(chan string, 1)
	go func() { last <- f.read(out) }()
	go func() {
		defer close(f.over)
		defer cancel()
		defer os.RemoveAll(dir)
		err := cmd.Wait()
		w.Close()
		said := <-last
		f.finish(run, dir, clientID, said, err)
	}()
	return f, nil
}

// toolEnv keeps the tools away from the user's own logins, in files, in the
// environment and in the keychain. glab deletes the keychain's login for the
// server even when it stores to a file, unless it believes to be in CI.
func toolEnv(dir, clientID string) []string {
	var env []string
	for _, k := range []string{"PATH", "LANG", "LC_ALL", "TMPDIR", "USER", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	env = append(env, "HOME="+dir, "XDG_CONFIG_HOME="+filepath.Join(dir, "config"), "GIT_CONFIG_GLOBAL="+filepath.Join(dir, "gitconfig"),
		"GH_CONFIG_DIR="+filepath.Join(dir, "gh"), "GLAB_CONFIG_DIR="+filepath.Join(dir, "glab"),
		"GH_PROMPT_DISABLED=1", "GLAB_NO_PROMPT=true", "GH_NO_UPDATE_NOTIFIER=1", "GLAB_CHECK_UPDATE=false", "GLAB_SEND_TELEMETRY=false",
		"GH_BROWSER=/usr/bin/true", "BROWSER=/usr/bin/true", "CI=true", "NO_COLOR=1", "TERM=dumb")
	if clientID != "" {
		env = append(env, "GITLAB_CLIENT_ID="+clientID)
	}
	return env
}

var (
	codeRe = regexp.MustCompile(`one-time code:\s*([A-Za-z0-9-]{4,24})\b`)
	urlRe  = regexp.MustCompile(`https?://[^\s"'<>]+`)
	ansiRe = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
)

// read follows what the tool says and returns the last of it.
func (f *Flow) read(out io.Reader) (last string) {
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		line := strings.TrimSpace(ansiRe.ReplaceAllString(sc.Text(), ""))
		if line == "" {
			continue
		}
		last = line
		f.mu.Lock()
		if m := codeRe.FindStringSubmatch(line); m != nil {
			f.code = m[1]
		}
		if u := urlRe.FindString(line); u != "" && f.url == "" && f.Server.owns(u) {
			f.url = u
		}
		f.mu.Unlock()
	}
	_, _ = io.Copy(io.Discard, out)
	return last
}

// owns reports whether an address is at the server: it becomes a link to
// where you type your password.
func (s Server) owns(address string) bool {
	u, err := url.Parse(address)
	b, _ := url.Parse(s.base())
	return err == nil && b != nil && u.Scheme == b.Scheme && settings.HostKey(u.Host) == b.Host && u.User == nil
}

func (f *Flow) finish(ctx context.Context, dir, clientID, said string, err error) {
	var l Login
	if err == nil {
		l, err = readLogin(dir, f.Server)
	} else {
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			err = errors.New("the code has run out; start again")
		case ctx.Err() != nil:
			err = errors.New("cancelled")
		case said != "":
			err = errors.New(clip(strings.TrimPrefix(strings.TrimPrefix(said, "error: "), "X ")))
		}
	}
	var a Account
	if err == nil {
		if l.OAuth && l.ClientID == "" {
			l.ClientID = clientID
		}
		a, err = f.Server.Who(ctx, l.Token, true)
		l.Account, l.Since = a.Login, time.Now().UTC()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.code, f.url = "", ""
	if err != nil {
		f.state, f.err = Failed, err
		return
	}
	f.state, f.login, f.account = Done, l, a
}

func clip(s string) string {
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// readLogin takes the login out of the file the tool left.
func readLogin(dir string, s Server) (Login, error) {
	host := settings.HostKey(s.Host)
	if s.Kind == settings.GitHub {
		b, err := os.ReadFile(filepath.Join(dir, "gh", "hosts.yml"))
		if err != nil {
			return Login{}, errors.New("gh signed in, but left no login")
		}
		var hosts map[string]struct {
			Token string `yaml:"oauth_token"`
		}
		if err := yaml.Unmarshal(b, &hosts); err != nil || hosts[host].Token == "" {
			return Login{}, errors.New("FrIDE does not understand the login gh left; is it a newer gh than FrIDE knows?")
		}
		return Login{Token: hosts[host].Token, OAuth: true}, nil
	}
	b, err := os.ReadFile(filepath.Join(dir, "glab", "config.yml"))
	if err != nil {
		return Login{}, errors.New("glab signed in, but left no login")
	}
	var conf struct {
		Hosts map[string]struct {
			Token    string `yaml:"token"`
			Refresh  string `yaml:"oauth2_refresh_token"`
			Expires  string `yaml:"oauth2_expiry_date"`
			ClientID string `yaml:"oauth2_issuing_client_id"`
		} `yaml:"hosts"`
	}
	if err := yaml.Unmarshal(b, &conf); err != nil || conf.Hosts[host].Token == "" {
		return Login{}, errors.New("FrIDE does not understand the login glab left; is it a newer glab than FrIDE knows?")
	}
	h := conf.Hosts[host]
	l := Login{Token: h.Token, OAuth: true, Refresh: h.Refresh, ClientID: h.ClientID}
	for _, layout := range []string{time.RFC3339, time.RFC822, time.RFC822Z} {
		if t, err := time.Parse(layout, h.Expires); err == nil {
			l.Expires = t.UTC()
			break
		}
	}
	if l.Expires.IsZero() && l.Refresh != "" {
		l.Expires = time.Now().Add(time.Hour).UTC() // GitLab's last two: renew in good time
	}
	return l, nil
}

// glabReady checks that glab can do it and that the server lets it.
func glabReady(ctx context.Context, bin string, s Server, clientID string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	own := settings.HostKey(s.Host) != "gitlab.com"
	cmd := exec.CommandContext(ctx, bin, "version")
	tmp, err := os.MkdirTemp("", "fride-signin-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	cmd.Dir, cmd.Env = tmp, toolEnv(tmp, "")
	out, _ := cmd.Output()
	// The sign-in by code came with 1.98, the application every newer GitLab
	// has with 1.136.
	need := 98
	if own && clientID == "" {
		need = 136
	}
	if m := toolVersion.FindSubmatch(out); m != nil {
		major, _ := strconv.Atoi(string(m[1]))
		minor, _ := strconv.Atoi(string(m[2]))
		if major == 1 && minor < need || major < 1 {
			return &Missing{fmt.Sprintf("Signing in with this server needs glab 1.%d or newer; yours is %s", need, m[0]), install("upgrade", "glab", "https://gitlab.com/gitlab-org/cli")}
		}
	}
	if !own {
		return nil
	}

	// What the server can do shows when it is asked for a code. Nobody uses
	// this one.
	var ans struct {
		Error string `json:"error"`
		Code  string `json:"device_code"`
	}
	var raw json.RawMessage
	code, err := s.form(ctx, "/oauth/authorize_device", url.Values{"client_id": {or(clientID, glabClientID)}, "scope": {"openid"}}, &raw)
	if err != nil {
		return err
	}
	_ = json.Unmarshal(raw, &ans)
	switch {
	case code == http.StatusOK && ans.Code != "":
		return nil
	case ans.Error == "invalid_client" || ans.Error == "unauthorized_client":
		if clientID != "" {
			return fmt.Errorf("%s does not know the application ID, or the application may not use the device authorization", s.Host)
		}
		return &NeedsApp{Page: s.base() + "/-/user_settings/applications", Name: "FrIDE", Scopes: []string{"openid", "profile", "read_user", "write_repository", "api"}}
	case ans.Error == "access_denied":
		return fmt.Errorf("the application %s signs in with on %s may not use the device authorization; its owner can switch that on. Or use an access token", or(clientID, "glab"), s.Host)
	case code == http.StatusNotFound:
		return fmt.Errorf("%s has no direct sign-in for tools: that needs GitLab 17.9 or newer. Use an access token", s.Host)
	}
	return &statusError{s.Host, code}
}

// View is where the flow stands. It never holds the login itself.
func (f *Flow) View() View {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := View{State: f.state, Code: f.code, URL: f.url, Account: f.account}
	if f.err != nil {
		v.Error = f.err.Error()
	}
	return v
}

// Login is what the sign-in brought, once it is done.
func (f *Flow) Login() (Login, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.login, f.state == Done
}

// Cancel ends the flow and waits until its tool and its folder are gone.
func (f *Flow) Cancel() {
	f.cancel()
	<-f.over
}

// Handed is a flow that is over at once: a login that somebody else holds and
// renews, of whom a is known.
func Handed(s Server, token string, a Account) *Flow {
	f := &Flow{Server: s, state: Done, account: a, cancel: func() {}, over: make(chan struct{}),
		login: Login{Token: token, Account: a.Login, Expires: a.Expires}}
	close(f.over)
	return f
}

// WithToken is a flow that is over at once: an access token, tried out.
func WithToken(ctx context.Context, s Server, token string) (*Flow, error) {
	a, err := s.Who(ctx, token, false)
	if err != nil {
		return nil, err
	}
	return Handed(s, token, a), nil
}
