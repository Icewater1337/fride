// Package move carries a task from one computer to another: "continue on
// another computer".
//
// What travels, per repository: the task's branch and, as a separate commit on
// top of it, everything not committed yet — modified, deleted and untracked
// files alike. Ignored files (.env, node_modules) do not travel: the target
// copies its own local config like any new workspace does. On the source they
// stay, set aside with the worktree, until the target confirms the arrival — a
// failed move puts them back — and go with the worktree once it has. Both go as a git bundle straight from computer
// to computer, so nothing is pushed anywhere and half-done work does not have to
// be committed to move. A bundle only contains what the target is missing: the
// target first says which base commits it has (fetching its own remote if
// needed), and only history after those is sent.
//
// Besides the repositories: the task itself, its decision log, the Claude
// Code transcripts recorded in the workspace, rewritten to the new paths so the
// conversation can be resumed there with everything the agent already knew, and
// every file at the workspace root outside the repositories — a plan, notes,
// idea pages, the agent's local settings. The source deletes only what
// travelled.
//
// The stack does not travel: it is stopped on the source and started fresh on
// the target, on a slot of its own.
//
// The protocol is two-phase, so that a failure part-way leaves the task intact
// on the source:
//
//  1. source: stop the agent and the stack, Snapshot, ask the target what it
//     Has, stream the archive to the target's Prepare (which only fetches into
//     side refs — nothing visible changes there yet);
//  2. source: Detach sets its worktrees aside (renamed, nothing deleted);
//     target: Finish creates the workspace and registers the task;
//  3. source: on success Forget the task, the worktrees set aside included; on
//     failure Restore the worktrees as they were and tell the target to Abort.
package move

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/agent"
	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/handed"
	"github.com/Icewater1337/fride/internal/journal"
	"github.com/Icewater1337/fride/internal/review"
	"github.com/Icewater1337/fride/internal/store"
	"github.com/Icewater1337/fride/internal/wip"
	"github.com/Icewater1337/fride/internal/workspace"
)

// Version of the archive format. 2 added Root: an older target would ignore it
// and the source would then delete files that never arrived.
const Version = 2

// Manifest describes a task in transit.
type Manifest struct {
	Version int        `json:"version"`
	Task    store.Task `json:"task"`
	// From is the source computer's node name.
	From string `json:"from"`
	// Workspace is the task's folder on the source; transcripts are rewritten
	// from it to the folder on the target.
	Workspace   string       `json:"workspace"`
	Repos       []Repo       `json:"repos"`
	Transcripts []Transcript `json:"transcripts,omitempty"`
	// Root is every file at the workspace root outside the repositories.
	Root []RootFile `json:"root,omitempty"`
	// Resume is the conversation to reopen on arrival.
	Resume string `json:"resume,omitempty"`
	// Source is the task's id where it came from, set only when it arrives
	// under another one (`fride task import --as`). The bundles still carry
	// the snapshot under that id, and a branch that is busy here is then
	// continued on a branch of the new id's own.
	Source string `json:"source,omitempty"`
	// NoEdits leaves the captured edits out of the archive (review.Capture).
	NoEdits bool `json:"-"`

	// aside is, per repository, where Detach set its worktree aside. It
	// lives only in the source's memory, between Detach and Restore or Forget.
	aside map[string]aside
}

// RootFile is one file at the workspace root, outside the repositories. Its
// size and time are as Snapshot saw them: Forget deletes the source's copy only
// while both still match, so a file changed since is kept.
type RootFile struct {
	// Path is relative to the workspace, with forward slashes; in the
	// archive it is root/<Path>.
	Path    string      `json:"path"`
	Mode    os.FileMode `json:"mode"`
	Size    int64       `json:"size"`
	ModTime time.Time   `json:"modTime"`
}

// Repo is one repository of the task in transit.
type Repo struct {
	Name   string `json:"name"`
	Branch string `json:"branch"`
	Head   string `json:"head"`
	// WIP is the commit holding everything uncommitted, on top of Head; empty
	// when the worktree was clean.
	WIP string `json:"wip,omitempty"`
	// Base is the commit the target already has; the bundle only carries
	// history after it. Empty means the bundle is complete.
	Base string `json:"base,omitempty"`
	// Bundle is the bundle's path inside the archive; empty when there is
	// nothing to send (the branch is at Base and nothing is uncommitted).
	Bundle string `json:"bundle,omitempty"`
}

// Transcript is one conversation file inside the archive.
type Transcript struct {
	File string `json:"file"`
	Cwd  string `json:"cwd"`
}

func git(dir string, env []string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return strings.TrimSpace(out.String()), fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimSpace(out.String()), nil
}

// removeUnder is os.RemoveAll for a path that must lie strictly inside root.
// Paths here are built from slugs and names another computer sent; a ".."
// that slipped past a check where the path was built once reached the whole
// state directory, so the check is made again at the one place that deletes.
func removeUnder(root, p string) error {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("refusing to remove %s: it is not inside %s", p, root)
	}
	return os.RemoveAll(p)
}

func wipRef(slug, repo string) string      { return "refs/fride/wip/" + slug + "/" + repo }
func incomingRef(slug, repo string) string { return "refs/fride/incoming/" + slug + "/" + repo }
func incomingWIP(slug, repo string) string { return "refs/fride/incoming-wip/" + slug + "/" + repo }

// ---------------------------------------------------------------- source

