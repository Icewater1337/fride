package move

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Icewater1337/fride/internal/store"
)

// oneRepoTask is a source computer with repository "app" and a task "t1" whose
// worktree has an uncommitted change and an untracked file. With target, a
// second computer has a clone of the repository.
func oneRepoTask(t *testing.T, target bool) (src, dst *computer, task *store.Task) {
	t.Helper()
	root := t.TempDir()
	src = newComputer(t, root, "a")
	repo := filepath.Join(root, "a", "repos", "app")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, repo, "init", "-q", "-b", "main")
	write(t, filepath.Join(repo, "f.txt"), "1\n")
	run(t, repo, "add", "-A")
	run(t, repo, "commit", "-qm", "base")
	src.cfg.Reload()
	if target {
		dst = newComputer(t, root, "b")
		if err := os.MkdirAll(filepath.Join(root, "b", "repos"), 0o755); err != nil {
			t.Fatal(err)
		}
		run(t, filepath.Join(root, "b", "repos"), "clone", "-q", repo, "app")
		dst.cfg.Reload()
	}
	wt := src.cfg.RepoDir("t1", "app")
	run(t, repo, "worktree", "add", "-q", "-b", "feat/t1", wt, "main")
	write(t, filepath.Join(wt, "f.txt"), "1\n2\n")
	write(t, filepath.Join(wt, "dir", "new.txt"), "new\n")
	task = &store.Task{Slug: "t1", Name: "t1", Status: store.StatusOpen,
		Repos: []store.TaskRepo{{Name: "app", BaseRef: "main", Branch: "feat/t1"}}, Agent: "claude"}
	if err := src.st.Add(task); err != nil {
		t.Fatal(err)
	}
	return src, dst, task
}

func moveIt(t *testing.T, src, dst *computer, task *store.Task) *Manifest {
	t.Helper()
	m, err := Snapshot(src.cfg, task, "a")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WriteArchive(&buf, src.cfg, m, Has(dst.cfg, m.Bases())); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(dst.cfg, dst.st, &buf, ""); err != nil {
		t.Fatal(err)
	}
	if err := Detach(src.cfg, m); err != nil {
		t.Fatal(err)
	}
	if _, notes, err := Finish(dst.cfg, dst.st, task.Slug, noLanding); err != nil {
		t.Fatalf("Finish: %v (%v)", err, notes)
	}
	return m
}

