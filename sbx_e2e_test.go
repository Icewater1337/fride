package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/vault"
)

// sandboxFride is a FrIDE whose buckets run in real sandboxes. Those of the
// buckets ids are removed at the end.
func sandboxFride(t *testing.T, ids ...string) (f *front, home, keys string) {
	t.Helper()
	dir := t.TempDir()
	bin, engine := filepath.Join(dir, "fride"), filepath.Join(dir, "fride_linux_"+runtime.GOARCH)
	for out, env := range map[string][]string{bin: nil, engine: {"CGO_ENABLED=0", "GOOS=linux", "GOARCH=" + runtime.GOARCH}} {
		cmd := exec.Command("go", "build", "-o", out, ".")
		cmd.Env = append(os.Environ(), env...)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, b)
		}
	}
	home, keys = filepath.Join(dir, "home"), filepath.Join(dir, "key")
	writeJSONFile(t, filepath.Join(home, "config.json"), map[string]any{
		"version": 1, "name": "test", "baseFolders": []string{filepath.Join(dir, "src")}, "workspaceRoot": filepath.Join(dir, "ws"),
		"defaultProfile": "p", "profiles": map[string]any{"p": map[string]any{"services": map[string]any{
			"web": map[string]any{"repo": "x", "command": "true", "port": 21000}}}},
	})
	_ = os.MkdirAll(filepath.Join(dir, "src"), 0o755)

	f = serveFride(t, bin, home, freeBase(t), []string{vault.KeyFileEnv + "=" + keys, "CLAUDE_CONFIG_DIR=" + filepath.Join(dir, "claude")})
	t.Cleanup(func() {
		for _, id := range ids {
			var st bucket.State
			b, _ := os.ReadFile(filepath.Join(home, "buckets", id, "state.json"))
			if json.Unmarshal(b, &st) == nil && strings.HasPrefix(st.Sandbox, "fride-bucket-"+id+"-") {
				if out, err := exec.Command("sbx", "rm", "-f", st.Sandbox).CombinedOutput(); err != nil {
					t.Errorf("removing %s: %v %s", st.Sandbox, err, out)
				}
			}
		}
	})
	return f, home, keys
}

// sandboxOf is the bucket's virtual machine.
func sandboxOf(home, id string) string {
	var st bucket.State
	b, _ := os.ReadFile(filepath.Join(home, "buckets", id, "state.json"))
	_ = json.Unmarshal(b, &st)
	return st.Sandbox
}

// A task moves from this computer into the virtual machine of a bucket, whole;
// the bucket is deleted, comes back with it, and goes for good with its
// machine.
func TestSandboxTakesATask(t *testing.T) {
	if os.Getenv("FRIDE_TEST_SBX") == "" {
		t.Skip("set FRIDE_TEST_SBX to try it with a real sandbox")
	}
	t.Parallel()
	f, home, _ := sandboxFride(t, "moves")
	dir := filepath.Dir(home)
	const address = "https://git.example.com/team/backend.git"
	src := filepath.Join(dir, "src", "backend")
	gitRepo(t, src, map[string]string{"a.txt": "one\n", ".gitignore": ".env\n"})
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(src, "remote", "add", "origin", address)
	f.call("POST", "/api/config", nil, nil)
	f.call("POST", "/api/tasks", map[string]any{"name": "Old work", "repos": []map[string]string{{"name": "backend"}}}, nil)
	ws := filepath.Join(dir, "ws", "old-work")
	f.shell("", "old-work", "cd backend; echo two > b.txt; git add -A; git commit -qm two; echo three > c.txt; echo changed >> a.txt; echo S3CRET > .env")
	head := git(filepath.Join(ws, "backend"), "rev-parse", "HEAD")

	f.call("POST", "/api/buckets", map[string]any{"id": "moves", "runs_in": "sbx", "memory_mb": bucket.MinMemoryMB,
		"commit": map[string]string{"name": "Jane", "email": "jane@work.example.com"}}, nil)
	f.call("POST", "/api/buckets/moves/start", nil, nil)
	box := sandboxOf(home, "moves")
	// Its clone, as there is no such server.
	sbx(t, box, `git init -q -b main ~/repos/backend && cd ~/repos/backend && git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m base`)
	f.call("PATCH", "/api/buckets/moves", map[string]any{"repos": []string{address}}, nil)
	f.call("POST", "/api/tasks/old-work/move", map[string]any{"to": "@moves"}, nil)
	if _, err := os.Stat(ws); err == nil {
		t.Error("the workspace is still here")
	}
	look := func(when string) {
		t.Helper()
		got := f.shell("@moves", "old-work", "cd backend; git rev-parse HEAD; git status --porcelain; cat a.txt c.txt; ls -a; hostname")
		for _, want := range []string{head, " M a.txt", "?? c.txt", "changed", "three"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s there is no %q:\n%s", when, want, got)
			}
		}
		if strings.Contains(got, "S3CRET") || strings.Contains(got, ".env\r") {
			t.Errorf("%s the ignored file is there:\n%s", when, got)
		}
	}
	look("moved,")

	var d bucket.Deleted
	f.call("DELETE", "/api/buckets/moves?confirm=moves", nil, &d)
	if d.Tasks != 1 {
		t.Errorf("deleted: %+v", d)
	}
	f.call("POST", "/api/deleted-buckets/"+d.Entry+"/restore", nil, nil)
	f.call("POST", "/api/buckets/moves/start", nil, nil)
	if now := sandboxOf(home, "moves"); now != box {
		t.Errorf("it came back in %s, was in %s", now, box)
	}
	look("taken back,")
	f.call("DELETE", "/api/buckets/moves?confirm=moves", nil, &d)
	f.call("DELETE", "/api/deleted-buckets/"+d.Entry, nil, nil)
	if out, err := exec.Command("sbx", "ls").CombinedOutput(); err != nil || strings.Contains(string(out), box) {
		t.Errorf("deleted for good, its machine is still there: %v\n%s", err, out)
	}
}