// Snapshot records the task's state. The agent and the stack must already be
// stopped: a snapshot of files something is still writing is not one.
func Snapshot(cfg *config.Config, t *store.Task, from string) (*Manifest, error) {
	if err := t.CodeHere(); err != nil {
		return nil, err
	}
	m := &Manifest{Version: Version, Task: *t, From: from, Workspace: cfg.WorkspaceDir(t.Slug)}
	m.Task.K, m.Task.Parked = 0, nil
	for _, tr := range t.Repos {
		wt := cfg.RepoDir(t.Slug, tr.Name)
		if _, err := os.Stat(wt); err != nil {
			return nil, fmt.Errorf("%s: worktree missing at %s", tr.Name, wt)
		}
		branch, err := git(wt, nil, "symbolic-ref", "--short", "HEAD")
		if err != nil {
			return nil, fmt.Errorf("%s: not on a branch (detached HEAD) — check out the task's branch first", tr.Name)
		}
		head, err := git(wt, nil, "rev-parse", "HEAD")
		if err != nil {
			return nil, err
		}
		r := Repo{Name: tr.Name, Branch: branch, Head: head}
		if wip, err := snapshotWIP(wt, t.Slug, tr.Name, head); err != nil {
			return nil, fmt.Errorf("%s: recording uncommitted work: %w", tr.Name, err)
		} else {
			r.WIP = wip
		}
		// The commit the task branched from is what the target most likely has.
		if tr.BaseRef != "" {
			if b, err := git(wt, nil, "merge-base", "--end-of-options", "HEAD", tr.BaseRef); err == nil {
				r.Base = b
			}
		}
		m.Repos = append(m.Repos, r)
	}
	root, err := rootFiles(m.Workspace, t.Repos, handed.Paths(cfg.StateDir))
	if err != nil {
		return nil, fmt.Errorf("listing the workspace's own files: %w", err)
	}
	m.Root = root
	for _, tr := range agent.ClaudeTranscripts(cfg.Home, m.Workspace) {
		m.Transcripts = append(m.Transcripts, Transcript{File: tr.Path, Cwd: tr.Cwd})
	}
	if agent.Normalize(t.Agent) == agent.Claude {
		if rec := agent.Sessions(agent.Claude, cfg.Home, m.Workspace); len(rec) > 0 {
			m.Resume = rec[0].ID
		}
	}
	return m, nil
}

// sidecarDir is the task's own metadata folder in the workspace. It does not
// travel: registering the task on the target writes it afresh.
const sidecarDir = ".fride"

// rootFiles lists the regular files of the workspace outside the task's
// repositories and its sidecar folder. Symlinks and other special files are
// not carried, and so never deleted by Forget either; nor are a bucket's
// secrets.
func rootFiles(ws string, repos []store.TaskRepo, secret map[string]bool) ([]RootFile, error) {
	skip := map[string]bool{sidecarDir: true}
	for _, r := range repos {
		skip[r.Name] = true
	}
	var out []RootFile
	err := filepath.WalkDir(ws, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(ws, p)
		if err != nil || rel == "." {
			return err
		}
		if d.IsDir() {
			if filepath.Dir(rel) == "." && skip[rel] {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || secret[p] {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, RootFile{Path: filepath.ToSlash(rel), Mode: fi.Mode().Perm(), Size: fi.Size(), ModTime: fi.ModTime()})
		return nil
	})
	return out, err
}

// snapshotWIP commits the worktree's uncommitted state (wip.Commit) and
// points refs/fride/wip/<task>/<repo> at it.
func snapshotWIP(wt, slug, repo, head string) (string, error) {
	c, err := wip.Commit(wt, head, "FrIDE: uncommitted work of "+slug)
	if err != nil || c == "" {
		return "", err
	}
	if _, err := git(wt, nil, "update-ref", wipRef(slug, repo), c); err != nil {
		return "", err
	}
	return c, nil
}

// Bases lists, per repository, the commit the bundle would like to start from.
func (m *Manifest) Bases() map[string]string {
	out := map[string]string{}
	for _, r := range m.Repos {
		if r.Base != "" {
			out[r.Name] = r.Base
		}
	}
	return out
}

// WriteArchive streams the task: manifest, bundles, journal and transcripts.
// have says which bases the target has; a repository whose base it lacks gets a
// complete bundle instead.
func WriteArchive(w io.Writer, cfg *config.Config, m *Manifest, have map[string]bool) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	tmp, err := os.MkdirTemp("", "fride-move-*")
	if err != nil {
		return err
	}
	defer removeUnder(os.TempDir(), tmp)

	// Bundles first, so the manifest written last records what was sent.
	man := *m
	man.Repos = append([]Repo(nil), m.Repos...)
	for i := range man.Repos {
		r := &man.Repos[i]
		if !have[r.Name] {
			r.Base = ""
		}
		if r.Base != "" && r.Base == r.Head && r.WIP == "" {
			continue // nothing the target does not already have
		}
		wt := cfg.RepoDir(m.Task.Slug, r.Name)
		file := filepath.Join(tmp, r.Name+".bundle")
		args := []string{"bundle", "create", file, "refs/heads/" + r.Branch}
		if r.WIP != "" {
			args = append(args, wipRef(m.Task.Slug, r.Name))
		}
		if r.Base != "" {
			args = append(args, "^"+r.Base)
		}
		if _, err := git(wt, nil, args...); err != nil {
			return fmt.Errorf("%s: %w", r.Name, err)
		}
		r.Bundle = "bundles/" + r.Name + ".bundle"
		if err := addFile(tw, r.Bundle, file); err != nil {
			return err
		}
	}
	jdir := journal.Dir(cfg, m.Task.Slug)
	if entries, err := os.ReadDir(jdir); err == nil {
		for _, e := range entries {
			// A lock file is this computer's, and only while someone holds it.
			if !e.IsDir() && !strings.HasSuffix(e.Name(), ".lock") {
				if err := addFile(tw, "journal/"+e.Name(), filepath.Join(jdir, e.Name())); err != nil {
					return err
				}
			}
		}
	}
	// The review: viewed marks, comment threads, the AI pass and captured
	// edits. Hunk ids and file hashes are content, so they still match on the
	// other computer once the work in progress is restored there.
	rdir := review.Dir(cfg, m.Task.Slug)
	if entries, err := os.ReadDir(rdir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && !strings.HasSuffix(e.Name(), ".tmp") && !(m.NoEdits && e.Name() == "edits.jsonl") {
				if err := addFile(tw, "review/"+e.Name(), filepath.Join(rdir, e.Name())); err != nil {
					return err
				}
			}
		}
	}
	ws := cfg.WorkspaceDir(m.Task.Slug)
	for _, f := range m.Root {
		if err := addFile(tw, "root/"+f.Path, filepath.Join(ws, filepath.FromSlash(f.Path))); err != nil {
			return err
		}
	}
	man.Transcripts = nil
	for i, t := range m.Transcripts {
		name := fmt.Sprintf("transcripts/%d-%s", i, filepath.Base(t.File))
		if err := addFile(tw, name, t.File); err != nil {
			return err
		}
		man.Transcripts = append(man.Transcripts, Transcript{File: name, Cwd: t.Cwd})
	}
	b, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o644, Size: int64(len(b)), ModTime: time.Now()}); err != nil {
		return err
	}
	if _, err := tw.Write(b); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func addFile(tw *tar.Writer, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: fi.Size(), ModTime: fi.ModTime()}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// Detach sets the task's worktrees aside on the source, ignored files and all,