// 1.5: the archive carried the repositories, the journal and the transcripts,
// and a completed move then deleted the whole workspace folder on the source.
// Everything else at the workspace root — the plan, idea pages, the agent's
// local settings — was lost on both computers.
func TestMoveCarriesTheWorkspaceFiles(t *testing.T) {
	src, dst, task := oneRepoTask(t, true)
	ws := src.cfg.WorkspaceDir("t1")
	files := map[string]string{
		"PLAN.md":                     "# plan\n",
		".idea-brain/ideas/spike.md":  "an idea\n",
		".claude/settings.local.json": `{"permissions":{}}`,
	}
	for p, body := range files {
		write(t, filepath.Join(ws, p), body)
	}
	if err := os.Chmod(filepath.Join(ws, "PLAN.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := moveIt(t, src, dst, task)

	dws := dst.cfg.WorkspaceDir("t1")
	for p, want := range files {
		b, err := os.ReadFile(filepath.Join(dws, p))
		if err != nil || string(b) != want {
			t.Errorf("%s on the target = %q, %v; want %q", p, b, err, want)
		}
	}
	if fi, err := os.Stat(filepath.Join(dws, "PLAN.md")); err != nil {
		t.Error(err)
	} else if fi.Mode().Perm() != 0o755 {
		t.Errorf("PLAN.md mode = %v, want 0755", fi.Mode())
	}
	kept, err := Forget(src.cfg, m)
	if err != nil || len(kept) > 0 {
		t.Fatalf("Forget: kept %v, %v", kept, err)
	}
	if _, err := os.Stat(ws); !os.IsNotExist(err) {
		t.Errorf("the source's workspace is still there")
	}
}

// What did not travel is kept on the source, and the task is not adopted back
// from it.
func TestForgetKeepsWhatDidNotTravel(t *testing.T) {
	src, dst, task := oneRepoTask(t, true)
	ws := src.cfg.WorkspaceDir("t1")
	write(t, filepath.Join(ws, "notes.txt"), "before\n")
	m := moveIt(t, src, dst, task)
	// Written between the snapshot and the end of the move.
	write(t, filepath.Join(ws, "notes.txt"), "written during the move\n")
	write(t, filepath.Join(ws, "late", "new.txt"), "late\n")

	kept, err := Forget(src.cfg, m)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(kept, ",") != "late/new.txt,notes.txt" {
		t.Errorf("kept = %v", kept)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "notes.txt")); string(b) != "written during the move\n" {
		t.Errorf("notes.txt = %q", b)
	}
	// As the server does once the move is complete.
	if err := src.st.Delete("t1"); err != nil {
		t.Fatal(err)
	}
	if _, err := src.st.Get("t1"); err == nil {
		t.Error("the moved task is adopted back on the source from what was kept")
	}
}

// 1.6: the WIP patch came from porcelain `git diff`, which honours the user's
// configuration. diff.noprefix or color.ui=always is enough for `git apply` to
// reject it, and the uncommitted work then does not come back.
func TestRestoreUnderTheUsersGitConfig(t *testing.T) {
	gc := filepath.Join(t.TempDir(), "gitconfig")
	write(t, gc, "[diff]\n\tnoprefix = true\n[color]\n\tui = always\n\tdiff = always\n")
	t.Setenv("GIT_CONFIG_GLOBAL", gc)
	src, _, task := oneRepoTask(t, false)
	m, err := Snapshot(src.cfg, task, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := Detach(src.cfg, m); err != nil {
		t.Fatal(err)
	}
	if err := Restore(src.cfg, m); err != nil {
		t.Fatal(err)
	}
	wt := src.cfg.RepoDir("t1", "app")
	if g := read(t, filepath.Join(wt, "f.txt")); g != "1\n2\n" {
		t.Errorf("f.txt = %q", g)
	}
	if g := read(t, filepath.Join(wt, "dir", "new.txt")); g != "new\n" {
		t.Errorf("dir/new.txt = %q", g)
	}
}

// A locked worktree (a headless agent run leaves one behind) is not removed by
// a single --force, so Detach failed and the move with it.
func TestDetachUnlocks(t *testing.T) {
	src, _, task := oneRepoTask(t, false)
	wt := src.cfg.RepoDir("t1", "app")
	run(t, filepath.Join(src.cfg.Home, "repos", "app"), "worktree", "lock", wt)
	m, err := Snapshot(src.cfg, task, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := Detach(src.cfg, m); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Error("the locked worktree is still there")
	}
}

// 1.7: the slug of an abort comes from another computer; ".." once removed the
// whole state directory.
func TestAbortStaysInsideTheStagingArea(t *testing.T) {
	src, _, _ := oneRepoTask(t, false)
	marker := filepath.Join(src.cfg.StateDir, "tasks.json")
	for _, slug := range []string{"..", "../..", "", "."} {
		Abort(src.cfg, slug)
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("Abort(%q) removed the state directory", slug)
		}
	}
}

// Every path here stays inside the test's own temporary folder, including the
// ones that must be refused: a broken removeUnder deletes what it is given, and
// this test must not take anything else with it.
func TestRemoveUnder(t *testing.T) {
	base := filepath.Join(t.TempDir(), "base")
	root := filepath.Join(base, "root")
	inside := filepath.Join(root, "a", "b")
	outside := filepath.Join(base, "outside")
	write(t, filepath.Join(inside, "f"), "x")
	write(t, filepath.Join(outside, "f"), "x")
	for _, p := range []string{root, base, filepath.Join(root, "a", "..", ".."), outside, filepath.Join(root, "..", "outside")} {
		if err := removeUnder(root, p); err == nil {
			t.Errorf("removeUnder(%s) was allowed", p)
		}
	}
	if _, err := os.Stat(inside); err != nil {
		t.Fatal("a refused removal removed something")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("a refused removal removed something outside root")
	}
	if err := removeUnder(root, inside); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Error("removeUnder did not remove a path inside root")
	}
}

