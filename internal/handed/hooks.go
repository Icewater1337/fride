// Package handed gives the tasks of a bucket its secrets (docs/BUCKETS.md,
// "Secrets"): variables, files, the agents' logins, SSH keys, registry logins
// and git tokens, each to the tasks it is for and to no other. It works in a
// bucket's engine. In a FrIDE that is none nothing here does anything.
package handed

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
)

var current atomic.Pointer[Hand]

// Use makes h what the functions below answer from.
func Use(h *Hand) { current.Store(h) }

// Add is env with what a task's programs are handed, which wins over what is
// in it. It also puts the task's files in place. No slug is what belongs to no
// task, such as the orchestrator: only what the whole bucket has.
func Add(env []string, slug string) []string {
	if h := current.Load(); h != nil {
		return h.add(env, h.task(slug))
	}
	return env
}

// AddDir is Add for the task whose workspace dir is in.
func AddDir(env []string, dir string) []string {
	h := current.Load()
	if h == nil {
		return env
	}
	for _, t := range h.tasks() {
		if within(t.Dir, dir) {
			return h.add(env, t)
		}
	}
	return h.add(env, Task{})
}

// AddGit is env with what git needs to reach these repositories, for FrIDE's
// own calls where there is no task (yet).
func AddGit(env []string, repos ...string) []string {
	h := current.Load()
	if h == nil {
		return env
	}
	var t Task
	for _, r := range repos {
		t.Repos = append(t.Repos, Repo{Name: r})
	}
	scope := "git:" + strings.Join(repos, ",")
	h.use(scope)
	return h.addGit(slices.Clone(env), scope, t, h.pick(t))
}

// AddForge is env with the token gh and glab are to use for a repository of
// the task slug.
func AddForge(env []string, slug, repo string) []string {
	h := current.Load()
	if h == nil {
		return env
	}
	t := h.task(slug)
	t.Repos = []Repo{{Name: repo}}
	return h.addTokens(slices.Clone(env), t, h.pick(t))
}

// The files are links into a folder that is in memory on Linux. Any fride of
// the bucket has to know them, also one that an agent runs, which has no Hand.

func memDir(stateDir string) string {
	if fi, err := os.Stat("/dev/shm"); err == nil && fi.IsDir() {
		// The same name each time, for the links to stay right.
		return filepath.Join("/dev/shm", "fride-"+short(stateDir))
	}
	return filepath.Join(stateDir, "handed")
}

// Link is where a secret file really is, "" for any other file.
func Link(stateDir, path string) string {
	to, err := os.Readlink(path)
	if err != nil || !within(memDir(stateDir), to) {
		return ""
	}
	return to
}

// Through is where to write a file: the path itself, or behind the link where
// a secret file is. Writing over the link would leave the secret on the disk.
func Through(stateDir, path string) string {
	if to := Link(stateDir, path); to != "" {
		return to
	}
	return path
}

func within(root, p string) bool {
	return root != "" && (p == root || strings.HasPrefix(p, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator)))
}