// so that nothing that exists only here is lost if the move fails. It has to
// happen before the target creates its worktrees: where both computers share
// one repository (two FrIDE homes on one machine), a branch can be checked out
// in one worktree only.
//
// Each worktree folder is renamed to a sibling (asideDir), and its git admin
// folder (<common>/worktrees/<id>) moves out of git's sight to
// <common>/fride-aside/<task>/<repo>. That frees the branch, a `git worktree
// prune` or gc on the target cannot drop the registration, and Restore puts
// back the very same worktree, index and lock included. Both are renames in
// the same folder, never copies. If any of it fails, what was already set aside
// goes back and the move stops with nothing deleted.
func Detach(cfg *config.Config, m *Manifest) error {
	if m.aside == nil {
		m.aside = map[string]aside{}
	}
	for _, r := range m.Repos {
		if _, ok := cfg.Repo(r.Name); !ok {
			continue
		}
		wt := cfg.RepoDir(m.Task.Slug, r.Name)
		if _, err := os.Stat(wt); err != nil {
			continue
		}
		a, err := setAside(wt, m.Task.Slug, r.Name)
		if err != nil {
			err = fmt.Errorf("%s: setting the worktree aside: %w — the move stops, nothing was deleted", r.Name, err)
			if rerr := Restore(cfg, m); rerr != nil {
				err = fmt.Errorf("%w; putting back what was already set aside failed: %v", err, rerr)
			}
			return err
		}
		m.aside[r.Name] = a
	}
	return nil
}

// aside is where Detach put one worktree.
type aside struct {
	Dir, Admin, AdminAside string
}

// asideDir is the sibling a worktree folder is renamed to while it travels.
func asideDir(wt string) string {
	return filepath.Join(filepath.Dir(wt), "."+filepath.Base(wt)+".fride-aside")
}

func setAside(wt, slug, repo string) (aside, error) {
	a := aside{Dir: asideDir(wt)}
	admin, err := git(wt, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return a, err
	}
	// Only a linked worktree's own admin folder may move, never a main .git.
	common := filepath.Dir(filepath.Dir(admin))
	if filepath.Base(filepath.Dir(admin)) != "worktrees" {
		return a, fmt.Errorf("%s is not a linked worktree (git dir %s)", wt, admin)
	}
	a.Admin, a.AdminAside = admin, filepath.Join(common, "fride-aside", slug, repo)
	for _, p := range []string{a.Dir, a.AdminAside} {
		if _, err := os.Lstat(p); err == nil {
			return a, fmt.Errorf("%s already exists, left from an earlier move — look at it, then remove it", p)
		}
	}
	if err := os.MkdirAll(filepath.Dir(a.AdminAside), 0o755); err != nil {
		return a, err
	}
	if err := os.Rename(wt, a.Dir); err != nil {
		return a, err
	}
	if err := os.Rename(a.Admin, a.AdminAside); err != nil {
		if rerr := os.Rename(a.Dir, wt); rerr != nil {
			return a, fmt.Errorf("%w; and %s could not be renamed back to %s: %v", err, a.Dir, wt, rerr)
		}
		return a, err
	}
	return a, nil
}

// putBack undoes setAside.
func putBack(wt string, a aside) error {
	for _, p := range []string{wt, a.Admin} {
		if _, err := os.Lstat(p); err == nil {
			return fmt.Errorf("%s is taken, the worktree is still at %s", p, a.Dir)
		}
	}
	if err := os.Rename(a.AdminAside, a.Admin); err != nil {
		return fmt.Errorf("the worktree is still at %s: %w", a.Dir, err)
	}
	if err := os.Rename(a.Dir, wt); err != nil {
		return fmt.Errorf("the worktree is still at %s: %w", a.Dir, err)
	}
	return nil
}

// checkWorktree confirms that wt is a working worktree of its own, repairing
// its link to the repository once when it is not.
func checkWorktree(repo, wt string) error {
	ok := func() bool {
		out, err := git(wt, nil, "rev-parse", "--git-dir", "--show-toplevel")
		if err != nil {
			return false
		}
		lines := strings.Split(out, "\n")
		top, _ := filepath.EvalSymlinks(lines[len(lines)-1])
		want, _ := filepath.EvalSymlinks(wt)
		return top == want
	}
	if ok() {
		return nil
	}
	_, _ = git(repo, nil, "worktree", "repair", wt)
	if ok() {
		return nil
	}
	return fmt.Errorf("%s exists but is not a working worktree of the repository, and git worktree repair did not fix it", wt)
}

