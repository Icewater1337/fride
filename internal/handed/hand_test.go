package handed

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/settings"
)

func run(t *testing.T, env []string, stdin, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

type world struct {
	*Hand
	t     *testing.T
	list  []Task
	err   error
	state string
	b     bucket.Bucket
}

var noon = time.Date(2026, 1, 2, 12, 0, 0, 123, time.UTC)

// newWorld is a bucket with the tasks one (backend), two (frontend and
// backend) and bare (nothing).
func newWorld(t *testing.T) *world {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"DOCKER_CONFIG", "GIT_CONFIG_COUNT", "GH_TOKEN", "GITLAB_TOKEN", "SSH_AUTH_SOCK"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	w := &world{t: t, state: filepath.Join(dir, "home"), b: bucket.Bucket{ID: "work", RunsIn: bucket.Here,
		Repos: []string{"https://github.com/team/backend", "git@github.com:team/frontend.git"}}}
	if err := os.MkdirAll(w.state, 0o700); err != nil {
		t.Fatal(err)
	}
	add := func(slug string, repos ...string) {
		k := Task{Slug: slug, Created: noon, Dir: filepath.Join(dir, "ws", slug)}
		if err := os.MkdirAll(k.Dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, r := range repos {
			at := filepath.Join(k.Dir, r)
			run(t, nil, "", k.Dir, "git", "init", "-q", at)
			k.Repos = append(k.Repos, Repo{Name: r, Dir: at})
		}
		w.list = append(w.list, k)
	}
	add("one", "backend")
	add("two", "frontend", "backend")
	add("bare")
	h, err := New(w.state, false, func() ([]Task, error) { return w.list, w.err })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	w.Hand = h
	Use(h)
	t.Cleanup(func() { Use(nil) })
	return w
}

func (w *world) set(list ...bucket.Secret) {
	w.t.Helper()
	if err := w.Set(w.b, list); err != nil {
		w.t.Fatal(err)
	}
	if p := w.Problems(); len(p) > 0 {
		w.t.Fatal(p)
	}
}

// scoped is a secret for "", "repo:<name>" or "task:<slug>".
func scoped(kind, name, scope, value string) bucket.Secret {
	s := bucket.Secret{SecretInfo: bucket.SecretInfo{Kind: kind, Name: name}, Value: value}
	if r, ok := strings.CutPrefix(scope, "repo:"); ok {
		s.Repo = r
	}
	if k, ok := strings.CutPrefix(scope, "task:"); ok {
		s.Task, s.TaskCreated = k, noon
	}
	return s
}

func value(env []string, name string) string {
	v := ""
	for _, kv := range env {
		if x, ok := strings.CutPrefix(kv, name+"="); ok {
			v = x
		}
	}
	return v
}

func newKey(t *testing.T) (private string, public ssh.PublicKey) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	public, err = ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block)), public
}

