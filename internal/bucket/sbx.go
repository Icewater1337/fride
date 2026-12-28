package bucket

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Icewater1337/fride/internal/mem"
	"github.com/Icewater1337/fride/internal/procgroup"
)

// SbxPlace runs a bucket's engine in a virtual machine of Docker Sandboxes,
// whose CLI is sbx. What makes it a wall:
//
//   - No folder of this computer is in the machine. Repositories, workspaces
//     and conversations live on its own disk.
//   - All its traffic leaves through sbx's proxy, which lets it reach the
//     hosts its bucket names and no port of this computer. That holds because
//     sbx's rule for all sandboxes is to deny everything, which Check insists
//     on.
//   - The bucket's git tokens stay outside: inside there is a placeholder, and
//     the proxy puts the token into requests to that login's host.
//   - The front reaches the engine through one published port on 127.0.0.1,
//     with a key, and nothing leads the other way.
type SbxPlace struct {
	// Bin is the sbx to run, "" to look for it.
	Bin string
	// Engine is the path of a fride for the machine: Linux, this computer's
	// architecture, this FrIDE's version. ready is false when it would have
	// to be downloaded first and may not be.
	Engine func(ctx context.Context, log io.Writer) (path string, err error)
	// Token is the command that prints the token of a login, which sbx runs
	// on this computer. It is good for one machine: that of a deleted bucket
	// must not get the logins of a new one of the same name.
	Token func(bucket, login, machine string) string
	// Template is the image of the machine, "" for DefaultTemplate.
	Template string

	// allow are rules for hosts that would be refused, for tests with a server
	// on this computer.
	allow map[string]string
}

// DefaultTemplate has git, gh, docker, node, go and Claude Code.
const DefaultTemplate = "docker.io/docker/sandbox-templates:claude-code-docker"

// EnginePort is where an engine listens inside its machine.
const EnginePort = 7788

// The folders inside the machine, whose user is agent.
const (
	sbxHome       = "/home/agent"
	sbxFride      = sbxHome + "/.fride"
	sbxRepos      = sbxHome + "/repos"
	sbxWorkspaces = sbxHome + "/workspaces"
	sbxEngine     = sbxHome + "/.fride-bin/fride"
)

// Need is one thing that is missing on this computer, and the command that
// would mend it.
type Need struct {
	Text    string `json:"text"`
	Command string `json:"command,omitempty"`
}

// Needs is an error that lists them.
type Needs []Need

func (n Needs) Error() string {
	var out []string
	for _, x := range n {
		s := x.Text
		if x.Command != "" {
			s += " — run: " + x.Command
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

func errUnreadable(what string) error {
	return fmt.Errorf("FrIDE does not understand what `sbx %s` prints; is it a newer version than FrIDE knows?", what)
}

// ---------------------------------------------------------------- running sbx

// sbxPlaces is where sbx is looked for when it is not on the PATH, which a
// FrIDE started at login may not have.
var sbxPlaces = []string{"/opt/homebrew/bin/sbx", "/usr/local/bin/sbx", "/usr/bin/sbx"}

func (p *SbxPlace) bin() (string, error) {
	if p.Bin != "" {
		return p.Bin, nil
	}
	if b, err := exec.LookPath("sbx"); err == nil {
		return b, nil
	}
	for _, b := range sbxPlaces {
		if fi, err := os.Stat(b); err == nil && !fi.IsDir() {
			return b, nil
		}
	}
	n := Need{Text: "Docker Sandboxes is not installed: buckets run in its virtual machines (https://docs.docker.com/ai/sandboxes/)"}
	if runtime.GOOS == "darwin" {
		n.Command = "brew install docker/tap/sbx"
	}
	return "", Needs{n}
}

// command is a call of sbx. It gets few variables: sbx offers logins it finds
// in its environment to the sandboxes.
func (p *SbxPlace) command(ctx context.Context, args ...string) (*exec.Cmd, error) {
	bin, err := p.bin()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if slices.Contains(passedOn, k) || strings.HasPrefix(k, "DOCKER_SANDBOXES_") || strings.HasPrefix(k, "XDG_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "SBX_NO_TELEMETRY=1")
	procgroup.Contain(cmd) // its own group: Ctrl-C is for the front
	return cmd, nil
}

// run runs sbx to its end. What it printed on standard output is never part of
// the error: for secrets that would be parts of them.
func (p *SbxPlace) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd, err := p.command(ctx, args...)
	if err != nil {
		return nil, err
	}
	what := strings.Join(args[:min(2, len(args))], " ")
	// What runs inside prints as much as it likes.
	out, errb := &upTo{max: maxAnswer}, &lastLines{}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, errb
	if err := cmd.Run(); err != nil || out.over {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if out.over {
			return nil, fmt.Errorf("sbx %s: it prints without end", what)
		}
		if said := lastLine(errb.lines()); said != "" {
			return nil, fmt.Errorf("sbx %s: %s", what, said)
		}
		return nil, fmt.Errorf("sbx %s: %w", what, err)
	}
	return out.got, nil
}

// maxAnswer is the most a call of sbx may print.
const maxAnswer = 8 << 20

// upTo keeps what is written to it, up to max; then the writer is cut off.
//
// The buffer is not embedded: io.Copy would use its ReadFrom, which has no end.
type upTo struct {
	got  []byte
	max  int
	over bool
}

func (u *upTo) Write(p []byte) (int, error) {
	if len(u.got)+len(p) > u.max {
		u.over = true
		return 0, errors.New("too much")
	}
	u.got = append(u.got, p...)
	return len(p), nil
}

// lastLine is the last line that says something, cut short. sbx puts hints for
// the terminal ("try: …") after what went wrong.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for _, l := range slices.Backward(lines) {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "try:") {
			return l[:min(len(l), 300)]
		}
	}
	return ""
}

