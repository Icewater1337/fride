package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/store"
)

// An engine's answer arrives under the front's own origin, so nothing in it
// may run there, set a cookie or send the browser somewhere else.
func TestAnEnginesAnswerIsOnlyData(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" || r.Header.Get("Cookie") != "" || r.Host != "fride" {
			t.Errorf("the engine was asked with %v, Host %s", r.Header, r.Host)
		}
		w.Header().Set("Set-Cookie", "a=b")
		w.Header().Set("Clear-Site-Data", `"*"`)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Security-Policy", "default-src *")
		w.Header().Set("Content-Type", r.URL.Query().Get("as"))
		if r.URL.Path == "/away" {
			w.Header().Set("Location", "http://127.0.0.1:1/")
			w.WriteHeader(http.StatusFound)
		}
		_, _ = w.Write([]byte("<script>alert(1)</script>"))
	}))
	defer engine.Close()
	r := remote{name: "bucket work", bucket: "work", key: "k", addr: strings.TrimPrefix(engine.URL, "http://"),
		stream: &http.Client{Transport: &http.Transport{}}}
	ask := func(path string) *http.Response {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Cookie", "mine=1")
		req.Header.Set("Authorization", "Bearer of-the-browser")
		r.proxy(w, req, req.URL.Path)
		return w.Result()
	}
	for as, want := range map[string]string{
		"text/html": "text/plain; charset=utf-8", "image/svg+xml": "text/plain; charset=utf-8",
		"application/javascript": "text/plain; charset=utf-8", "": "text/plain; charset=utf-8",
		"application/json": "application/json", "image/png": "image/png",
	} {
		res := ask("/x?as=" + as)
		if got := res.Header.Get("Content-Type"); got != want {
			t.Errorf("%q is passed on as %q, want %q", as, got, want)
		}
		if res.Header.Get("X-Content-Type-Options") != "nosniff" || res.Header.Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
			t.Errorf("%q: %v", as, res.Header)
		}
		for _, h := range []string{"Set-Cookie", "Clear-Site-Data", "Access-Control-Allow-Origin"} {
			if res.Header.Get(h) != "" {
				t.Errorf("%s reaches the browser", h)
			}
		}
	}
	if res := ask("/away"); res.StatusCode != http.StatusBadGateway || res.Header.Get("Location") != "" {
		t.Errorf("a redirect is passed on: %s %v", res.Status, res.Header)
	}
}

func TestCleanRest(t *testing.T) {
	for _, ok := range []string{"tasks", "tasks/a", "tasks/a/", "tasks/a/stack/up"} {
		if err := cleanRest(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"../engine/stop", "tasks/../../engine/stop", "tasks//a", "./tasks", "tasks/..", `tasks\..`} {
		if cleanRest(bad) == nil {
			t.Errorf("%q is accepted", bad)
		}
	}
}

func TestPatchedReplacesWholeFields(t *testing.T) {
	b := bucket.Bucket{ID: "work", RunsIn: bucket.Here, Color: "blue", Repos: []string{"https://a/1.git", "https://a/2.git"},
		Commit: bucket.Person{Name: "Jane", Email: "jane@example.com"}}
	got, err := patched(b, strings.NewReader(`{"id":"other","runs_in":"sbx","repos":["https://a/3.git"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "work" || got.RunsIn != bucket.Here || got.Color != "blue" || got.Commit != b.Commit {
		t.Errorf("not named, but changed: %+v", got)
	}
	if len(got.Repos) != 1 || got.Repos[0] != "https://a/3.git" {
		t.Errorf("repos: %v", got.Repos)
	}
}

// The board of a bucket that sleeps comes from a file an engine's answers were
// written to, so it is checked like an answer.
func TestTheBoardOfASleepingBucket(t *testing.T) {
	home := t.TempDir()
	st, err := store.New(home, filepath.Join(home, "ws"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &config.Config{StateDir: home}, st: st}
	m, err := bucket.Open(home, map[string]bucket.Place{bucket.Here: bucket.HerePlace{}})
	if err != nil {
		t.Fatal(err)
	}
	s.EnableBuckets(m)
	defer s.StopBuckets()
	if err := m.Create(bucket.Bucket{ID: "work", RunsIn: bucket.Here, Commit: bucket.Person{Name: "Jane", Email: "jane@example.com"}}); err != nil {
		t.Fatal(err)
	}
	const board = `[{"slug":"a","name":"A","status":"open","node":"studio","bucket":"private","waiting":2,"stack":{"up":true}},
		{"slug":"../b","name":"B","status":"open"}, {"slug":"c","status":"what"}]`
	if err := os.WriteFile(m.Files("work").Board(), []byte(board), 0o600); err != nil {
		t.Fatal(err)
	}
	got := s.bucketBoard()
	if len(got) != 2 {
		t.Fatalf("board: %v", got)
	}
	a, c := got[0], got[1]
	if a["node"] != "@work" || a["bucket"] != "work" || a["asleep"] != true || a["stack"] != nil || a["waiting"] != nil {
		t.Errorf("a: %v", a)
	}
	if c["name"] != "c" || c["status"] != "open" {
		t.Errorf("c: %v", c)
	}
}
