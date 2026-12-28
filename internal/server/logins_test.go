package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/signin"
)

func labIdentity(host string) bucket.Identity {
	return bucket.Identity{SignIn: bucket.SignInBrowser, GitIdentity: settings.GitIdentity{
		ID: "lab", Kind: settings.GitLab, Host: host, Name: "Jane", Email: "jane@example.com"}}
}

// A renewal that comes back after its bucket was deleted leaves nothing
// behind: no folder that blocks the name, and no login that still holds.
func TestALateRenewalOfADeletedBucket(t *testing.T) {
	asked, answer := make(chan bool), make(chan bool)
	var mu sync.Mutex
	revoked := ""
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			asked <- true
			<-answer
			writeJSON(w, 200, map[string]any{"access_token": "a2", "refresh_token": "r2", "expires_in": 7200})
		case "/oauth/revoke":
			mu.Lock()
			revoked += r.FormValue("token") + " "
			mu.Unlock()
			writeJSON(w, 200, map[string]any{})
		}
	}))
	defer gl.Close()
	s := front(t, webEngines{}, "work:here")
	b, _ := s.buckets.m.Get("work")
	id := labIdentity(strings.TrimPrefix(gl.URL, "http://"))
	b.Git.Identities = []bucket.Identity{id}
	if err := s.buckets.m.Save(b); err != nil {
		t.Fatal(err)
	}
	if err := s.buckets.keep.Set("work", "lab", signin.Login{Token: "a1", OAuth: true, Refresh: "r1", Expires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() { _, _, _ = s.buckets.keep.Fresh(context.Background(), "work", "lab", serverOf(id)) })
	<-asked
	var d bucket.Deleted
	wg.Go(func() {
		w := do(t, http.HandlerFunc(s.handleBuckets), "DELETE", "/api/buckets/work?confirm=work", "")
		if err := json.Unmarshal(w.Body.Bytes(), &d); w.Code != 200 || err != nil {
			t.Errorf("delete: %d %s", w.Code, w.Body)
		}
	})
	answer <- true
	wg.Wait()
	s.buckets.ending.Wait()
	mu.Lock()
	if !strings.Contains(revoked, "a2") && !strings.Contains(revoked, "r2") {
		t.Errorf("the login that holds now was not ended: %q", revoked)
	}
	mu.Unlock()
	if _, err := os.Lstat(filepath.Join(bucket.Dir(s.cfg.StateDir), "work")); !os.IsNotExist(err) {
		t.Errorf("something is left of it: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bucket.Dir(s.cfg.StateDir), ".trash", d.Entry, "vault.json")); !os.IsNotExist(err) {
		t.Errorf("its logins are in the trash: %v", err)
	}
	if err := s.buckets.m.Create(b); err != nil {
		t.Errorf("its name is not free: %v", err)
	}
}

// A sign-in goes to one bucket. What fails on the way gives it back.
func TestASignInIsUsedOnce(t *testing.T) {
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/user" {
			fmt.Fprint(w, `{"username":"jane","id":1}`)
			return
		}
		w.WriteHeader(404)
	}))
	defer gl.Close()
	at := signin.Server{Kind: settings.GitLab, Host: strings.TrimPrefix(gl.URL, "http://")}
	s := front(t, webEngines{})
	f, err := signin.WithToken(context.Background(), at, "not-a-real-token")
	if err != nil {
		t.Fatal(err)
	}
	s.buckets.flows["one"] = &flow{Flow: f, since: time.Now()}
	id, _ := json.Marshal(labIdentity(at.Host))
	make := func(name, more, commit string) int {
		return do(t, http.HandlerFunc(s.handleBuckets), "POST", "/api/buckets"+more, fmt.Sprintf(
			`{"title":%q,"runs_in":"here","commit":{"name":"Jane","email":%q},"git":{"identities":[%s]},"signins":{"lab":"one"}}`, name, commit, id)).Code
	}
	for _, c := range []struct {
		name, more, commit string
		want               int
	}{
		{"One", "?check=1", "jane@example.com", 200},
		{"One", "", "no address", 400},
		{"One", "", "jane@example.com", 201},
		{"Two", "", "jane@example.com", 400},
	} {
		if got := make(c.name, c.more, c.commit); got != c.want {
			t.Errorf("%+v: %d", c, got)
		}
	}
	if l, err := s.buckets.keep.Login("one", "lab"); err != nil || l.Token != "not-a-real-token" {
		t.Errorf("the bucket's login: %v", err)
	}
}

