package task

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/journal"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/stack"
	"github.com/Icewater1337/fride/internal/store"
	"github.com/Icewater1337/fride/internal/trash"
	"golang.org/x/sys/unix"
)

func done(t *testing.T, st *store.Store, slug string) {
	t.Helper()
	if _, err := st.Update(slug, func(t *store.Task) error { t.Status = store.StatusDone; return nil }); err != nil {
		t.Fatal(err)
	}
}

func park(t *testing.T, cfg *config.Config, st *store.Store, slug string) *store.Parked {
	t.Helper()
	done(t, st, slug)
	p, err := Park(cfg, st, slug)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func only(t *testing.T, dir string, want ...string) {
	t.Helper()
	var got []string
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		got = append(got, e.Name())
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("%s holds %v, want %v", dir, got, want)
	}
}

func identity(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "Dev")
	t.Setenv("GIT_AUTHOR_EMAIL", "dev@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Dev")
	t.Setenv("GIT_COMMITTER_EMAIL", "dev@example.com")
}

// Done leaves only .fride behind, with the uncommitted work on a branch of its
// own on origin and the task's branch where it was; reopening is as if nothing
// had happened, and the setup steps run again.
func TestParkAndReopen(t *testing.T) {
	identity(t)
	cfg, st := trashHome(t, "api", "web")
	cfg.Settings.Repos = map[string]*settings.Repo{"api": {Copy: []string{".env"}}}
	writeFile(t, filepath.Join(cfg.Repos[0].Main, ".env"), "SECRET=home\n")
	tk := newTask(t, cfg, st, "PROJ-7 search", "api", "web")
	slug, ws := tk.Slug, cfg.WorkspaceDir(tk.Slug)
	api, web, branch := cfg.RepoDir(slug, "api"), cfg.RepoDir(slug, "web"), tk.Repos[0].Branch
	dirty(t, api, "a") // writes .env too: local config edited in the workspace
	writeFile(t, filepath.Join(api, "node_modules", "x", "index.js"), "x")
	writeFile(t, filepath.Join(ws, "PLAN.md"), "the plan\n")
	writeFile(t, filepath.Join(ws, "samples", "a.txt"), "sample\n")
	if _, err := journal.Write(cfg, slug, journal.Options{Name: tk.Name, Repos: []string{"api", "web"}}); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(cfg.RunDir(slug), "setup-api.state")
	writeFile(t, state, "done\n")
	head := out(t, api, "rev-parse", "HEAD")

	p := park(t, cfg, st, slug)
	if p.Pending || len(p.Kept) != 0 || len(p.Repos) != 2 {
		t.Fatalf("parked %+v", p)
	}
	only(t, ws, ".fride")
	gone(t, state)
	r := p.Repos[0]
	origin := filepath.Join(cfg.Home, "origin", "api.git")
	if got := out(t, origin, "rev-parse", "refs/heads/"+r.Pushed); got != r.WIP || r.WIP == "" {
		t.Errorf("origin has %s at %q, want %q", r.Pushed, got, r.WIP)
	}
	if got := out(t, origin, "log", "-1", "--format=%an <%ae> %s", r.Pushed); got != "Dev <dev@example.com> chore: park uncommitted work of proj-7-search [skip ci]" {
		t.Errorf("the pushed commit is %q", got)
	}
	if got := out(t, origin, "ls-tree", "-r", "--name-only", r.Pushed); strings.Contains(got, ".env") || strings.Contains(got, "docs/") || !strings.Contains(got, "notes/new.txt") {
		t.Errorf("pushed files:\n%s", got)
	}
	if got := out(t, origin, "for-each-ref", "--format=%(refname:short)"); strings.Contains(got, branch) {
		t.Errorf("the task's own branch was pushed: %s", got)
	}
	if w := p.Repos[1]; w.WIP != "" || w.Pushed != "" {
		t.Errorf("web was clean: %+v", w)
	}
	if !strings.Contains(readFile(t, RationaleFile(cfg, slug)), "PROJ-7 search") {
		t.Error("the rationale document is not in the sidecar")
	}
	if _, err := stack.Up(cfg, slug, stack.UpOptions{}); err == nil || !strings.Contains(err.Error(), "parked") {
		t.Errorf("a stack started without code: %v", err)
	}
	if _, err := journal.Write(cfg, slug, journal.Options{Repos: []string{"web"}}); err == nil {
		t.Error("the rationale was written into a worktree that is not there")
	}
	only(t, ws, ".fride")

	back, notes, err := Reopen(cfg, st, slug, store.StatusInProgress)
	if err != nil {
		t.Fatalf("%v (%v)", err, notes)
	}
	if back.Status != store.StatusInProgress || back.Parked != nil {
		t.Errorf("reopened %+v", back)
	}
	if got := out(t, api, "symbolic-ref", "--short", "HEAD") + out(t, api, "rev-parse", "HEAD"); got != branch+head {
		t.Errorf("api is at %s, want %s%s", got, branch, head)
	}
	checkDirty(t, api, "a")
	if got := readFile(t, filepath.Join(api, ".env")); got != "SECRET=1\n" {
		t.Errorf(".env = %q: the edit made in the workspace is lost", got)
	}
	gone(t, filepath.Join(ws, ".fride", "parked"))
	if readFile(t, filepath.Join(ws, "PLAN.md"))+readFile(t, filepath.Join(ws, "samples", "a.txt")) != "the plan\nsample\n" {
		t.Error("the workspace's own files did not come back")
	}
	if got := out(t, web, "status", "--porcelain"); got != "" {
		t.Errorf("web is dirty: %s", got)
	}
	if refs := out(t, cfg.Repos[0].Main, "for-each-ref", "refs/fride/"); refs != "" {
		t.Errorf("refs left behind: %s", refs)
	}
	// And round again, past the branch that is on origin already.
	if p := park(t, cfg, st, slug); len(p.Kept) != 0 || len(p.Repos) != 2 {
		t.Errorf("parked again: %+v", p)
	}
}