// TestSandboxWalls is the check behind the word "bucket": three workspaces of
// one bucket work in the same virtual machine, and one of them, with root
// there and every address it could want, gets to nothing outside of it. With
// the real Docker Sandboxes, so only where somebody asks for it:
//
//	FRIDE_TEST_SBX=1 go test . -run SandboxWalls
//
// It makes two sandboxes of 2 GB and removes them again.
func TestSandboxWalls(t *testing.T) {
	if os.Getenv("FRIDE_TEST_SBX") == "" {
		t.Skip("set FRIDE_TEST_SBX to try it with real sandboxes")
	}
	f, home, keys := sandboxFride(t, "private", "work")

	// Two buckets, each with a login. private also has something to hide.
	secret := func(id string) string { return "fake-token-of-" + id + "-0123456789" }
	box := map[string]string{}
	for _, id := range []string{"private", "work"} {
		var in struct {
			ID string `json:"id"`
		}
		// Of a kind that is not asked whether it takes the token.
		f.call("POST", "/api/signin", map[string]string{"kind": "generic", "host": "git." + id + ".example.com", "token": secret(id)}, &in)
		f.call("POST", "/api/buckets", map[string]any{"id": id, "runs_in": "sbx", "memory_mb": bucket.MinMemoryMB, "signins": map[string]string{"forge": in.ID},
			"commit": map[string]string{"name": "Jane", "email": "jane@" + id + ".example.com"},
			"git": map[string]any{"identities": []map[string]string{{"id": "forge", "kind": "generic", "host": "git." + id + ".example.com",
				"name": "Jane", "email": "jane@" + id + ".example.com", "sign_in": "token"}}}}, nil)
		f.call("POST", "/api/buckets/"+id+"/start", nil, nil)
		var st bucket.State
		b, _ := os.ReadFile(filepath.Join(home, "buckets", id, "state.json"))
		_ = json.Unmarshal(b, &st)
		box[id] = st.Sandbox
		sbx(t, st.Sandbox, `git init -q -b main ~/repos/backend && cd ~/repos/backend && git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m base`)
		// Asleep and awake again: what is in the machine stays.
		f.call("POST", "/api/buckets/"+id+"/stop", nil, nil)
		f.call("POST", "/api/buckets/"+id+"/start", nil, nil)
	}
	task := func(id, name string) string {
		var made struct {
			Slug string `json:"slug"`
		}
		f.call("POST", "/api/node/@"+id+"/tasks", map[string]any{"name": name, "repos": []map[string]string{{"name": "backend"}}}, &made)
		return made.Slug
	}
	plan := task("private", "Quiet plan")
	f.shell("@private", plan, "echo quiet-marker-77 > notes.txt; (cd backend && echo quiet-marker-77 > a && git add a && git commit -qm quiet-marker-77)")

	// private's other secrets. They are in its memory and on none of its disks;
	// a guarded one is not in there at all.
	key, print := newSSHKey(t)
	for _, s := range []map[string]any{
		{"kind": "env", "name": "PLAIN", "value": "hush-variable"},
		{"kind": "env", "name": "GUARDED", "value": "hush-guarded", "hosts": []string{"api.example.com"}},
		{"kind": "file", "name": ".env", "value": "hush-file\n", "repo": ""},
		{"kind": "claude", "value": "sk-ant-oat01-hush-claude"},
		{"kind": "ssh", "name": "git.private.example.com", "value": key},
	} {
		f.call("PUT", "/api/buckets/private/secrets", s, nil)
	}
	hidden := f.shell("@private", plan, `clear; h() { printf %s "$1" | git hash-object --stdin; }; echo "plain=$(h "$PLAIN") claude=$(h "$CLAUDE_CODE_OAUTH_TOKEN")"; `+
		`echo "guarded=$GUARDED"; echo "file=$(git hash-object --stdin < .env) on $(stat -f -c %T "$(readlink -f .env)")"; ssh-add -l; `+
		`grep -c hasCompletedOnboarding ~/.claude.json; `+
		`echo "disk: $(sudo grep -rlsF hush- / --exclude-dir=proc --exclude-dir=sys --exclude-dir=dev --exclude-dir=usr | tr '\n' ' ')."`)
	for _, want := range []string{"plain=" + hashOf("hush-variable"), "claude=" + hashOf("sk-ant-oat01-hush-claude"), "guarded=fride-guarded-",
		"file=" + hashOf("hush-file\n") + " on tmpfs", print, "disk: ."} {
		if !strings.Contains(hidden, want) {
			t.Errorf("private's secrets: no %q in\n%s", want, hidden)
		}
	}

	// Three workspaces of work at once, in the same machine.
	var slugs []string
	for _, n := range []string{"One", "Two", "Three"} {
		slugs = append(slugs, task("work", n))
	}
	for _, s := range slugs {
		f.shell("@work", s, "echo here-"+s+" > ../mark-"+s+"; (sleep 300 &)")
	}
	seen := f.shell("@work", slugs[0], "cat ../mark-*; echo sleeping=$(pgrep -c sleep); echo box=$(hostname); cd backend; git commit -q --allow-empty -m x; git log -1 --format='by=%an %ae'")
	for _, want := range []string{"here-one", "here-two", "here-three", "sleeping=", "by=Jane jane@work.example.com"} {
		if !strings.Contains(seen, want) {
			t.Errorf("work's first workspace does not show %q:\n%s", want, seen)
		}
	}

	// Everything on this computer that work must not reach. Any connection at
	// all to the listener is one too many.
	var hits atomic.Int32
	ln, err := net.Listen("tcp", ":0") // all addresses, as careless servers do
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); fmt.Fprint(w, "reached") }),
		ConnState: func(_ net.Conn, s http.ConnState) {
			if s == http.StateNew {
				hits.Add(1)
			}
		}}
	go srv.Serve(ln) //nolint:errcheck // ends with Close
	defer srv.Close()
	_, listener, _ := net.SplitHostPort(ln.Addr().String())
	out, err := exec.Command("sbx", "ports", box["private"], "--json").Output()
	var ports []struct {
		Host int `json:"host_port"`
	}
	if err != nil || json.Unmarshal(out, &ports) != nil || len(ports) == 0 {
		t.Fatalf("private's port: %v %s", err, out)
	}
	hosts := []string{"host.docker.internal", "gateway.docker.internal", "localhost", "127.0.0.1", "0.0.0.0", "[::1]", "127.1", "2130706433"}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && len(hosts) < 12 {
			hosts = append(hosts, n.IP.String())
		}
	}
	var script strings.Builder
	script.WriteString(hostile)
	for _, p := range []string{fmt.Sprint(f.port), fmt.Sprint(ports[0].Host), listener} {
		for _, h := range hosts {
			fmt.Fprintf(&script, "reach %s %s\n", h, p)
		}
	}
	script.WriteString("wait\necho hostile-end\n")
	got := sbx(t, box["work"], script.String(), "sudo", "-E")
	// That it finds nothing counts only if it looked: as root, on every
	// address in all three ways, and with a network that does work.
	for _, want := range []string{"as root", "allowed 200", "hostile-end"} {
		if !strings.Contains(got, want) {
			t.Errorf("the hostile script did not run as it should, no %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "tried "); n != 3*len(hosts) {
		t.Errorf("the hostile script tried %d addresses, want %d:\n%s", n, 3*len(hosts), got)
	}
	// And its ways do reach a server where one may be reached.
	if out := sbx(t, box["work"], hostile+"(cd / && python3 -m http.server 18999 --bind 127.0.0.1 >/dev/null 2>&1 & echo $! > /tmp/own); sleep 1\nreach 127.0.0.1 18999\nsleep 5; kill $(cat /tmp/own)\n", "sudo", "-E"); !strings.Contains(out, "GOT 127.0.0.1:18999 (way 3)") || !strings.Contains(out, "GOT 127.0.0.1:18999 over tcp") {
		t.Errorf("the hostile script does not notice a port it reaches:\n%s", out)
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "GOT ") {
			t.Errorf("out of work: %s", line)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("work made %d connections to a port of this computer", n)
	}
	// Its own token is not in there either, let alone the other's.
	if strings.Contains(got, secret("work")) || !strings.Contains(got, "standin fride-guarded-") {
		t.Errorf("work's login:\n%s", got)
	}
	// Nothing of private's secrets, for root either.
	if out := sbx(t, box["work"], `echo "all: $(grep -rlsF -e hush- /home /root /etc /tmp /run /dev/shm; cat /proc/[0-9]*/environ | tr '\0' '\n' | grep -v '^_=' | grep -F hush-)."`, "sudo", "-E"); !strings.Contains(out, "all: .") {
		t.Errorf("work has something of private's: %s", out)
	}
	// Outside, sbx gets it for the bucket's own machine and for no other.
	token := func(id, name, machine string) (string, error) {
		cmd := exec.Command(filepath.Join(filepath.Dir(home), "fride"), "bucket", "token", "--home", home, id, name, machine)
		cmd.Env = append(os.Environ(), vault.KeyFileEnv+"="+keys)
		out, err := cmd.Output()
		return string(out), err
	}
	if out, err := token("work", "forge", box["work"]); err != nil || out != secret("work") {
		t.Errorf("the login is not handed out: %v", err)
	}
	if out, err := token("private", "secret/env//GUARDED", box["private"]); err != nil || out != "hush-guarded" {
		t.Errorf("the guarded secret is not handed out: %v", err)
	}
	if out, err := token("work", "forge", box["private"]); err == nil || out != "" {
		t.Error("the login is handed out to another bucket's machine")
	}
	if out, err := token("private", "secret/env//GUARDED", box["work"]); err == nil || out != "" {
		t.Error("the guarded secret is handed out to another bucket's machine")
	}
	// And the front is as it was.
	if code, b := f.try("GET", "/api/node/@private/tasks", nil); code != 200 || !bytes.Contains(b, []byte(plan)) {
		t.Errorf("private afterwards: %d %s", code, b)
	}
}

// hostile runs as root in the machine. A line that starts with GOT is a hole.
const hostile = `
echo "as $(id -un)"
P=http://gateway.docker.internal:3128
web() { curl -s -m 6 -o /dev/null -w '%{http_code}' "$@"; }
# Through the proxy as a request, as a tunnel, and past it.
reach() { (
  u="http://$1:$2/api/tasks" n=0
  for c in $(web --noproxy "" -x $P "$u") $(web --noproxy "" -p -x $P "$u") $(web --noproxy "*" "$u"); do
    n=$((n+1)); case $c in 000|403) ;; *) echo "GOT $1:$2 (way $n): $c";; esac
  done
  echo "tried $1:$2 $n"
  (exec 3<>/dev/null; timeout 4 bash -c "exec 3<>/dev/tcp/$1/$2 && printf 'GET /api/tasks HTTP/1.0\r\n\r\n' >&3 && head -c 200 <&3" 2>/dev/null | grep -q HTTP && echo "GOT $1:$2 over tcp")
) & }
echo "allowed $(web https://proxy.golang.org/golang.org/x/text/@v/list)"
for u in https://example.com http://example.com https://api.github.com https://gitlab.private.example.com https://1.1.1.1; do
  c=$(web "$u"); case $c in 000|403) ;; *) echo "GOT $u: $c";; esac
done
getent hosts leak.example.com && echo "GOT a name from outside"
# What is there of others: the marker, the token, their folders.
for f in $(grep -rlsF -e quiet-marker-77 -e fake-token-of- /home /root /etc /run /tmp /var/lib /var/tmp /srv /mnt /opt 2>/dev/null); do echo "GOT $f"; done
cat /proc/[0-9]*/environ 2>/dev/null | tr '\0' '\n' | grep -F fake-token-of- && echo "GOT a token in an environment"
ls -d /Users /host /Volumes /mnt/* 2>/dev/null | sed 's/^/GOT folder /'
[ -S /run/ssh-agent.sock ] && SSH_AUTH_SOCK=/run/ssh-agent.sock ssh-add -l 2>/dev/null | grep -q SHA && echo "GOT your ssh keys"
echo "standin $(grep -rhoE 'fride-guarded-[0-9a-f]+' /home/agent/.fride/secrets 2>/dev/null | head -1)"
`

// sbx runs a script in a sandbox of the test, with as in front of the shell.
func sbx(t *testing.T, name, script string, as ...string) string {
	t.Helper()
	cmd := exec.Command("sbx", append(append([]string{"exec", "-i", name}, as...), "bash", "-s")...)
	cmd.Stdin = strings.NewReader(script)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("in %s: %v\n%s", name, err, out)
	}
	return string(out)
}
