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
	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/signin"
	"github.com/Icewater1337/fride/internal/store"
	"github.com/Icewater1337/fride/internal/term"
	"github.com/Icewater1337/fride/internal/vault"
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

// Who commits is corrected in one place, and the logins that had the same
// identity follow; one with its own keeps it.
func TestACorrectedCommitIdentityReachesTheLogins(t *testing.T) {
	login := func(id, email string) bucket.Identity {
		return bucket.Identity{GitIdentity: settings.GitIdentity{ID: id, Kind: "generic", Host: id + ".example.com", Name: "Jane", Email: email}}
	}
	b := bucket.Bucket{ID: "work", RunsIn: bucket.Here, Commit: bucket.Person{Name: "Jane", Email: "wrong@example.com"},
		Git: bucket.Git{Identities: []bucket.Identity{login("a", "wrong@example.com"), login("b", "other@example.com")}}}
	got, err := patched(b, strings.NewReader(`{"commit":{"name":"Jane D","email":"right@example.com"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if a := got.Git.Identities[0]; a.Name != "Jane D" || a.Email != "right@example.com" {
		t.Errorf("the login still commits as %s <%s>", a.Name, a.Email)
	}
	if o := got.Git.Identities[1]; o.Name != "Jane" || o.Email != "other@example.com" {
		t.Errorf("a login of its own changed: %+v", o)
	}
	if b.Git.Identities[0].Email != "wrong@example.com" {
		t.Error("the settings before were changed too")
	}
}

// front is a server with the buckets named, which run in place.
func front(t *testing.T, place bucket.Place, names ...string) *Server {
	t.Helper()
	home := t.TempDir()
	st, err := store.New(home, filepath.Join(home, "ws"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{st: st, cfg: &config.Config{StateDir: home, Registry: filepath.Join(home, "instances.json"),
		Settings: &settings.Settings{MaxSlots: 4}}}
	m, err := bucket.Open(home, map[string]bucket.Place{bucket.Here: place, bucket.Sbx: place})
	if err != nil {
		t.Fatal(err)
	}
	s.EnableBuckets(m, signin.NewKeeper(vault.Open(bucket.Dir(home), vault.KeyFile(filepath.Join(home, "key")))))
	t.Cleanup(s.StopBuckets)
	for _, n := range names {
		id, in, _ := strings.Cut(n, ":")
		if in == "" {
			in = bucket.Sbx
		}
		if err := m.Create(bucket.Bucket{ID: id, RunsIn: in, Commit: bucket.Person{Name: "Jane", Email: "jane@example.com"}}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// webEngines are engines that answer as the test says, by bucket.
type webEngines map[string]http.HandlerFunc

func (webEngines) Check(context.Context) error                 { return nil }
func (webEngines) Remove(context.Context, bucket.Launch) error { return nil }
func (webEngines) Ready(_ context.Context, o bucket.Launch) (bucket.Hello, error) {
	return o.Hello, nil
}
func (e webEngines) Start(_ context.Context, o bucket.Launch) (*bucket.Process, error) {
	srv := httptest.NewServer(e[o.Bucket.ID])
	return bucket.Attach(strings.TrimPrefix(srv.URL, "http://"), srv.CloseClientConnections), nil
}

func claiming(slots ...int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/engine/sync" {
			fmt.Fprint(w, "[]")
			return
		}
		var info struct {
			Slots []map[string]any `json:"slots"`
		}
		for _, k := range slots {
			info.Slots = append(info.Slots, map[string]any{"k": k, "name": fmt.Sprint("t", k)})
		}
		_ = json.NewEncoder(w).Encode(info)
	}
}

func start(t *testing.T, s *Server, id string) {
	t.Helper()
	if _, err := s.buckets.m.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

// Whatever a walled bucket claims, there is a slot for everybody else; what it
// claims in good faith is kept free for its mirrors.
func TestSlotsThatBucketsClaim(t *testing.T) {
	s := front(t, webEngines{"work": claiming(2, 3), "bad": claiming(-1, 0, 1, 2, 3, 4, 5, 99), "sorted": claiming(1, 7)},
		"work", "bad", "sorted:here")
	start(t, s, "work")
	if got := s.slotsElsewhere(); len(got) != 2 || got[2] != "@work/t2" || got[3] != "@work/t3" {
		t.Errorf("work holds 2 and 3: %v", got)
	}
	start(t, s, "bad")
	if got := s.slotsElsewhere(); len(got) != 0 {
		t.Errorf("all slots claimed by walled buckets still block: %v", got)
	}
	start(t, s, "sorted") // it uses this computer's ports, so its slot is really taken
	if got := s.slotsElsewhere(); len(got) != 1 || got[1] != "@sorted/t1" {
		t.Errorf("beside a bucket that runs here: %v", got)
	}
}

// One bucket must not learn the names of another's tasks.
func TestABucketLearnsNoNames(t *testing.T) {
	told := make(chan string, 9)
	s := front(t, webEngines{"private": claiming(1), "work": func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 4096)
		n, _ := r.Body.Read(b)
		told <- string(b[:n])
		fmt.Fprint(w, "{}")
	}}, "private", "work")
	start(t, s, "private")
	start(t, s, "work")
	if got := <-told; !strings.Contains(got, `"1":`) || strings.Contains(got, "t1") || strings.Contains(got, "private") {
		t.Errorf("work is told %s", got)
	}
}

// The UI draws all buckets' tasks in one go, so what is no task does not get
// that far, and an engine that hangs holds nobody up.
func TestBoardsOfBadEngines(t *testing.T) {
	hang := make(chan struct{})
	defer close(hang)
	good := `{"slug":"ok","name":"Ok","status":"open","repos":[{"name":"api"}],"prs":[{"repo":"api","number":1}]}`
	s := front(t, webEngines{
		"bad": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/tasks" {
				fmt.Fprintf(w, `[{"slug":"a","name":"A","repos":5},{"slug":"b","setup":{"x":1}},{"slug":"c","name":%q},7,null,
					{"slug":"../../d","name":"D"},%s]`, strings.Repeat("x", maxTask), good)
				return
			}
			fmt.Fprint(w, "{}")
		},
		"hung": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/engine/sync" {
				fmt.Fprint(w, "{}")
				return
			}
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		},
	}, "bad", "hung")
	start(t, s, "bad")
	start(t, s, "hung")
	at := time.Now()
	got := s.bucketBoard()
	if d := time.Since(at); d > 5*time.Second {
		t.Errorf("a hung engine held the board up for %s", d)
	}
	if len(got) != 1 || got[0]["slug"] != "ok" || got[0]["asleep"] != nil || len(got[0]["repos"].([]any)) != 1 {
		t.Errorf("board: %v", got)
	}
}

// A board that cannot be read is not written over, and the server that does
// not run the engines writes none.
func TestBoardFilesAreKept(t *testing.T) {
	s := front(t, webEngines{}, "work", "home")
	path := s.buckets.m.Files("work").Board()
	if err := os.WriteFile(path, []byte(`[{"slug":"a"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := s.bucketBoard(); len(got) != 0 {
		t.Errorf("board: %v", got)
	}
	s.buckets.saveBoards(true)
	if b, _ := os.ReadFile(path); string(b) != `[{"slug":"a"` {
		t.Errorf("the board that could not be read now holds %q", b)
	}

	const now = `[{"slug":"a","name":"A","status":"open"}]`
	path = s.buckets.m.Files("home").Board()
	second := &Server{cfg: s.cfg, st: s.st}
	m, err := bucket.Open(s.cfg.StateDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	second.EnableBuckets(m, s.buckets.keep)
	defer second.StopBuckets()
	second.bucketBoard() // sees it empty
	if err := os.WriteFile(path, []byte(now), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := second.bucketBoard(); len(got) != 1 {
		t.Errorf("the second server does not see what the first wrote: %v", got)
	}
	second.buckets.saveBoards(true)
	if b, _ := os.ReadFile(path); string(b) != now {
		t.Errorf("the second server wrote %s", b)
	}
}

// The board of a bucket that sleeps comes from a file an engine's answers were
// written to, so it is checked like an answer.
func TestTheBoardOfASleepingBucket(t *testing.T) {
	s := front(t, webEngines{}, "work")
	m := s.buckets.m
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

// A panel is code an orchestrator wrote. One of "default" gets nothing of the
// buckets beside it, and one of a bucket gets to its bucket and nowhere else.
func TestPanelsStayInTheirBucket(t *testing.T) {
	var asked []string
	var mu sync.Mutex
	s := front(t, webEngines{"work": func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/engine/sync" {
			fmt.Fprint(w, `{"slots":[{"k":2,"name":"quiet-plan"}]}`)
			return
		}
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.Path+" "+r.Header.Get(panelHeader))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"slug":"quiet-plan","name":"Quiet plan"}]`)
	}, "private": claiming(3)}, "work", "private")
	start(t, s, "work")
	start(t, s, "private")
	if err := os.MkdirAll(filepath.Join(s.cfg.StateDir, "ws", "own"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.st.Add(&store.Task{Slug: "own", Name: "Own", Status: store.StatusOpen}); err != nil {
		t.Fatal(err)
	}
	s.terms, s.prs = term.NewManager(), newPRState()
	h := s.guard(s.Routes())
	call := func(panel, method, path, body string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = "127.0.0.1"
		if panel != "" {
			r.Header.Set(panelHeader, panel)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := call("", "GET", "/api/fleet/tasks", ""); code != 200 || !strings.Contains(body, "quiet-plan") {
		t.Fatalf("your own board: %d %s", code, body)
	}
	for _, c := range []struct{ panel, method, path, body string }{
		{"board", "GET", "/api/buckets", ""},
		{"board", "POST", "/api/buckets/work/start", ""},
		{"board", "GET", "/api/node/@work/tasks", ""},
		{"board", "GET", "/api/node/%40work/tasks", ""},
		{"board", "POST", "/api/fleet/mirror", `{"node":"@work","task":"quiet-plan"}`},
		{"board", "POST", "/api/tasks/own/move", `{"to":"@work"}`},
		{"@work/board", "GET", "/api/tasks", ""},
		{"@work/board", "GET", "/api/buckets", ""},
		{"@work/board", "POST", "/api/run", `{"cmd":"true"}`},
		{"@work/board", "GET", "/api/node/@private/tasks", ""},
		{"@work/board", "GET", "/api/node/@work2/tasks", ""},
		{"@work/", "GET", "/api/tasks", ""},
		{"@", "GET", "/api/tasks", ""},
	} {
		if code, body := call(c.panel, c.method, c.path, c.body); code != http.StatusForbidden {
			t.Errorf("panel %s: %s %s: %d %s", c.panel, c.method, c.path, code, body)
		}
	}
	for _, path := range []string{"/api/fleet/tasks", "/api/fleet/slots", "/api/fleet", "/api/fleet/mirror", "/api/instances"} {
		if code, body := call("board", "GET", path, ""); code != 200 || strings.Contains(body, "quiet") || strings.Contains(body, "@") {
			t.Errorf("%s says to a panel of default: %d %s", path, code, body)
		}
	}
	mu.Lock()
	asked = nil
	mu.Unlock()
	if code, body := call("@work/board", "GET", "/api/node/@work/tasks", ""); code != 200 || !strings.Contains(body, "quiet-plan") {
		t.Errorf("a panel of work in work: %d %s", code, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 1 || asked[0] != "GET /api/tasks board" {
		t.Errorf("the engine was asked %q", asked)
	}
}

// A title nothing of which can be an id still makes a bucket (#391).
func TestFreeIDWithoutLetters(t *testing.T) {
	s := front(t, webEngines{}, "bucket")
	if got := s.freeID("日本語"); got != "bucket-2" {
		t.Errorf("freeID(日本語) = %q, want bucket-2", got)
	}
	if got := s.freeID("My work"); got != "my-work" {
		t.Errorf("freeID(My work) = %q", got)
	}
	if got := s.freeID("  "); got != "" {
		t.Errorf("a blank title gets %q", got)
	}
}

// What an engine says it could not hand over reaches terminals without its
// escape sequences (#390).
func TestProblemsLoseControlCharacters(t *testing.T) {
	s := front(t, webEngines{"work": func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"problems":["a\u001b[2Kb\tc\u009b\u007f"]}`)
	}}, "work")
	start(t, s, "work")
	if err := s.syncEngine(context.Background(), s.buckets.m.Engine("work")); err != nil {
		t.Fatal(err)
	}
	s.buckets.mu.Lock()
	got := s.buckets.viewLocked("work").info.Problems
	s.buckets.mu.Unlock()
	if len(got) != 1 || got[0] != "a[2Kb\tc" {
		t.Errorf("problems: %q", got)
	}
}
