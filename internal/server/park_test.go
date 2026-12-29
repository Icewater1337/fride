package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/store"
)

func parkedWhenDone(t *testing.T, s *Server, slug string) *store.Parked {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if tk, err := s.st.Get(slug); err == nil && tk.Parked != nil && !tk.Parked.Pending {
			return tk.Parked
		}
	}
	t.Fatal("the task was never parked")
	return nil
}

// The board's Done parks the code, nothing starts in the empty workspace, and
// the board's In progress brings it back.
func TestDoneParksAndReopenBringsBack(t *testing.T) {
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "dev@example.com")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	s, _, _ := testServer(t)
	s.cfg.Settings.KeepDoneCode = false
	s.cfg.Settings.Review = nil // the approvals gate is another test's
	h := s.guard(s.Routes())
	if w := do(t, h, "POST", "/api/tasks", `{"name":"foo","agent":"claude","repos":[{"name":"api","baseRef":"main"}]}`); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	work := filepath.Join(s.cfg.RepoDir("foo", "api"), "uncommitted.txt")
	if err := os.WriteFile(work, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if w := do(t, h, "PUT", "/api/tasks/foo/status", `{"status":"done"}`); w.Code != 200 {
		t.Fatalf("done: %d %s", w.Code, w.Body)
	}
	p := parkedWhenDone(t, s, "foo")
	if len(p.Kept) != 0 || len(p.Repos) != 1 || p.Repos[0].WIP == "" {
		t.Fatalf("parked %+v", p)
	}
	if es, _ := os.ReadDir(s.cfg.WorkspaceDir("foo")); len(es) != 1 || es[0].Name() != ".fride" {
		t.Errorf("the workspace holds %v", es)
	}
	for _, c := range [][2]string{{"terminals", `{"kind":"shell"}`}, {"terminals", `{"kind":"agent"}`}, {"review", `{}`}, {"stack/up", ``}} {
		if w := do(t, h, "POST", "/api/tasks/foo/"+c[0], c[1]); w.Code < 400 || !strings.Contains(w.Body.String(), "parked") {
			t.Errorf("%s %s: %d %s", c[0], c[1], w.Code, w.Body)
		}
	}
	// Looking at it, and Done a second time, change nothing.
	for _, a := range []string{"", "/git", "/changes", "/idea", "/stack", "/rationale"} {
		if w := do(t, h, "GET", "/api/tasks/foo"+a, ""); w.Code != 200 {
			t.Errorf("GET %s: %d %s", a, w.Code, w.Body)
		} else if a == "/rationale" && !strings.Contains(w.Body.String(), "[mined]") {
			t.Errorf("the rationale has lost its commits: %s", w.Body)
		}
	}
	if w := do(t, h, "PUT", "/api/tasks/foo/status", `{"status":"done"}`); w.Code != 200 {
		t.Errorf("done again: %d %s", w.Code, w.Body)
	}
	if es, _ := os.ReadDir(s.cfg.WorkspaceDir("foo")); len(es) != 1 {
		t.Errorf("looking at a parked task wrote into its workspace: %v", es)
	}

	w := do(t, h, "PUT", "/api/tasks/foo/status", `{"status":"in_progress"}`)
	var v taskView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != 200 || v.Parked != nil || v.Status != store.StatusInProgress {
		t.Fatalf("reopen: %d %s", w.Code, w.Body)
	}
	if b, err := os.ReadFile(work); err != nil || string(b) != "keep me\n" {
		t.Errorf("the uncommitted work did not come back: %q %v", b, err)
	}

	// A restart while it was being parked: the next start finishes it.
	if _, err := s.st.Update("foo", func(t *store.Task) error {
		t.Status, t.Parked = store.StatusDone, &store.Parked{Pending: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.resumeParks()
	if p := parkedWhenDone(t, s, "foo"); len(p.Repos) != 1 {
		t.Errorf("resumed: %+v", p)
	}
}

func TestKeepDoneCode(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	s, _, _ := testServer(t)
	s.cfg.Settings.Review = nil
	h := s.guard(s.Routes())
	if w := do(t, h, "POST", "/api/tasks", `{"name":"foo","agent":"claude","repos":[{"name":"api","baseRef":"main"}]}`); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, "PUT", "/api/tasks/foo/status", `{"status":"done"}`); w.Code != 200 {
		t.Fatalf("done: %d %s", w.Code, w.Body)
	}
	if tk, _ := s.st.Get("foo"); tk.Parked != nil {
		t.Errorf("parked although config.json says to keep it: %+v", tk.Parked)
	}
	if _, err := os.Stat(s.cfg.RepoDir("foo", "api")); err != nil {
		t.Error(err)
	}
}