// A login is never shown over a connection anybody on the way can read.
func TestALoginIsNotSentInTheClear(t *testing.T) {
	seen := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _, ok := r.BasicAuth()
		seen = seen || ok
		w.WriteHeader(401)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	s := front(t, webEngines{})
	w := httptest.NewRecorder()
	s.tryRepo(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"repo":"http://gitlab.example.com/shop/api"}`)),
		signin.Server{Kind: settings.GitLab, Host: "gitlab.example.com"}, signin.Login{Token: "not-a-real-token"})
	if seen || w.Code != 400 || !strings.Contains(w.Body.String(), "https://") {
		t.Errorf("sent %v; %d %s", seen, w.Code, w.Body)
	}
}

// A bucket uses the companion's login only when told to, follows what the
// companion does to it, and never gets one of the user's own by its name.
// TestASecretThatCannotBeRead: a bucket that runs goes on, with an error that
// says which one, and it can be removed.
func TestASecretThatCannotBeRead(t *testing.T) {
	s := front(t, webEngines{"one": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") }}, "one:here")
	m := s.buckets.m
	put := func(name string) *httptest.ResponseRecorder {
		return do(t, http.HandlerFunc(s.handleBuckets), "PUT", "/api/buckets/one/secrets", fmt.Sprintf(`{"kind":"env","name":%q,"value":"v"}`, name))
	}
	for _, n := range []string{"A", "B"} {
		if w := put(n); w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if _, err := m.Start(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	awake := func(when string) {
		t.Helper()
		if m.Engine("one") == nil {
			t.Fatalf("%s: it was stopped", when)
		}
	}
	file := filepath.Join(bucket.Dir(s.cfg.StateDir), "one", "vault.json")
	damage := func(name, field, to string) {
		t.Helper()
		// The others stay to the byte: their notes are sealed in with them.
		var v struct {
			Items map[string]map[string]json.RawMessage `json:"items"`
		}
		b, err := os.ReadFile(file)
		if err != nil || json.Unmarshal(b, &v) != nil {
			t.Fatal(err)
		}
		for k, it := range v.Items {
			if strings.Contains(k, name) {
				it[field] = json.RawMessage(to)
			}
		}
		b, _ = json.Marshal(v)
		if err := os.WriteFile(file, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(name string) *httptest.ResponseRecorder {
		return do(t, http.HandlerFunc(s.handleBuckets), "DELETE", "/api/buckets/one/secrets?kind=env&name="+name, "")
	}
	damage("env//A", "sealed", `"AAAA"`)
	if w := put("C"); w.Code != 502 || !strings.Contains(w.Body.String(), "variable A") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	awake("a value that is damaged")
	if w := remove("A"); w.Code != 200 {
		t.Errorf("removing it: %d %s", w.Code, w.Body)
	}
	awake("it is removed")
	damage("env//B", "note", `"x"`)
	if w := do(t, http.HandlerFunc(s.handleBuckets), "GET", "/api/buckets/one/secrets", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"C"`) ||
		!strings.Contains(w.Body.String(), "env//B is damaged") {
		t.Errorf("the list: %d %s", w.Code, w.Body)
	}
	if w := remove("B"); w.Code != 200 {
		t.Errorf("removing it: %d %s", w.Code, w.Body)
	}
	awake("the other one is removed")
}

