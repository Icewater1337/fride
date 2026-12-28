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
