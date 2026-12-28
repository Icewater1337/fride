package bucket

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/settings"
)

// The kinds of secrets a bucket holds beside its git logins. Those are in its
// settings (Git), because more than a value belongs to them; what is a secret
// is a token for one repository or one task, which wins over the login there.
const (
	SecretEnv      = "env"      // an environment variable
	SecretFile     = "file"     // a file
	SecretClaude   = "claude"   // Claude Code's login
	SecretCodex    = "codex"    // Codex's login
	SecretSSH      = "ssh"      // an SSH key
	SecretRegistry = "registry" // a login at a container registry
	SecretGit      = "git"      // a git token narrower than the bucket's logins
)

// SecretInfo is a secret without its value: all of it that is ever shown.
type SecretInfo struct {
	Kind string `json:"kind"`
	// Name is what it is called where it is used: the variable, the file's
	// path, or the server of an SSH key, a registry or a git token. An agent's
	// login has none.
	Name string `json:"name,omitempty"`
	// Repo or Task narrow it to the tasks with that repository, or to one
	// task. That decides who is handed it and is no wall: all tasks of a
	// bucket share its environment.
	Repo string `json:"repo,omitempty"`
	Task string `json:"task,omitempty"`
	// TaskCreated tells the task from a later one of the same name.
	TaskCreated time.Time `json:"task_created,omitzero"`
	// User is the account at a registry, and at a git server that wants one.
	User string `json:"user,omitempty"`
	// Hosts make a variable a guarded one: its value stays outside of the
	// bucket's virtual machine, and is put into requests to these hosts.
	Hosts   []string  `json:"hosts,omitempty"`
	Changed time.Time `json:"changed,omitzero"`
}

// Secret is one with its value.
type Secret struct {
	SecretInfo
	Value string `json:"value"`
}

// String keeps the value out of anything printed, such as a log line that
// holds a Hello.
func (s Secret) String() string { return s.Key() }

// GoString does so for %#v.
func (s Secret) GoString() string { return s.Key() }

// Key tells the secrets of a bucket apart. A second one with the same key
// takes the first one's place.
func (s SecretInfo) Key() string {
	scope := ""
	switch {
	case s.Task != "":
		scope = "task:" + s.Task
	case s.Repo != "":
		scope = "repo:" + s.Repo
	}
	return s.Kind + "/" + scope + "/" + s.Name
}

// TokenID is what it is called where a guarded value is asked for, apart from
// the logins' ids, which hold no slash.
func (s SecretInfo) TokenID() string { return "secret/" + s.Key() }

// Rank says how narrow its scope is; the higher wins.
func (s SecretInfo) Rank() int {
	switch {
	case s.Task != "":
		return 2
	case s.Repo != "":
		return 1
	}
	return 0
}

// Label is what a person calls it.
func (s SecretInfo) Label() string {
	out := map[string]string{SecretEnv: "the variable ", SecretFile: "the file ", SecretClaude: "the login of Claude Code",
		SecretCodex: "the login of Codex", SecretSSH: "the SSH key for ", SecretRegistry: "the login at ", SecretGit: "the git token for "}[s.Kind] + s.Name
	switch {
	case s.Task != "":
		out += " of the task " + s.Task
	case s.Repo != "":
		out += " of " + s.Repo
	}
	return out
}

var (
	envNameRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	secretUserRe = regexp.MustCompile(`^[^\s:]{1,200}$`)
)