func TestTheCompanionsLogin(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/installation/repositories" {
			fmt.Fprint(w, `{"repositories":[{"full_name":"team/api","clone_url":"https://git.example.com/team/api.git","permissions":{"push":true}}]}`)
			return
		}
		w.WriteHeader(403) // the login of an app is nobody's
	}))
	defer hub.Close()
	host := strings.TrimPrefix(hub.URL, "http://")
	s := front(t, webEngines{})
	conf := filepath.Join(s.cfg.StateDir, "config.json")
	if err := os.WriteFile(conf, []byte(`{"version":1,"maxSlots":4,"git":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	if s.cfg.Settings, err = settings.Load(s.cfg.StateDir); err != nil {
		t.Fatal(err)
	}
	give := func(id, host, token string) {
		t.Helper()
		w := httptest.NewRecorder()
		body := fmt.Sprintf(`{"label":"Team","kind":"github","host":%q,"name":"Jane","email":"jane@example.com","token":%q}`, host, token)
		s.companionPutIdentity(w, httptest.NewRequest("PUT", "/", strings.NewReader(body)), id)
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		s.buckets.ending.Wait()
	}
	signIn := func(id string) (int, signinView) {
		var v signinView
		w := do(t, http.HandlerFunc(s.handleSignIn), "POST", "/api/signin", fmt.Sprintf(`{"kind":"github","host":%q,"companion":%q}`, host, id))
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v
	}
	give("team", host, "ghs_one")
	give("other", "git.example.com", "ghs_other")
	if code, _ := signIn("other"); code != 400 {
		t.Errorf("one of another server: %d", code)
	}
	if code, _ := signIn("none"); code != 400 {
		t.Errorf("one there is not: %d", code)
	}
	code, v := signIn("team")
	if code != 201 || v.State != signin.Done || v.Account.Login != "Team" || v.Account.Email != "jane@example.com" {
		t.Fatalf("%d %+v", code, v)
	}
	if w := do(t, http.HandlerFunc(s.handleSignIn), "GET", "/api/signin/"+v.ID+"/repos", ""); !strings.Contains(w.Body.String(), "team/api") {
		t.Errorf("its repositories: %d %s", w.Code, w.Body)
	}
	w := do(t, http.HandlerFunc(s.handleBuckets), "POST", "/api/buckets", fmt.Sprintf(
		`{"title":"One","runs_in":"here","commit":{"name":"Jane","email":"jane@example.com"},"git":{"identities":[{"id":"hub","kind":"github","host":%q,"name":"Jane","email":"jane@example.com"}]},"signins":{"hub":%q}}`, host, v.ID))
	if w.Code != 201 || strings.Contains(w.Body.String(), "ghs_") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	b, _ := s.buckets.m.Get("one")
	if id, _ := b.Identity("hub"); id.SignIn != bucket.SignInCompanion || id.From != "team" {
		t.Fatalf("%+v", id)
	}
	has := func(when, want string) {
		t.Helper()
		if l, _ := s.buckets.keep.Login("one", "hub"); l.Token != want {
			t.Errorf("%s: %q, not %q", when, l.Token, want)
		}
	}
	has("made", "ghs_one")
	give("team", host, "ghs_two")
	has("renewed", "ghs_two")
	give("other", host, "ghs_three")
	has("another one", "ghs_two")
	// Now for another server: that token is not this server's.
	give("team", "git.example.com", "ghs_four")
	has("moved", "")
	if v := s.loginViews(b)["hub"]; !strings.Contains(v.Warning, "companion") {
		t.Errorf("no warning: %+v", v)
	}
	give("team", host, "ghs_five")
	has("back", "ghs_five")
	// One of your own takes its place under that name.
	s.cfg.Settings.Git.Identities = []settings.GitIdentity{{ID: "team", Kind: settings.GitHub, Host: host}}
	h := bucket.Hello{}
	if err := s.prepare(context.Background(), b, &h); err != nil || h.Tokens["hub"] != "" {
		t.Errorf("your own: %v %v", h.Tokens, err)
	}
	s.cfg.Settings.Git.Identities = nil
	if err := s.prepare(context.Background(), b, &h); err != nil || h.Tokens["hub"] != "ghs_five" {
		t.Errorf("after it: %v %v", h.Tokens, err)
	}
	rec := httptest.NewRecorder()
	s.companionDeleteIdentity(rec, "team")
	s.buckets.ending.Wait()
	if rec.Code != 204 {
		t.Fatal(rec.Code)
	}
	has("taken back", "")
}
