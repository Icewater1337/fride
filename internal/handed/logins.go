package handed

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/Icewater1337/fride/internal/atomicfile"
	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/gitid"
	"github.com/Icewater1337/fride/internal/settings"
)

// ---------------------------------------------------------------- Claude Code

// greeted answers the questions Claude Code asks a new user before anything
// else, since the login is there and nobody sits at an agent's first start.
// Only where the home folder is the bucket's: elsewhere it is yours.
func (h *Hand) greeted() error {
	h.mu.Lock()
	has := slices.ContainsFunc(h.list, func(s bucket.Secret) bool { return s.Kind == bucket.SecretClaude })
	h.mu.Unlock()
	if !has || h.home == "" {
		return nil
	}
	path := filepath.Join(h.home, ".claude.json")
	doc := map[string]any{}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil && json.Unmarshal(b, &doc) != nil {
		return nil // Claude Code's to repair
	}
	if doc["hasCompletedOnboarding"] == true {
		return nil
	}
	doc["hasCompletedOnboarding"] = true
	if _, ok := doc["theme"]; !ok {
		doc["theme"] = "dark"
	}
	return atomicfile.WriteJSON(path, doc, 0o600)
}

// ---------------------------------------------------------------- Codex

// Codex reads its login from a file and renews it there, which ends the one it
// was given. So the file lies on the bucket's disk, and is written again only
// when the secret is another one, not at every start.

func codexDir() string {
	if d := os.Getenv("CODEX_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

const codexMark = "auth.fride" // the hash of the secret auth.json was made from

func writeCodex(dir, value string) error {
	mark := filepath.Join(dir, codexMark)
	if b, err := os.ReadFile(mark); err == nil && string(b) == short("codex\x00"+value) {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	body := []byte(value)
	if !bucket.CodexFile(value) {
		var err error
		if body, err = json.Marshal(map[string]string{"OPENAI_API_KEY": value}); err != nil {
			return err
		}
	}
	auth := filepath.Join(dir, "auth.json")
	if err := atomicfile.Write(auth, body, 0o600); err != nil {
		return err
	}
	return atomicfile.Write(mark, []byte(short("codex\x00"+value)), 0o600)
}

func dropCodex(dir string) error {
	mark := filepath.Join(dir, codexMark)
	if _, err := os.Lstat(mark); errors.Is(err, fs.ErrNotExist) {
		return nil // a login made in the bucket itself stays
	}
	if err := removeAll(filepath.Join(dir, "auth.json")); err != nil {
		return err
	}
	return removeAll(mark)
}

// codexLogin sets the whole bucket's login and removes those of narrower
// scopes that are gone.
func (h *Hand) codexLogin() error {
	h.mu.Lock()
	var whole *bucket.Secret
	scoped := map[string]bool{}
	for i, s := range h.list {
		if s.Kind != bucket.SecretCodex {
			continue
		}
		if s.Rank() == 0 {
			whole = &h.list[i]
		} else {
			scoped[short(s.Key())] = true
		}
	}
	h.mu.Unlock()
	var errs []error
	drop := func(dir string) {
		if err := dropCodex(dir); err != nil {
			errs = append(errs, fmt.Errorf("the login of Codex: %w", err))
		}
	}
	dirs, err := os.ReadDir(filepath.Join(h.state, "codex-homes"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, d := range dirs {
		if !scoped[d.Name()] {
			drop(filepath.Join(h.state, "codex-homes", d.Name()))
		}
	}
	if whole == nil {
		drop(codexDir())
	} else {
		h.outcome("codex", whole.Label(), writeCodex(codexDir(), whole.Value))
	}
	return errors.Join(errs...)
}

// codexHome is a folder for Codex with a login of its own and everything else
// shared with the bucket's: its settings, and the conversations, which FrIDE
// looks for there.
func (h *Hand) codexHome(s bucket.Secret) (string, error) {
	dir := filepath.Join(h.state, "codex-homes", short(s.Key()))
	base := codexDir()
	for _, d := range []string{dir, filepath.Join(base, "sessions")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", err
		}
	}
	if err := mirror(base, dir, "auth.json", codexMark); err != nil {
		return "", err
	}
	return dir, writeCodex(dir, s.Value)
}

// mirror links everything of one folder into another, but for a few names.
func mirror(from, to string, but ...string) error {
	entries, err := os.ReadDir(from)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if slices.Contains(but, e.Name()) {
			continue
		}
		if err := os.Symlink(filepath.Join(from, e.Name()), filepath.Join(to, e.Name())); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- registries

const dockerPrefix = "docker-"

func dockerDir(scope string) string { return dockerPrefix + short(scope) }

// dockerConfig is a configuration folder for docker with these logins and, for
// the rest, what the bucket's own holds.
func (h *Hand) dockerConfig(scope string, logins []bucket.Secret) (dir string, err error) {
	dir = filepath.Join(h.mem, dockerDir(scope))
	base := os.Getenv("DOCKER_CONFIG")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return dir, err
		}
		base = filepath.Join(home, ".docker")
	}
	doc := map[string]any{}
	if b, err := os.ReadFile(filepath.Join(base, "config.json")); err == nil {
		_ = json.Unmarshal(b, &doc)
	}
	auths, _ := doc["auths"].(map[string]any)
	if auths == nil || h.home == "" { // on this computer they are yours
		auths = map[string]any{}
	}
	for _, s := range logins {
		at := s.Name
		if at == "docker.io" {
			at = "https://index.docker.io/v1/" // what docker calls it
		}
		auths[at] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(s.User + ":" + s.Value))}
	}
	doc["auths"] = auths
	delete(doc, "credsStore") // it would be asked in place of the file
	delete(doc, "credHelpers")
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return dir, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return dir, err
	}
	if err := mirror(base, dir, "config.json"); err != nil {
		return dir, err
	}
	return dir, h.write(filepath.Join(dir, "config.json"), b)
}