// State is what a task's worktree holds: the commit it is at, and the tree of
// everything in it that is not ignored, committed or not.
type State struct {
	Head string `json:"head"`
	Tree string `json:"tree"`
}

// States is what a task that travels has to look like where it arrives.
func (m *Manifest) States(cfg *config.Config) (map[string]State, error) {
	out := map[string]State{}
	for _, r := range m.Repos {
		main, ok := cfg.Repo(r.Name)
		if !ok {
			return nil, fmt.Errorf("%s: not a repository here", r.Name)
		}
		s, err := stateOf(main.Main, r.Head, r.WIP)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Name, err)
		}
		out[r.Name] = s
	}
	return out, nil
}

// Look is what a task's worktrees hold now.
func Look(cfg *config.Config, t *store.Task) (map[string]State, error) {
	out := map[string]State{}
	for _, r := range t.Repos {
		wt := cfg.RepoDir(t.Slug, r.Name)
		head, err := git(wt, nil, "rev-parse", "HEAD")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Name, err)
		}
		c, err := wip.Commit(wt, head, "FrIDE: a look at "+t.Slug)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Name, err)
		}
		s, err := stateOf(wt, head, c)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Name, err)
		}
		out[r.Name] = s
	}
	return out, nil
}

func stateOf(dir, head, wip string) (State, error) {
	c := head
	if wip != "" {
		c = wip
	}
	tree, err := git(dir, nil, "rev-parse", "--verify", c+"^{tree}")
	return State{Head: head, Tree: tree}, err
}

