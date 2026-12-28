package handed

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fride/internal/atomicfile"
	"github.com/Icewater1337/fride/internal/bucket"
)

// Task is what a secret's scope is about.
type Task struct {
	Slug    string
	Created time.Time
	Dir     string // the workspace
	Repos   []Repo
}

// Repo is a repository checked out in a task.
type Repo struct{ Name, Dir string }

// Hand holds a bucket's secrets while its engine runs. Values are in memory,
// or, where a tool wants a file, in a folder that is in memory too on Linux.
type Hand struct {
	state string // the engine's FRIDE_HOME
	home  string // the bucket's own home folder, "" where it has none
	mem   string
	tasks func() ([]Task, error)

	// change is held for reading from picking secrets to the end of handing
	// them over, and for writing while they are replaced: what is taken away
	// must not come back from somebody who picked it just before.
	change  sync.RWMutex
	placing sync.Mutex // one at a time puts files in place

	mu       sync.Mutex
	bucket   bucket.Bucket
	list     []bucket.Secret
	sum      map[string]string // what was last written, by file in mem
	agents   map[string]*keyAgent
	used     map[string]bool // the scopes something was started for
	problems map[string]string
}

// New prepares the folder for the files. What an engine that ended badly left
// in it is removed. walled says that the home folder is the bucket's own.
func New(state string, walled bool, tasks func() ([]Task, error)) (*Hand, error) {
	h := &Hand{state: state, tasks: tasks, sum: map[string]string{}, agents: map[string]*keyAgent{},
		used: map[string]bool{}, problems: map[string]string{}}
	if walled {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		h.home = home
	}
	h.mem = memDir(state)
	if err := removeAll(h.mem); err != nil {
		return nil, err
	}
	// Mkdir and not MkdirAll: /dev/shm is everybody's, and a folder somebody
	// else made there is not one to put a secret into.
	if err := os.Mkdir(h.mem, 0o700); err != nil {
		return nil, err
	}
	return h, nil
}

// Close takes everything back that is not on a disk of the bucket's own.
func (h *Hand) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.list = nil
	for _, a := range h.agents {
		a.close()
	}
	h.agents = map[string]*keyAgent{}
	_ = removeAll(h.mem)
}

// Set replaces the secrets. Files, SSH keys and registry logins change at
// once, for what runs too; a variable is what it was when a program started.
// The error is that something could not be taken back. What could not be
// handed over is among the Problems.
func (h *Hand) Set(b bucket.Bucket, list []bucket.Secret) error {
	h.change.Lock()
	defer h.change.Unlock()
	tasks, err := h.tasks()
	if err != nil {
		// Without the tasks everything would look as if nobody wanted it.
		return fmt.Errorf("the tasks cannot be read, so nothing was changed: %w", err)
	}
	tasks = append([]Task{{}}, tasks...)
	was := h.links(tasks)
	h.mu.Lock()
	h.bucket, h.list = b, slices.Clone(list)
	h.problems = map[string]string{}
	h.mu.Unlock()

	err = h.codexLogin()
	h.outcome("claude", "the login of Claude Code", h.greeted())
	scopes := map[string]bool{}
	for _, t := range tasks {
		scopes[t.scope()] = true
		h.mu.Lock()
		used := h.used[t.scope()]
		h.mu.Unlock()
		if used {
			h.add(nil, t) // for what runs
		} else {
			h.placeAll(t)
		}
	}
	return errors.Join(err, h.clear(tasks, scopes, was))
}

// clear takes back the files and tokens that are gone, and the keys and logins
// of tasks that are, and of FrIDE's own calls: those are made anew at the next
// one.
func (h *Hand) clear(tasks []Task, scopes, was map[string]bool) error {
	links, keep := h.links(tasks), map[string]bool{}
	for p := range links {
		keep[filepath.Base(h.real(p))] = true
	}
	h.removeLinks(links, was)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.list {
		if s.Kind == bucket.SecretGit {
			keep[tokenFile(s)] = true
		}
	}
	var errs []error
	for scope := range h.used {
		if scopes[scope] {
			continue
		}
		a := h.agents[scope]
		if repos, ok := strings.CutPrefix(scope, gitScope); ok {
			// A clone may be under way with it.
			if a != nil {
				errs = append(errs, a.set(sshKeys(h.pickLocked(reposOnly(strings.Split(repos, ","))))))
			}
			continue
		}
		if a != nil {
			a.close()
			delete(h.agents, scope)
		}
		delete(h.used, scope)
	}
	for _, t := range tasks {
		if h.used[t.scope()] && (h.home == "" || slices.ContainsFunc(h.pickLocked(t), func(s bucket.Secret) bool { return s.Kind == bucket.SecretRegistry })) {
			keep[dockerDir(t.scope())] = true
		}
	}
	entries, err := os.ReadDir(h.mem)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if n := e.Name(); !keep[n] {
			delete(h.sum, filepath.Join(h.mem, n))
			delete(h.sum, filepath.Join(h.mem, n, "config.json"))
			errs = append(errs, removeAll(filepath.Join(h.mem, n)))
		}
	}
	return errors.Join(errs...)
}