// ---------------------------------------------------------------- git

// addGit is env with the SSH keys and the git tokens among t's secrets. The
// tokens come after a login that env has already, and win over it: one for a
// repository only there, one for a task on its whole server.
func (h *Hand) addGit(env []string, scope string, t Task, secrets []bucket.Secret) []string {
	keys := sshKeys(secrets)
	add, err := h.sshEnv(scope, keys)
	h.outcome("ssh "+scope, "SSH keys", err)
	env = append(env, add...)
	h.mu.Lock()
	b := h.bucket
	h.mu.Unlock()
	g := &gitSettings{env: env, n: configCount(env)}
	first := g.n
	for _, r := range t.Repos {
		// A key for another repository of the task is none for this one.
		mine := slices.DeleteFunc(slices.Clone(keys), func(s bucket.Secret) bool { return s.Repo != "" && s.Repo != r.Name })
		for _, u := range b.Repos {
			u = strings.TrimSpace(u)
			if n, err := bucket.RepoName(u); err != nil || n != r.Name {
				continue
			}
			// The bucket's git turns ssh addresses into https ones. With a key
			// for its server this one stays, or becomes one again.
			if host, ssh := gitid.RemoteHost(u); ssh && b.BySSH(mine, host) {
				g.add("url."+u+".insteadOf", u)
				if c, err := bucket.CloneURL(u); err == nil {
					g.add("url."+u+".insteadOf", c)
				}
			}
		}
	}
	if g.n > first {
		g.env = append(g.env, "GIT_CONFIG_COUNT="+strconv.Itoa(g.n), handedFrom+"="+strconv.Itoa(first))
	}
	return h.addTokens(g.env, t, secrets, first)
}

func sshKeys(secrets []bucket.Secret) (keys []bucket.Secret) {
	for _, s := range secrets {
		if s.Kind == bucket.SecretSSH {
			keys = append(keys, s)
		}
	}
	return keys
}

// gitSettings adds to git's settings in an environment. The count is the
// caller's to add.
type gitSettings struct {
	env []string
	n   int
}

