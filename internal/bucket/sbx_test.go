package bucket

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/settings"
)

// The test binary doubles as sbx: fakeSbx points SbxPlace.Bin at a script that
// runs it with this variable set to the folder of its state.
const fakeSbxEnv = "FRIDE_FAKE_SBX"

func TestMain(m *testing.M) {
	if dir := os.Getenv(fakeSbxEnv); dir != "" {
		os.Exit(playSbx(dir, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// sbxState is what the fake sbx knows, in a file.
type sbxState struct {
	Version  string
	Diagnose map[string]string
	Rules    []sbxRule
	Settings map[string]any
	MCP      []map[string]any
	Global   []string // services with a login for all sandboxes
	Boxes    map[string]*fakeBox
	Fail     string // a command that fails
	Next     int
}

type fakeBox struct {
	Status  string
	Create  []string
	Secrets map[string]fakeSecret
	Port    int
	Engine  string // the hash of the engine in it
}

type fakeSecret struct {
	Hosts   []string
	Command string
}

type fake struct {
	t   *testing.T
	dir string
	p   *SbxPlace
}

func fakeSbx(t *testing.T) *fake {
	t.Helper()
	f := &fake{t: t, dir: t.TempDir()}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(f.dir, "sbx")
	script := fmt.Sprintf("#!/bin/sh\n%s='%s' exec '%s' \"$@\"\n", fakeSbxEnv, f.dir, exe)
	engine := filepath.Join(f.dir, "engine")
	if err := errors.Join(os.WriteFile(bin, []byte(script), 0o755), os.WriteFile(engine, []byte("engine one"), 0o755)); err != nil {
		t.Fatal(err)
	}
	f.p = &SbxPlace{Bin: bin, Engine: func(context.Context, io.Writer) (string, error) { return engine, nil },
		Token: func(b, l string) string { return "/bin/token " + b + " " + l }}
	f.set(func(s *sbxState) {
		s.Version = "v0.50.0"
		s.Diagnose = map[string]string{"Daemon": "pass", "Authentication": "pass"}
		s.Rules = []sbxRule{{ID: "g1", Scope: "global", Type: "network", Decision: "deny", Status: "active", Resources: []string{"**"}, Editable: true}}
		s.Settings = map[string]any{"ssh.agentForwardingEnabled": false, "browser.enabled": false, "clipboard.imagePaste": false}
	})
	return f
}

func loadSbx(dir string) *sbxState {
	s := &sbxState{Boxes: map[string]*fakeBox{}}
	b, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	_ = json.Unmarshal(b, s)
	return s
}

func (s *sbxState) save(dir string) {
	b, _ := json.Marshal(s)
	_ = os.WriteFile(filepath.Join(dir, "state.json"), b, 0o600)
}

func (f *fake) state() *sbxState { return loadSbx(f.dir) }
func (f *fake) set(change func(*sbxState)) {
	s := f.state()
	change(s)
	s.save(f.dir)
}

// calls are the commands since the last time it was asked.
func (f *fake) calls() []string {
	b, _ := os.ReadFile(filepath.Join(f.dir, "calls"))
	_ = os.Remove(filepath.Join(f.dir, "calls"))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func flag(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func flags(args []string, name string) (out []string) {
	for i, a := range args[:max(0, len(args)-1)] {
		if a == name {
			out = append(out, args[i+1])
		}
	}
	return out
}

// playSbx is the fake. It is one process at a time but for the questions
// Check asks at once, which change nothing.
func playSbx(dir string, args []string) int {
	log, _ := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintln(log, strings.ReplaceAll(strings.Join(args, " "), "\n", "⏎"))
	log.Close()
	s := loadSbx(dir)
	defer func() { _ = recover() }()
	cmd := strings.Join(args[:min(2, len(args))], " ")
	if s.Fail != "" && strings.HasPrefix(strings.Join(args, " "), s.Fail) {
		fmt.Println("value-of-a-secret")
		fmt.Fprintln(os.Stderr, "Error: it did not work\n\n  try: sbx something")
		return 1
	}
	show := func(v any) int { _ = json.NewEncoder(os.Stdout).Encode(v); return 0 }
	box := func(name string) *fakeBox {
		if b := s.Boxes[name]; b != nil {
			return b
		}
		fmt.Fprintln(os.Stderr, "Error: no sandbox "+name)
		os.Exit(1)
		return nil
	}
	switch {
	case args[0] == "version":
		fmt.Println("sbx version " + s.Version + " abc")
	case args[0] == "diagnose":
		var c []map[string]string
		for n, st := range s.Diagnose {
			c = append(c, map[string]string{"name": n, "status": st})
		}
		return show(map[string]any{"checks": c})
	case cmd == "policy ls":
		return show(map[string]any{"rules": s.Rules})
	case cmd == "settings ls":
		rows := []map[string]any{}
		for k, v := range s.Settings {
			rows = append(rows, map[string]any{"key": k, "value": v})
		}
		return show(rows)
	case cmd == "mcp ls":
		return show(append([]map[string]any{}, s.MCP...))
	case args[0] == "ls":
		rows := []map[string]any{}
		for n, b := range s.Boxes {
			rows = append(rows, map[string]any{"name": n, "status": b.Status})
		}
		return show(rows)
	case args[0] == "create":
		s.Boxes[flag(args, "--name")] = &fakeBox{Status: "running", Create: args, Secrets: map[string]fakeSecret{}}
	case cmd == "secret ls":
		secrets, custom := []map[string]any{}, []map[string]any{}
		if b := s.Boxes[flag(args, "--sandbox")]; b != nil {
			for ph, c := range b.Secrets {
				custom = append(custom, map[string]any{"targets": c.Hosts, "placeholder": ph})
			}
		} else {
			for _, n := range s.Global {
				secrets = append(secrets, map[string]any{"name": n, "secret": "abc****"})
			}
		}
		return show(map[string]any{"secrets": secrets, "custom_secrets": custom})
	case cmd == "secret set-custom":
		box(flag(args, "--sandbox")).Secrets[flag(args, "--placeholder")] = fakeSecret{flags(args, "--host"), flag(args, "--command")}
	case cmd == "secret rm":
		delete(box(flag(args, "--sandbox")).Secrets, flag(args, "--placeholder"))
	case cmd == "policy allow":
		box(flag(args, "--sandbox"))
		for _, r := range strings.Split(args[len(args)-1], ",") {
			s.Next++
			s.Rules = append(s.Rules, sbxRule{ID: fmt.Sprint("r", s.Next), Scope: "sandbox:" + flag(args, "--sandbox"), Type: "network",
				Decision: "allow", Status: "active", Resources: []string{r}, Editable: true})
		}
	case cmd == "policy rm":
		s.Rules = slices.DeleteFunc(s.Rules, func(r sbxRule) bool {
			return r.ID == flag(args, "--id") && r.Scope == "sandbox:"+flag(args, "--sandbox")
		})
	case args[0] == "ports":
		b := box(args[1])
		if p := flag(args, "--publish"); p != "" {
			s.Next++
			b.Port = 40000 + s.Next
			break
		}
		if b.Port == 0 {
			return show([]any{})
		}
		return show([]map[string]any{{"host_ip": "127.0.0.1", "host_port": b.Port, "sandbox_port": EnginePort}})
	case args[0] == "rm":
		box(args[len(args)-1])
		delete(s.Boxes, args[len(args)-1])
	case args[0] == "exec":
		i := slices.Index(args, "sh")
		b, script, rest := box(args[i-1]), args[i+2], args[i+4:]
		b.Status = "running"
		switch {
		case script == startScript:
			s.save(dir)
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			_ = os.WriteFile(filepath.Join(dir, "hello"), []byte(line), 0o600)
			_ = os.WriteFile(filepath.Join(dir, "env"), []byte(strings.Join(os.Environ(), "\n")), 0o600)
			show(Greeting{Proto: Proto, Addr: "[::]:7788", Version: "dev"})
			_, _ = io.Copy(io.Discard, os.Stdin)
			return 0
		case script == installScript:
			h := sha256.New()
			_, _ = io.Copy(h, os.Stdin)
			b.Engine = hex.EncodeToString(h.Sum(nil))
			if b.Engine != rest[1] {
				return 1
			}
		default:
			fmt.Println(b.Engine)
		}
	default:
		fmt.Fprintln(os.Stderr, "Error: unknown command "+cmd)
		return 1
	}
	s.save(dir)
	return 0
}

func (f *fake) hello() (h Hello) {
	b, err := os.ReadFile(filepath.Join(f.dir, "hello"))
	if err == nil {
		err = json.Unmarshal(b, &h)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return h
}

func sbxBucket(id string) Bucket {
	return Bucket{ID: id, RunsIn: Sbx, Commit: Person{"Jane", "jane@example.com"}, MemoryMB: MinMemoryMB,
		Repos: []string{"https://git.example.com:8443/a/app"}, Network: []string{"*.example.org"},
		Git: Git{Identities: []Identity{
			{SignIn: SignInToken, GitIdentity: settings.GitIdentity{ID: "gh", Kind: settings.GitHub, Host: "github.com", Name: "Jane", Email: "jane@example.com"}},
			{SignIn: SignInToken, GitIdentity: settings.GitIdentity{ID: "gl", Kind: settings.GitLab, Host: "gitlab.example.com", Name: "Jane", Email: "jane@example.com"}}}}}
}

func manage(t *testing.T, f *fake, tokens map[string]string) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	m, err := Open(dir, map[string]Place{Sbx: f.p})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	m.Prepare = func(_ context.Context, _ Bucket, h *Hello) error { h.Tokens = tokens; return nil }
	return m, dir
}

// The whole life of a bucket in a sandbox: what it is made with, what the
// engine is told, what it may reach, and that it is found again.
func TestSandboxOfABucket(t *testing.T) {
	f := fakeSbx(t)
	const secret = "ghp_not-a-real-token"
	tokens := map[string]string{"gh": secret, "gl": ""}
	m, dir := manage(t, f, tokens)
	if err := m.Create(sbxBucket("work")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	t.Setenv("GH_TOKEN", "the-computers-own")
	e, err := m.Start(ctx, "work")
	if err != nil {
		t.Fatal(err)
	}
	calls := f.calls()
	name := sandboxName(m.Files("work"), "work")
	box := f.state().Boxes[name]
	if box == nil {
		t.Fatalf("no sandbox %s: %v", name, calls)
	}
	made := strings.Join(box.Create, " ")
	if made != "create --name "+name+" --memory 2048m -t "+DefaultTemplate+" --pull missing --skills off -p 7788 shell" {
		t.Errorf("made with %q", made)
	}
	if e.Dial != fmt.Sprintf("127.0.0.1:%d", box.Port) || !e.Walled {
		t.Errorf("reached at %s, walled %v; the port is %d", e.Dial, e.Walled, box.Port)
	}
	// The wall stands before anything inside runs.
	at := func(prefix string) int {
		return slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, prefix) })
	}
	if a, s, x := at("policy allow"), at("secret set-custom"), at("exec"); a < 0 || s < 0 || x < 0 || a > x || s > x {
		t.Errorf("rules at %d, logins at %d, first command inside at %d", a, s, x)
	}
	// A token is neither on a command line nor in the machine.
	if strings.Contains(strings.Join(calls, "\n"), secret) {
		t.Error("the token is on a command line")
	}
	h := f.hello()
	if h.Tokens["gh"] != placeholder(name, "gh") || h.Tokens["gl"] != "" || len(h.Tokens) != 2 {
		t.Errorf("the engine is told %v", h.Tokens)
	}
	if h.Listen != "0.0.0.0:7788" || h.Repos != sbxRepos || h.Workspaces != sbxWorkspaces {
		t.Errorf("the engine is told %+v", h)
	}
	if s := box.Secrets[h.Tokens["gh"]]; len(box.Secrets) != 1 || s.Command != "/bin/token work gh" || strings.Join(s.Hosts, " ") != "api.github.com github.com uploads.github.com" {
		t.Errorf("logins of the sandbox: %+v", box.Secrets)
	}
	if env, _ := os.ReadFile(filepath.Join(f.dir, "env")); strings.Contains(string(env), "the-computers-own") {
		t.Error("sbx sees the computer's own login")
	}

	allowed := func() (out []string) {
		for _, r := range f.state().Rules {
			if r.Scope == "sandbox:"+name {
				out = append(out, r.Resources...)
			}
		}
		slices.Sort(out)
		return out
	}
	rules := allowed()
	for _, want := range []string{"github.com:443", "gitlab.example.com:443", "git.example.com:8443", "*.example.org:443", "api.anthropic.com:443"} {
		if !slices.Contains(rules, want) {
			t.Errorf("%s is not reachable: %v", want, rules)
		}
	}

	// Settings that change while it runs reach the wall and the engine's
	// next hello, and what was taken out is closed.
	b, _ := m.Get("work")
	b.Network = nil
	if err := m.Save(b); err != nil {
		t.Fatal(err)
	}
	tokens["gh"] = ""
	h, err = m.Hello(ctx, "work")
	if err != nil || h.Tokens["gh"] != "" {
		t.Errorf("after the login was taken away: %v, %v", h.Tokens, err)
	}
	if got := allowed(); slices.Contains(got, "*.example.org:443") || len(got) != len(rules)-1 {
		t.Errorf("the rules are now %v", got)
	}
	if n := len(f.state().Boxes[name].Secrets); n != 0 {
		t.Errorf("%d logins are left", n)
	}

	// Asleep and awake again it is the same machine, with the engine it has.
	if err := m.Stop("work"); err != nil {
		t.Fatal(err)
	}
	f.calls()
	if _, err := m.Start(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	again := strings.Join(f.calls(), "\n")
	if strings.Contains(again, "create ") || strings.Contains(again, "mv -f") || strings.Contains(again, "policy allow") {
		t.Errorf("the second start does it all again:\n%s", again)
	}
	_ = m.Stop("work")

	// A machine that somebody removed is not quietly made anew: the work was
	// in it.
	f.set(func(s *sbxState) { delete(s.Boxes, name) })
	if _, err := m.Start(ctx, "work"); !errors.Is(err, ErrGone) {
		t.Errorf("without its machine: %v", err)
	}
	if len(f.state().Boxes) != 0 {
		t.Error("a new machine was made")
	}
	_ = dir
}

// Each thing that would make the sandbox no wall keeps buckets from starting,
// and says how to mend it.
func TestWhatTheWallNeeds(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*sbxState)
		want   string
	}{
		"all is well":         {func(*sbxState) {}, ""},
		"old":                 {func(s *sbxState) { s.Version = "v0.49.9" }, "too old"},
		"no version":          {func(s *sbxState) { s.Version = "next" }, "too old"},
		"not running":         {func(s *sbxState) { s.Diagnose["Daemon"] = "fail" }, "sbx daemon start"},
		"signed out":          {func(s *sbxState) { s.Diagnose["Authentication"] = "fail" }, "sbx login"},
		"unknown diagnosis":   {func(s *sbxState) { s.Diagnose = nil }, "does not understand"},
		"no rule for all":     {func(s *sbxState) { s.Rules = []sbxRule{} }, "deny-all"},
		"rules it can't read": {func(s *sbxState) { s.Rules = nil }, "does not understand"},
		"a rule for all allows": {func(s *sbxState) {
			s.Rules = append(s.Rules, sbxRule{Scope: "global", Type: "network", Decision: "allow", Status: "active", Resources: []string{"example.com:443"}})
		}, "sbx policy reset"},
		"ssh keys":        {func(s *sbxState) { s.Settings["ssh.agentForwardingEnabled"] = true }, "ssh.agentForwardingEnabled false"},
		"browser":         {func(s *sbxState) { s.Settings["browser.enabled"] = "yes" }, "browser.enabled false"},
		"unknown setting": {func(s *sbxState) { delete(s.Settings, "clipboard.imagePaste") }, "does not understand"},
		"mcp servers":     {func(s *sbxState) { s.MCP = []map[string]any{{"name": "x"}} }, "MCP"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := fakeSbx(t)
			f.set(c.change)
			err := f.p.Check(context.Background())
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("%v, want it to say %q", err, c.want)
			}
		})
	}
}

// sbx adds a login it holds for all sandboxes to this one's requests as well.
func TestLoginsForAllSandboxes(t *testing.T) {
	b := sbxBucket("work")
	rules, left, err := rulesFor(b, sbxSecrets{Services: []string{"anthropic"}}, nil)
	if err != nil || !slices.Contains(left, "api.anthropic.com") || slices.Contains(rules, "api.anthropic.com:443") {
		t.Errorf("a host the bucket did not ask for: left out %v, %v", left, err)
	}
	if _, _, err := rulesFor(b, sbxSecrets{Services: []string{"github"}}, nil); err == nil {
		t.Error("the bucket would act on GitHub with the login of all sandboxes")
	}
	if _, _, err := rulesFor(b, sbxSecrets{Custom: []sbxCustom{{Targets: []string{"*.example.com"}}}}, nil); err == nil {
		t.Error("the bucket would use a custom login of all sandboxes")
	}
	if _, _, err := rulesFor(b, sbxSecrets{Services: []string{"new-thing"}}, nil); err == nil {
		t.Error("a login for all sandboxes that FrIDE does not know goes unnoticed")
	}
}

// What went wrong is said without what sbx printed for its caller.
func TestSbxErrors(t *testing.T) {
	f := fakeSbx(t)
	f.set(func(s *sbxState) { s.Fail = "secret ls" })
	_, err := f.p.run(context.Background(), nil, "secret", "ls", "--json")
	if err == nil || err.Error() != "sbx secret ls: Error: it did not work" {
		t.Errorf("%v", err)
	}
}

// A start that fails in the middle leaves a machine that the next one takes,
// and a removal that takes only its own.
func TestStartsCutShortAndRemoval(t *testing.T) {
	f := fakeSbx(t)
	m, _ := manage(t, f, nil)
	if err := m.Create(sbxBucket("work")); err != nil {
		t.Fatal(err)
	}
	f.set(func(s *sbxState) { s.Fail = "policy allow" })
	ctx := context.Background()
	if _, err := m.Start(ctx, "work"); err == nil {
		t.Fatal("started without its rules")
	}
	if strings.Contains(strings.Join(f.calls(), "\n"), "serve --engine") {
		t.Error("the engine ran without its rules")
	}
	f.set(func(s *sbxState) { s.Fail = ""; s.Boxes["fride-bucket-other"] = &fakeBox{} })
	if _, err := m.Start(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.state().Boxes); n != 2 {
		t.Errorf("%d sandboxes", n)
	}
	if err := m.Stop("work"); err != nil {
		t.Fatal(err)
	}
	st := loadState(m.stateDir, "work")
	if err := f.p.Remove(ctx, Launch{Bucket: sbxBucket("work"), Files: m.Files("work"), State: &st}); err != nil {
		t.Fatal(err)
	}
	if s := f.state(); len(s.Boxes) != 1 || s.Boxes["fride-bucket-other"] == nil {
		t.Errorf("after the removal: %v", s.Boxes)
	}
	o := Launch{Bucket: sbxBucket("work"), Files: m.Files("work"), State: &State{Sandbox: "fride-bucket-other"}}
	if err := f.p.Remove(ctx, o); err == nil {
		t.Error("a sandbox that is not the bucket's was removed")
	}
}

// sbx's proxy knows this computer by many names, and none of them is a host a
// bucket can ask for.
func TestThisComputerIsNoHost(t *testing.T) {
	for _, h := range []string{"localhost", "a.localhost", "LOCALHOST:8080", "127.0.0.1", "127.1", "2130706433", "0x7f000001", "0", "0.0.0.0", "169.254.169.254",
		"host.docker.internal", "*.docker.internal", "*.internal", "*.localhost", "*.local", "gateway.docker.internal:3128"} {
		if r, err := NetworkRule(h); err == nil {
			t.Errorf("%s becomes the rule %s", h, r)
		}
	}
	for _, h := range []string{"git.corp.internal", "10.1.2.3", "nas.local:8443", "example.com"} {
		if _, err := NetworkRule(h); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
	own, _ := os.Hostname()
	b := sbxBucket("work")
	b.Network = []string{own}
	if _, err := NetworkRule(own); err != nil {
		t.Skipf("the computer's name %q is no host name", own)
	}
	if _, _, err := rulesFor(b, sbxSecrets{}, nil); err == nil {
		t.Errorf("%s is this computer and is let in", own)
	}
}

// The start is bounded, also when sbx hangs.
func TestSbxThatHangs(t *testing.T) {
	f := fakeSbx(t)
	if err := os.WriteFile(f.p.Bin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := f.p.Check(ctx); err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("%v after %s", err, time.Since(start))
	}
}