// ownVariables are variables that decide where a bucket's own things are. One
// set by hand would take the bucket apart, or lead out of it.
var ownVariables = []string{"PATH", "HOME", "SHELL", "USER", "LOGNAME", "PWD", "TERM", "TMPDIR", "IFS", "ENV", "BASH_ENV",
	"CLAUDE_CONFIG_DIR", "CODEX_HOME", "DOCKER_CONFIG", "DOCKER_HOST", "GH_CONFIG_DIR", "GLAB_CONFIG_DIR", "SSH_AUTH_SOCK", "XDG_CONFIG_HOME",
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_OPTIONS"}

// maxSecret is how long a value may be: what fits into a key or a settings
// file, and well into the line an engine is told at its start.
const maxSecret = 64 << 10

// Validate says what is wrong with a secret for a bucket. It does not repeat
// the value.
func (s Secret) Validate(b Bucket) error {
	if b.ID == Default {
		return errors.New("the bucket default uses this computer's own logins and variables; secrets are for the other buckets")
	}
	if s.Value == "" {
		return errors.New("the value is empty")
	}
	if len(s.Value) > maxSecret {
		return fmt.Errorf("the value is longer than %d KB", maxSecret>>10)
	}
	if s.Kind != SecretFile && strings.ContainsRune(s.Value, 0) {
		return errors.New("the value holds a zero byte")
	}
	if s.Repo != "" && s.Task != "" {
		return errors.New("a secret is for a repository or for a task, not for both")
	}
	if s.Repo != "" && !slices.ContainsFunc(b.Repos, func(u string) bool { n, err := RepoName(u); return err == nil && n == s.Repo }) {
		return fmt.Errorf("the bucket has no repository %q", s.Repo)
	}
	if len(s.Hosts) > 0 {
		if s.Kind != SecretEnv {
			return errors.New("only a variable can stay outside of the bucket")
		}
		if !b.Walled() {
			return errors.New("a value can only stay outside of a bucket that runs in a virtual machine")
		}
		for _, h := range s.Hosts {
			if strings.ContainsAny(h, ":*") {
				return fmt.Errorf("%s: a host by its whole name, without a port", h)
			}
		}
	}
	for _, h := range s.SecretHosts() {
		if !b.Walled() {
			break
		}
		if _, err := hostRule(h); err != nil {
			return err
		}
	}
	if s.User != "" && (s.Kind != SecretRegistry && s.Kind != SecretGit || !secretUserRe.MatchString(s.User)) {
		return errors.New("a user, without spaces and :, is for a registry login or a git token")
	}
	switch s.Kind {
	case SecretEnv:
		return validVariable(s.Name)
	case SecretFile:
		return validPath(s.SecretInfo, b)
	case SecretClaude:
		if s.Name != "" {
			return errors.New("a login of Claude Code has no name")
		}
		if !strings.HasPrefix(s.Value, "sk-ant-") || strings.ContainsAny(s.Value, " \t\r\n") {
			return errors.New("that is neither a token of `claude setup-token` nor an API key; both begin with sk-ant-")
		}
	case SecretCodex:
		if s.Name != "" {
			return errors.New("a login of Codex has no name")
		}
		if !CodexFile(s.Value) && (!strings.HasPrefix(s.Value, "sk-") || strings.ContainsAny(s.Value, " \t\r\n")) {
			return errors.New("that is neither an API key, which begins with sk-, nor the auth.json that `codex login` writes")
		}
	case SecretSSH:
		if err := validServer(s.Name); err != nil {
			return err
		}
		if !strings.HasPrefix(s.Value, "-----BEGIN ") {
			return errors.New("that is not a private SSH key; it begins with -----BEGIN")
		}
	case SecretRegistry:
		if err := validServer(s.Name); err != nil {
			return err
		}
		if s.User == "" {
			return errors.New("a registry login needs its user")
		}
		if strings.ContainsAny(s.Value, "\r\n") {
			return errors.New("the password is one line")
		}
	case SecretGit:
		if err := validServer(s.Name); err != nil {
			return err
		}
		if s.Rank() == 0 {
			return errors.New("a git token for the whole bucket is one of its logins: sign in there. A secret is one for a repository or a task")
		}
		for _, u := range b.Repos {
			if n, err := RepoName(u); err != nil || n != s.Repo {
				continue
			}
			if c, err := CloneURL(u); err != nil {
				return err
			} else if err := TokenGoesTo(c, s.Name); err != nil {
				return err
			}
		}
		if strings.ContainsFunc(s.Value, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return errors.New("a git token is one word")
		}
	default:
		return fmt.Errorf("kind %q: one of env, file, claude, codex, ssh, registry, git", s.Kind)
	}
	return nil
}

// BySSH reports whether a git server is spoken to over ssh: one of the secrets
// is a key for it, and the bucket has no login there.
func (b Bucket) BySSH(secrets []Secret, host string) bool {
	name := func(h string) string { n, _, _ := strings.Cut(settings.HostKey(h), ":"); return n }
	return slices.ContainsFunc(secrets, func(s Secret) bool { return s.Kind == SecretSSH && name(s.Name) == name(host) }) &&
		!slices.ContainsFunc(b.Git.Identities, func(id Identity) bool { return name(id.Host) == name(host) })
}

// TokenGoesTo refuses to show a token of the server host to a repository's
// address: one at another server, or one that anybody on the way can listen to.
func TokenGoesTo(address, host string) error {
	u, err := url.Parse(address)
	switch {
	case err != nil || settings.HostKey(u.Host) != settings.HostKey(host):
		return fmt.Errorf("the repository is not at %s", host)
	case u.Scheme != "https" && !settings.Loopback(host):
		return errors.New("the repository's address is not encrypted, so the token is not sent there. Use its https:// address")
	}
	return nil
}

func validVariable(name string) error {
	if !envNameRe.MatchString(name) || len(name) > 200 {
		return fmt.Errorf("%q is no name of a variable: letters, digits and _", name)
	}
	up := strings.ToUpper(name)
	if strings.HasPrefix(up, "CLAUDE_CODE_") || up == "CLAUDECODE" {
		return errors.New("variables of Claude Code are not passed on; its login is a secret of its own")
	}
	for _, p := range []string{"FRIDE_", "GIT_", "LD_", "DYLD_"} {
		if strings.HasPrefix(up, p) {
			return fmt.Errorf("%s is one FrIDE or the system uses itself", name)
		}
	}
	if slices.Contains(ownVariables, up) {
		return fmt.Errorf("%s is one FrIDE or the system uses itself", name)
	}
	return nil
}

// validPath: a file goes into the workspace, into a repository of it, or, as
// ~/…, into the home folder of a bucket that has one of its own.
func validPath(s SecretInfo, b Bucket) error {
	p := s.Name
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if !b.Walled() {
			return errors.New("this bucket shares your home folder, so a file of its own cannot go there")
		}
		if s.Rank() > 0 {
			return errors.New("the home folder is the whole bucket's; a file there cannot be for one repository or task")
		}
		p = rest
	}
	if p == "" || len(p) > 400 || path.IsAbs(p) || path.Clean(p) != p || p == "." || p == ".." || strings.HasPrefix(p, "../") ||
		strings.ContainsFunc(p, func(r rune) bool { return r < ' ' || r == 0x7f || r == '\\' }) {
		return fmt.Errorf("%q is no path inside of the workspace, such as .env or config/local.json", s.Name)
	}
	if slices.ContainsFunc(strings.Split(p, "/"), func(d string) bool { return strings.EqualFold(d, ".git") || strings.EqualFold(d, ".fride") }) {
		return fmt.Errorf("%s: not into .git or .fride", s.Name)
	}
	if s.Rank() == 0 && p == s.Name && !strings.Contains(p, "/") && slices.Contains([]string{"CLAUDE.md", "AGENTS.md", "GEMINI.md"}, p) {
		return fmt.Errorf("%s is a file FrIDE writes itself", p)
	}
	return nil
}