// Restore puts the worktrees back after a failed move: those Detach set aside
// exactly as they were, ignored files and the index included. A worktree that
// was missing already is checked out again, with the uncommitted work
// re-applied. It returns an error naming every repository that did not come
// back as it was.
func Restore(cfg *config.Config, m *Manifest) error {
	var errs []string
	for _, r := range m.Repos {
		main, ok := cfg.Repo(r.Name)
		if !ok {
			continue
		}
		wt := cfg.RepoDir(m.Task.Slug, r.Name)
		if a, ok := m.aside[r.Name]; ok {
			if err := putBack(wt, a); err != nil {
				errs = append(errs, r.Name+": "+err.Error())
				continue
			}
			delete(m.aside, r.Name)
		}
		if _, err := os.Stat(wt); err == nil {
			if err := checkWorktree(main.Main, wt); err != nil {
				errs = append(errs, r.Name+": "+err.Error())
			}
			continue
		}
		if _, err := git(main.Main, nil, "worktree", "add", wt, r.Branch); err != nil {
			errs = append(errs, r.Name+": "+err.Error())
			continue
		}
		if r.WIP != "" {
			if err := applyWIP(wt, r.WIP); err != nil {
				errs = append(errs, r.Name+": "+err.Error())
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// applyWIP re-creates uncommitted work in a worktree checked out at the WIP
// commit's parent (wip.Apply).
func applyWIP(wt, c string) error { return wip.Apply(wt, c) }

// Forget removes what is left of the task on the source after a successful
// move: the files that travelled, the sidecar, the folders they leave empty and
// then the workspace folder. Anything else — a file changed since the
// snapshot, a symlink, whatever appeared later — is kept, and listed in kept:
// deleting it would lose it on both computers. The sidecar goes regardless, or
// the store would adopt the task straight back from what is left. The branches
// stay — they are the user's — and so do the snapshot refs, for a while, as a
// way back. The journal, the review state and the transcripts that travelled
// go too: left here they would become those of the next task to take this id.
func Forget(cfg *config.Config, m *Manifest) (kept []string, err error) {
	ws := cfg.WorkspaceDir(m.Task.Slug)
	// An empty or path-like slug would aim the RemoveAll at every task's journal.
	if s := m.Task.Slug; s == "" || s != filepath.Base(s) || s == "." || s == ".." {
		return nil, fmt.Errorf("bad task id %q", s)
	}
	if err := os.RemoveAll(journal.Dir(cfg, m.Task.Slug)); err != nil {
		return nil, err
	}
	review.RemoveState(cfg, m.Task.Slug)
	for _, t := range m.Transcripts {
		if err := os.Remove(t.File); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	// The worktrees Detach set aside: the target has the task now. Their
	// ignored files go, as worktree removal always took them; the target has
	// its own local config.
	for name, a := range m.aside {
		if err := removeUnder(ws, a.Dir); err != nil {
			return nil, err
		}
		if err := removeUnder(filepath.Dir(filepath.Dir(filepath.Dir(a.AdminAside))), a.AdminAside); err != nil {
			return nil, err
		}
		_ = os.Remove(filepath.Dir(a.AdminAside))
		_ = os.Remove(filepath.Dir(filepath.Dir(a.AdminAside)))
		delete(m.aside, name)
	}
	for _, f := range m.Root {
		p := filepath.Join(ws, filepath.FromSlash(f.Path))
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != f.Size || !fi.ModTime().Equal(f.ModTime) {
			continue
		}
		if err := removeUnder(ws, p); err != nil {
			return nil, err
		}
	}
	if err := removeUnder(ws, filepath.Join(ws, sidecarDir)); err != nil {
		return nil, err
	}
	// Deepest first, and os.Remove only takes a folder that is empty.
	var dirs []string
	_ = filepath.WalkDir(ws, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
	if _, err := os.Lstat(ws); os.IsNotExist(err) {
		return nil, nil
	}
	_ = filepath.WalkDir(ws, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(ws, p)
			kept = append(kept, filepath.ToSlash(rel))
		}
		return nil
	})
	return kept, nil
}

// ---------------------------------------------------------------- target

// Has reports which of the given commits (repo -> commit) this computer has,
// fetching a repository's remote once when one is missing.
func Has(cfg *config.Config, commits map[string]string) map[string]bool {
	out := map[string]bool{}
	for repo, c := range commits {
		r, ok := cfg.Repo(repo)
		if !ok {
			continue
		}
		have := func() bool { _, err := git(r.Main, nil, "cat-file", "-e", c+"^{commit}"); return err == nil }
		if !have() {
			_, _ = git(r.Main, nil, "fetch", "--quiet", "origin")
		}
		out[repo] = have()
	}
	return out
}

// Check says why a task could not land here, before anything is sent.
func Check(cfg *config.Config, st *store.Store, slug string, repos []string) []string {
	var problems []string
	if !cfg.Configured() {
		return []string{"FrIDE is not set up on this computer"}
	}
	if _, err := st.Get(slug); err == nil {
		problems = append(problems, "a task "+slug+" already exists here")
	} else if _, err := os.Stat(cfg.WorkspaceDir(slug)); err == nil {
		problems = append(problems, cfg.WorkspaceDir(slug)+" already exists here")
	}
	// Finish would merge the arriving log and review into what is left there.
	for _, d := range []string{journal.Dir(cfg, slug), review.Dir(cfg, slug)} {
		if des, err := os.ReadDir(d); err == nil && len(des) > 0 {
			problems = append(problems, d+" holds what an earlier task "+slug+" left")
		}
	}
	for _, r := range repos {
		if _, ok := cfg.Repo(r); !ok {
			problems = append(problems, "repository "+r+" is not under this computer's base folders")
		}
	}
	return problems
}

func incomingDir(cfg *config.Config) string { return filepath.Join(cfg.StateDir, "incoming") }

func stagingDir(cfg *config.Config, slug string) string {
	return filepath.Join(incomingDir(cfg), slug)
}

// foldKey is a path component as a case-insensitive, normalising filesystem
// sees it: Unicode-folded and NFC, without the trailing dots and spaces
// Windows drops.
func foldKey(c string) string {
	return cases.Fold().String(norm.NFC.String(strings.TrimRight(c, ". ")))
}

// checkRootCollisions refuses root files whose paths fold onto one another, or
// where one folds onto a directory the other needs.
func checkRootCollisions(files []RootFile) error {
	dir := map[string]bool{}
	for _, f := range files {
		var parts []string
		for _, c := range strings.Split(filepath.ToSlash(filepath.Clean(filepath.FromSlash(f.Path))), "/") {
			parts = append(parts, foldKey(c))
		}
		for i := 1; i < len(parts); i++ {
			dir[strings.Join(parts[:i], "/")] = true
		}
	}
	seen := map[string]bool{}
	for _, f := range files {
		var parts []string
		for _, c := range strings.Split(filepath.ToSlash(filepath.Clean(filepath.FromSlash(f.Path))), "/") {
			parts = append(parts, foldKey(c))
		}
		k := strings.Join(parts, "/")
		if seen[k] || dir[k] {
			return fmt.Errorf("refusing workspace file %q: its path folds onto another entry", f.Path)
		}
		seen[k] = true
	}
	return nil
}

// checkRootPath refuses a root file that would land outside the workspace, in
// one of its repositories or in its sidecar. The archive comes from another
// computer, and the paths in it are only as good as that computer's code.
func checkRootPath(p string, repos []Repo) error {
	clean := filepath.Clean(filepath.FromSlash(p))
	first, _, _ := strings.Cut(filepath.ToSlash(clean), "/")
	bad := p == "" || filepath.IsAbs(clean) || clean == "." || first == ".." || foldKey(first) == sidecarDir
	for _, r := range repos {
		bad = bad || foldKey(first) == foldKey(r.Name)
	}
	// Case-insensitive filesystems and Unicode normalisation make these names
	// the same as ".git" on disk.
	for _, c := range strings.Split(filepath.ToSlash(clean), "/") {
		bad = bad || foldKey(c) == ".git"
	}
	if bad {
		return fmt.Errorf("refusing workspace file %q", p)
	}
	return nil
}

// checkManifest refuses a manifest that names anything outside what an arriving
// task owns: a file outside the staging area (a transcript or bundle path with
// "..", which Finish would copy out of it), a branch or commit git would read
// as an option, or a task repository that did not travel and whose worktree
// path a later removal would then trust. Like the archive, the manifest is only
// as good as the other computer's code.
func checkManifest(m *Manifest) error {
	for _, f := range m.Root {
		if err := checkRootPath(f.Path, m.Repos); err != nil {
			return err
		}
	}
	if err := checkRootCollisions(m.Root); err != nil {
		return err
	}
	sent := map[string]bool{}
	for _, r := range m.Repos {
		if r.Bundle != "" && !filepath.IsLocal(filepath.FromSlash(r.Bundle)) {
			return fmt.Errorf("%s: refusing bundle path %q", r.Name, r.Bundle)
		}
		if strings.HasPrefix(r.Branch, "-") || exec.Command("git", "check-ref-format", "refs/heads/"+r.Branch).Run() != nil {
			return fmt.Errorf("%s: refusing branch name %q", r.Name, r.Branch)
		}
		if !isCommitID(r.Head) || (r.WIP != "" && !isCommitID(r.WIP)) {
			return fmt.Errorf("%s: refusing commit %q / %q", r.Name, r.Head, r.WIP)
		}
		sent[r.Name] = true
	}
	for _, tr := range m.Task.Repos {
		if err := workspace.ValidateBaseRef(tr.BaseRef); err != nil {
			return fmt.Errorf("%s: %w", tr.Name, err)
		}
		if !sent[tr.Name] {
			return fmt.Errorf("refusing task repository %q: nothing was sent for it", tr.Name)
		}
	}
	for _, t := range m.Transcripts {
		if !filepath.IsLocal(filepath.FromSlash(t.File)) {
			return fmt.Errorf("refusing conversation path %q", t.File)
		}
	}
	return nil
}

// isCommitID reports whether s is a full SHA-1 or SHA-256 object id, the only
// form Snapshot records.
func isCommitID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// Prepare receives the archive and fetches its bundles into side refs. Nothing
// a user sees changes yet; Finish makes it real, Abort throws it away.
//
// as, when it is not empty, is another task id to land it under. It is how a
// bundle lands next to the task it was taken from, which keeps its id.
func Prepare(cfg *config.Config, st *store.Store, r io.Reader, as string) (*Manifest, error) {
	tmp, err := os.MkdirTemp(cfg.StateDir, "incoming-*")
	if err != nil {
		return nil, err
	}
	drop := func() { _ = removeUnder(cfg.StateDir, tmp) }
	if err := extract(r, tmp); err != nil {
		drop()
		return nil, err
	}
	m, err := readManifest(tmp)
	if err != nil {
		drop()
		return nil, err
	}
	// src is the id the archive was made under: its snapshot refs are named
	// after it. slug is the one the task gets here.
	src := m.Task.Slug
	if err := store.ValidateSlug(src); err != nil {
		drop()
		return nil, err
	}
	slug := src
	if as != "" && as != src {
		if err := store.ValidateSlug(as); err != nil {
			drop()
			return nil, err
		}
		slug = as
		m.Task.Slug, m.Source = as, src
		// Staged under the new id, so Finish and Abort read it as such.
		b, err := json.MarshalIndent(m, "", "  ")
		if err == nil {
			err = os.WriteFile(filepath.Join(tmp, "manifest.json"), b, 0o600)
		}
		if err != nil {
			drop()
			return nil, err
		}
	}
	repos := make([]string, 0, len(m.Repos))
	for _, rp := range m.Repos {
		repos = append(repos, rp.Name)
	}
	if p := Check(cfg, st, slug, repos); len(p) > 0 {
		drop()
		return nil, errors.New(strings.Join(p, "; "))
	}
	if err := checkManifest(m); err != nil {
		drop()
		return nil, err
	}
	staging := stagingDir(cfg, slug)
	if err := removeUnder(incomingDir(cfg), staging); err != nil {
		drop()
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(staging), 0o755); err != nil {
		drop()
		return nil, err
	}
	if err := os.Rename(tmp, staging); err != nil {
		drop()
		return nil, err
	}
	for _, rp := range m.Repos {
		main, _ := cfg.Repo(rp.Name)
		if rp.Bundle == "" {
			if _, err := git(main.Main, nil, "cat-file", "-e", rp.Head+"^{commit}"); err != nil {
				Abort(cfg, slug)
				return nil, fmt.Errorf("%s: commit %s is not here, and nothing was sent for it", rp.Name, short(rp.Head))
			}
			continue
		}
		file := filepath.Join(staging, rp.Bundle)
		if _, err := git(main.Main, nil, "bundle", "verify", "--quiet", file); err != nil {
			Abort(cfg, slug)
			return nil, fmt.Errorf("%s: %w", rp.Name, err)
		}
		// git leaves a ref out of a bundle when its tip is the excluded base —
		// a branch with no commits of its own yet. The target has that commit
		// (it said so), so the branch then points there.
		heads, _ := git(main.Main, nil, "bundle", "list-heads", file)
		specs := []string{"fetch", "--quiet", "--no-tags", file}
		if strings.Contains(heads, " refs/heads/"+rp.Branch) {
			specs = append(specs, "+refs/heads/"+rp.Branch+":"+incomingRef(slug, rp.Name))
		} else if _, err := git(main.Main, nil, "update-ref", incomingRef(slug, rp.Name), rp.Head); err != nil {
			Abort(cfg, slug)
			return nil, fmt.Errorf("%s: commit %s is not here: %w", rp.Name, short(rp.Head), err)
		}
		if rp.WIP != "" {
			specs = append(specs, "+"+wipRef(src, rp.Name)+":"+incomingWIP(slug, rp.Name))
		}
		if len(specs) > 4 {
			if _, err := git(main.Main, nil, specs...); err != nil {
				Abort(cfg, slug)
				return nil, fmt.Errorf("%s: %w", rp.Name, err)
			}
		}
	}
	return m, nil
}

// Staged returns the manifest of a prepared move.
func Staged(cfg *config.Config, slug string) (*Manifest, error) {
	return readManifest(stagingDir(cfg, slug))
}

// Landing is what this computer adds to a task that arrives: its own local
// config (Local, which returns notes for the user), the agent's guide file and
// the journal hook. Passed in so this package stays free of the workspace
// package's dependencies; task.Landing is the real one.
type Landing struct {
	Local func(repo, dest string) []string
	Guide func(slug string, repos []string, agent, branch string) error
	Hook  func(slug string) error
}

// Finish creates the workspace from a prepared move and registers the task.
func Finish(cfg *config.Config, st *store.Store, slug string, land Landing) (*Manifest, []string, error) {
	if err := store.ValidateSlug(slug); err != nil {
		return nil, nil, err
	}
	staging := stagingDir(cfg, slug)
	m, err := readManifest(staging)
	if err != nil {
		return nil, nil, err
	}
	if err := checkManifest(m); err != nil {
		return nil, nil, err
	}
	ws := cfg.WorkspaceDir(slug)
	if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
		return nil, nil, err
	}
	// Mkdir, not MkdirAll: Prepare checked that the folder was free, and one
	// that appeared since is somebody else's — a failure below removes the
	// workspace, which must then be this call's own.
	if err := os.Mkdir(ws, 0o755); err != nil {
		return nil, nil, fmt.Errorf("%s already exists here: %w", ws, err)
	}
	var notes []string
	var made []string
	var touched []placed
	fail := func(err error) (*Manifest, []string, error) {
		for _, name := range made {
			if main, ok := cfg.Repo(name); ok {
				_, _ = git(main.Main, nil, "worktree", "remove", "--force", cfg.RepoDir(slug, name))
			}
		}
		// The branches after the worktrees: a checked-out branch must not move
		// under its worktree. Each undo is a compare-and-swap, so a branch that
		// moved since Finish placed it keeps what was added to it.
		for i := len(touched) - 1; i >= 0; i-- {
			p := touched[i]
			ref := "refs/heads/" + p.branch
			var uerr error
			if checkedOut(p.repo, p.branch) {
				uerr = fmt.Errorf("checked out")
			} else if p.old == "" {
				_, uerr = git(p.repo, nil, "update-ref", "-d", ref, p.want)
			} else {
				_, uerr = git(p.repo, nil, "update-ref", ref, p.old, p.want)
			}
			if uerr != nil {
				notes = append(notes, fmt.Sprintf("branch %s in %s changed after this move placed it — left as it is", p.branch, p.repo))
			}
		}
		_ = removeUnder(cfg.WorkspaceRoot, ws)
		return nil, notes, err
	}
	for i := range m.Repos {
		rp := &m.Repos[i]
		main, _ := cfg.Repo(rp.Name)
		target := rp.Head
		if rp.Bundle != "" {
			target = incomingRef(slug, rp.Name)
		}
		branch, p, err := landBranch(main.Main, rp.Branch, target, m.Source != "", slug)
		if p != nil {
			touched = append(touched, *p)
		}
		if err != nil {
			return fail(fmt.Errorf("%s: %w", rp.Name, err))
		}
		if branch != rp.Branch {
			notes = append(notes, fmt.Sprintf("%s: branch %s is in use here — the task continues on %s", rp.Name, rp.Branch, branch))
			rp.Branch = branch
		}
		wt := cfg.RepoDir(slug, rp.Name)
		if _, err := git(main.Main, nil, "worktree", "add", wt, rp.Branch); err != nil {
			return fail(fmt.Errorf("%s: %w", rp.Name, err))
		}
		made = append(made, rp.Name)
		if rp.WIP != "" {
			if err := applyWIP(wt, incomingWIP(slug, rp.Name)); err != nil {
				return fail(fmt.Errorf("%s: re-applying uncommitted work: %w", rp.Name, err))
			}
		}
		notes = append(notes, land.Local(rp.Name, wt)...)
	}
	// The workspace's own files, before the guide and the hook: those are
	// this computer's to write, with its own paths.
	for _, f := range m.Root {
		dst := filepath.Join(ws, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fail(err)
		}
		b, err := os.ReadFile(filepath.Join(staging, "root", filepath.FromSlash(f.Path)))
		if err != nil {
			return fail(fmt.Errorf("workspace file %s: %w", f.Path, err))
		}
		if err := os.WriteFile(dst, b, f.Mode.Perm()|0o600); err != nil {
			return fail(fmt.Errorf("workspace file %s: %w", f.Path, err))
		}
	}

	// The journal, then the task itself: Add writes its sidecar.
	if entries, err := os.ReadDir(filepath.Join(staging, "journal")); err == nil {
		jdir := journal.Dir(cfg, slug)
		if err := os.MkdirAll(jdir, 0o755); err == nil {
			for _, e := range entries {
				_ = copyFile(filepath.Join(staging, "journal", e.Name()), filepath.Join(jdir, e.Name()))
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(staging, "review")); err == nil {
		rdir := review.Dir(cfg, slug)
		if err := os.MkdirAll(rdir, 0o755); err == nil {
			for _, e := range entries {
				src, dst := filepath.Join(staging, "review", e.Name()), filepath.Join(rdir, e.Name())
				if e.Name() == "edits.jsonl" && m.Workspace != ws {
					if b, err := os.ReadFile(src); err == nil {
						_ = os.WriteFile(dst, RewriteCaptures(b, m.Workspace, ws), 0o644)
						continue
					}
				}
				_ = copyFile(src, dst)
			}
		}
	}
	t := m.Task
	t.K = 0
	t.Repos = append([]store.TaskRepo(nil), m.Task.Repos...)
	for i := range t.Repos {
		for _, rp := range m.Repos {
			if rp.Name == t.Repos[i].Name {
				t.Repos[i].Branch = rp.Branch
			}
		}
	}
	if err := st.Add(&t); err != nil {
		return fail(err)
	}
	repos := make([]string, 0, len(m.Repos))
	branch := ""
	for _, rp := range m.Repos {
		repos = append(repos, rp.Name)
		if branch == "" {
			branch = rp.Branch
		}
	}
	if err := land.Guide(slug, repos, t.Agent, branch); err != nil {
		notes = append(notes, "the agent guide could not be written: "+err.Error())
	}
	if err := land.Hook(slug); err != nil {
		notes = append(notes, "the journal hook could not be installed: "+err.Error())
	}
	if n, err := installTranscripts(cfg, staging, m, ws); err != nil {
		notes = append(notes, "conversation history: "+err.Error())
	} else if n > 0 {
		notes = append(notes, fmt.Sprintf("%d conversation(s) carried over", n))
	}
	cleanup(cfg, slug, m)
	return m, notes, nil
}

// landBranch places the task's branch, and returns the one it ended up on. A
// task that arrives under a new id (rename) may share its repository with the
// task it was taken from, whose worktree has that branch checked out; it then
// continues on <branch>-<slug> rather than failing. A task that keeps its id
// never changes branch: that is the user's name for the work. It also returns
// what placeBranch changed, nil when nothing.
func landBranch(repo, branch, target string, rename bool, slug string) (string, *placed, error) {
	if rename && checkedOut(repo, branch) {
		branch = branch + "-" + slug
	}
	p, err := placeBranch(repo, branch, target)
	if err != nil && rename && !strings.HasSuffix(branch, "-"+slug) {
		branch = branch + "-" + slug
		p, err = placeBranch(repo, branch, target)
	}
	return branch, p, err
}

// checkedOut reports whether a worktree of repo has branch checked out.
func checkedOut(repo, branch string) bool {
	wl, _ := git(repo, nil, "worktree", "list", "--porcelain")
	for _, l := range strings.Split(wl, "\n") {
		if strings.TrimSpace(l) == "branch refs/heads/"+branch {
			return true
		}
	}
	return false
}

// placeBranch makes branch point at target: created when missing, fast-
// forwarded when behind, left alone when equal. A branch here that has commits
// the task does not is never overwritten — that would lose them. It returns
// what it changed, so a failed Finish can undo it; nil when nothing.
func placeBranch(repo, branch, target string) (*placed, error) {
	want, err := git(repo, nil, "rev-parse", target+"^{commit}")
	if err != nil {
		return nil, err
	}
	cur, err := git(repo, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil || cur == "" {
		if _, err := git(repo, nil, "branch", branch, want); err != nil {
			return nil, err
		}
		return &placed{repo: repo, branch: branch, want: want}, nil
	}
	if cur == want {
		return nil, nil
	}
	if _, err := git(repo, nil, "merge-base", "--is-ancestor", cur, want); err != nil {
		return nil, fmt.Errorf("branch %s already exists here with commits the task does not have — rename or remove it first", branch)
	}
	if wl, _ := git(repo, nil, "worktree", "list", "--porcelain"); strings.Contains(wl, "branch refs/heads/"+branch+"\n") ||
		strings.HasSuffix(wl, "branch refs/heads/"+branch) {
		return nil, fmt.Errorf("branch %s is checked out in another worktree here", branch)
	}
	if _, err := git(repo, nil, "update-ref", "refs/heads/"+branch, want, cur); err != nil {
		return nil, err
	}
	return &placed{repo: repo, branch: branch, old: cur, want: want}, nil
}

// placed is a branch placeBranch changed: created (old empty) or moved
// forward from old, in both cases to want.
type placed struct{ repo, branch, old, want string }

// installTranscripts places the conversations where Claude Code looks for them
// on this computer, with the source's workspace path rewritten to this one's.
func installTranscripts(cfg *config.Config, staging string, m *Manifest, ws string) (int, error) {
	n := 0
	for _, t := range m.Transcripts {
		b, err := os.ReadFile(filepath.Join(staging, t.File))
		if err != nil {
			return n, err
		}
		cwd := ws + strings.TrimPrefix(t.Cwd, m.Workspace)
		body := strings.ReplaceAll(string(b), m.Workspace, ws)
		dir := agent.ClaudeProjectDir(cfg.Home, cwd)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return n, err
		}
		name := strings.SplitN(filepath.Base(t.File), "-", 2)
		dest := filepath.Join(dir, name[len(name)-1])
		if err := os.WriteFile(dest, []byte(body), 0o600); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// RewriteCaptures points the review captures (edits.jsonl) at this computer's
// workspace, or at the folder a task restored from the trash got: they store
// absolute paths, which provenance matches against the current worktree. Only
// a "file" that is the old workspace or lies under it (whole path component)
// changes; any other line, malformed ones included, stays byte for byte.
func RewriteCaptures(b []byte, from, to string) []byte {
	lines := bytes.SplitAfter(b, []byte("\n"))
	for i, l := range lines {
		var c struct {
			File string `json:"file"`
		}
		if json.Unmarshal(l, &c) != nil || c.File != from && !strings.HasPrefix(c.File, from+"/") && !strings.HasPrefix(c.File, from+string(filepath.Separator)) {
			continue
		}
		old, _ := json.Marshal(c.File)
		nu, _ := json.Marshal(to + c.File[len(from):])
		lines[i] = bytes.Replace(l, append([]byte(`"file":`), old...), append([]byte(`"file":`), nu...), 1)
	}
	return bytes.Join(lines, nil)
}

// Abort throws a prepared move away.
func Abort(cfg *config.Config, slug string) {
	if store.ValidateSlug(slug) != nil {
		return
	}
	if m, err := readManifest(stagingDir(cfg, slug)); err == nil {
		cleanup(cfg, slug, m)
		return
	}
	_ = removeUnder(incomingDir(cfg), stagingDir(cfg, slug))
}

func cleanup(cfg *config.Config, slug string, m *Manifest) {
	for _, rp := range m.Repos {
		if main, ok := cfg.Repo(rp.Name); ok {
			_, _ = git(main.Main, nil, "update-ref", "-d", incomingRef(slug, rp.Name))
			_, _ = git(main.Main, nil, "update-ref", "-d", incomingWIP(slug, rp.Name))
		}
	}
	_ = removeUnder(incomingDir(cfg), stagingDir(cfg, slug))
}

func readManifest(dir string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("no manifest in the archive: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m.Version != Version {
		return nil, fmt.Errorf("archive version %d, this FrIDE reads %d — update both computers", m.Version, Version)
	}
	return &m, nil
}

// extract unpacks the archive, refusing any path that would leave dir.
func extract(r io.Reader, dir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		clean := filepath.Clean(h.Name)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("refusing archive path %q", h.Name)
		}
		dest := filepath.Join(dir, clean)
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return err
		}
		f.Close()
	}
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

func short(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	return s
}

// Summary describes a manifest for a confirmation or a log line.
func (m *Manifest) Summary() string {
	var parts []string
	for _, r := range m.Repos {
		s := r.Name + "@" + r.Branch
		if r.WIP != "" {
			s += " (+ uncommitted)"
		}
		parts = append(parts, s)
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}
