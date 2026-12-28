package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/move"
	"github.com/Icewater1337/fride/internal/review"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/store"
	"github.com/Icewater1337/fride/internal/term"
	"github.com/Icewater1337/fride/internal/trash"
)

// waking are engines that take a while to start: during is what happens then.
type waking struct {
	webEngines
	during func()
}

func (p *waking) Start(ctx context.Context, o bucket.Launch) (*bucket.Process, error) {
	if p.during != nil {
		p.during()
	}
	return p.webEngines.Start(ctx, o)
}

// moving is a FrIDE with a task that has uncommitted work and an ignored file,
// and a bucket with an engine that takes tasks.
type moving struct {
	*Server
	t        *testing.T
	main, wt string
	task     *store.Task
	place    *waking
	// arrived is what the engine was sent, by name; upload is called before it
	// answers.
	arrived map[string]string
	upload  func()
}

func (m *moving) git(dir string, args ...string) string {
	m.t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		m.t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newMoving(t *testing.T, repos ...string) *moving {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	m := &moving{t: t, place: &waking{webEngines: webEngines{}}, arrived: map[string]string{}}
	m.Server = front(t, m.place)
	m.terms = term.NewManager()
	base := t.TempDir()
	m.cfg.WorkspaceRoot, m.cfg.Home = filepath.Join(m.cfg.StateDir, "ws"), os.Getenv("HOME")
	m.main = filepath.Join(base, "api")
	m.git(base, "init", "-q", "-b", "main", "api")
	m.git(m.main, "config", "user.name", "Jane")
	m.git(m.main, "config", "user.email", "jane@example.com")
	m.git(m.main, "commit", "-q", "--allow-empty", "-m", "first")
	m.git(m.main, "remote", "add", "origin", "https://git.example.com/shop/api.git")
	m.cfg.Repos = []config.Repo{{Name: "api", Main: m.main}}
	m.wt = m.cfg.RepoDir("t1", "api")
	m.git(m.main, "worktree", "add", "-q", "-b", "feat/t1", m.wt, "main")
	for n, c := range map[string]string{".gitignore": ".env\n", ".env": "KEY=not-a-real-secret\n", "work.txt": "before\n"} {
		if err := os.WriteFile(filepath.Join(m.wt, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m.task = &store.Task{Slug: "t1", Name: "t1", Status: store.StatusOpen, Repos: []store.TaskRepo{{Name: "api", BaseRef: "main", Branch: "feat/t1"}}}
	if err := m.st.Add(m.task); err != nil {
		t.Fatal(err)
	}
	m.place.webEngines["work"] = m.engine
	if err := m.buckets.m.Create(bucket.Bucket{ID: "work", Title: "Work", RunsIn: bucket.Sbx,
		Commit: bucket.Person{Name: "Jane", Email: "jane@example.com"}, Repos: repos, Network: []string{"old.example.org"}}); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *moving) engine(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/tasks":
		writeJSON(w, 200, []any{})
	case "/engine/sync":
		writeJSON(w, 200, map[string]any{"repos": []map[string]string{{"name": "api", "state": "ready"}, {"name": "web", "state": "ready"}}})
	case "/fleet/import/prepare":
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			m.t.Error(err)
			return
		}
		for tr := tar.NewReader(gz); ; {
			h, err := tr.Next()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(tr)
			m.arrived[h.Name] = string(b)
		}
		if m.upload != nil {
			m.upload()
		}
		writeJSON(w, 200, map[string]string{})
	case "/fleet/import/finish":
		var man move.Manifest
		if err := json.Unmarshal([]byte(m.arrived["manifest.json"]), &man); err != nil {
			m.t.Error(err)
		}
		look := map[string]move.State{}
		for _, rp := range man.Repos {
			look[rp.Name] = move.State{Head: rp.Head, Tree: m.git(m.main, "rev-parse", rp.WIP+"^{tree}")}
		}
		writeJSON(w, 200, map[string]any{"look": look})
	default:
		writeJSON(w, 200, map[string]any{})
	}
}

const shopAPI = "https://git.example.com/shop/api.git"

// What an editor saves while the task is on its way is in neither place, so
// the task does not go.
func TestAMoveStopsWhenFilesChangeMeanwhile(t *testing.T) {
	for _, noTrash := range []bool{false, true} {
		m := newMoving(t, shopAPI)
		file := filepath.Join(m.wt, "work.txt")
		m.upload = func() { _ = os.WriteFile(file, []byte("saved meanwhile\n"), 0o644) }
		_, err := m.moveTask(m.task, "@work", moveOptions{NoTrash: noTrash})
		if err == nil || !strings.Contains(err.Error(), "while they were sent") {
			t.Fatalf("moved all the same: %v", err)
		}
		if b, _ := os.ReadFile(file); string(b) != "saved meanwhile\n" {
			t.Errorf("the file is %q", b)
		}
		if _, err := m.st.Get("t1"); err != nil {
			t.Error(err)
		}
		if es, _ := trash.List(m.cfg); len(es) != 0 {
			t.Error("a task that stays has a copy in the trash")
		}
		m.upload = nil
		if _, err := m.moveTask(m.task, "@work", moveOptions{NoTrash: noTrash}); err != nil {
			t.Fatalf("the second time: %v", err)
		}
		if _, err := os.Stat(m.wt); !os.IsNotExist(err) {
			t.Errorf("it is still here: %v", err)
		}
	}
}

// Nothing of an ignored file goes into a bucket, not by way of the record of
// what the agents wrote either.
func TestAMoveLeavesIgnoredFilesOut(t *testing.T) {
	m := newMoving(t, shopAPI)
	c, _ := json.Marshal(review.Capture{Tool: "Write", File: filepath.Join(m.wt, ".env"), Lines: []string{"KEY=not-a-real-secret"}})
	dir := review.Dir(m.cfg, "t1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n, b := range map[string][]byte{"edits.jsonl": append(c, '\n'), "threads.json": []byte("[]")} {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.moveTask(m.task, "@work", moveOptions{}); err != nil {
		t.Fatal(err)
	}
	for n, b := range m.arrived {
		if strings.Contains(b, "not-a-real-secret") {
			t.Errorf("%s has the ignored file in it", n)
		}
	}
	if m.arrived["review/threads.json"] == "" {
		t.Error("the review did not go along")
	}
}

// Settings that change while a bucket wakes for a task stay changed.
func TestAMoveKeepsNewerSettings(t *testing.T) {
	m := newMoving(t, "https://git.example.com/shop/web.git")
	m.place.during = func() {
		b, _ := m.buckets.m.Get("work")
		b.Network = nil
		b.Git.Identities = []bucket.Identity{{SignIn: bucket.SignInToken, GitIdentity: settings.GitIdentity{
			ID: "github", Kind: settings.GitHub, Host: "github.com", Name: "Jane", Email: "jane@example.com"}}}
		if err := m.buckets.m.Save(b); err != nil {
			t.Error(err)
		}
	}
	if err := m.readyBucket("work", m.task, true); err != nil {
		t.Fatal(err)
	}
	b, err := m.buckets.m.Get("work")
	if err != nil || len(b.Network) != 0 || len(b.Git.Identities) != 1 || len(b.Repos) != 2 {
		t.Errorf("%v; hosts %v, %d logins, repositories %v", err, b.Network, len(b.Git.Identities), b.Repos)
	}
}

// Your other computers see this one's tasks, not its buckets: they neither
// learn what is in one nor wake one or put something into it.
func TestTheFleetDoesNotReachBuckets(t *testing.T) {
	m := newMoving(t)
	h := fleetGuard(m.fleetRoutes())
	for _, c := range [][2]string{
		{"/api/tasks/t1/move", `{"to":"@work","check":true}`},
		{"/api/tasks/t1/move", `{"to":"@work","addRepos":true}`},
	} {
		r := httptest.NewRequest("POST", c[0], strings.NewReader(c[1]))
		r.Host = "fride"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s: %d %s", c[0], c[1], w.Code, w.Body)
		}
	}
	if b, _ := m.buckets.m.Get("work"); len(b.Repos) != 0 || m.buckets.m.Engine("work") != nil {
		t.Error("another computer woke or changed the bucket")
	}
}
