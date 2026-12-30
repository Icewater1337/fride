package workspace

import (
	"github.com/Icewater1337/fride/internal/lessons"
	"github.com/Icewater1337/fride/internal/settings"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/config"
)

func TestWriteGuideTellsTheAgentHowToRunTheStack(t *testing.T) {
	cfg := &config.Config{WorkspaceRoot: t.TempDir()}
	if err := os.MkdirAll(cfg.WorkspaceDir("t1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteGuide(cfg, "t1", []string{"backend"}, "claude", "feat/x"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(cfg.WorkspaceDir("t1"), "CLAUDE.md"))
	for _, want := range []string{stackHeading, "fride stack up t1 --wait", "never by running", commitHeading, "git push -u origin HEAD",
		splitHeading, "without asking first", "never let two change the same file", "start no others"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("guide lacks %q", want)
		}
	}
}

func TestEnsureGuideAppendsTheStackSectionOnce(t *testing.T) {
	cfg := &config.Config{WorkspaceRoot: t.TempDir()}
	dir := cfg.WorkspaceDir("old")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "CLAUDE.md")
	// A guide from before the section existed, with a line the user added by hand.
	if err := os.WriteFile(path, []byte("# Workspace old\n\nmy own note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := EnsureGuide(cfg, "old", "claude"); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(path)
	got := string(b)
	if !strings.HasPrefix(got, "# Workspace old\n\nmy own note\n") {
		t.Errorf("existing content was not kept:\n%s", got)
	}
	if n := strings.Count(got, stackHeading); n != 1 {
		t.Errorf("stack section appears %d times, want 1", n)
	}
	if n := strings.Count(got, commitHeading); n != 1 {
		t.Errorf("commit section appears %d times, want 1", n)
	}
	if n := strings.Count(got, splitHeading); n != 1 {
		t.Errorf("split section appears %d times, want 1", n)
	}
	if !strings.Contains(got, "fride stack up old") {
		t.Errorf("section is not filled in for this slug:\n%s", got)
	}
}

func TestEnsureGuideLeavesAWorkspaceWithoutAGuideAlone(t *testing.T) {
	cfg := &config.Config{WorkspaceRoot: t.TempDir()}
	if err := EnsureGuide(cfg, "none", "claude"); err != nil {
		t.Fatalf("EnsureGuide = %v, want nil", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.WorkspaceDir("none"), "CLAUDE.md")); err == nil {
		t.Error("a guide was created where none existed")
	}
}

// The guide is how an agent learns that out-of-scope findings have a place
// (issue #141): without it, it fixes them on the side or drops them.
func TestWriteGuideTellsTheAgentToRecordFollowups(t *testing.T) {
	cfg := &config.Config{WorkspaceRoot: t.TempDir()}
	if err := os.MkdirAll(cfg.WorkspaceDir("t1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteGuide(cfg, "t1", []string{"backend"}, "claude", "feat/x"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(cfg.WorkspaceDir("t1"), "CLAUDE.md"))
	for _, want := range []string{`fride note followup "..." --why "..."`, "instead of fixing it on the side or\n  dropping it"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("guide lacks %q", want)
		}
	}
}

func TestWriteGuideCarriesOnlyTheLessonsThatApplyAndCapsThem(t *testing.T) {
	cfg := &config.Config{WorkspaceRoot: t.TempDir(), StateDir: t.TempDir(), Settings: &settings.Settings{}}
	cfg.Settings.Lessons = &settings.Lessons{BriefCap: 2}
	os.MkdirAll(cfg.RepoDir("t1", "api"), 0o755)
	os.MkdirAll(filepath.Join(cfg.RepoDir("t1", "api"), "db"), 0o755)
	dir := lessons.Dir(cfg.StateDir)
	at := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	rec := func(p lessons.Proposal, tasks ...string) {
		for _, task := range tasks {
			if _, _, _, err := lessons.Record(dir, p, task, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	rec(lessons.Proposal{Text: "RULE-ONCE", Repo: "api"}, "a")
	rec(lessons.Proposal{Text: "RULE-TWICE", Repo: "api"}, "a", "b")
	rec(lessons.Proposal{Text: "RULE-DB", Repo: "api", Area: "db"}, "a", "b", "c")
	rec(lessons.Proposal{Text: "RULE-NO-DIR", Repo: "api", Area: "missing"}, "a", "b", "c", "d")
	rec(lessons.Proposal{Text: "RULE-OTHER-REPO", Repo: "web"}, "a", "b", "c", "d")
	rec(lessons.Proposal{Text: "RULE-REVIEWER", Repo: "api", Role: "reviewer"}, "a", "b", "c", "d")

	write := func() string {
		if err := WriteGuide(cfg, "t1", []string{"api"}, "claude", "feat/x"); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(filepath.Join(cfg.WorkspaceDir("t1"), "CLAUDE.md"))
		return string(b)
	}
	g := write()
	if !strings.Contains(g, "RULE-DB") || !strings.Contains(g, "RULE-TWICE") {
		t.Errorf("the two most repeated that apply belong in the brief:\n%s", g)
	}
	for _, no := range []string{"RULE-ONCE", "RULE-NO-DIR", "RULE-OTHER-REPO", "RULE-REVIEWER"} {
		if strings.Contains(g, no) {
			t.Errorf("%s does not apply or is over the cap", no)
		}
	}
	cfg.Settings.Lessons = &settings.Lessons{Enabled: new(bool)}
	if g := write(); strings.Contains(g, "Lessons from earlier tasks") {
		t.Error("lessons.enabled=false must leave the brief alone")
	}
	// A broken file costs the section, not the workspace.
	cfg.Settings.Lessons = nil
	os.WriteFile(lessons.File(dir), []byte("{oops"), 0o644)
	if g := write(); !strings.Contains(g, stackHeading) {
		t.Error("the guide must still be written")
	}
}

// A workspace made before the commit rule changed gets the current one, so a
// task carries it however old its workspace is; the sections around it stay.
func TestEnsureGuideBringsAnOlderCommitSectionUpToDate(t *testing.T) {
	cfg := &config.Config{WorkspaceRoot: t.TempDir()}
	dir := cfg.WorkspaceDir("old")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "CLAUDE.md")
	old := "# Workspace old\n\n" + commitHeading + "\n\nCommit now and then.\n\n## My notes\n\nkeep me\n"
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := EnsureGuide(cfg, "old", "claude"); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(path)
	got := string(b)
	if strings.Contains(got, "Commit now and then.") || !strings.Contains(got, "one logical change each") || !strings.Contains(got, "never to main") {
		t.Errorf("commit section was not replaced:\n%s", got)
	}
	if n := strings.Count(got, commitHeading); n != 1 {
		t.Errorf("commit section appears %d times, want 1", n)
	}
	if !strings.Contains(got, "\n\n## My notes\n\nkeep me\n") {
		t.Errorf("the next section was not kept:\n%s", got)
	}
}