// TestEveryKindAndScope hands out one secret of each kind in all three scopes
// and looks at what each task then has of it: the narrowest that is for it.
func TestEveryKindAndScope(t *testing.T) {
	keys, pubs := map[string]string{}, map[string]string{}
	for _, v := range []string{"whole", "repo", "task"} {
		priv, pub := newKey(t)
		keys[v], pubs[string(pub.Marshal())] = priv, v
	}
	kinds := map[string]struct {
		name  string
		value func(v string) string
		// is what a task has: which of the values, "" for none.
		is func(w *world, k Task, env []string) string
	}{
		"env": {"API_KEY", func(v string) string { return v }, func(_ *world, _ Task, env []string) string { return value(env, "API_KEY") }},
		"claude": {"", func(v string) string { return "sk-ant-oat01-" + v }, func(_ *world, _ Task, env []string) string {
			return strings.TrimPrefix(value(env, "CLAUDE_CODE_OAUTH_TOKEN"), "sk-ant-oat01-")
		}},
		"codex": {"", func(v string) string { return "sk-" + v }, func(w *world, _ Task, env []string) string {
			dir := value(env, "CODEX_HOME")
			if dir == "" {
				dir = os.Getenv("CODEX_HOME")
			}
			var auth struct{ OPENAI_API_KEY string }
			b, _ := os.ReadFile(filepath.Join(dir, "auth.json"))
			_ = json.Unmarshal(b, &auth)
			return strings.TrimPrefix(auth.OPENAI_API_KEY, "sk-")
		}},
		"registry": {"ghcr.io", func(v string) string { return v }, func(w *world, _ Task, env []string) string {
			var c struct {
				Auths map[string]struct{ Auth string }
			}
			b, _ := os.ReadFile(filepath.Join(value(env, "DOCKER_CONFIG"), "config.json"))
			_ = json.Unmarshal(b, &c)
			p, _ := base64.StdEncoding.DecodeString(c.Auths["ghcr.io"].Auth)
			return strings.TrimPrefix(string(p), "jane:")
		}},
		"ssh": {"git.example.com", func(v string) string { return keys[v] }, func(w *world, _ Task, env []string) string {
			return strings.Join(agentKeys(w.t, value(env, "SSH_AUTH_SOCK"), pubs), "+")
		}},
	}
	for kind, k := range kinds {
		t.Run(kind, func(t *testing.T) {
			for _, c := range []struct {
				scopes         []string
				one, two, bare string
				none           string // what belongs to no task
			}{
				{[]string{""}, "whole", "whole", "whole", "whole"},
				{[]string{"repo:frontend"}, "", "repo", "", ""},
				{[]string{"task:one"}, "task", "", "", ""},
				{[]string{"", "repo:frontend"}, "whole", "repo", "whole", "whole"},
				{[]string{"", "repo:backend", "task:one"}, "task", "repo", "whole", "whole"},
				{[]string{"repo:backend", "task:two"}, "repo", "task", "", ""},
				{nil, "", "", "", ""},
			} {
				w := newWorld(t)
				w.t = t
				var list []bucket.Secret
				for _, s := range c.scopes {
					v := "whole"
					if s != "" {
						v = s[:4]
					}
					sec := scoped(kind, k.name, s, k.value(v))
					if kind == "registry" {
						sec.User = "jane"
					}
					if err := sec.Validate(w.b); err != nil {
						t.Fatal(err)
					}
					list = append(list, sec)
				}
				w.set(list...)
				got := []string{}
				for _, slug := range []string{"one", "two", "bare", ""} {
					got = append(got, k.is(w, w.task(slug), Add(nil, slug)))
				}
				if want := []string{c.one, c.two, c.bare, c.none}; !slices.Equal(got, want) {
					t.Errorf("%v: one, two, bare and no task have %q, want %q", c.scopes, got, want)
				}
				if p := w.Problems(); len(p) > 0 {
					t.Errorf("%v: %v", c.scopes, p)
				}
				Use(nil)
				w.Close()
			}
		})
	}
}

func agentKeys(t *testing.T, sock string, pubs map[string]string) (out []string) {
	t.Helper()
	if sock == "" {
		return nil
	}
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	l, err := agent.NewClient(c).List()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range l {
		out = append(out, pubs[string(k.Blob)])
	}
	return out
}

// TestAnotherTaskOfTheName: a task made anew under the name of a deleted one
// does not inherit what was for that one.
func TestAnotherTaskOfTheName(t *testing.T) {
	w := newWorld(t)
	w.set(scoped("env", "API_KEY", "task:one", "secret"))
	if v := value(Add(nil, "one"), "API_KEY"); v != "secret" {
		t.Fatalf("one has %q", v)
	}
	w.list[0].Created = noon.Add(time.Hour)
	if v := value(Add(nil, "one"), "API_KEY"); v != "" {
		t.Errorf("the later one has %q", v)
	}
}