func TestCheckRootPath(t *testing.T) {
	repos := []Repo{{Name: "app"}}
	for _, bad := range []string{"", ".", "..", "../x", "a/../../x", "/etc/passwd", "app/f.txt", ".fride/task.json"} {
		if checkRootPath(bad, repos) == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	for _, good := range []string{"PLAN.md", ".claude/settings.local.json", "apps/x", "a/../b"} {
		if err := checkRootPath(good, repos); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
}

func TestCheckRootPathFolds(t *testing.T) {
	repos := []Repo{{Name: "app"}}
	for _, bad := range []string{".GIT/config", "x/.Git/hooks/pre-commit", ".git ", "x/.git./y", "APP/f.txt", "App/.git", ".FRIDE/task.json", "caf\u00e9/.git"} {
		if checkRootPath(bad, repos) == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if checkRootPath("gitignore/x", repos) != nil || checkRootPath("app2/x", repos) != nil {
		t.Error("an unrelated name was refused")
	}
	files := func(p ...string) *Manifest {
		m := &Manifest{}
		for _, x := range p {
			m.Root = append(m.Root, RootFile{Path: x})
		}
		return m
	}
	for _, c := range [][]string{{"Notes/a.md", "notes/A.MD"}, {"cafe\u0301/x", "caf\u00e9/x"}, {"a/b", "A"}} {
		if checkManifest(files(c...)) == nil {
			t.Errorf("%q: entries that fold onto each other were accepted", c)
		}
	}
	if err := checkManifest(files("a/b", "a/c", "d")); err != nil {
		t.Error(err)
	}
}

// An archive's manifest named a transcript as "../../x": Finish copied that
// file from outside the staging area into the agent's projects folder.
func TestCheckManifest(t *testing.T) {
	head := strings.Repeat("a", 40)
	good := func() *Manifest {
		return &Manifest{
			Task:        store.Task{Repos: []store.TaskRepo{{Name: "app"}}},
			Repos:       []Repo{{Name: "app", Branch: "feat/t1", Head: head, WIP: strings.Repeat("b", 64), Bundle: "bundles/app.bundle"}},
			Transcripts: []Transcript{{File: "transcripts/0-s.jsonl"}},
		}
	}
	if err := checkManifest(good()); err != nil {
		t.Fatal(err)
	}
	for name, spoil := range map[string]func(m *Manifest){
		"transcript ..":     func(m *Manifest) { m.Transcripts[0].File = "../../.ssh/id_ed25519" },
		"transcript abs":    func(m *Manifest) { m.Transcripts[0].File = "/etc/passwd" },
		"transcript empty":  func(m *Manifest) { m.Transcripts[0].File = "" },
		"bundle ..":         func(m *Manifest) { m.Repos[0].Bundle = "bundles/../../other" },
		"branch option":     func(m *Manifest) { m.Repos[0].Branch = "--force" },
		"branch invalid":    func(m *Manifest) { m.Repos[0].Branch = "a..b" },
		"branch empty":      func(m *Manifest) { m.Repos[0].Branch = "" },
		"head option":       func(m *Manifest) { m.Repos[0].Head = "--all" },
		"wip short":         func(m *Manifest) { m.Repos[0].WIP = "abc" },
		"task repo unsent":  func(m *Manifest) { m.Task.Repos = append(m.Task.Repos, store.TaskRepo{Name: "../../x"}) },
		"root file escapes": func(m *Manifest) { m.Root = []RootFile{{Path: "../x"}} },
	} {
		m := good()
		spoil(m)
		if checkManifest(m) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// ignoredTask is oneRepoTask with ignored files in the worktree that exist
// only there — a task-specific .env and a dependency folder — and a staged file.
func ignoredTask(t *testing.T) (src, dst *computer, task *store.Task, wt string) {
	t.Helper()
	src, dst, task = oneRepoTask(t, true)
	repo := filepath.Join(src.cfg.Home, "repos", "app")
	write(t, filepath.Join(repo, ".git", "info", "exclude"), ".env\nnode_modules/\n")
	wt = src.cfg.RepoDir("t1", "app")
	write(t, filepath.Join(wt, ".env"), "TOKEN=only-this-task\n")
	write(t, filepath.Join(wt, "node_modules", "x"), "dep\n")
	write(t, filepath.Join(wt, "staged.txt"), "staged\n")
	run(t, wt, "add", "staged.txt")
	return src, dst, task, wt
}

// #132: a move whose Finish failed lost the worktree's ignored files on the
// source: Detach had removed the worktree, and Restore checked out a fresh one.
func TestFailedMoveKeepsIgnoredFiles(t *testing.T) {
	src, dst, task, wt := ignoredTask(t)
	m, err := Snapshot(src.cfg, task, "a")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WriteArchive(&buf, src.cfg, m, Has(dst.cfg, m.Bases())); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(dst.cfg, dst.st, &buf, ""); err != nil {
		t.Fatal(err)
	}
	if err := Detach(src.cfg, m); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatal("Detach left the worktree in place")
	}
	// Finish fails: the target's workspace folder is taken.
	if err := os.MkdirAll(dst.cfg.WorkspaceDir("t1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Finish(dst.cfg, dst.st, "t1", noLanding); err == nil {
		t.Fatal("Finish should fail")
	}
	Abort(dst.cfg, "t1")
	if err := Restore(src.cfg, m); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{".env": "TOKEN=only-this-task\n", "node_modules/x": "dep\n",
		"f.txt": "1\n2\n", "dir/new.txt": "new\n"} {
		if g := read(t, filepath.Join(wt, filepath.FromSlash(f))); g != want {
			t.Errorf("%s = %q, want %q", f, g, want)
		}
	}
	repo := filepath.Join(src.cfg.Home, "repos", "app")
	if wl := run(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(wl, "branch refs/heads/feat/t1") {
		t.Errorf("the worktree is not registered on its branch:\n%s", wl)
	}
	if b := run(t, wt, "symbolic-ref", "--short", "HEAD"); b != "feat/t1" {
		t.Errorf("branch = %q", b)
	}
	status := run(t, wt, "status", "--porcelain")
	for _, want := range []string{"M f.txt", "A  staged.txt", "?? dir/"} {
		if !strings.Contains(status, want) {
			t.Errorf("status lacks %q:\n%s", want, status)
		}
	}
	if _, err := os.Stat(asideDir(wt)); !os.IsNotExist(err) {
		t.Error("the aside folder is still there after the rollback")
	}
}

// On success the worktrees set aside go, registration included.
func TestForgetRemovesTheAsideWorktree(t *testing.T) {
	src, dst, task, wt := ignoredTask(t)
	m := moveIt(t, src, dst, task)
	a := m.aside["app"]
	if _, err := Forget(src.cfg, m); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{asideDir(wt), a.AdminAside, a.Admin} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s is still there", p)
		}
	}
	if wl := run(t, filepath.Join(src.cfg.Home, "repos", "app"), "worktree", "list", "--porcelain"); strings.Contains(wl, "feat/t1") {
		t.Errorf("the worktree is still registered:\n%s", wl)
	}
}

// If one worktree cannot be set aside, those already set aside go back and the
// move stops with the source as it was.
func TestDetachFailurePutsBack(t *testing.T) {
	src, _, task, wt := ignoredTask(t)
	lib := filepath.Join(src.cfg.Home, "repos", "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, lib, "init", "-q", "-b", "main")
	write(t, filepath.Join(lib, "l.txt"), "l\n")
	run(t, lib, "add", "-A")
	run(t, lib, "commit", "-qm", "base")
	src.cfg.Reload()
	libWT := src.cfg.RepoDir("t1", "lib")
	run(t, lib, "worktree", "add", "-q", "-b", "feat/t1", libWT, "main")
	task.Repos = append(task.Repos, store.TaskRepo{Name: "lib", BaseRef: "main", Branch: "feat/t1"})
	m, err := Snapshot(src.cfg, task, "a")
	if err != nil {
		t.Fatal(err)
	}
	// Something is in the way of lib's aside folder.
	write(t, filepath.Join(asideDir(libWT), "x"), "x")
	if err := Detach(src.cfg, m); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Fatalf("err = %v", err)
	}
	if g := read(t, filepath.Join(wt, ".env")); g != "TOKEN=only-this-task\n" {
		t.Errorf(".env = %q", g)
	}
	if _, err := os.Stat(asideDir(wt)); !os.IsNotExist(err) {
		t.Error("app's aside folder is still there")
	}
	for _, r := range []string{"app", "lib"} {
		w := src.cfg.RepoDir("t1", r)
		if b := run(t, w, "symbolic-ref", "--short", "HEAD"); b != "feat/t1" {
			t.Errorf("%s: branch = %q", r, b)
		}
	}
	if status := run(t, wt, "status", "--porcelain"); !strings.Contains(status, "A  staged.txt") {
		t.Errorf("app lost its index:\n%s", status)
	}
}

// #364: once the target has the task, the source keeps none of its journal,
// review state or transcripts, which the next task with this id would inherit;
// and a target with such leftovers refuses the id.
func TestForgetRemovesJournalReviewAndTranscripts(t *testing.T) {
	src, dst, task := oneRepoTask(t, true)
	ws := src.cfg.WorkspaceDir("t1")
	jdir := filepath.Join(src.cfg.StateDir, "journal", "t1")
	rdir := filepath.Join(src.cfg.StateDir, "review", "t1")
	write(t, filepath.Join(jdir, "entries.jsonl"), `{"kind":"decision","text":"x"}`+"\n")
	write(t, filepath.Join(rdir, "viewed.json"), "{}\n")
	tr := filepath.Join(src.cfg.Home, ".claude", "projects", strings.NewReplacer("/", "-", ".", "-", "_", "-").Replace(ws), "s.jsonl")
	write(t, tr, `{"type":"user","uuid":"u0","cwd":"`+ws+`","sessionId":"s","timestamp":"2026-01-01T00:00:00Z"}`+"\n")
	m := moveIt(t, src, dst, task)
	if len(m.Transcripts) != 1 {
		t.Fatalf("transcripts in the snapshot = %v", m.Transcripts)
	}
	if _, err := Forget(src.cfg, m); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{jdir, rdir, tr} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s is still on the source", p)
		}
	}

	// The target, had the task never arrived but its log had: Check refuses.
	if err := dst.st.Delete("t1"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dst.cfg.WorkspaceDir("t1")); err != nil {
		t.Fatal(err)
	}
	if p := Check(dst.cfg, dst.st, "t1", []string{"app"}); len(p) != 2 {
		t.Errorf("Check with a journal and review left = %v, want two problems", p)
	}
	_ = os.RemoveAll(filepath.Join(dst.cfg.StateDir, "journal", "t1"))
	_ = os.RemoveAll(filepath.Join(dst.cfg.StateDir, "review", "t1"))
	if p := Check(dst.cfg, dst.st, "t1", []string{"app"}); len(p) != 0 {
		t.Errorf("Check on a free id = %v", p)
	}
}
