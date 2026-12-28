package bucket

import (
	"context"
	"errors"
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
	hello := o.Hello
	hello.Listen, hello.Repos, hello.Workspaces = "127.0.0.1:0", f.Repos(), f.Workspaces()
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
	if p.Addr == "" {
		p.Kill()
		return nil, errors.New("the engine did not say where it listens")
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
	)
}
