// Package handed gives the tasks of a bucket its secrets (docs/BUCKETS.md,
// "Secrets"): variables, files, the agents' logins, SSH keys, registry logins
// and git tokens, each to the tasks it is for and to no other. It works in a
// bucket's engine. In a FrIDE that is none nothing here does anything.
package handed

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/settings"
)

var current atomic.Pointer[Hand]

// Use makes h what the functions below answer from.
func Use(h *Hand) { current.Store(h) }

// Add is env with what a task's programs are handed, which wins over what is
// in it. It also puts the task's files in place. No slug is what belongs to no
// task, such as the orchestrator: only what the whole bucket has.
func Add(env []string, slug string) []string {
	if h := current.Load(); h != nil {
		h.change.RLock()
		defer h.change.RUnlock()
		return h.add(env, h.task(slug))
	}
	return env
}

// Place puts the files of a task in place, before something else is written
// there.
func Place(slug string) {
	if h := current.Load(); h != nil {
		h.change.RLock()
		defer h.change.RUnlock()
		h.placeAll(h.task(slug))
	}
}

// AddDir is Add for the task whose workspace dir is in.
func AddDir(env []string, dir string) []string {
	h := current.Load()
	if h == nil {
		return env
	}
	h.change.RLock()
	defer h.change.RUnlock()
	return h.add(env, h.find(func(t Task) bool { return within(t.Dir, dir) }))
}

// AddGit is env with what git needs to reach these repositories, for FrIDE's
// own calls where there is no task (yet).
func AddGit(env []string, repos ...string) []string {
	h := current.Load()
	if h == nil {
		return Again(env)
	}
	h.change.RLock()
	defer h.change.RUnlock()
	t, scope := reposOnly(repos), gitScope+strings.Join(repos, ",")
	h.use(scope)
	return h.addGit(slices.Clone(env), scope, t, h.pick(t))
}

const gitScope = "git:"

func reposOnly(repos []string) (t Task) {
	for _, r := range repos {
		t.Repos = append(t.Repos, Repo{Name: r})
	}
	return t
}

// Again is env, which is to go on top of this process's own, with what of git's
// settings this process was handed on top once more. That is for a fride that
// an agent runs: the login in env would win over the tokens otherwise.
func Again(env []string) []string {
	from, err := strconv.Atoi(os.Getenv(handedFrom))
	mine := slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "GIT_CONFIG_COUNT=") })
	if current.Load() != nil || err != nil || from < 0 || !mine {
		return env
	}
	g := &gitSettings{env: slices.Clone(env), n: configCount(env)}
	for i := from; i < configCount(nil); i++ {
		g.add(os.Getenv("GIT_CONFIG_KEY_"+strconv.Itoa(i)), os.Getenv("GIT_CONFIG_VALUE_"+strconv.Itoa(i)))
	}
	return append(g.env, "GIT_CONFIG_COUNT="+strconv.Itoa(g.n))
}

// AddForge is env with the token gh and glab are to use for a repository of
// the task slug at host. They would show one of another server to this one.
func AddForge(env []string, slug, repo, host string) []string {
	h := current.Load()
	if h == nil {
		return env
	}
	h.change.RLock()
	defer h.change.RUnlock()
	t := h.task(slug)
	t.Repos = []Repo{{Name: repo}}
	secrets := slices.DeleteFunc(h.pick(t), func(s bucket.Secret) bool {
		return s.Kind == bucket.SecretGit && settings.HostKey(s.Name) != settings.HostKey(host)
	})
	return h.addTokens(slices.Clone(env), t, secrets, configCount(env))
}

// taskVar tells a fride that a program of the bucket runs whose task's secrets
// its environment has, "-" for none. It is there when that makes a difference.
const taskVar = "FRIDE_SECRETS_OF"

// Others reports whether this process has the secrets of something else than
// the task slug. What it starts for that task would get them, and not its own.
func Others(slug string) bool {
	of := os.Getenv(taskVar)
	return of != "" && of != slug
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

func notes(stateDir string) string { return filepath.Join(stateDir, "handed.json") }

// note is what was done for a file beside the link: the line in git's list of
// what to ignore, where it is FrIDE's.
type note struct {
	Exclude string `json:"exclude,omitempty"`
	Line    string `json:"line,omitempty"`
}

// noted are the files by path. Written by one at a time, whole each time.
func noted(stateDir string) map[string]note {
	out := map[string]note{}
	if b, err := os.ReadFile(notes(stateDir)); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	if out == nil { // the file says null
		out = map[string]note{}
	}
	return out
}

// Clear removes the links below a workspace that is being deleted, and the
// folders that were there for them alone.
func Clear(stateDir, workspace string) {
	for p := range noted(stateDir) {
		if !within(workspace, p) || Link(stateDir, p) == "" || os.Remove(p) != nil {
			continue
		}
		for d := filepath.Dir(p); within(workspace, d) && d != filepath.Clean(workspace); d = filepath.Dir(d) {
			if os.Remove(d) != nil { // not empty
				break
			}
		}
	}
}

// Paths are the files that secrets were put at. Many a tool writes a new file
// in place of the link, and that holds the secret too: nothing at these paths
// is to be shared, sent or kept.
func Paths(stateDir string) map[string]bool {
	out := map[string]bool{}
	for p := range noted(stateDir) {
		out[p] = true
	}
	return out
}

func within(root, p string) bool {
	if root == "" {
		return false
	}
	root, p = filepath.Clean(root), filepath.Clean(p)
	return root != "" && (p == root || strings.HasPrefix(p, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator)))
}