// exec runs a script in the machine, which starts it if it is not running.
func (p *SbxPlace) exec(ctx context.Context, sandbox string, stdin io.Reader, script string, args ...string) ([]byte, error) {
	a := []string{"exec"}
	if stdin != nil {
		a = append(a, "-i")
	}
	return p.run(ctx, stdin, append(append(a, sandbox, "sh", "-c", script, "fride"), args...)...)
}

// ---------------------------------------------------------------- what has to be there

// checkFor bounds a round of questions to sbx.
const checkFor = 40 * time.Second

// Check says what is missing for a sandbox that is a wall. FrIDE only looks:
// these are settings of all your sandboxes, and changing them is yours to do.
func (p *SbxPlace) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, checkFor)
	defer cancel()
	if _, err := p.bin(); err != nil {
		return err
	}
	out, err := p.run(ctx, nil, "version")
	if err != nil {
		return err
	}
	if v, ok := sbxVersion(out); !ok {
		n := Need{Text: fmt.Sprintf("Docker Sandboxes %s is too old, FrIDE needs v%d.%d or newer", v, sbxOldest[0], sbxOldest[1])}
		if runtime.GOOS == "darwin" {
			n.Command = "brew upgrade sbx"
		}
		return Needs{n}
	}
	// diagnose fails when a check does, and still prints them all.
	cmd, err := p.command(ctx, "diagnose", "--json")
	if err != nil {
		return err
	}
	out, _ = cmd.Output()
	switch sbxCheck(out, "Daemon") {
	case "":
		return errUnreadable("diagnose")
	case "pass", "warn":
	default:
		return Needs{{Text: "Docker Sandboxes is not running", Command: "sbx daemon start"}}
	}
	if sbxCheck(out, "Authentication") != "pass" {
		return Needs{{Text: "Docker Sandboxes needs you to sign in to Docker", Command: "sbx login"}}
	}

	type answer struct {
		out []byte
		err error
	}
	ask := func(args ...string) func() ([]byte, error) {
		c := make(chan answer, 1)
		go func() {
			out, err := p.run(ctx, nil, args...)
			c <- answer{out, err}
		}()
		return func() ([]byte, error) { a := <-c; return a.out, a.err }
	}
	policy, sets, mcp := ask("policy", "ls", "--json"), ask("settings", "ls", "--json"), ask("mcp", "ls", "--json")
	var needs Needs

	if out, err = policy(); err != nil {
		return err
	}
	rules, ok := sbxRules(out)
	if !ok {
		return errUnreadable("policy ls")
	}
	if deny, allow := sbxForAll(rules); !deny || allow {
		// Set once, it can only be changed by starting over, which is not a
		// command to hand somebody without saying what it takes with it.
		n := Need{Text: "Docker Sandboxes has no rule for all sandboxes yet. A bucket is only a wall when that one denies everything; each sandbox then has a list of its own",
			Command: "sbx policy init deny-all"}
		if allow {
			n = Need{Text: "Docker Sandboxes lets every sandbox reach more than its own rules say, so a bucket would be no wall. The rule for all sandboxes has to deny everything (`sbx policy init deny-all`), " +
				"and none may allow a host for all. To choose it again you have to start over with `sbx policy reset`, which removes the rules of all your sandboxes and stops them. See them first",
				Command: "sbx policy ls"}
		}
		needs = append(needs, n)
	}
	if out, err = sets(); err != nil {
		return err
	}
	for _, s := range []struct {
		key, why string
		newer    bool // not every version has it
	}{
		{"ssh.agentForwardingEnabled", "sandboxes can sign with your SSH keys", false},
		{"browser.enabled", "sandboxes can open pages in your browser", false},
		{"clipboard.imagePaste", "sandboxes can read your clipboard", false},
		{"claude.chrome", "Claude Code in a sandbox can use the pages open in your browser", true},
	} {
		switch sbxSetting(out, s.key) {
		case false:
		case nil:
			if !s.newer {
				return errUnreadable("settings ls")
			}
		default:
			needs = append(needs, Need{Text: s.why, Command: "sbx settings set " + s.key + " false"})
		}
	}
	// The gateway to these servers is open to every sandbox, whatever its
	// rules say.
	if out, err = mcp(); err != nil {
		return err
	}
	servers, ok := sbxRows(out)
	if !ok {
		return errUnreadable("mcp ls")
	}
	if len(servers) > 0 {
		needs = append(needs, Need{Text: "every sandbox can use the MCP servers registered with Docker Sandboxes, a bucket too", Command: "sbx mcp ls"})
	}
	if len(needs) > 0 {
		return needs
	}
	return nil
}

