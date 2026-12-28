package bucket

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// HerePlace runs a bucket's engine on this computer, as you. It sorts — own
// folder, own settings, own logins of the tools FrIDE knows — and it protects
// nothing: an agent in it can read whatever you can.
type HerePlace struct {
	// Exe is the fride to run, "" for this one.
	Exe string
}

// Check: this computer can always run one.
func (HerePlace) Check(context.Context) error { return nil }

// Remove has nothing to do: everything is in the bucket's folder.
func (HerePlace) Remove(context.Context, Launch) error { return nil }

// Ready has nothing to guard: the engine gets the tokens themselves.
func (HerePlace) Ready(_ context.Context, o Launch) (Hello, error) {
	h := o.Hello
	h.Listen, h.Repos, h.Workspaces = "127.0.0.1:0", o.Files.Repos(), o.Files.Workspaces()
	return h, nil
}

// Start runs the engine as a child of this process.
func (h HerePlace) Start(ctx context.Context, o Launch) (*Process, error) {
	exe := h.Exe
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return nil, err
		}
	}
	f := o.Files
	for _, d := range []string{f.Home(), f.Repos(), f.Workspaces()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	hello, err := h.Ready(ctx, o)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "serve", "--engine")
	cmd.Dir = f.Root
	cmd.Env = hereEnv(f)
	// A process group of its own: Ctrl-C at the front's terminal is for the
	// front, which then lets its engines end properly.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p, err := launch(ctx, cmd, hello, o.Log)
	if err != nil {
		return nil, err
	}
	if h, _, err := net.SplitHostPort(p.Addr); err != nil || h != "127.0.0.1" {
		p.Kill()
		return nil, fmt.Errorf("the engine says it listens on %q", p.Addr)
	}
	p.Dial = p.Addr
	return p, nil
}

// passedOn are the variables of this process an engine here gets. A list of
// what may pass, not of what may not: agents inherit an engine's environment,
// and a token someone exported in the shell FrIDE was started from belongs to
// no bucket.
var passedOn = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TERM", "COLORTERM", "LANG", "LC_ALL", "LC_CTYPE", "TZ",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	"DOCKER_HOST", "DOCKER_CONTEXT", "JAVA_HOME", "ANDROID_HOME", "NVM_DIR", "PYENV_ROOT", "GOPATH", "GOROOT",
	"XDG_RUNTIME_DIR",
}

func hereEnv(f Files) []string {
	var env []string
	for _, k := range passedOn {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	// The tools' own folders, so that a login made in the bucket stays there
	// and one of yours does not reach in.
	return append(env,
		"FRIDE_HOME="+f.Home(),
		"CLAUDE_CONFIG_DIR="+filepath.Join(f.Home(), "claude"),
		"CODEX_HOME="+filepath.Join(f.Home(), "codex"),
		"GH_CONFIG_DIR="+filepath.Join(f.Home(), "gh"),
		"GLAB_CONFIG_DIR="+filepath.Join(f.Home(), "glab"),
		// Not enough for these two: without a login in their folder they look
		// into the computer's keychain, where yours is. A token in the
		// environment comes first, so a bucket without a login gets one that
		// is none. A task with a login has its own (gitid.Env).
		"GH_TOKEN="+noLogin, "GH_ENTERPRISE_TOKEN="+noLogin, "GITLAB_TOKEN="+noLogin,
		// Nor does ssh find your keys. The bucket's addresses are https.
		"GIT_SSH_COMMAND=ssh -F /dev/null -o IdentityFile=/dev/null -o IdentitiesOnly=yes -o IdentityAgent=none -o BatchMode=yes",
	)
}

const noLogin = "this-bucket-has-no-login"