func (g *gitSettings) add(key, value string) {
	g.env = append(g.env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", g.n, key), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", g.n, value))
	g.n++
}

// lastSetting is what git takes for a key in env, or else this process.
func lastSetting(env []string, key string) string {
	in := map[string]string{}
	for _, kv := range append(os.Environ(), env...) {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "GIT_CONFIG_") {
			in[k] = v
		}
	}
	for i := configCount(env) - 1; i >= 0; i-- {
		if in["GIT_CONFIG_KEY_"+strconv.Itoa(i)] == key {
			return in["GIT_CONFIG_VALUE_"+strconv.Itoa(i)]
		}
	}
	return ""
}

// addTokens adds the git tokens. from is the first of git's settings in env
// that is the secrets' already.
func (h *Hand) addTokens(env []string, t Task, secrets []bucket.Secret, from int) []string {
	var tokens []bucket.Secret
	for _, s := range secrets {
		if s.Kind == bucket.SecretGit {
			tokens = append(tokens, s)
		}
	}
	// The narrowest last: of those that fit, git takes the last one.
	slices.SortStableFunc(tokens, func(a, b bucket.Secret) int { return a.Rank() - b.Rank() })
	g := &gitSettings{env: env, n: configCount(env)}
	first := g.n
	login := h.loginIn(env)
	for _, s := range tokens {
		places, err := h.tokenAt(s)
		helper := ""
		if err == nil {
			helper, err = h.tokenHelper(s, lastSetting(env, "credential."+settings.HostURL(s.Name)+".helper"))
		}
		if h.outcome("git "+s.Key(), s.Label(), err); err != nil {
			continue
		}
		for _, at := range places {
			// The empty one first: it ends the list of those before it.
			for _, v := range []string{"", helper} {
				g.add("credential."+at+".helper", v)
			}
		}
		// gh and glab know one token, or one for a server. It is this one,
		// unless other repositories of the task need the login that is there.
		kind := h.forgeKind(s.Name)
		switch {
		case !loggedIn(env, kind):
		case login != "" && login != settings.HostKey(s.Name):
			if slices.ContainsFunc(t.Repos, func(r Repo) bool { return h.hostOf(r.Name) == login }) {
				continue
			}
		case s.Task == "" && len(t.Repos) != 1:
			continue
		}
		g.env = append(g.env, forgeEnv(kind, s)...)
	}
	if g.n > first {
		g.env = append(g.env, "GIT_CONFIG_COUNT="+strconv.Itoa(g.n), handedFrom+"="+strconv.Itoa(from), handedVar+"="+t.Slug)
	}
	return g.env
}

// loginIn is the server of the bucket's login that env has, "" for none.
func (h *Hand) loginIn(env []string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, kv := range slices.Backward(env) {
		if id, ok := strings.CutPrefix(kv, "FRIDE_GIT_IDENTITY="); ok {
			g, _ := h.bucket.Identity(id)
			return settings.HostKey(g.Host)
		}
	}
	return ""
}

// hostOf is the server a repository of the bucket is at.
func (h *Hand) hostOf(repo string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, u := range h.bucket.Repos {
		if n, err := bucket.RepoName(u); err == nil && n == repo {
			host, _ := gitid.RemoteHost(u)
			return settings.HostKey(host)
		}
	}
	return ""
}

// handedVar tells a fride that an agent runs that its environment has the git
// tokens of this task already.
const handedVar = "FRIDE_GIT_SECRETS"

// handedFrom is the number of the first of git's settings (GIT_CONFIG_KEY_<n>)
// that comes from the secrets.
const handedFrom = "FRIDE_GIT_SECRETS_FROM"

// Has reports whether this process was handed git tokens of the task slug. The
// environment of the task's identity then is not to be put on top of its own
// again: it would win over them.
func Has(slug string) bool { return slug != "" && os.Getenv(handedVar) == slug }