// Nothing is deleted when it could be lost: the repository stays as it was, the
// reason is on the task, and parking it again later finishes the job.
func TestParkKeepsWhatItCannotSave(t *testing.T) {
	identity(t)
	for name, c := range map[string]struct {
		break_ func(t *testing.T, cfg *config.Config, wt string)
		mend   func(t *testing.T, cfg *config.Config, wt string)
		why    string
	}{
		"push refused": {func(t *testing.T, cfg *config.Config, wt string) {
			hook := filepath.Join(cfg.Home, "origin", "api.git", "hooks", "pre-receive")
			writeFile(t, hook, "#!/bin/sh\necho not allowed >&2\nexit 1\n")
			if err := os.Chmod(hook, 0o755); err != nil {
				t.Fatal(err)
			}
		}, func(t *testing.T, cfg *config.Config, wt string) {
			os.Remove(filepath.Join(cfg.Home, "origin", "api.git", "hooks", "pre-receive"))
		}, "not allowed"},
		"mid-merge": {func(t *testing.T, cfg *config.Config, wt string) {
			writeFile(t, filepath.Join(out(t, wt, "rev-parse", "--absolute-git-dir"), "MERGE_HEAD"), out(t, wt, "rev-parse", "HEAD")+"\n")
		}, func(t *testing.T, cfg *config.Config, wt string) {
			os.Remove(filepath.Join(out(t, wt, "rev-parse", "--absolute-git-dir"), "MERGE_HEAD"))
		}, "middle of a merge"},
		"big file": {func(t *testing.T, cfg *config.Config, wt string) {
			old := trash.MaxFile
			trash.MaxFile = 1 << 10
			t.Cleanup(func() { trash.MaxFile = old })
			writeFile(t, filepath.Join(wt, "big.bin"), strings.Repeat("x", 4<<10))
		}, func(t *testing.T, cfg *config.Config, wt string) {
			os.Remove(filepath.Join(wt, "big.bin"))
		}, "big.bin"},
		// The push is slow, and somebody saves a file meanwhile.
		"edited meanwhile": {func(t *testing.T, cfg *config.Config, wt string) {
			hook := filepath.Join(cfg.Home, "origin", "api.git", "hooks", "pre-receive")
			writeFile(t, hook, "#!/bin/sh\necho late > '"+filepath.Join(wt, "late.txt")+"'\n")
			if err := os.Chmod(hook, 0o755); err != nil {
				t.Fatal(err)
			}
		}, func(t *testing.T, cfg *config.Config, wt string) {
			if got := readFile(t, filepath.Join(wt, "late.txt")); got != "late\n" {
				t.Errorf("late.txt = %q", got)
			}
			os.Remove(filepath.Join(cfg.Home, "origin", "api.git", "hooks", "pre-receive"))
		}, "changed while"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, st := trashHome(t, "api", "web")
			slug := newTask(t, cfg, st, "foo", "api", "web").Slug
			wt := cfg.RepoDir(slug, "api")
			dirty(t, wt, "a")
			c.break_(t, cfg, wt)
			p := park(t, cfg, st, slug)
			if !strings.Contains(p.Kept["api"], c.why) || len(p.Repos) != 1 || p.Repos[0].Name != "web" {
				t.Fatalf("parked %+v, want api kept for %q", p, c.why)
			}
			checkDirty(t, wt, "a")
			gone(t, cfg.RepoDir(slug, "web"))
			if _, err := os.Stat(filepath.Join(cfg.WorkspaceDir(slug), "CLAUDE.md")); err != nil {
				t.Error("the guide left the code it is about")
			}
			c.mend(t, cfg, wt)
			if p := park(t, cfg, st, slug); len(p.Kept) != 0 || len(p.Repos) != 2 {
				t.Fatalf("parked again: %+v", p)
			}
			only(t, cfg.WorkspaceDir(slug), ".fride")
			if _, notes, err := Reopen(cfg, st, slug, store.StatusOpen); err != nil {
				t.Fatalf("%v (%v)", err, notes)
			}
			checkDirty(t, wt, "a")
		})
	}
}