func TestFiles(t *testing.T) {
	w := newWorld(t)
	w.set(
		scoped("file", ".env", "repo:backend", "KEY=backend\n"),
		scoped("file", ".env", "repo:frontend", "KEY=frontend\n"),
		scoped("file", "conf/shared.json", "", "{}"),
		scoped("file", "backend/.env", "task:two", "KEY=two\n"),
	)
	read := func(parts ...string) string {
		b, _ := os.ReadFile(filepath.Join(parts...))
		return string(b)
	}
	one, two, bare := w.list[0].Dir, w.list[1].Dir, w.list[2].Dir
	for path, want := range map[string]string{
		one + "/backend/.env":      "KEY=backend\n",
		one + "/conf/shared.json":  "{}",
		two + "/frontend/.env":     "KEY=frontend\n",
		two + "/backend/.env":      "KEY=two\n", // the narrower one, at the same place
		bare + "/conf/shared.json": "{}",
	} {
		if got := read(path); got != want {
			t.Errorf("%s holds %q, want %q", path, got, want)
		}
		if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s is no link: the secret lies in the workspace", path)
		}
	}
	// Nothing for git to commit, and with that nothing for a move to carry.
	if out := run(t, nil, "", one+"/backend", "git", "status", "--porcelain", "--untracked-files=all"); out != "" {
		t.Errorf("git sees %s", out)
	}
	// FrIDE writes ports into such files: through the link, not over it.
	env := filepath.Join(one, "backend", ".env")
	if to := Through(w.state, env); to == env || to != Link(w.state, env) {
		t.Errorf("writing goes to %s", to)
	}
	if err := os.WriteFile(Through(w.state, env), []byte("KEY=backend\nPORT=8081\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	Add(nil, "one")
	if got := read(env); got != "KEY=backend\nPORT=8081\n" {
		t.Errorf("what was added to it is gone: %q", got)
	}
	// Another value takes its place, one that went away takes its link along,
	// and what somebody put there instead stays.
	if err := os.Remove(filepath.Join(bare, "conf/shared.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bare, "conf/shared.json"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.Set(w.b, []bucket.Secret{scoped("file", ".env", "repo:backend", "KEY=new\n")}); err != nil {
		t.Fatal(err)
	}
	if p := w.Problems(); len(p) != 1 || !strings.Contains(p[0], "shared.json") {
		t.Errorf("problems: %v", p)
	}
	if got := read(env); got != "KEY=new\n" {
		t.Errorf("%s holds %q", env, got)
	}
	if _, err := os.Lstat(filepath.Join(two, "frontend", ".env")); !os.IsNotExist(err) {
		t.Errorf("the link of a secret that is gone: %v", err)
	}
	if got := read(bare, "conf/shared.json"); got != "mine" {
		t.Errorf("somebody's own file: %q", got)
	}
	// The bucket goes to sleep: nothing is left to read. It wakes, and what
	// is gone since is taken away.
	w.Close()
	if got := read(env); got != "" {
		t.Errorf("still readable: %q", got)
	}
	h, err := New(w.state, false, func() ([]Task, error) { return w.list, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if err := h.Set(w.b, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(env); !os.IsNotExist(err) {
		t.Errorf("the link is still there: %v", err)
	}
}

// TestFileThatIsThere: a file of the user's or of the repository is never
// replaced, and FrIDE says that it was not.
func TestFileThatIsThere(t *testing.T) {
	w := newWorld(t)
	repo := w.list[0].Repos[0].Dir
	for _, n := range []string{".env", "tracked"} {
		if err := os.WriteFile(filepath.Join(repo, n), []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run(t, nil, "", repo, "git", "add", "tracked")
	if err := os.Remove(filepath.Join(repo, "tracked")); err != nil {
		t.Fatal(err)
	}
	if err := w.Set(w.b, []bucket.Secret{scoped("file", ".env", "task:one", "x"), scoped("file", "tracked", "repo:backend", "x"),
		scoped("file", "backend/.env", "task:one", "y")}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, ".env")); string(b) != "mine" {
		t.Errorf("my file is now %q", b)
	}
	if _, err := os.Lstat(filepath.Join(repo, "tracked")); !os.IsNotExist(err) {
		t.Error("a link stands where the repository has a file")
	}
	if p := w.Problems(); len(p) < 2 {
		t.Errorf("problems: %v", p)
	}
	// Out of the way, it is handed over and no problem any more.
	n := len(w.Problems())
	if err := os.Remove(filepath.Join(repo, ".env")); err != nil {
		t.Fatal(err)
	}
	Add(nil, "one")
	if b, _ := os.ReadFile(filepath.Join(repo, ".env")); string(b) != "x" && string(b) != "y" || len(w.Problems()) >= n {
		t.Errorf("after it made room: %q, %v", b, w.Problems())
	}
	// A task whose checkout is not there yet is left alone: git would refuse
	// to make it in a folder with something in it.
	w.list = append(w.list, Task{Slug: "new", Created: noon, Dir: filepath.Join(filepath.Dir(w.list[0].Dir), "new"),
		Repos: []Repo{{"backend", filepath.Join(filepath.Dir(w.list[0].Dir), "new", "backend")}}})
	w.placeAll(w.list[3])
	if _, err := os.Lstat(w.list[3].Dir); !os.IsNotExist(err) {
		t.Error("the folder of a task that is being made exists already")
	}
}

// TestTakenBack: whatever an agent did to its files and folders, the value of a
// secret that was removed is nowhere any more, and a file that took the place
// of its link stays known as one not to pass on.
func TestTakenBack(t *testing.T) {
	w := newWorld(t)
	secret := scoped("file", "conf/key", "", "top-secret")
	w.set(secret, scoped("codex", "", "", `{"tokens":{}}`), scoped("git", "github.com", "task:one", "one-token"))
	Add(nil, "one")
	conf := func(i int) string { return filepath.Join(w.list[i].Dir, "conf") }
	// One folder cannot be written to, one link is gone, one is a file now.
	if err := os.Chmod(conf(0), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(conf(0), 0o700) })
	if err := os.Remove(filepath.Join(conf(1), "key")); err != nil {
		t.Fatal(err)
	}
	inPlace := filepath.Join(conf(2), "key")
	if err := os.Remove(inPlace); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inPlace, []byte("top-secret and more"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(w.mem, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(os.Getenv("CODEX_HOME"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := w.Set(w.b, nil); err != nil {
		t.Fatal(err)
	}
	if left, err := filepath.Glob(filepath.Join(w.mem, "[^d]*")); err != nil || len(left) > 0 {
		t.Errorf("still there: %v %v", left, err)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("CODEX_HOME"), "auth.json")); !os.IsNotExist(err) {
		t.Errorf("the login of Codex: %v", err)
	}
	if p := w.Problems(); len(p) != 2 {
		t.Errorf("problems: %v", p)
	}
	if !Paths(w.state)[inPlace] {
		t.Error("the file in the link's place would be passed on")
	}
	w.set()
	if !Paths(w.state)[inPlace] {
		t.Error("forgotten at the next change")
	}
	// Another task's folder goes with it.
	if err := os.RemoveAll(w.list[2].Dir); err != nil {
		t.Fatal(err)
	}
	w.set()
	if Paths(w.state)[inPlace] {
		t.Error("the file of a task that is gone is still noted")
	}
	// An agent can write into the list of links. It leads nowhere else.
	victim := filepath.Join(w.state, "victim")
	link := filepath.Join(w.list[1].Dir, "link")
	if err := errors.Join(os.WriteFile(victim, nil, 0o600), os.Symlink(w.mem+"/../victim", link),
		os.WriteFile(notes(w.state), []byte(fmt.Sprintf("[%q]", link)), 0o600)); err != nil {
		t.Fatal(err)
	}
	w.set()
	if _, err := os.Stat(victim); err != nil {
		t.Error(err)
	}
	if Through(w.state, link) != link {
		t.Error("a link out of the folder is followed")
	}
}

// TestTheExcludeLine: git ignores the path only for as long as there is a link
// in one of the workspaces, and a line that was the user's stays.
func TestTheExcludeLine(t *testing.T) {
	w := newWorld(t)
	repo := w.list[0].Repos[0].Dir
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	if err := os.WriteFile(exclude, []byte("/mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.set(scoped("file", ".env", "repo:backend", "x"), scoped("file", "mine", "repo:backend", "x"))
	if b, _ := os.ReadFile(exclude); string(b) != "/mine\n/.env\n" {
		t.Errorf("with the files: %q", b)
	}
	w.set(scoped("file", ".env", "repo:backend", "y"))
	w.set()
	if b, _ := os.ReadFile(exclude); string(b) != "/mine\n" {
		t.Errorf("without them: %q", b)
	}
}

// TestADamagedList: the list of the files is only a help, and no reason to fail.
func TestADamagedList(t *testing.T) {
	for _, s := range []string{"null", "[]", "{", ""} {
		w := newWorld(t)
		if err := os.MkdirAll(filepath.Dir(notes(w.state)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(notes(w.state), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		w.set(scoped("file", ".env", "repo:backend", "x"))
		if b, _ := os.ReadFile(filepath.Join(w.list[0].Repos[0].Dir, ".env")); string(b) != "x" || len(Paths(w.state)) == 0 {
			t.Errorf("%q: %q, %v", s, b, Paths(w.state))
		}
	}
}

// TestFoldersOfRepositories: in a task that lacks the repository a file for the
// whole bucket makes no folder that looks like its checkout.
func TestFoldersOfRepositories(t *testing.T) {
	w := newWorld(t)
	w.set(scoped("file", "frontend/.env", "", "x"), scoped("file", "conf/a", "", "x"))
	if _, err := os.Lstat(filepath.Join(w.list[0].Dir, "frontend")); !os.IsNotExist(err) {
		t.Errorf("the folder of a repository that is not in the task: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(w.list[1].Dir, "frontend", ".env")); string(b) != "x" {
		t.Error("the task that has it did not get the file")
	}
	// A workspace that is deleted keeps nothing of them.
	ws := w.list[2].Dir
	Clear(w.state, ws)
	if left, _ := os.ReadDir(ws); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// TestTasksThatCannotBeRead: not knowing the tasks is no reason to take back
// what they have, nor to say that all went well.
func TestTasksThatCannotBeRead(t *testing.T) {
	w := newWorld(t)
	key, public := newKey(t)
	w.set(scoped("file", ".env", "repo:backend", "x"), scoped("ssh", "git.example.com", "task:one", key))
	sock := value(Add(nil, "one"), "SSH_AUTH_SOCK")
	w.err = errors.New("damaged")
	if err := w.Set(w.b, nil); err == nil {
		t.Error("taken as if there were no tasks")
	}
	if got := agentKeys(t, sock, map[string]string{string(public.Marshal()): "key"}); len(got) != 1 {
		t.Errorf("keys: %v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(w.list[0].Repos[0].Dir, ".env")); string(b) != "x" {
		t.Error("the file is gone")
	}
	if env := Add(nil, "one"); value(env, "SSH_AUTH_SOCK") != "" || len(w.Problems()) == 0 {
		t.Errorf("%v, %v", env, w.Problems())
	}
}

// TestSetWhileAgentsStart: what is taken away does not come back from somebody
// who asked for it at the same moment.
func TestSetWhileAgentsStart(t *testing.T) {
	w := newWorld(t)
	key, _ := newKey(t)
	pw := scoped("registry", "registry.example.com", "", "pw")
	pw.User = "jane"
	all := []bucket.Secret{scoped("git", "github.com", "repo:backend", "backend-token"), scoped("ssh", "git.example.com", "", key), pw,
		scoped("file", ".env", "repo:backend", "x")}
	for range 15 {
		w.set(all...)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { Add(nil, "one"); AddGit(nil, "backend"); AddForge(nil, "one", "backend", "github.com") })
		}
		w.set()
		wg.Wait()
		left, _ := filepath.Glob(filepath.Join(w.mem, "[^d]*"))
		if len(left) > 0 {
			t.Fatalf("back again: %v", left)
		}
		if b, _ := os.ReadFile(filepath.Join(value(Add(nil, "one"), "DOCKER_CONFIG"), "config.json")); strings.Contains(string(b), "registry.example.com") {
			t.Fatal("the registry's login is back")
		}
	}
}

// TestAddressesWithAKey: git goes over ssh to a repository a key is for, in the
// tasks that have the key, and over https everywhere else.
func TestAddressesWithAKey(t *testing.T) {
	w := newWorld(t)
	w.b.Repos = []string{"git@git.example.com:team/backend.git", "git@git.example.com:team/frontend"}
	conf := filepath.Join(w.state, "gitconfig")
	if err := os.WriteFile(conf, []byte("[url \"https://git.example.com/\"]\n\tinsteadOf = git@git.example.com:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, _ := newKey(t)
	w.set(scoped("ssh", "git.example.com", "repo:frontend", key))
	goes := func(env []string, address string) string {
		return strings.TrimSpace(run(t, append(env, "GIT_CONFIG_GLOBAL="+conf), "", t.TempDir(), "git", "ls-remote", "--get-url", address))
	}
	one, two, clone := Add(nil, "one"), Add(nil, "two"), AddGit(nil, "frontend")
	for _, c := range []struct {
		env      []string
		of, want string
	}{
		{two, "git@git.example.com:team/frontend", "git@git.example.com:team/frontend"},
		{two, "https://git.example.com/team/frontend.git", "git@git.example.com:team/frontend.git"},
		{clone, "git@git.example.com:team/frontend", "git@git.example.com:team/frontend"},
		{two, "git@git.example.com:team/backend.git", "https://git.example.com/team/backend.git"},
		{one, "git@git.example.com:team/frontend", "https://git.example.com/team/frontend"},
	} {
		if got := goes(slices.Clone(c.env), c.of); got != c.want {
			t.Errorf("%s goes to %s, want %s", c.of, got, c.want)
		}
	}
	// The key of a clone that is under way stays when something else changes.
	sock := value(clone, "SSH_AUTH_SOCK")
	w.set(scoped("ssh", "git.example.com", "repo:frontend", key), scoped("env", "A", "", "x"))
	if out := run(t, []string{"SSH_AUTH_SOCK=" + sock}, "", "", "ssh-add", "-l"); !strings.Contains(out, "SHA256") {
		t.Errorf("the clone's agent: %s", out)
	}
}

// TestAFrideInATask: a fride that an agent runs puts the task's login on top of
// what it has. The tokens stay above that.
func TestAFrideInATask(t *testing.T) {
	w := newWorld(t)
	w.set(scoped("git", "github.com", "repo:backend", "backend-token"))
	login := func(n int) []string {
		return []string{fmt.Sprintf("GIT_CONFIG_KEY_%d=credential.https://github.com.helper", n), fmt.Sprintf("GIT_CONFIG_VALUE_%d=", n),
			fmt.Sprintf("GIT_CONFIG_KEY_%d=credential.https://github.com.helper", n+1), fmt.Sprintf("GIT_CONFIG_VALUE_%d=!echo username=x; echo password=login; :", n+1),
			fmt.Sprintf("GIT_CONFIG_COUNT=%d", n+2)}
	}
	outer := Add(login(0), "one")
	for _, kv := range outer {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	ask := func(env []string) string {
		return run(t, append(slices.Clone(env), "GIT_TERMINAL_PROMPT=0"), "protocol=https\nhost=github.com\npath=team/backend.git\n\n", t.TempDir(),
			"git", "-c", "credential.useHttpPath=true", "credential", "fill")
	}
	Use(nil)
	inner := login(configCount(nil))
	if got := ask(inner); !strings.Contains(got, "password=login") {
		t.Fatalf("the test sees nothing: %s", got)
	}
	if got := ask(Again(inner)); !strings.Contains(got, "password=backend-token") {
		t.Errorf("the login is above the token: %s", got)
	}
	if got := AddGit(nil, "backend"); got != nil {
		t.Errorf("without a login of its own: %v", got)
	}
	// Taken away, a program that runs gets the bucket's login.
	w.set()
	if got := ask(outer); !strings.Contains(got, "password=login") {
		t.Errorf("after the token was removed: %s", got)
	}
}

// TestNotThere: a place where git would see the file, or that is somewhere
// else in truth, is refused.
func TestNotThere(t *testing.T) {
	w := newWorld(t)
	repo, away := w.list[0].Repos[0].Dir, t.TempDir()
	if err := errors.Join(os.Symlink(away, filepath.Join(repo, "conf")),
		os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("!.env.local\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := w.Set(w.b, []bucket.Secret{scoped("file", "conf/key", "repo:backend", "x"), scoped("file", ".env.local", "repo:backend", "x")}); err != nil {
		t.Fatal(err)
	}
	if e, _ := os.ReadDir(away); len(e) > 0 {
		t.Errorf("a file outside of the repository: %v", e)
	}
	if _, err := os.Lstat(filepath.Join(repo, ".env.local")); !os.IsNotExist(err) {
		t.Errorf("a link git sees: %v", err)
	}
	if p := strings.Join(w.Problems(), "\n"); !strings.Contains(p, "conf") || !strings.Contains(p, ".gitignore") {
		t.Errorf("problems: %s", p)
	}
}

// TestDockerIsTheBuckets: without a home folder of its own a bucket's docker
// never gets to the user's logins, whether it has one itself or not.
func TestDockerIsTheBuckets(t *testing.T) {
	w := newWorld(t)
	own := filepath.Join(os.Getenv("HOME"), ".docker")
	if err := errors.Join(os.MkdirAll(own, 0o700), os.WriteFile(filepath.Join(own, "config.json"),
		[]byte(`{"auths":{"mine.example.com":{"auth":"bWluZQ=="}},"credsStore":"keychain","currentContext":"vm"}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	login := scoped("registry", "registry.example.com", "", "pw")
	login.User = "jane"
	for _, list := range [][]bucket.Secret{nil, {login}, nil} {
		w.set(list...)
		dir := value(Add(nil, "one"), "DOCKER_CONFIG")
		b, err := os.ReadFile(filepath.Join(dir, "config.json"))
		if s := string(b); err != nil || dir == own || strings.Contains(s, "mine.example.com") || strings.Contains(s, "credsStore") ||
			!strings.Contains(s, `"vm"`) || strings.Contains(s, "registry.example.com") != (list != nil) {
			t.Errorf("%d logins: %v %s", len(list), err, s)
		}
	}
}

// TestGitTokens asks git itself which token it takes where.
func TestGitTokens(t *testing.T) {
	w := newWorld(t)
	w.b.Git.Identities = []bucket.Identity{{GitIdentity: settings.GitIdentity{ID: "github", Kind: "github", Host: "github.com"}}}
	w.set(scoped("git", "github.com", "repo:backend", "backend-token"), scoped("git", "github.com", "task:two", "two-token"),
		scoped("git", "gitlab.example.com", "task:one", "gitlab-token"))
	// The bucket's login, as gitid gives it.
	login := []string{"GIT_CONFIG_KEY_0=credential.https://github.com.helper", "GIT_CONFIG_VALUE_0=",
		"GIT_CONFIG_KEY_1=credential.https://github.com.helper", "GIT_CONFIG_VALUE_1=!echo username=x; echo password=login; :",
		"GIT_CONFIG_COUNT=2", "GH_TOKEN=login"}
	ask := func(env []string, host, path string) string {
		out := run(t, append(slices.Clone(env), "GIT_TERMINAL_PROMPT=0"), "protocol=https\nhost="+host+"\npath="+path+"\n\n", t.TempDir(),
			"git", "-c", "credential.useHttpPath=true", "credential", "fill")
		for _, l := range strings.Split(out, "\n") {
			if p, ok := strings.CutPrefix(l, "password="); ok {
				return p
			}
		}
		return ""
	}
	one, two, bare := Add(login, "one"), Add(login, "two"), Add(login, "bare")
	for _, c := range []struct {
		env        []string
		host, path string
		want       string
	}{
		{one, "github.com", "team/backend.git", "backend-token"},
		{one, "github.com", "team/backend", "backend-token"},
		{one, "github.com", "team/other.git", "login"},
		{one, "github.com", "team/backend-two.git", "login"},
		{one, "gitlab.example.com", "group/app.git", "gitlab-token"},
		{two, "github.com", "team/backend.git", "two-token"}, // a task is narrower than a repository
		{two, "github.com", "team/frontend.git", "two-token"},
		{two, "github.com", "team/other.git", "two-token"},
		{bare, "github.com", "team/backend.git", "login"},
		{AddGit(login, "backend"), "github.com", "team/backend.git", "backend-token"},
		{AddGit(login, "frontend"), "github.com", "team/frontend.git", "login"},
	} {
		if got := ask(c.env, c.host, c.path); got != c.want {
			t.Errorf("%s/%s: %q, want %q", c.host, c.path, got, c.want)
		}
	}
	// gh and glab.
	for _, c := range []struct {
		env       []string
		name, tok string
	}{
		{one, "GH_TOKEN", "backend-token"}, {one, "GITLAB_TOKEN", "gitlab-token"}, {one, "GITLAB_HOST", "gitlab.example.com"},
		{two, "GH_TOKEN", "two-token"}, {two, "GITLAB_TOKEN", ""}, {bare, "GH_TOKEN", "login"},
		{AddForge(login, "one", "backend", "github.com"), "GH_TOKEN", "backend-token"},
		{AddForge(login, "two", "frontend", "github.com"), "GH_TOKEN", "two-token"},
	} {
		if got := value(c.env, c.name); got != c.tok {
			t.Errorf("%s is %q, want %q", c.name, got, c.tok)
		}
	}
	// Neither gets a token of another server, which it would show to this one.
	if e := AddForge(nil, "one", "backend", "gitlab.com"); value(e, "GITLAB_TOKEN") != "" || value(e, "GH_TOKEN") != "" {
		t.Errorf("for another server: %v", e)
	}
	// A task's token for one server leaves glab the login for the other, where
	// the task has a repository.
	b := w.b
	b.Repos = append(slices.Clone(b.Repos), "https://gitlab.com/team/web")
	b.Git.Identities = []bucket.Identity{{GitIdentity: settings.GitIdentity{ID: "lab", Kind: "gitlab", Host: "gitlab.com"}}}
	if err := w.Set(b, []bucket.Secret{scoped("git", "gitlab.example.com", "task:one", "gitlab-token")}); err != nil {
		t.Fatal(err)
	}
	lab := []string{"FRIDE_GIT_IDENTITY=lab", "GITLAB_TOKEN=lab-login", "GITLAB_HOST=gitlab.com"}
	if got := value(Add(lab, "one"), "GITLAB_TOKEN"); got != "gitlab-token" {
		t.Errorf("no repository at the login's server: %s", got)
	}
	w.list[0].Repos = append(w.list[0].Repos, Repo{Name: "web", Dir: t.TempDir()})
	if got := value(Add(lab, "one"), "GITLAB_TOKEN"); got != "lab-login" {
		t.Errorf("a repository at the login's server: %s", got)
	}
	// Nor git, when a repository has moved since the token was set.
	for _, u := range []string{"https://git.example.com/team/backend", "http://github.com/team/backend"} {
		b := w.b
		b.Repos = []string{u}
		if err := w.Set(b, []bucket.Secret{scoped("git", "github.com", "repo:backend", "backend-token")}); err != nil {
			t.Fatal(err)
		}
		if e := strings.Join(AddGit(nil, "backend"), " "); strings.Contains(e, "credential.") || len(w.Problems()) != 1 {
			t.Errorf("%s: %s, %v", u, e, w.Problems())
		}
	}
	// No value stands in the settings git gets, which it prints.
	for _, kv := range one {
		if strings.HasPrefix(kv, "GIT_CONFIG_") && strings.Contains(kv, "-token") {
			t.Errorf("a token in %s", kv)
		}
	}
	// A fride the agent runs keeps to it.
	if t.Setenv(handedVar, value(one, handedVar)); !Has("one") || Has("two") || Has("") {
		t.Errorf("Has: %q", os.Getenv(handedVar))
	}
	// Taken away: what runs gets it no more.
	w.set(scoped("git", "github.com", "task:two", "two-token"))
	cmd := exec.Command("git", "-c", "credential.useHttpPath=true", "credential", "fill")
	cmd.Env = append(append(os.Environ(), one...), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=true")
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\npath=team/backend.git\n\n")
	if out, _ := cmd.CombinedOutput(); strings.Contains(string(out), "backend-token") {
		t.Errorf("still handed out: %s", out)
	}
}

// TestKeysOfRunningPrograms: an agent process keeps its ssh-agent, whose keys
// change under it.
func TestKeysOfRunningPrograms(t *testing.T) {
	w := newWorld(t)
	a, pa := newKey(t)
	b, pb := newKey(t)
	pubs := map[string]string{string(pa.Marshal()): "a", string(pb.Marshal()): "b"}
	w.set(scoped("ssh", "git.example.com", "", a))
	sock := value(Add(nil, "one"), "SSH_AUTH_SOCK")
	if got := agentKeys(t, sock, pubs); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("keys: %v", got)
	}
	if out := run(t, []string{"SSH_AUTH_SOCK=" + sock}, "", "", "ssh-add", "-l"); !strings.Contains(out, ssh.FingerprintSHA256(pa)) {
		t.Errorf("ssh-add: %s", out)
	}
	w.set(scoped("ssh", "git.example.com", "", b))
	if got := agentKeys(t, sock, pubs); !slices.Equal(got, []string{"b"}) {
		t.Errorf("after a change: %v", got)
	}
	if err := w.Set(w.b, []bucket.Secret{scoped("ssh", "git.example.com", "", "-----BEGIN nonsense")}); err != nil {
		t.Fatal(err)
	}
	if got := agentKeys(t, sock, pubs); len(got) != 0 || len(w.Problems()) == 0 {
		t.Errorf("after one that does not work: %v, %v", got, w.Problems())
	}
	w.set(scoped("ssh", "git.example.com", "", b))
	w.set()
	if got := agentKeys(t, sock, pubs); len(got) != 0 {
		t.Errorf("after it was taken away: %v", got)
	}
	// Nobody can put a key of their own into it.
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	if err := agent.NewClient(c).Add(agent.AddedKey{PrivateKey: priv}); err == nil {
		t.Error("the agent took a key")
	}
	// The task is gone, and with it its agent.
	w.list = w.list[1:]
	w.set()
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Errorf("the agent of a task that is gone: %v", err)
	}
}

func TestCheckKey(t *testing.T) {
	good, _ := newKey(t)
	if err := CheckKey(good); err != nil {
		t.Error(err)
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	locked, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	old, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(old)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})), string(pem.EncodeToMemory(locked)), "-----BEGIN OPENSSH PRIVATE KEY-----\nx\n-----END OPENSSH PRIVATE KEY-----\n", "x"} {
		if err := CheckKey(bad); err == nil {
			t.Errorf("taken: %.40s", bad)
		}
	}
}

// TestCodexRenews: Codex writes a newer login into its file. A restart of the
// bucket must not put the old one back, which has ended.
func TestCodexRenews(t *testing.T) {
	w := newWorld(t)
	first := scoped("codex", "", "", `{"tokens":{"refresh_token":"first"}}`)
	w.set(first)
	auth := filepath.Join(os.Getenv("CODEX_HOME"), "auth.json")
	if err := os.WriteFile(auth, []byte(`{"tokens":{"refresh_token":"second"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w.set(first)
	if b, _ := os.ReadFile(auth); !strings.Contains(string(b), "second") {
		t.Errorf("the renewed login was overwritten: %s", b)
	}
	w.set(scoped("codex", "", "", `{"tokens":{"refresh_token":"third"}}`))
	if b, _ := os.ReadFile(auth); !strings.Contains(string(b), "third") {
		t.Errorf("the new secret did not arrive: %s", b)
	}
	w.set()
	if _, err := os.Stat(auth); !os.IsNotExist(err) {
		t.Errorf("after it was taken away: %v", err)
	}
	// One made in the bucket itself is nobody's to remove.
	if err := os.WriteFile(auth, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.set()
	if _, err := os.Stat(auth); err != nil {
		t.Errorf("the bucket's own login: %v", err)
	}
}

// TestOutsideOfABucket: in a FrIDE that is no engine nothing changes.
func TestOutsideOfABucket(t *testing.T) {
	Use(nil)
	env := []string{"A=1"}
	if got := Add(env, "x"); !slices.Equal(got, env) {
		t.Error(got)
	}
	if got := AddGit(nil, "x"); got != nil {
		t.Error(got)
	}
	if got := AddDir(env, "/"); !slices.Equal(got, env) {
		t.Error(got)
	}
	f := filepath.Join(t.TempDir(), "f")
	if got := Through(t.TempDir(), f); got != f {
		t.Error(got)
	}
}