// loggedIn reports whether env has a login for gh or glab.
func loggedIn(env []string, kind string) bool {
	of := map[string][]string{settings.GitHub: {"GH_TOKEN", "GH_CONFIG_DIR"}, settings.GitLab: {"GITLAB_TOKEN", "GLAB_CONFIG_DIR"}}[kind]
	return slices.ContainsFunc(env, func(kv string) bool {
		k, v, _ := strings.Cut(kv, "=")
		return v != "" && slices.Contains(of, k)
	})
}

// configCount is how many entries env, or else this process, has for git.
func configCount(env []string) int {
	is := os.Getenv("GIT_CONFIG_COUNT")
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			is = v
		}
	}
	n, err := strconv.Atoi(strings.TrimSpace(is))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// tokenAt are the addresses a git token is for. A repository may be at another
// server than when the token was set, which is not one to show it to.
func (h *Hand) tokenAt(s bucket.Secret) ([]string, error) {
	base := settings.HostURL(s.Name)
	if s.Repo == "" {
		return []string{base}, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, u := range h.bucket.Repos {
		if n, err := bucket.RepoName(u); err != nil || n != s.Repo {
			continue
		}
		c, err := bucket.CloneURL(u)
		if err != nil {
			continue
		}
		// git compares the whole address, and both ways to write it are used.
		if err := bucket.TokenGoesTo(c, s.Name); err != nil {
			return nil, err
		}
		c = strings.TrimSuffix(strings.TrimRight(c, "/"), ".git")
		return []string{c, c + ".git"}, nil
	}
	return nil, errors.New("the bucket does not have that repository any more")
}

const tokenPrefix = "git-"

func tokenFile(s bucket.Secret) string { return tokenPrefix + short(s.Key()) }

// tokenHelper answers git from a file, so that the token is in no variable,
// and a program that runs takes a new one. When it was taken away, that program
// gets the login from before it, whose helper is behind.
func (h *Hand) tokenHelper(s bucket.Secret, behind string) (string, error) {
	file := filepath.Join(h.mem, tokenFile(s))
	user := s.User
	if user == "" {
		user = gitid.Username(h.forgeKind(s.Name))
	}
	if err := h.write(file, []byte("username="+user+"\npassword="+s.Value+"\n")); err != nil {
		return "", err
	}
	next := ":"
	if cmd, ok := strings.CutPrefix(behind, "!"); ok {
		next = cmd + ` "$@"`
	}
	return `!f() { if test -f ` + quote(file) + `; then test "$1" != get || cat ` + quote(file) + `; else ` + next + `; fi; }; f`, nil
}

// forgeKind tells the servers apart whose tools and user names differ. One of
// the bucket's own logins says it best.
func (h *Hand) forgeKind(host string) string {
	h.mu.Lock()
	ids := h.bucket.Git.Identities
	h.mu.Unlock()
	for _, id := range ids {
		if settings.HostKey(id.Host) == settings.HostKey(host) {
			return id.Kind
		}
	}
	switch h := settings.HostKey(host); {
	case h == "github.com":
		return settings.GitHub
	case h == "gitlab.com" || strings.HasPrefix(h, "gitlab."):
		return settings.GitLab
	}
	return settings.Generic
}

// forgeEnv is for gh and glab, which do not ask git.
func forgeEnv(kind string, s bucket.Secret) []string {
	at := settings.HostKey(s.Name)
	switch {
	case kind == settings.GitHub && at == "github.com":
		return []string{"GH_TOKEN=" + s.Value}
	case kind == settings.GitHub:
		return []string{"GH_HOST=" + at, "GH_ENTERPRISE_TOKEN=" + s.Value}
	case kind == settings.GitLab:
		return []string{"GITLAB_TOKEN=" + s.Value, "GITLAB_HOST=" + at}
	}
	return nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// ---------------------------------------------------------------- SSH

// keyAgent is an ssh-agent for one task: programs can use its keys and never
// see them, and they are in no file.
type keyAgent struct {
	dir  string
	sock string
	ln   net.Listener

	mu   sync.Mutex
	ring agent.Agent
	has  string
}

func newKeyAgent() (*keyAgent, error) {
	// Not in FrIDE's folder: a socket's path may only be about 100 long.
	dir, err := os.MkdirTemp("", "fride-ssh-")
	if err != nil {
		return nil, err
	}
	a := &keyAgent{dir: dir, sock: filepath.Join(dir, "agent"), ring: agent.NewKeyring()}
	if a.ln, err = net.Listen("unix", a.sock); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	go func() {
		for {
			c, err := a.ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = agent.ServeAgent(a, c)
			}()
		}
	}()
	return a, nil
}

func (a *keyAgent) close() { a.ln.Close(); _ = os.RemoveAll(a.dir) }

// set replaces the keys, for programs that run already too.
func (a *keyAgent) set(keys []bucket.Secret) error {
	has := ""
	for _, k := range keys {
		has += short(k.Name+"\x00"+k.Value) + " "
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if has == a.has {
		return nil
	}
	// The old ones go first, whatever comes of the new.
	a.ring, a.has = agent.NewKeyring(), ""
	var errs []error
	for _, k := range keys {
		if err := addKey(a.ring, k.Name, k.Value); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", k.Label(), err))
		}
	}
	if len(errs) == 0 {
		a.has = has
	}
	return errors.Join(errs...)
}

func addKey(ring agent.Agent, name, value string) error {
	raw, err := ssh.ParseRawPrivateKey([]byte(value))
	var locked *ssh.PassphraseMissingError
	switch {
	case errors.As(err, &locked):
		return errors.New("the key has a passphrase, which nobody could type in the bucket; make a key without one for it")
	case err != nil:
		return errors.New("that is not a private SSH key ssh understands")
	}
	if err := ring.Add(agent.AddedKey{PrivateKey: raw, Comment: name}); err != nil {
		return errors.New("ssh does not take a key of that type; make one with `ssh-keygen -t ed25519`")
	}
	return nil
}

func (a *keyAgent) keys() agent.Agent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ring
}