// The task's record alone brings the code back into a repository that was
// cloned again: that is what the push is for.
func TestReopenFetchesFromOrigin(t *testing.T) {
	identity(t)
	cfg, st := trashHome(t, "api")
	slug := newTask(t, cfg, st, "foo", "api").Slug
	dirty(t, cfg.RepoDir(slug, "api"), "a")
	park(t, cfg, st, slug)
	main := cfg.Repos[0].Main
	if err := os.RemoveAll(main); err != nil {
		t.Fatal(err)
	}
	git(t, cfg.Home, "clone", "-q", "--single-branch", filepath.Join(cfg.Home, "origin", "api.git"), main)
	if _, notes, err := Reopen(cfg, st, slug, store.StatusOpen); err != nil {
		t.Fatalf("%v (%v)", err, notes)
	}
	checkDirty(t, cfg.RepoDir(slug, "api"), "a")
}

// The fetch back runs as the task's git identity, as the push did: a private
// origin may let no one else read it.
func TestReopenFetchesAsTheTasksIdentity(t *testing.T) {
	identity(t)
	t.Setenv("FRIDE_GIT_IDENTITY", "")
	cfg, st := trashHome(t, "api")
	cfg.Settings.Git = &settings.Git{Identities: []settings.GitIdentity{{ID: "work", Kind: settings.GitHub, Host: "github.com"}}}
	slug := newTask(t, cfg, st, "foo", "api").Slug
	if _, err := st.Update(slug, func(t *store.Task) error { t.GitIdentity = "work"; return nil }); err != nil {
		t.Fatal(err)
	}
	dirty(t, cfg.RepoDir(slug, "api"), "a")
	park(t, cfg, st, slug)
	main := cfg.Repos[0].Main
	if err := os.RemoveAll(main); err != nil {
		t.Fatal(err)
	}
	git(t, cfg.Home, "clone", "-q", "--no-local", "--single-branch", filepath.Join(cfg.Home, "origin", "api.git"), main)
	// Not a local clone, which would hardlink the parked commit's objects
	// along. And an origin that serves only the identity.
	gate := filepath.Join(cfg.Home, "upload-pack")
	writeFile(t, gate, "#!/bin/sh\n[ \"$FRIDE_GIT_IDENTITY\" = work ] || { echo who are you >&2; exit 1; }\nexec git-upload-pack \"$@\"\n")
	if err := os.Chmod(gate, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, main, "config", "remote.origin.uploadpack", gate)
	if _, notes, err := Reopen(cfg, st, slug, store.StatusOpen); err != nil {
		t.Fatalf("%v (%v)", err, notes)
	}
	checkDirty(t, cfg.RepoDir(slug, "api"), "a")
}