// links are the paths files are wanted at, in all tasks.
func (h *Hand) links(tasks []Task) map[string]bool {
	out := map[string]bool{}
	for _, t := range tasks {
		for _, f := range h.files(t) {
			out[f.path] = true
		}
	}
	return out
}

// removeAll removes for good what an agent may have made hard to remove.
func removeAll(path string) error {
	err := os.RemoveAll(path)
	if errors.Is(err, fs.ErrPermission) {
		_ = os.Chmod(filepath.Dir(path), 0o700)
		_ = os.Chmod(path, 0o700)
		err = os.RemoveAll(path)
	}
	return err
}

// Problems are the secrets that could not be handed over, for a person.
func (h *Hand) Problems() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []string{}
	for _, p := range h.problems {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// outcome notes that something could not be handed over, or that it was.
func (h *Hand) outcome(key, what string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		h.problems[key] = what + ": " + err.Error()
	} else {
		delete(h.problems, key)
	}
}

// scope names what belongs to a task alone.
func (t Task) scope() string {
	if t.Slug == "" {
		return "bucket"
	}
	return taskScope + t.Slug
}

const taskScope = "task:"

// pick are the secrets for a task, of each the narrowest: one for the task
// before one for a repository, and that before the bucket's. Where two of a
// task's repositories have the same, the task's first one counts.
func (h *Hand) pick(t Task) []bucket.Secret {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pickLocked(t)
}

func (h *Hand) pickLocked(t Task) []bucket.Secret {
	type place struct{ rank, repo int }
	best, at := map[string]bucket.Secret{}, map[string]place{}
	for _, s := range h.list {
		p := place{rank: s.Rank()}
		switch {
		case s.Task != "":
			if t.Slug == "" || s.Task != t.Slug || !s.TaskCreated.Equal(t.Created) {
				continue
			}
		case s.Repo != "":
			i := slices.IndexFunc(t.Repos, func(r Repo) bool { return r.Name == s.Repo })
			if i < 0 {
				continue
			}
			p.repo = -i
		}
		key := s.Kind + "/" + s.Name
		if s.Kind == bucket.SecretGit && s.Repo != "" {
			key += "/" + s.Repo // each is for its repository alone
		}
		if s.Kind == bucket.SecretFile {
			key = "file/" + h.filePath(t, s) // .env of two repositories are two files
		}
		if have, ok := at[key]; ok && (have.rank > p.rank || have.rank == p.rank && have.repo >= p.repo) {
			continue
		}
		best[key], at[key] = s, p
	}
	keys := make([]string, 0, len(best))
	for k := range best {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]bucket.Secret, 0, len(keys))
	for _, k := range keys {
		out = append(out, best[k])
	}
	return out
}

func (h *Hand) task(slug string) Task {
	if slug == "" {
		return Task{}
	}
	return h.find(func(t Task) bool { return t.Slug == slug })
}

// find is the first task that fits, one without a name when there is none:
// what belongs to no task gets the whole bucket's secrets.
func (h *Hand) find(fits func(Task) bool) Task {
	tasks, err := h.tasks()
	h.outcome("tasks", "the tasks cannot be read, so only what is the whole bucket's was handed over", err)
	if i := slices.IndexFunc(tasks, fits); err == nil && i >= 0 {
		return tasks[i]
	}
	return Task{}
}

