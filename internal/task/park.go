package task

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/gitid"
	"github.com/Icewater1337/fride/internal/handed"
	"github.com/Icewater1337/fride/internal/journal"
	"github.com/Icewater1337/fride/internal/quality"
	"github.com/Icewater1337/fride/internal/stack"
	"github.com/Icewater1337/fride/internal/store"
	"github.com/Icewater1337/fride/internal/trash"
	"github.com/Icewater1337/fride/internal/wip"
	"github.com/Icewater1337/fride/internal/workspace"
	"golang.org/x/sys/unix"
)

// Parking puts the code of a Done task away: its worktrees go, and with them
// the dependencies and build output that fill a disk, and only the sidecar
// folder (.fride) stays. Reopening the task brings the code back.
//
// Per repository, the uncommitted work — untracked files included, ignored
// ones not — becomes a commit on top of the worktree's HEAD, pinned by a ref in
// the main checkout and pushed to a branch of its own on origin. The task's
// branch is neither moved nor pushed: a pull request open on it must not get
// half-done work. What git does not have moves into the sidecar folder: the
// files at the workspace root, and the local config edited in the workspace.
//
// Whatever cannot be put away safely stays where it is, and the task says why.

// ErrNotDone: only a Done task is parked. One reopened while it waited for its
// turn is not an error to report.
var ErrNotDone = errors.New("the task is not done")

const pushTimeout = 5 * time.Minute

// RationaleFile is the document of a parked task, in its workspace.
func RationaleFile(cfg *config.Config, slug string) string {
	return filepath.Join(cfg.WorkspaceDir(slug), stack.SidecarDir, "rationale.md")
}

// parkedPath is in the part of the sidecar folder that holds what was moved
// out of the way: root/ from the workspace root, local/<repo>/ local config.
func parkedPath(cfg *config.Config, slug string, p ...string) string {
	return filepath.Join(append([]string{cfg.WorkspaceDir(slug), stack.SidecarDir, "parked"}, p...)...)
}