// Parking and reopening can be killed at any point; the record is written so
// that the next attempt finishes the job without losing or doubling anything.
func TestParkInterrupted(t *testing.T) {
	identity(t)
	cfg, st := trashHome(t, "api")
	slug := newTask(t, cfg, st, "foo", "api").Slug
	wt := cfg.RepoDir(slug, "api")
	dirty(t, wt, "a")
	p := park(t, cfg, st, slug)
	record := func() {
		t.Helper()
		if _, err := st.Update(slug, func(t *store.Task) error { t.Parked = p; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	p.Repos[0].Ref = "refs/fride/parked/other/api" // the real one goes with the first reopen
	git(t, cfg.Repos[0].Main, "update-ref", p.Repos[0].Ref, p.Repos[0].WIP)
	if _, _, err := Reopen(cfg, st, slug, store.StatusOpen); err != nil {
		t.Fatal(err)
	}
	// Killed after the worktree was back with its work, before the record went.
	record()
	if _, notes, err := Reopen(cfg, st, slug, store.StatusOpen); err != nil {
		t.Fatalf("%v (%v)", err, notes)
	}
	checkDirty(t, wt, "a")
	// Killed before the work was applied.
	git(t, wt, "reset", "-q", "--hard")
	git(t, wt, "clean", "-qfd")
	git(t, cfg.Repos[0].Main, "update-ref", p.Repos[0].Ref, p.Repos[0].WIP)
	record()
	if _, notes, err := Reopen(cfg, st, slug, store.StatusOpen); err != nil {
		t.Fatalf("%v (%v)", err, notes)
	}
	checkDirty(t, wt, "a")
	// Other work since: neither is overwritten.
	writeFile(t, filepath.Join(wt, "main.txt"), "other\n")
	record()
	if _, _, err := Reopen(cfg, st, slug, store.StatusOpen); err == nil || !strings.Contains(err.Error(), p.Repos[0].WIP) {
		t.Errorf("reopened over other changes: %v", err)
	}
	if got := readFile(t, filepath.Join(wt, "main.txt")); got != "other\n" {
		t.Errorf("main.txt = %q", got)
	}
}

// A folder that appeared where the worktree was is moved aside, not deleted.
func TestReopenOverAFolderThatAppeared(t *testing.T) {
	identity(t)
	cfg, st := trashHome(t, "api")
	slug := newTask(t, cfg, st, "foo", "api").Slug
	if _, err := journal.Write(cfg, slug, journal.Options{Name: "foo", Repos: []string{"api"}}); err != nil {
		t.Fatal(err)
	}
	if p := park(t, cfg, st, slug); p.Repos[0].WIP != "" {
		t.Errorf("the rationale document counted as uncommitted work: %+v", p)
	}
	writeFile(t, filepath.Join(cfg.RepoDir(slug, "api"), "build", "x"), "x")
	_, notes, err := Reopen(cfg, st, slug, store.StatusOpen)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(cfg.RepoDir(slug, "api"), "main.txt")); got != "v1\n" {
		t.Errorf("main.txt = %q", got)
	}
	found, _ := filepath.Glob(filepath.Join(cfg.WorkspaceDir(slug), ".fride", "parked", "found-api-*", "build", "x"))
	if len(found) != 1 || !strings.Contains(strings.Join(notes, "\n"), "found-api-") {
		t.Errorf("found %v, notes %v", found, notes)
	}
}

// Deleting a parked task keeps the same copy in the trash as any other.
func TestDeleteParked(t *testing.T) {
	identity(t)
	cfg, st := trashHome(t, "api")
	slug := newTask(t, cfg, st, "foo", "api").Slug
	dirty(t, cfg.RepoDir(slug, "api"), "a")
	park(t, cfg, st, slug)
	if _, id, err := Remove(cfg, st, slug, RemoveOptions{Force: true, Purge: true}); err != nil || id != "foo" {
		t.Fatalf("delete: %q %v", id, err)
	}
	gone(t, cfg.WorkspaceDir(slug))
	back, _, err := Restore(cfg, st, "foo", "")
	if err != nil || back.Parked != nil {
		t.Fatalf("restore: %+v %v", back, err)
	}
	checkDirty(t, cfg.RepoDir(slug, "api"), "a")
}

func TestParkOnlyDone(t *testing.T) {
	cfg, st := trashHome(t, "api")
	slug := newTask(t, cfg, st, "foo", "api").Slug
	if _, err := Park(cfg, st, slug); !errors.Is(err, ErrNotDone) {
		t.Errorf("parked an open task: %v", err)
	}
	if _, err := os.Stat(cfg.RepoDir(slug, "api")); err != nil {
		t.Error(err)
	}
}

// A folder name is not always a valid ref name, and the ref of a parked
// repository is not built from it unchanged.
func TestParkARepositoryWhoseNameIsNoRef(t *testing.T) {
	identity(t)
	cfg, st := trashHome(t, "My App")
	slug := newTask(t, cfg, st, "foo", "My App").Slug
	dirty(t, cfg.RepoDir(slug, "My App"), "a")
	p := park(t, cfg, st, slug)
	if len(p.Kept) != 0 || len(p.Repos) != 1 || p.Repos[0].Name != "My App" {
		t.Fatalf("parked %+v", p)
	}
	if _, notes, err := Reopen(cfg, st, slug, store.StatusOpen); err != nil {
		t.Fatalf("%v (%v)", err, notes)
	}
	checkDirty(t, cfg.RepoDir(slug, "My App"), "a")
	if refs := out(t, cfg.Repos[0].Main, "for-each-ref", "refs/fride/"); refs != "" {
		t.Errorf("refs left behind: %s", refs)
	}
}

// A workspace file that appeared while the task was parked does not leave
// the one from before in parked/root, where it would stop the next park.
func TestReopenOverAWorkspaceFileThatAppeared(t *testing.T) {
	identity(t)
	cfg, st := trashHome(t, "api")
	slug := newTask(t, cfg, st, "foo", "api").Slug
	ws := cfg.WorkspaceDir(slug)
	writeFile(t, filepath.Join(ws, "PLAN.md"), "before\n")
	park(t, cfg, st, slug)
	writeFile(t, filepath.Join(ws, "PLAN.md"), "new\n")
	_, notes, err := Reopen(cfg, st, slug, store.StatusOpen)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(ws, "PLAN.md")); got != "new\n" {
		t.Errorf("PLAN.md = %q", got)
	}
	found, _ := filepath.Glob(filepath.Join(ws, ".fride", "parked", "found-root-*", "PLAN.md"))
	if len(found) != 1 || readFile(t, found[0]) != "before\n" || !strings.Contains(strings.Join(notes, "\n"), found[0]) {
		t.Errorf("found %v, notes %v", found, notes)
	}
	gone(t, filepath.Join(ws, ".fride", "parked", "root"))
	if p := park(t, cfg, st, slug); len(p.Kept) != 0 {
		t.Errorf("parked again: %+v", p)
	}
}

// A park waiting for a Done task's retro and a delete of that task never run
// at the same time, and a park after the delete finds nothing to put away.
func TestDeleteWhileAParkWaits(t *testing.T) {
	identity(t)
	cfg, st := trashHome(t, "api")
	slug := newTask(t, cfg, st, "foo", "api").Slug
	dirty(t, cfg.RepoDir(slug, "api"), "a")
	done(t, st, slug)
	var free error = errors.New("not asked")
	beforeTrash = func() {
		f, err := os.Open(filepath.Join(cfg.RunDir(slug), "park.lock"))
		if err != nil {
			free = err
			return
		}
		defer f.Close()
		if free = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); free == nil {
			_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		}
	}
	t.Cleanup(func() { beforeTrash = func() {} })
	if _, _, err := Remove(cfg, st, slug, RemoveOptions{Force: true, Purge: true}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(free, unix.EWOULDBLOCK) {
		t.Errorf("a park could start in the middle of the delete: %v", free)
	}
	if p, err := Park(cfg, st, slug); err == nil {
		t.Errorf("parked a deleted task: %+v", p)
	}
	if refs := out(t, cfg.Repos[0].Main, "for-each-ref", "refs/fride/parked/"); refs != "" {
		t.Errorf("refs left behind: %s", refs)
	}
	if got := out(t, filepath.Join(cfg.Home, "origin", "api.git"), "for-each-ref", "refs/heads/wip/"); got != "" {
		t.Errorf("pushed: %s", got)
	}
}