// ---------------------------------------------------------------- the machine

// sandboxName is the machine's name: the bucket's, and something of this FrIDE
// folder's, as two of them can have a bucket of the same name.
func sandboxName(f Files, id string) string {
	root := filepath.Dir(f.Root)
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	sum := sha256.Sum256([]byte(root))
	return "fride-bucket-" + id + "-" + hex.EncodeToString(sum[:3])
}

// namedElsewhere reports whether another bucket than the one with the files f,
// here or in the trash, has the machine of this name. One whose state cannot
// be read is an error: it could be that one.
func namedElsewhere(f Files, name string) (bool, error) {
	dir := filepath.Dir(f.Root)
	if filepath.Base(dir) == ".trash" {
		dir = filepath.Dir(dir)
	}
	for _, pattern := range []string{"*", filepath.Join(".trash", "*")} {
		roots, err := filepath.Glob(filepath.Join(globEscape(dir), pattern))
		if err != nil {
			return false, err
		}
		for _, root := range roots {
			if root == f.Root {
				continue
			}
			st, err := Files{root}.loadState()
			if err != nil && !errors.Is(err, unix.ENOTDIR) {
				return false, err
			}
			if st.Sandbox == name {
				return true, nil
			}
		}
	}
	return false, nil
}

var globEscape = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace

// status is sbx's word for the machine, "" when there is none.
func (p *SbxPlace) status(ctx context.Context, name string) (string, error) {
	out, err := p.run(ctx, nil, "ls", "--json")
	if err != nil {
		return "", err
	}
	rows, ok := sbxRows(out)
	if !ok {
		return "", errUnreadable("ls")
	}
	for _, r := range rows {
		if str(r, "name") == name {
			return cmpOr(str(r, "status"), "unknown"), nil
		}
	}
	return "", nil
}

// ErrGone says that the machine with a bucket's work is not there any more.
var ErrGone = errors.New("its virtual machine is gone")

// ensure has the bucket's machine: the one it has, or a new one for a bucket
// that never had one.
func (p *SbxPlace) ensure(ctx context.Context, o Launch) (name string, err error) {
	first := o.State.Sandbox == ""
	if first {
		o.State.Sandbox = sandboxName(o.Files, o.Bucket.ID)
	}
	if name, err = machine(o); err != nil {
		return "", err
	}
	st, err := p.status(ctx, name)
	// One that is there already is of an earlier bucket of this name, which may
	// be in the trash, with that one's files in it. That bucket's name is not
	// free either while its machine is gone or was never made: when its time in
	// the trash is over, the machine of that name is deleted.
	for n := 2; first && err == nil; n++ {
		taken := st != ""
		if !taken {
			taken, err = namedElsewhere(o.Files, name)
		}
		if !taken || err != nil {
			break
		}
		name = sandboxName(o.Files, o.Bucket.ID) + "-" + strconv.Itoa(n)
		o.State.Sandbox = name
		st, err = p.status(ctx, name)
	}
	if err != nil {
		return "", err
	}
	if st != "running" {
		if err := room(); err != nil {
			return "", err
		}
	}
	switch {
	case st != "":
		// Also one that a start which was cut short has left: what follows
		// does no harm twice.
		return name, nil
	case o.State.Made:
		return "", fmt.Errorf("%w: sbx has no %s any more, and the workspaces of the bucket were in it. "+
			"`sbx rm` or `sbx prune` removes machines", ErrGone, name)
	}
	memory := o.Bucket.MemoryMB
	if memory == 0 {
		memory = DefaultMemoryMB
	}
	if o.Keep != nil {
		if err := o.Keep(); err != nil {
			return "", err // it would be nobody's
		}
	}
	fmt.Fprintf(o.Log, "making the virtual machine %s\n", name)
	// Without a folder of this computer, without the shared skills, and with
	// one port, on an address only this computer reaches.
	_, err = p.run(ctx, nil, "create", "--name", name, "--memory", strconv.Itoa(memory)+"m",
		"-t", cmpOr(p.Template, DefaultTemplate), "--pull", "missing", "--skills", "off",
		"-p", strconv.Itoa(EnginePort), "shell")
	if err != nil {
		return "", fmt.Errorf("making the virtual machine: %w", err)
	}
	return name, nil
}