func validServer(host string) error {
	return settings.GitIdentity{ID: "x", Kind: settings.Generic, Host: host}.Validate()
}

// CodexFile reports whether a Codex login is its auth.json and not a key.
func CodexFile(value string) bool {
	var doc map[string]json.RawMessage
	return strings.HasPrefix(strings.TrimSpace(value), "{") && json.Unmarshal([]byte(value), &doc) == nil
}

// SecretHosts are the hosts a bucket has to reach for a secret to be of use.
func (s SecretInfo) SecretHosts() []string {
	switch s.Kind {
	case SecretEnv:
		return s.Hosts
	case SecretSSH:
		if strings.Contains(s.Name, ":") {
			return []string{s.Name}
		}
		return []string{s.Name + ":22"}
	case SecretRegistry:
		return append([]string{s.Name}, registryHosts[s.Name]...)
	case SecretGit:
		return []string{s.Name}
	}
	return nil
}

// registryHosts are where registries keep their layers and sign people in,
// when that is somewhere else. Docker's own are in everyBucket.
var registryHosts = map[string][]string{
	"ghcr.io":             {"pkg-containers.githubusercontent.com"},
	"registry.gitlab.com": {"gitlab.com", "cdn.registry.gitlab-static.net"},
}

// Guarded are the hosts whose requests get the value on their way out, while
// the bucket has only a placeholder. nil is a secret that is inside.
func (s SecretInfo) Guarded(b Bucket) []string {
	switch {
	case !b.Walled():
		return nil
	case s.Kind == SecretGit:
		return loginHosts(s.Name)
	}
	return slices.Sorted(slices.Values(s.Hosts))
}
