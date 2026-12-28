package handed

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
	tasks func() []Task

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
func New(state string, walled bool, tasks func() []Task) (*Hand, error) {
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
	if err := os.RemoveAll(h.mem); err != nil {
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
	_ = os.RemoveAll(h.mem)
}

// Set replaces the secrets. Files, SSH keys and registry logins change at
// once, for what runs too; a variable is what it was when a program started.
func (h *Hand) Set(b bucket.Bucket, list []bucket.Secret) error {
	h.mu.Lock()
	h.bucket, h.list = b, slices.Clone(list)
	h.problems = map[string]string{}
	h.mu.Unlock()

	var errs []error
	if err := h.codexLogin(); err != nil {
		errs = append(errs, fmt.Errorf("the login of Codex: %w", err))
	}
	if err := h.greeted(); err != nil {
		errs = append(errs, err)
	}
	keep, scopes := map[string]bool{}, map[string]bool{}
	for _, t := range append([]Task{{}}, h.tasks()...) {
		scopes[t.scope()] = true
		for _, f := range h.files(t) {
			keep[f.path] = true
		}
		h.mu.Lock()
		used := h.used[t.scope()]
		h.mu.Unlock()
		if used {
			h.add(nil, t) // for what runs
		} else {
			h.placeAll(t)
		}
	}
	if err := h.removeOthers(keep); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(append(errs, h.clear(list, scopes))...)
}

// clear takes back the tokens that are gone, and the keys and logins of tasks
// that are, and of FrIDE's own calls: those are made anew at the next one.
func (h *Hand) clear(list []bucket.Secret, scopes map[string]bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	keep := map[string]bool{}
	for _, s := range list {
		if s.Kind == bucket.SecretGit {
			keep[tokenFile(s)] = true
		}
	}
	for scope := range h.used {
		if scopes[scope] {
			continue
		}
		if a := h.agents[scope]; a != nil {
			a.close()
			delete(h.agents, scope)
		}
		delete(h.used, scope)
	}
	entries, err := os.ReadDir(h.mem)
	if err != nil {
		return err
	}
	for scope := range h.used {
		if slices.ContainsFunc(h.pickLocked(h.taskOf(scope)), func(s bucket.Secret) bool { return s.Kind == bucket.SecretRegistry }) {
			keep[dockerDir(scope)] = true
		}
	}
	var errs []error
	for _, e := range entries {
		n := e.Name()
		if (strings.HasPrefix(n, tokenPrefix) || strings.HasPrefix(n, dockerPrefix)) && !keep[n] {
			delete(h.sum, filepath.Join(h.mem, n))
			delete(h.sum, filepath.Join(h.mem, n, "config.json"))
			errs = append(errs, os.RemoveAll(filepath.Join(h.mem, n)))
		}
	}
	return errors.Join(errs...)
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

// taskOf is the task a scope names, none for the bucket's.
func (h *Hand) taskOf(scope string) Task { return h.task(strings.TrimPrefix(scope, taskScope)) }

func (h *Hand) task(slug string) Task {
	if slug != "" {
		for _, t := range h.tasks() {
			if t.Slug == slug {
				return t
			}
		}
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
	if len(registries) > 0 {
		dir, err := h.dockerConfig(t.scope(), registries)
		if h.outcome("docker "+t.scope(), "registry logins", err); err == nil {
			env = append(env, "DOCKER_CONFIG="+dir)
		}
	}
	return h.addGit(env, t.scope(), t, secrets)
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
	if s.Repo != "" {
		for _, r := range t.Repos {
			if r.Name == s.Repo {
				return filepath.Join(r.Dir, name)
			}
		}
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
	real := filepath.Join(h.mem, short(f.path)+"-"+filepath.Base(f.path))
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
	if f.repo != "" {
		if err := ignore(f.repo, f.path); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		return err
	}
	// Noted before it is there: a link nobody knows of would stay for ever.
	if err := h.note(f.path); err != nil {
		return err
	}
	return os.Symlink(real, f.path)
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
func ignore(repo, path string) error {
	rel, err := filepath.Rel(repo, path)
	if err != nil {
		return err
	}
	rel = filepath.ToSlash(rel)
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).Output()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := git("ls-files", "--", ":(literal)"+rel); err != nil {
		return fmt.Errorf("asking git about it: %w", err)
	} else if out != "" {
		return errors.New("the repository has a file of that name, which stays")
	}
	where, err := git("rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	if err != nil {
		return err
	}
	line := "/" + strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`).Replace(rel)
	b, err := os.ReadFile(where)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if slices.Contains(strings.Split(string(b), "\n"), line) {
		return nil
	}
	if len(b) > 0 && b[len(b)-1] != '\n' {
		b = append(b, '\n')
	}
	if err := os.MkdirAll(filepath.Dir(where), 0o755); err != nil {
		return err
	}
	return atomicfile.Write(where, append(b, line+"\n"...), 0o644)
}

// The links are written down, by path alone, so that one whose secret went
// away while the bucket slept is found again.

func (h *Hand) notes() string { return filepath.Join(h.state, "handed.json") }

func (h *Hand) links() (out []string) {
	b, err := os.ReadFile(h.notes())
	if err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func (h *Hand) placed(path string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Contains(h.links(), path)
}

func (h *Hand) note(path string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.links()
	if slices.Contains(l, path) {
		return nil
	}
	return atomicfile.WriteJSON(h.notes(), append(l, path), 0o600)
}

// removeOthers takes away the links whose secret is gone. Only links: a file
// that took one's place since is somebody's work.
func (h *Hand) removeOthers(keep map[string]bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	have := h.links()
	var left []string
	for _, p := range have {
		if keep[p] {
			left = append(left, p)
			continue
		}
		if to, err := os.Readlink(p); err == nil && within(h.mem, to) {
			if err := os.Remove(p); err != nil {
				return err
			}
			_ = os.Remove(to)
			delete(h.sum, to)
		}
	}
	if len(left) == len(have) {
		return nil
	}
	return atomicfile.WriteJSON(h.notes(), left, 0o600)
}

func short(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}
