package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Icewater1337/fride/internal/journal"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/store"
)

func note(t *testing.T, s *Server, kind journal.Kind, text string) {
	t.Helper()
	if err := journal.Append(s.cfg, "foo", journal.Entry{Kind: kind, Text: text}); err != nil {
		t.Fatal(err)
	}
}

// An agent's move to Done waits for evidence of each plan point; the same
// move by hand from the board only warns; the switch turns it off.
func TestEvidenceBeforeDone(t *testing.T) {
	s, _, _ := testServer(t)
	h := s.guard(s.Routes())
	if w := do(t, h, "POST", "/api/tasks", `{"name":"foo","agent":"claude","repos":[{"name":"api","baseRef":"main"}]}`); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	wt := s.cfg.RepoDir("foo", "api")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	os.WriteFile(filepath.Join(wt, "widget.go"), []byte("package api\n"), 0o644)
	os.WriteFile(filepath.Join(wt, "widget_test.go"), []byte("package api\n\nfunc TestWidgetRenders(t *testing.T) {}\n"), 0o644)
	git("add", "-A")
	git("commit", "-qm", "widget")
	note(t, s, journal.KindPlan, "- add the widget\n- check it looks right\n- document it")
	host := orchHost{s}
	yes := true
	s.cfg.Settings.Review = &settings.Review{TabDisabled: &yes} // the approvals gate is another test's

	err := host.SetStatus("foo", "done")
	if err == nil || !strings.Contains(err.Error(), "P1") || !strings.Contains(err.Error(), "P3") {
		t.Fatalf("every point is missing: %v", err)
	}
	if tk, _ := s.st.Get("foo"); tk.Status == store.StatusDone {
		t.Fatal("a refused move must not close the task")
	}
	// A claim that does not hold is not evidence.
	note(t, s, journal.KindNote, "evidence P1: file nope.go")
	note(t, s, journal.KindNote, "evidence P2: verified by hand:")
	note(t, s, journal.KindNote, "evidence P3: check") // no green proof
	if err := host.SetStatus("foo", "done"); err == nil || !strings.Contains(err.Error(), "P1") || !strings.Contains(err.Error(), "P2") || !strings.Contains(err.Error(), "P3") {
		t.Fatalf("empty claims: %v", err)
	}
	// By hand: a warning, not a block.
	w := do(t, h, "PUT", "/api/tasks/foo/status", `{"status":"in_progress"}`)
	if w.Code != 200 || strings.Contains(w.Body.String(), "evidenceWarning") {
		t.Fatalf("not a done move: %d %s", w.Code, w.Body)
	}
	note(t, s, journal.KindNote, "evidence P1: file widget.go")
	note(t, s, journal.KindNote, "evidence P2: verified by hand: opened the page and saw it render")
	if err := host.SetStatus("foo", "done"); err == nil || !strings.Contains(err.Error(), "P3") || strings.Contains(err.Error(), "P1") {
		t.Fatalf("only P3 is left: %v", err)
	}
	w = do(t, h, "PUT", "/api/tasks/foo/status", `{"status":"done"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "evidenceWarning") || !strings.Contains(w.Body.String(), "P3") {
		t.Fatalf("by hand it only warns: %d %s", w.Code, w.Body)
	}
	do(t, h, "PUT", "/api/tasks/foo/status", `{"status":"in_progress"}`)
	note(t, s, journal.KindNote, "evidence P3: test TestWidgetRenders")
	if err := host.SetStatus("foo", "done"); err != nil {
		t.Fatalf("all points have evidence: %v", err)
	}

	// Weakened tests hold it too, and the switch turns the whole check off.
	do(t, h, "PUT", "/api/tasks/foo/status", `{"status":"in_progress"}`)
	os.WriteFile(filepath.Join(wt, "widget_test.go"), []byte("package api\n\nfunc TestWidgetRenders(t *testing.T) { t.Skip(\"later\") }\n"), 0o644)
	git("commit", "-qam", "skip the test")
	if err := host.SetStatus("foo", "done"); err == nil || !strings.Contains(err.Error(), "Tests weakened") {
		t.Fatalf("a skipped test: %v", err)
	}
	s.cfg.Settings.Evidence = &settings.Evidence{Enabled: new(bool)}
	if err := host.SetStatus("foo", "done"); err != nil {
		t.Fatalf("evidence.enabled=false: %v", err)
	}
}