// room refuses to start a machine where memory is short already: it takes
// what it needs as it goes, up to the bucket's limit.
func room() error {
	s := mem.Get(mem.Budget{})
	if s.HostTotal == 0 {
		return nil
	}
	if s.Pressure >= 4 || s.HostFree < MinMemoryMB<<20 {
		return fmt.Errorf("only %.1f GB of the computer's memory are free, and a bucket needs at least %d to start. Put another bucket to sleep, or close something large",
			float64(s.HostFree)/(1<<30), MinMemoryMB>>10)
	}
	return nil
}

// machine is the name of the bucket's machine. sbx takes a rule or a login
// without a sandbox for one of all sandboxes, so a name that is not one stops
// here.
func machine(o Launch) (string, error) {
	n := o.State.Sandbox
	if !strings.HasPrefix(n, "fride-bucket-"+o.Bucket.ID+"-") {
		return "", fmt.Errorf("the bucket %s has no virtual machine (%q)", o.Bucket.ID, n)
	}
	return n, nil
}

// Ready brings what guards the bucket outside its machine up to its settings
// and returns what the engine may know: the hello, with placeholders for the
// tokens. All that the bucket may no longer have is closed first, whatever
// else goes wrong.
func (p *SbxPlace) Ready(ctx context.Context, o Launch) (Hello, error) {
	h := o.Hello
	h.Listen = "0.0.0.0:" + strconv.Itoa(EnginePort) // the published port ends at the machine's network card
	h.Repos, h.Workspaces = sbxRepos, sbxWorkspaces
	name, err := machine(o)
	if err != nil {
		return h, err
	}
	openNet, left, nerr := p.closeNetwork(ctx, name, o.Bucket, o.Hello.Secrets)
	has := guards(o.Hello)
	giveLogins, lerr := p.takeGuarded(ctx, name, o.Bucket, has)
	if err := errors.Join(nerr, lerr); err != nil {
		return h, err
	}
	if len(left) > 0 && o.Log != nil {
		fmt.Fprintf(o.Log, "not reachable, because Docker Sandboxes holds a login for them that is not this bucket's: %s\n", strings.Join(left, ", "))
	}
	if err := errors.Join(openNet(), giveLogins()); err != nil {
		return h, err
	}
	stand := map[string]string{}
	for _, g := range has {
		stand[g.id] = placeholder(name, g.id)
	}
	h.Tokens = map[string]string{}
	for id := range o.Hello.Tokens {
		h.Tokens[id] = stand[id] // "" where the token was taken away
	}
	h.Secrets = slices.Clone(o.Hello.Secrets)
	for i, s := range h.Secrets {
		if v := stand[s.TokenID()]; v != "" {
			h.Secrets[i].Value = v
		}
	}
	return h, nil
}

// Start makes the machine if need be and runs the engine in it. The machine
// runs for as long as the engine does: sbx stops one in which it has nothing
// to do.
func (p *SbxPlace) Start(ctx context.Context, o Launch) (*Process, error) {
	engine, err := p.Engine(ctx, o.Log)
	if err != nil {
		return nil, err
	}
	name, err := p.ensure(ctx, o)
	if err != nil {
		return nil, err
	}
	// The rules first, while nothing of the bucket runs yet.
	hello, err := p.Ready(ctx, o)
	if err != nil {
		return nil, err
	}
	if err := p.install(ctx, name, engine); err != nil {
		return nil, fmt.Errorf("putting FrIDE into the virtual machine: %w", err)
	}
	// Not bound to ctx, which is the start's.
	cmd, err := p.command(context.Background(), "exec", "-i", name, "sh", "-c", startScript, "fride", sbxEngine, sbxFride)
	if err != nil {
		return nil, err
	}
	proc, err := launch(ctx, cmd, hello, o.Log)
	if err != nil {
		return nil, err
	}
	port, err := p.port(ctx, name)
	if err != nil {
		proc.Kill()
		return nil, err
	}
	o.State.Made = true // kept with the rest once the bucket is awake
	proc.halt = func(ctx context.Context) error {
		_, err := p.run(ctx, nil, "stop", name)
		return err
	}
	proc.Dial = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	return proc, nil
}