// withParkLock keeps parking and reopening one task apart, across the server
// and the CLI.
func withParkLock(cfg *config.Config, slug string, fn func() error) error {
	if err := os.MkdirAll(cfg.RunDir(slug), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(cfg.RunDir(slug), "park.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	return fn()
}

func gitIn(dir string, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	// Nobody is there to answer a prompt.
	cmd.Env = append(append(os.Environ(), env...), "GIT_TERMINAL_PROMPT=0")
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if ctx.Err() != nil {
			msg = "timed out"
		} else if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", args[0], msg)
	}
	return strings.TrimSpace(out.String()), nil
}

// Park puts a Done task's code away. The caller has closed the task's
// terminals. What stayed, and why, is in the result's Kept; the error is only
// for a task that could not be looked at, or is not Done.
func Park(cfg *config.Config, st *store.Store, slug string) (p *store.Parked, err error) {
	err = withParkLock(cfg, slug, func() error {
		t, err := st.Get(slug)
		if err != nil {
			return err
		}
		if t.Status != store.StatusDone {
			return ErrNotDone
		}
		p = &store.Parked{At: time.Now().UTC(), Pending: true}
		if t.Parked != nil {
			p.Repos = t.Parked.Repos // parked by an earlier run
		}
		save := func() error {
			_, err := st.Update(slug, func(t *store.Task) error { t.Parked = p; return nil })
			return err
		}
		p.Kept = parkAll(cfg, st, t, p, save)
		for repo, why := range p.Kept { // git explains itself at length; a card has a line
			if why = strings.Join(strings.Fields(why), " "); len(why) > 300 {
				why = strings.ToValidUTF8(why[:300], "") + "…"
			}
			p.Kept[repo] = why
		}
		p.Pending = false
		return save()
	})
	return p, err
}

func parkAll(cfg *config.Config, st *store.Store, t *store.Task, p *store.Parked, save func() error) (kept map[string]string) {
	slug, ws := t.Slug, cfg.WorkspaceDir(t.Slug)
	kept = map[string]string{}
	if _, err := stack.Down(cfg, slug); err != nil {
		kept["workspace"] = "its stack could not be stopped: " + err.Error()
		return kept
	}
	if s := stack.Get(cfg, slug); s.Up || s.Running > 0 {
		kept["workspace"] = "its stack is still running"
		return kept
	}
	// These read the worktrees, so before they go.
	quality.Keep(cfg, st, slug)
	workspace.RefreshCopies(cfg, slug) // a secret set here reaches the other checkouts
	names := make([]string, 0, len(t.Repos))
	for _, r := range t.Repos {
		names = append(names, r.Name)
	}
	if err := journal.TakeDoc(cfg, slug, names, RationaleFile(cfg, slug)); err != nil {
		log.Printf("task %s: parking: the rationale document: %v", slug, err)
	}

	env, err := gitid.ForID(cfg.Settings, cfg.StateDir, t.GitIdentity)
	if err != nil {
		log.Printf("task %s: parking: %v — it is pushed with git's own configuration", slug, err)
	}
	entries, err := os.ReadDir(ws)
	if err != nil {
		kept["workspace"] = err.Error()
		return kept
	}
	left := trash.MaxTotal
	for _, e := range entries {
		if _, err := os.Lstat(filepath.Join(ws, e.Name(), ".git")); err != nil {
			continue
		}
		repo, ok := cfg.Repo(e.Name())
		if !ok {
			kept[e.Name()] = "not one of the repositories FrIDE knows"
			continue
		}
		if err := parkRepo(cfg, t, repo, p, handed.AddGit(env, repo.Name), &left, save); err != nil {
			kept[repo.Name] = err.Error()
		}
	}
	if len(kept) > 0 {
		return kept // an agent's guide and plans stay beside the code they are about
	}
	if err := parkRoot(cfg, slug); err != nil {
		kept["workspace"] = err.Error()
	}
	stack.ForgetLogs(cfg, slug)
	return kept
}

// parkable refuses what parking could not bring back, before it changes anything.
func parkable(repo config.Repo, wt string, left *int64) error {
	if err := trash.WorktreeOf(repo.Main, wt); err != nil {
		return err
	}
	if err := settled(wt); err != nil {
		return err
	}
	return trash.CheckUntracked(repo.Name, wt, left)
}

// WouldKeep says, per repository, why parking would leave it: for the dry run.
func WouldKeep(cfg *config.Config, t *store.Task) map[string]error {
	out, left := map[string]error{}, trash.MaxTotal
	for _, r := range workspace.Repos(cfg, t.Slug) {
		if err := parkable(r, cfg.RepoDir(t.Slug, r.Name), &left); err != nil {
			out[r.Name] = err
		}
	}
	return out
}

// parkRepo puts one worktree away. On an error it is still there, as it was.
func parkRepo(cfg *config.Config, t *store.Task, repo config.Repo, p *store.Parked, env []string, left *int64, save func() error) error {
	wt := cfg.RepoDir(t.Slug, repo.Name)
	if err := parkable(repo, wt, left); err != nil {
		return err
	}
	head, err := gitIn(wt, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	r := store.ParkedRepo{Name: repo.Name, Head: head,
		// With when the task was made: two FrIDE homes can share a repository,
		// and a slug.
		Ref: fmt.Sprintf("refs/fride/parked/%s-%d/%s", t.Slug, t.Created.Unix(), refName(repo.Name))}
	if ref, err := gitIn(wt, nil, "symbolic-ref", "--quiet", "HEAD"); err == nil {
		r.Branch = strings.TrimPrefix(ref, "refs/heads/")
	}
	// Both GitHub and GitLab start no CI for a commit that says [skip ci].
	r.WIP, err = wip.CommitAs(wt, head, "chore: park uncommitted work of "+t.Slug+" [skip ci]\n\n"+
		"The task was done with this left uncommitted on "+orHead(r.Branch)+".\nReopening it puts these changes back.", env)
	if err != nil {
		return fmt.Errorf("recording the uncommitted work: %w", err)
	}
	if _, err := gitIn(repo.Main, nil, "update-ref", "-m", "fride: task "+t.Slug+" parked", r.Ref, pinned(r)); err != nil {
		return err
	}
	if r.WIP != "" {
		if _, err := gitIn(wt, nil, "remote", "get-url", "origin"); err == nil {
			// Named after its commit, so it is always new: a colleague's task
			// can have the same id, and nothing of theirs may be overwritten.
			r.Pushed = "wip/" + t.Slug + "-" + r.WIP[:10]
			if _, err := gitIn(wt, env, "push", "--quiet", "origin", r.WIP+":refs/heads/"+r.Pushed); err != nil {
				return fmt.Errorf("its uncommitted work could not be pushed: %w", err)
			}
		}
	}
	if err := workspace.SaveEdited(cfg, t.Slug, repo.Name, parkedPath(cfg, t.Slug, "local", repo.Name)); err != nil {
		return fmt.Errorf("its local config: %w", err)
	}
	// Written down before the worktree goes: an interruption in between leaves
	// a record with the code still there, never the other way round.
	drop := func() {
		p.Repos = slices.DeleteFunc(slices.Clone(p.Repos), func(x store.ParkedRepo) bool { return x.Name == r.Name })
	}
	drop()
	p.Repos = append(p.Repos, r)
	if err := save(); err != nil {
		drop()
		return err
	}
	if err := removeWorktree(repo.Main, wt, r); err != nil {
		drop()
		return err
	}
	stack.ForgetSetup(cfg, t.Slug, repo.Name)
	return nil
}

// Uncommitted lists, per repository of a task that is not parked yet, what
// parking it would push: `git status --porcelain` lines, without the
// rationale document, which is taken out first.
func Uncommitted(cfg *config.Config, t *store.Task) map[string][]string {
	names := make([]string, 0, len(t.Repos))
	for _, r := range t.Repos {
		names = append(names, r.Name)
	}
	host, doc := journal.DocPath(cfg, t.Slug, names)
	out := map[string][]string{}
	for _, r := range workspace.Repos(cfg, t.Slug) {
		wt := cfg.RepoDir(t.Slug, r.Name)
		s, err := gitIn(wt, nil, "-c", "status.relativePaths=false", "status", "--porcelain", "--untracked-files=all")
		if err != nil {
			out[r.Name] = []string{"! " + err.Error()}
			continue
		}
		for _, l := range strings.Split(s, "\n") {
			_, path, _ := strings.Cut(strings.TrimSpace(l), " ")
			path = filepath.Join(wt, strings.TrimSpace(path))
			if l == "" || r.Name == host && (path == doc || path == filepath.Join(filepath.Dir(doc), "index.md")) {
				continue
			}
			out[r.Name] = append(out[r.Name], strings.TrimSpace(l))
		}
	}
	return out
}

// refName is a repository's name as a part of a ref: a folder name may hold
// what a ref may not (a space, "..", a trailing ".lock"). The hash keeps two
// names that read alike apart; reopening uses the ref the task stored, so one
// parked under the plain name still comes back.
func refName(name string) string {
	sum := sha256.Sum256([]byte(name))
	safe := strings.Map(func(r rune) rune {
		if r < 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_') {
			return r
		}
		return '-'
	}, name)
	return safe + "-" + hex.EncodeToString(sum[:4])
}

func pinned(r store.ParkedRepo) string {
	if r.WIP != "" {
		return r.WIP
	}
	return r.Head
}

func orHead(branch string) string {
	if branch == "" {
		return "a detached HEAD"
	}
	return branch
}

// settled refuses a worktree whose state a commit cannot hold: an operation git
// is in the middle of, and submodules, whose own changes `git add` leaves out.
func settled(wt string) error {
	dir, err := gitIn(wt, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	for f, what := range map[string]string{"rebase-merge": "rebase", "rebase-apply": "rebase",
		"MERGE_HEAD": "merge", "CHERRY_PICK_HEAD": "cherry-pick", "REVERT_HEAD": "revert"} {
		if _, err := os.Lstat(filepath.Join(dir, f)); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("it is in the middle of a %s: finish or abort it first", what)
		}
	}
	if _, err := os.Lstat(filepath.Join(wt, ".gitmodules")); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	subs, err := gitIn(wt, nil, "submodule", "status")
	if err != nil {
		return err
	}
	// A leading "-" is a submodule that is not checked out. gitIn trims, and
	// what it could trim (the space of one in sync) is not a dash either.
	for _, l := range strings.Split(subs, "\n") {
		if l != "" && !strings.HasPrefix(l, "-") {
			return errors.New("it has submodules checked out, whose changes would be lost")
		}
	}
	return nil
}

// holds reports whether the worktree is exactly what r records.
func holds(wt string, r store.ParkedRepo) (bool, error) {
	head, err := gitIn(wt, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || head != r.Head {
		return false, err
	}
	now, err := wip.Commit(wt, head, "compare")
	if err != nil || now == "" || r.WIP == "" {
		return now == r.WIP, err
	}
	a, err := gitIn(wt, nil, "rev-parse", now+"^{tree}")
	if err != nil {
		return false, err
	}
	b, err := gitIn(wt, nil, "rev-parse", r.WIP+"^{tree}")
	return a == b, err
}

func removeWorktree(main, wt string, r store.ParkedRepo) error {
	// Pushing took a while, and an editor may have saved a file meanwhile.
	if same, err := holds(wt, r); err != nil {
		return err
	} else if !same {
		return errors.New("it changed while it was being put away")
	}
	// A headless agent run leaves a stale lock behind.
	_, _ = gitIn(main, nil, "worktree", "unlock", wt)
	args := []string{"worktree", "remove", wt}
	if r.WIP != "" {
		args = []string{"worktree", "remove", "--force", wt}
	}
	_, err := gitIn(main, nil, args...)
	if err == nil {
		return nil
	}
	if trash.WorktreeOf(main, wt) == nil {
		return err
	}
	// git forgets a worktree even when it could not delete every file of it
	// (one in a read-only folder, say). There is no going back from there.
	if err := os.RemoveAll(wt); err != nil {
		log.Printf("parking %s: some files could not be deleted: %v", wt, errors.Unwrap(err))
	}
	return nil
}

// parkRoot moves what lies beside the worktrees into the sidecar folder: the
// agent's guide and plans, and whatever the user put there. It is in no
// repository, so moving it is all that keeps it.
func parkRoot(cfg *config.Config, slug string) error {
	ws, to := cfg.WorkspaceDir(slug), parkedPath(cfg, slug, "root")
	handed.Clear(cfg.StateDir, ws)
	entries, err := os.ReadDir(ws)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(to, 0o700); err != nil {
		return err
	}
	for _, e := range entries {
		from := filepath.Join(ws, e.Name())
		_, noPkg := os.Lstat(filepath.Join(ws, "package.json"))
		switch {
		case e.Name() == stack.SidecarDir:
			continue
		case e.Name() == ".DS_Store", e.Name() == "node_modules" && noPkg == nil:
			err = os.RemoveAll(from)
		default:
			if _, err := os.Lstat(filepath.Join(to, e.Name())); err == nil {
				return fmt.Errorf("%s is in %s already", e.Name(), to)
			}
			err = os.Rename(from, filepath.Join(to, e.Name()))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Reopen moves a task out of Done (or anywhere else) and brings its code back
// when it is parked, with the setup steps started as for a new task. When
// something cannot be brought back the task stays as it was, with what did come
// back in place, and reopening it again goes on from there.
func Reopen(cfg *config.Config, st *store.Store, slug string, status store.Status) (t *store.Task, notes []string, err error) {
	err = withParkLock(cfg, slug, func() error {
		var back []string
		if back, notes, err = unpark(cfg, st, slug); err != nil {
			return err
		}
		// Under the lock, or a park waiting for it would still find it Done.
		if t, err = st.Update(slug, func(t *store.Task) error { t.Status = status; return nil }); err != nil {
			return err
		}
		if len(back) > 0 {
			notes = append(notes, arrived(cfg, st, slug, back)...)
		}
		return nil
	})
	return t, notes, err
}

// unpark brings a task's code back, and returns the repositories it did that
// for. A task that is not parked has nothing to do.
func unpark(cfg *config.Config, st *store.Store, slug string) (back, notes []string, err error) {
	t, err := st.Get(slug)
	if err != nil || t.Parked == nil {
		return nil, nil, err
	}
	workspace.PruneStale(cfg)
	// Fetched back as it was pushed: a private origin may serve only the identity.
	env, err := gitid.ForID(cfg.Settings, cfg.StateDir, t.GitIdentity)
	if err != nil {
		log.Printf("task %s: reopening: %v — it is fetched with git's own configuration", slug, err)
	}
	for _, r := range t.Parked.Repos {
		branch, n, err := unparkRepo(cfg, slug, r, env)
		for _, s := range n {
			notes = append(notes, r.Name+": "+s)
		}
		if err != nil {
			return back, notes, fmt.Errorf("%s could not be brought back: %w", r.Name, err)
		}
		// One at a time, so that a failure at the next one loses nothing.
		if _, err := st.Update(slug, func(t *store.Task) error {
			t.Parked.Repos = slices.DeleteFunc(t.Parked.Repos, func(x store.ParkedRepo) bool { return x.Name == r.Name })
			for i := range t.Repos {
				if t.Repos[i].Name == r.Name && branch != "" {
					t.Repos[i].Branch = branch
				}
			}
			return nil
		}); err != nil {
			return back, notes, err
		}
		if repo, ok := cfg.Repo(r.Name); ok {
			_, _ = gitIn(repo.Main, nil, "update-ref", "-d", r.Ref, pinned(r))
		}
		_ = os.RemoveAll(parkedPath(cfg, slug, "local", r.Name))
		back = append(back, r.Name)
	}
	n, err := unparkRoot(cfg, slug)
	notes = append(notes, n...)
	if err != nil {
		return back, notes, err
	}
	_, err = st.Update(slug, func(t *store.Task) error { t.Parked = nil; return nil })
	return back, notes, err
}

func unparkRepo(cfg *config.Config, slug string, r store.ParkedRepo, env []string) (branch string, notes []string, err error) {
	repo, ok := cfg.Repo(r.Name)
	if !ok {
		return "", nil, errors.New("the repository is not under the base folders any more")
	}
	wt := cfg.RepoDir(slug, r.Name)
	branch = r.Branch
	if trash.WorktreeOf(repo.Main, wt) != nil {
		// Not a worktree, yet there: an editor or a build wrote into the empty
		// place. Out of the way, not deleted.
		if _, err := os.Lstat(wt); err == nil {
			aside := parkedPath(cfg, slug, fmt.Sprintf("found-%s-%d", r.Name, time.Now().Unix()))
			if err := os.MkdirAll(filepath.Dir(aside), 0o700); err != nil {
				return "", nil, err
			}
			if err := os.Rename(wt, aside); err != nil {
				return "", nil, err
			}
			notes = append(notes, "a folder had appeared in its place; it is now "+aside)
		}
		if err := fetchParked(repo, r, env); err != nil {
			return "", notes, err
		}
		var made bool
		var note string
		if branch, made, note, err = trash.PlaceBranch(repo.Main, trash.Repo{Name: r.Name, Branch: r.Branch, Head: r.Head}); err != nil {
			return "", notes, err
		}
		args := []string{"worktree", "add", wt, branch}
		if branch == "" {
			args = []string{"worktree", "add", "--detach", wt, r.Head}
		}
		if _, err := gitIn(repo.Main, nil, args...); err != nil {
			if made {
				_, _ = gitIn(repo.Main, nil, "update-ref", "-d", "refs/heads/"+branch, r.Head)
			}
			return "", notes, err
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	// The worktree may have been there all along: parking or reopening it was
	// interrupted. Then its uncommitted work is applied only where it is not.
	if r.WIP != "" {
		same, err := holds(wt, r)
		if err != nil {
			return "", notes, err
		}
		clean, err := holds(wt, store.ParkedRepo{Head: r.Head})
		if err != nil {
			return "", notes, err
		}
		switch {
		case same:
		case clean:
			if err := wip.Apply(wt, r.WIP); err != nil {
				return "", notes, fmt.Errorf("re-applying the uncommitted work, which is commit %s: %w", r.WIP, err)
			}
			if r.Pushed != "" {
				notes = append(notes, "its uncommitted work is back; branch "+r.Pushed+" on origin still has it too")
			}
		default:
			return "", notes, fmt.Errorf("its worktree has other changes than the ones parked in commit %s: commit or remove them first", r.WIP)
		}
	}
	// Its notes are about the copy list, not about this task; a file that could
	// not be copied is tried again at every start.
	workspace.CopyLocalConfig(cfg, r.Name, wt)
	if err := workspace.PutEdited(parkedPath(cfg, slug, "local", r.Name), wt); err != nil {
		return "", notes, fmt.Errorf("its local config: %w", err)
	}
	return branch, notes, nil
}

// fetchParked gets the parked commit from origin when the main checkout does
// not have it: it was cloned again since.
func fetchParked(repo config.Repo, r store.ParkedRepo, env []string) error {
	has := func() bool {
		_, err := gitIn(repo.Main, nil, "cat-file", "-e", pinned(r)+"^{commit}")
		return err == nil
	}
	if has() {
		return nil
	}
	from := r.Pushed
	if from == "" {
		from = r.Branch
	}
	if from != "" {
		if _, err := gitIn(repo.Main, handed.AddGit(env, repo.Name), "fetch", "--quiet", "origin", "refs/heads/"+from); err != nil {
			return fmt.Errorf("commit %s is not in %s: %w", pinned(r), repo.Main, err)
		}
	}
	if !has() {
		return fmt.Errorf("commit %s is neither in %s nor on origin", pinned(r), repo.Main)
	}
	return nil
}

func unparkRoot(cfg *config.Config, slug string) (notes []string, err error) {
	from := parkedPath(cfg, slug, "root")
	entries, err := os.ReadDir(from)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Left in root/, the one from before would stop the next park.
	aside := parkedPath(cfg, slug, fmt.Sprintf("found-root-%d", time.Now().Unix()))
	for _, e := range entries {
		at := filepath.Join(cfg.WorkspaceDir(slug), e.Name())
		to := at
		if _, err := os.Lstat(at); err == nil {
			if err := os.MkdirAll(aside, 0o700); err != nil {
				return notes, err
			}
			to = filepath.Join(aside, e.Name())
		}
		if err := os.Rename(filepath.Join(from, e.Name()), to); err != nil {
			return notes, err
		}
		if to != at {
			notes = append(notes, fmt.Sprintf("%s is there already; the one from before is now %s", at, to))
		}
	}
	// Only what is empty: os.Remove deletes nothing else.
	_ = os.Remove(from)
	_ = os.Remove(parkedPath(cfg, slug, "local"))
	_ = os.Remove(parkedPath(cfg, slug))
	return notes, nil
}