var errFixed = errors.New("the keys of this agent are the bucket's secrets")

func (a *keyAgent) List() ([]*agent.Key, error) { return a.keys().List() }
func (a *keyAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return a.keys().Sign(key, data)
}
func (a *keyAgent) SignWithFlags(key ssh.PublicKey, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	return a.keys().(agent.ExtendedAgent).SignWithFlags(key, data, flags)
}
func (a *keyAgent) Extension(string, []byte) ([]byte, error) {
	return nil, agent.ErrExtensionUnsupported
}
func (a *keyAgent) Add(agent.AddedKey) error       { return errFixed }
func (a *keyAgent) Remove(ssh.PublicKey) error     { return errFixed }
func (a *keyAgent) RemoveAll() error               { return errFixed }
func (a *keyAgent) Lock([]byte) error              { return errFixed }
func (a *keyAgent) Unlock([]byte) error            { return errFixed }
func (a *keyAgent) Signers() ([]ssh.Signer, error) { return nil, errFixed }

// sshEnv points ssh, and git, to the agent with these keys. Without any there
// is none, unless a running program may still know one: that is emptied.
func (h *Hand) sshEnv(scope string, keys []bucket.Secret) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.agents[scope]
	if a == nil {
		if len(keys) == 0 {
			return nil, nil
		}
		var err error
		if a, err = newKeyAgent(); err != nil {
			return nil, err
		}
		h.agents[scope] = a
	}
	err := a.set(keys)
	if len(keys) == 0 {
		return nil, err
	}
	return []string{"SSH_AUTH_SOCK=" + a.sock, "GIT_SSH_COMMAND=" + gitSSH(h.state)}, err
}

// gitSSH is git's ssh with the agent's keys and nothing of the computer's. A
// server nobody has seen yet is trusted once and then held to its key.
func gitSSH(state string) string {
	return "ssh -F /dev/null -o IdentityFile=/dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=" +
		quote(filepath.Join(state, "known_hosts"))
}

// CheckKey says why an SSH key cannot be used.
func CheckKey(value string) error { return addKey(agent.NewKeyring(), "", value) }