// port is where the engine's port is published. sbx picks another at every
// start of the machine.
func (p *SbxPlace) port(ctx context.Context, name string) (int, error) {
	for try := range 2 {
		out, err := p.run(ctx, nil, "ports", name, "--json")
		if err != nil {
			return 0, err
		}
		if n := sbxPort(out, EnginePort); n > 0 {
			return n, nil
		}
		if try == 0 {
			if _, err := p.run(ctx, nil, "ports", name, "--publish", strconv.Itoa(EnginePort)); err != nil {
				return 0, err
			}
		}
	}
	return 0, errUnreadable("ports")
}

// startScript runs the engine in place of itself. An engine that an earlier
// front left is ended first: ending `sbx exec` does not end what it started.
// Of the environment only what describes the machine is kept. sbx also puts
// stand-ins for logins there, which the agents would take for logins.
const startScript = `set -eu
bin=$1 home=$2
old=$(pgrep -f "^$bin serve --engine" || true)
[ -z "$old" ] || kill $old 2>/dev/null || true
set --
for v in PATH HOME LANG LC_ALL TZ XDG_RUNTIME_DIR \
  HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy NODE_USE_ENV_PROXY JAVA_TOOL_OPTIONS \
  SSL_CERT_FILE NODE_EXTRA_CA_CERTS REQUESTS_CA_BUNDLE PROXY_CA_CERT_B64 NPM_CONFIG_PREFIX; do
  eval "x=\${$v-}"
  [ -z "$x" ] || set -- "$@" "$v=$x"
done
cd "$HOME"
exec env -i "$@" USER=agent LOGNAME=agent SHELL=/bin/bash TERM=xterm-256color FRIDE_HOME="$home" "$bin" serve --engine
`

// installScript replaces the engine with what comes in, unless it is that
// already.
const installScript = `set -eu
bin=$1
mkdir -p "${bin%/*}"
cat > "$bin.new"
chmod 755 "$bin.new"
[ "$(sha256sum < "$bin.new" | cut -d' ' -f1)" = "$2" ] || { rm -f "$bin.new"; echo "it did not arrive whole" >&2; exit 1; }
mv -f "$bin.new" "$bin"
`

// sums remembers the hash of an engine binary, by path, size and time.
var sums sync.Map

func (p *SbxPlace) install(ctx context.Context, name, engine string) error {
	f, err := os.Open(engine)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	key := fmt.Sprint(engine, fi.Size(), fi.ModTime().UnixNano())
	sum, ok := sums.Load(key)
	if !ok {
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		sum = hex.EncodeToString(h.Sum(nil))
		sums.Store(key, sum)
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	out, err := p.exec(ctx, name, nil, `[ ! -f "$1" ] || sha256sum < "$1" | cut -d' ' -f1`, sbxEngine)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(out)) == sum {
		return nil
	}
	_, err = p.exec(ctx, name, f, installScript, sbxEngine, sum.(string))
	return err
}

// Halt stops the machine of a bucket that is deleted, with whatever its agents
// left running in it.
func (p *SbxPlace) Halt(ctx context.Context, o Launch) error {
	name, err := machine(o)
	if o.State.Sandbox == "" || err != nil {
		return err
	}
	if st, err := p.status(ctx, name); err != nil || st != "running" {
		return err
	}
	_, err = p.run(ctx, nil, "stop", name)
	return err
}

// Remove deletes the machine and with it everything in it. Its rules and
// placeholders go with it.
func (p *SbxPlace) Remove(ctx context.Context, o Launch) error {
	name := o.State.Sandbox
	if name == "" {
		return nil // it never had one
	}
	if own := sandboxName(o.Files, o.Bucket.ID); name != own && !strings.HasPrefix(name, own+"-") {
		// The folder was moved, or state.json was edited. Deleting a machine
		// by a name from a file is not something to guess about.
		return fmt.Errorf("the virtual machine %s does not look like this bucket's; remove it yourself if it is: sbx rm %s", name, name)
	}
	st, err := p.status(ctx, name)
	if err != nil || st == "" {
		return err
	}
	if _, err := p.run(ctx, nil, "rm", "-f", name); err != nil {
		return err
	}
	log.Printf("bucket %s: its virtual machine %s is removed", o.Bucket.ID, name)
	return nil
}