// add is the environment of a task's programs, on top of env, and puts its
// files in place.
func (h *Hand) add(env []string, t Task) []string {
	env = slices.Clone(env)
	h.use(t.scope())
	secrets := h.pick(t)
	var registries []bucket.Secret
	for _, s := range secrets {
		switch s.Kind {
		case bucket.SecretEnv:
			env = append(env, s.Name+"="+s.Value)
		case bucket.SecretClaude:
			// Only one of the two: Claude Code takes the key when both are there.
			if strings.HasPrefix(s.Value, "sk-ant-oat") {
				env = append(env, "CLAUDE_CODE_OAUTH_TOKEN="+s.Value, "ANTHROPIC_API_KEY=")
			} else {
				env = append(env, "ANTHROPIC_API_KEY="+s.Value)
			}
		case bucket.SecretCodex:
			if s.Rank() > 0 {
				dir, err := h.codexHome(s)
				if h.outcome("codex "+s.Key(), s.Label(), err); err == nil {
					env = append(env, "CODEX_HOME="+dir)
				}
			}
		case bucket.SecretRegistry:
			registries = append(registries, s)
		}
	}
	h.placeAll(t)
	// Without a home folder of the bucket's own docker would find your logins,
	// so there it is pointed elsewhere, whatever comes of it.
	if len(registries) > 0 || h.home == "" {
		dir, err := h.dockerConfig(t.scope(), registries)
		h.outcome("docker "+t.scope(), "registry logins", err)
		env = append(env, "DOCKER_CONFIG="+dir)
	}
	h.mu.Lock()
	scoped := slices.ContainsFunc(h.list, func(s bucket.Secret) bool { return s.Rank() > 0 })
	h.mu.Unlock()
	if scoped {
		env = append(env, taskVar+"="+or(t.Slug, "-"))
	}
	return h.addGit(env, t.scope(), t, secrets)
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (h *Hand) use(scope string) {
	h.mu.Lock()
	h.used[scope] = true
	h.mu.Unlock()
}

// ---------------------------------------------------------------- files

type file struct {
	secret bucket.Secret
	path   string
	repo   string // the checkout it is in, "" outside of one
	root   string // the folder that has to be there already
}

// filePath is where a file goes, "" when the task has no place for it.
func (h *Hand) filePath(t Task, s bucket.Secret) string {
	name := filepath.FromSlash(s.Name)
	if rest, ok := strings.CutPrefix(s.Name, "~/"); ok {
		if h.home == "" {
			return ""
		}
		return filepath.Join(h.home, filepath.FromSlash(rest))
	}
	if t.Dir == "" {
		return ""
	}
	in := func(repo string) int { return slices.IndexFunc(t.Repos, func(r Repo) bool { return r.Name == repo }) }
	if s.Repo != "" {
		if i := in(s.Repo); i >= 0 {
			return filepath.Join(t.Repos[i].Dir, name)
		}
		return ""
	}
	// The folder of a repository the task does not have stays away: with a
	// file in it, it would look like a checkout.
	if first, _, deeper := strings.Cut(s.Name, "/"); deeper && in(first) < 0 && slices.ContainsFunc(h.bucket.Repos, func(u string) bool {
		n, err := bucket.RepoName(u)
		return err == nil && n == first
	}) {
		return ""
	}
	return filepath.Join(t.Dir, name)
}

func (h *Hand) files(t Task) (out []file) {
	for _, s := range h.pick(t) {
		if s.Kind != bucket.SecretFile {
			continue
		}
		f := file{secret: s, path: h.filePath(t, s)}
		if f.path == "" {
			continue
		}
		if f.root = t.Dir; within(h.home, f.path) && !within(t.Dir, f.path) {
			f.root = h.home
		}
		for _, r := range t.Repos {
			if within(r.Dir, f.path) {
				f.repo, f.root = r.Dir, r.Dir
			}
		}
		out = append(out, f)
	}
	return out
}

// placeAll puts a task's files in place.
func (h *Hand) placeAll(t Task) {
	h.placing.Lock()
	defer h.placing.Unlock()
	for _, f := range h.files(t) {
		if _, err := os.Stat(f.root); err != nil {
			continue // the task is being made or deleted
		}
		at := f.secret.Label()
		if t.Slug != "" && f.secret.Task == "" {
			at += " in the task " + t.Slug
		}
		h.outcome(f.path, at, h.place(f))
	}
}

// place puts a link to the file where it is wanted. The content stays in
// memory, git does not see it, and nothing that is there already is replaced.
func (h *Hand) place(f file) error {
	real := h.real(f.path)
	if err := direct(f.root, f.path); err != nil {
		return err
	}
	if err := h.write(real, []byte(f.secret.Value)); err != nil {
		return err
	}
	if to, err := os.Readlink(f.path); err == nil && to == real {
		return nil
	}
	if fi, err := os.Lstat(f.path); err == nil {
		if fi.Mode()&fs.ModeSymlink == 0 || !h.placed(f.path) {
			return errors.New("there is a file already, which stays")
		}
		if err := os.Remove(f.path); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var n note
	if f.repo != "" {
		var err error
		if n, err = h.ignore(f.repo, f.path); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		return err
	}
	// Noted before it is there: a link nobody knows of would stay for ever.
	if err := h.note(f.path, n); err != nil {
		return err
	}
	return os.Symlink(real, f.path)
}

// real is where the content of the file at path is.
func (h *Hand) real(path string) string {
	return filepath.Join(h.mem, "file-"+short(path)+"-"+filepath.Base(path))
}

// direct refuses a path that goes through a link: the file would be somewhere
// else than its name says, and git would look for it there.
func direct(root, path string) error {
	rel, err := filepath.Rel(root, filepath.Dir(path))
	if err != nil || rel == "." {
		return err
	}
	at := root
	for _, d := range strings.Split(rel, string(filepath.Separator)) {
		at = filepath.Join(at, d)
		fi, err := os.Lstat(at)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s is no folder of its own there, but a link or a file", d)
		}
	}
	return nil
}

// write keeps what a tool changed in the file since, until the secret itself
// is another one.
func (h *Hand) write(real string, b []byte) error {
	sum := sha256.Sum256(b)
	is := hex.EncodeToString(sum[:])
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sum[real] == is {
		if _, err := os.Stat(real); err == nil {
			return nil
		}
	}
	if err := atomicfile.Write(real, b, 0o600); err != nil {
		return err
	}
	h.sum[real] = is
	return nil
}

// ignore keeps git from taking the link into a commit, and with that a move or
// an export of the task from carrying it.
func (h *Hand) ignore(repo, path string) (n note, err error) {
	rel, err := filepath.Rel(repo, path)
	if err != nil {
		return n, err
	}
	rel = filepath.ToSlash(rel)
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).Output()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := git("ls-files", "--", ":(literal)"+rel); err != nil {
		return n, fmt.Errorf("asking git about it: %w", err)
	} else if out != "" {
		return n, errors.New("the repository has a file of that name, which stays")
	}
	where, err := git("rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	if err != nil {
		return n, err
	}
	line := "/" + strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`).Replace(rel)
	b, err := os.ReadFile(where)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return n, err
	}
	n = note{Exclude: where, Line: line}
	added := false
	if !slices.Contains(strings.Split(string(b), "\n"), line) {
		if len(b) > 0 && b[len(b)-1] != '\n' {
			b = append(b, '\n')
		}
		if err := os.MkdirAll(filepath.Dir(where), 0o755); err != nil {
			return n, err
		}
		if err := atomicfile.Write(where, append(b, line+"\n"...), 0o644); err != nil {
			return n, err
		}
		added = true
	} else if !slices.Contains(slices.Collect(maps.Values(noted(h.state))), n) {
		n = note{} // somebody else's line, and theirs to remove
	}
	// A .gitignore of the repository may say the opposite, and wins.
	if _, err := git("check-ignore", "-q", "--", rel); err != nil {
		if added { // else another workspace of the repository needs it
			unignore(n)
		}
		return n, errors.New("git does not ignore it there, by a rule of the repository's .gitignore, so it could end up in a commit")
	}
	return n, nil
}

// unignore takes a line back from git's list, for a file that may be there and
// be somebody's work from now on.
func unignore(n note) {
	b, err := os.ReadFile(n.Exclude)
	if n.Line == "" || err != nil || filepath.Base(n.Exclude) != "exclude" {
		return
	}
	lines := strings.Split(string(b), "\n")
	if i := slices.Index(lines, n.Line); i >= 0 {
		if err := atomicfile.Write(n.Exclude, []byte(strings.Join(slices.Delete(lines, i, i+1), "\n")), 0o644); err != nil {
			log.Printf("secrets: %v", err)
		}
	}
}

// The links are written down, by path alone, so that one whose secret went
// away while the bucket slept is found again.

func (h *Hand) notes() string { return notes(h.state) }

func (h *Hand) placed(path string) bool {
	_, ok := noted(h.state)[path]
	return ok
}

func (h *Hand) note(path string, n note) error {
	l := noted(h.state)
	if have, ok := l[path]; ok && (have == n || n == note{}) {
		return nil
	}
	l[path] = n
	return atomicfile.WriteJSON(h.notes(), l, 0o600)
}

// removeLinks takes away the links whose secret is gone. Only links: a file
// that a tool put in one's place may hold somebody's work besides. It stays,
// and stays noted, so that it is not passed on like any other file. was are the
// paths of the secrets until now: what became of them is said once.
func (h *Hand) removeLinks(keep, was map[string]bool) {
	have := noted(h.state)
	left := maps.Clone(have)
	for p := range have {
		if keep[p] {
			continue
		}
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			delete(left, p)
			continue
		}
		if err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			if to, _ := os.Readlink(p); within(h.mem, to) {
				err = os.Remove(p)
			} // else it is somebody else's by now
			if err == nil {
				delete(left, p)
				continue
			}
		} else if err == nil {
			err = errors.New("its secret is gone, but a program wrote a file of its own there, which stays. Delete it if it still holds the value")
		}
		if was[p] {
			h.outcome(p, p, err)
		}
	}
	if len(left) == len(have) {
		return
	}
	for p, n := range have {
		if _, ok := left[p]; !ok && !slices.Contains(slices.Collect(maps.Values(left)), n) {
			unignore(n)
		}
	}
	h.outcome(h.notes(), "the list of the files", atomicfile.WriteJSON(h.notes(), left, 0o600))
}

func short(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}
