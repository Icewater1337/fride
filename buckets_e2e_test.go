package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// front is one `fride serve` of a test, on a FrIDE folder that outlives it.
type front struct {
	t    *testing.T
	home string
	port int
	log  string
	cmd  *exec.Cmd
}

// serveFride starts bin on home. env replaces variables of this process.
func serveFride(t *testing.T, bin, home string, port int, env []string, args ...string) *front {
	t.Helper()
	f := &front{t: t, home: home, port: port, log: home + ".log"}
	f.cmd = exec.Command(bin, append([]string{"serve", "--port", fmt.Sprint(port)}, args...)...)
	// The keychain of whoever runs the test is not for it.
	f.cmd.Env = append(append(os.Environ(), "FRIDE_HOME="+home, "FRIDE_KEY_FILE="+home+".key"), env...)
	out, err := os.OpenFile(f.log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.cmd.Stdout, f.cmd.Stderr = out, out
	if err := f.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.stop(); out.Close() })
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if res, err := http.Get(f.url("/api/tasks")); err == nil {
			res.Body.Close()
			return f
		}
		if time.Now().After(end) {
			t.Fatalf("fride did not start%s", f.logs())
		}
	}
}

// stop ends it the way a service manager does.
func (f *front) stop() {
	if f.cmd.ProcessState != nil {
		return
	}
	_ = f.cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = f.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		_ = f.cmd.Process.Kill()
		<-done
		f.t.Errorf("fride did not stop when asked%s", f.logs())
	}
}

func (f *front) url(path string) string { return fmt.Sprintf("http://127.0.0.1:%d%s", f.port, path) }

func (f *front) logs() string {
	b, _ := os.ReadFile(f.log)
	out := "\n--- " + f.log + "\n" + string(b)
	engines, _ := filepath.Glob(filepath.Join(f.home, "buckets", "*", "engine.log"))
	for _, e := range engines {
		b, _ := os.ReadFile(e)
		out += "\n--- " + e + "\n" + string(b)
	}
	return out
}

// try does a JSON request and returns the status and the raw answer.
func (f *front) try(method, path string, in any) (int, []byte) {
	f.t.Helper()
	var body bytes.Buffer
	if in != nil {
		_ = json.NewEncoder(&body).Encode(in)
	}
	req, _ := http.NewRequest(method, f.url(path), &body)
	res, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		f.t.Fatalf("%s %s: %v%s", method, path, err, f.logs())
	}
	defer res.Body.Close()
	raw := new(bytes.Buffer)
	_, _ = raw.ReadFrom(res.Body)
	return res.StatusCode, raw.Bytes()
}

func (f *front) call(method, path string, in, out any) {
	f.t.Helper()
	code, raw := f.try(method, path, in)
	if code >= 300 {
		f.t.Fatalf("%s %s: %d %s%s", method, path, code, raw, f.logs())
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			f.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
}

// shell opens a shell tab of a task at an address, types a command and
// returns what the terminal showed until the command was done.
func (f *front) shell(at, slug, command string) string {
	f.t.Helper()
	base := "/api"
	if at != "" {
		base = "/api/node/" + at
	}
	var sess struct {
		ID string `json:"id"`
	}
	f.call("POST", base+"/tasks/"+slug+"/terminals", map[string]string{"kind": "shell"}, &sess)
	ctx, cancel := context.WithTimeout(f.t.Context(), 60*time.Second)
	defer cancel()
	seen := ""
	// A viewer that falls behind is cut off (term.publish) and connects again,
	// which starts with everything the terminal has shown.
	for try := 0; !strings.Contains(seen, "done-42"); try++ {
		ws, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/ws/term?node=%s&id=%s", f.port, at, sess.ID),
			&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {fmt.Sprintf("http://127.0.0.1:%d", f.port)}}})
		if err != nil {
			f.t.Fatalf("terminal of %s at %q: %v\n%q%s", slug, at, err, seen, f.logs())
		}
		ws.SetReadLimit(-1)
		if try == 0 {
			_ = wsjson.Write(ctx, ws, map[string]string{"type": "data", "data": command + "; echo done-$((40+2))\n"})
		}
		seen = ""
		for err == nil && !strings.Contains(seen, "done-42") {
			var msg []byte
			_, msg, err = ws.Read(ctx)
			seen += string(msg)
		}
		_ = ws.CloseNow()
	}
	return seen
}

// terminal is what a terminal shows until it shows want, or for 3 seconds.
func (f *front) terminal(at, id, want string) (seen string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 3*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/ws/term?node=%s&id=%s", f.port, at, id),
		&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {fmt.Sprintf("http://127.0.0.1:%d", f.port)}}})
	if err != nil {
		return ""
	}
	defer ws.CloseNow() //nolint:errcheck // only read
	ws.SetReadLimit(-1)
	for err == nil && !strings.Contains(seen, want) {
		var msg []byte
		_, msg, err = ws.Read(ctx)
		seen += string(msg)
	}
	return seen
}

type bucketState struct {
	ID    string `json:"id"`
	State string `json:"state"`
	Error string `json:"error"`
	Tasks int    `json:"tasks"`
	Info  struct {
		Repos []struct{ Name, State, Error string } `json:"repos"`
	} `json:"info"`
}

func (f *front) bucket(id string) bucketState {
	f.t.Helper()
	var b bucketState
	f.call("GET", "/api/buckets/"+id, nil, &b)
	return b
}

// awake waits until a bucket runs and its repositories are there.
func (f *front) awake(id string) {
	f.t.Helper()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		b := f.bucket(id)
		ready := b.State == "awake" && len(b.Info.Repos) > 0
		for _, r := range b.Info.Repos {
			ready = ready && r.State == "ready"
		}
		if ready {
			return
		}
		if time.Now().After(end) || b.State == "failed" {
			f.t.Fatalf("bucket %s: %+v%s", id, b, f.logs())
		}
	}
}

// gitOverHTTP serves repositories the way a plain web server does, which git
// can clone from.
func gitOverHTTP(t *testing.T, repos map[string]map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, files := range repos {
		src := filepath.Join(t.TempDir(), "src")
		gitRepo(t, src, files)
		bare := filepath.Join(root, name)
		for _, args := range [][]string{{"clone", "-q", "--bare", src, bare}, {"-C", bare, "update-server-info"}} {
			if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(root)))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Two buckets with a repository and a task of the same name as in "default"
// work side by side behind one server: what is done in one is seen in that
// one alone, commits are by the bucket's own person whatever the computer's
// git settings say, and nothing of the shell FrIDE was started from reaches
// them. The same in companion mode and in fleet mode.
func TestBucketsSideBySide(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary and starts several servers")
	}
	bin := buildFride(t)
	root := t.TempDir()
	git := gitOverHTTP(t, map[string]map[string]string{
		"private/app.git": {"who.txt": "the private app\n"},
		"work/app.git":    {"who.txt": "the work app\n"},
	})
	repos := filepath.Join(root, "repos")
	gitRepo(t, filepath.Join(repos, "app"), map[string]string{"who.txt": "the default app\n"})
	home := filepath.Join(root, "home")
	base := freeBase(t)
	profile := map[string]any{"local": map[string]any{"services": map[string]any{
		"app": map[string]any{"repo": "app", "run": "exec sleep 1000", "port": base}}}}
	writeJSONFile(t, filepath.Join(home, "config.json"), map[string]any{
		"version": 1, "workspaceRoot": filepath.Join(root, "ws"), "baseFolders": []string{repos}, "profiles": profile,
	})
	// The computer's own git settings, which are nobody's in a bucket.
	gitconfig := filepath.Join(root, "gitconfig")
	if err := os.WriteFile(gitconfig, []byte("[user]\n\tname = This Computer\n\temail = computer@example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A plain shell: the one of whoever runs the test has settings of its own.
	env := []string{"GIT_CONFIG_GLOBAL=" + gitconfig, "TOKEN_FROM_THE_SHELL=t0p-s3cret", "SHELL=/bin/sh"}
	port := freeBase(t, base)
	f := serveFride(t, bin, home, port, env)

	for _, id := range []string{"private", "work"} {
		f.call("POST", "/api/buckets", map[string]any{
			"id": id, "runs_in": "here", "repos": []string{git + "/" + id + "/app.git"},
			"commit": map[string]string{"name": "Jane at " + id, "email": id + "@example.com"},
		}, nil)
		f.call("POST", "/api/buckets/"+id+"/start", nil, nil)
		f.awake(id)
	}
	places := map[string]string{"": "default", "@private": "private", "@work": "work"}
	for at := range places {
		prefix := "/api"
		if at != "" {
			prefix = "/api/node/" + at
		}
		var created struct {
			Slug string `json:"slug"`
		}
		f.call("POST", prefix+"/tasks", map[string]any{"name": "Fix login", "repos": []map[string]string{{"name": "app"}}}, &created)
		if created.Slug != "fix-login" {
			t.Fatalf("at %q the task is %q", at, created.Slug)
		}
	}

	// One window: three tasks of one name, each with its address.
	board := func() map[string]map[string]any {
		var tasks []map[string]any
		f.call("GET", "/api/fleet/tasks", nil, &tasks)
		out := map[string]map[string]any{}
		for _, t := range tasks {
			out[t["bucket"].(string)] = t
		}
		return out
	}
	for at, id := range places {
		if e := board()[id]; e == nil || e["slug"] != "fix-login" || (at != "" && e["node"] != at) {
			t.Errorf("on the board, %s has %v", id, e)
		}
	}

	// Each has its own repository, its own person, and no secret of the shell.
	for at, id := range places {
		got := f.shell(at, "fix-login", "cat app/who.txt; cd app; echo "+id+" > mark.txt; git add -A; git commit -qm x; "+
			"git log -1 --format='by %an <%ae> / %cn <%ce>'; echo shell=$TOKEN_FROM_THE_SHELL.")
		want := []string{"the " + id + " app"}
		if at == "" {
			want = append(want, "by This Computer <computer@example.com>", "shell=t0p-s3cret.")
		} else {
			who := "Jane at " + id + " <" + id + "@example.com>"
			want = append(want, "by "+who+" / "+who, "shell=.")
		}
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("in %s the terminal does not show %q:\n%s", id, w, got)
			}
		}
	}
	// GET /git counts each task's own commit alone.
	for at, id := range places {
		dir := filepath.Join(root, "ws")
		if at != "" {
			dir = filepath.Join(home, "buckets", id, "workspaces")
		}
		b, err := os.ReadFile(filepath.Join(dir, "fix-login", "app", "mark.txt"))
		if err != nil || strings.TrimSpace(string(b)) != id {
			t.Errorf("the work of %s: %q, %v", id, b, err)
		}
	}

	// Their stacks share this computer's localhost, so they share the slots.
	slots := map[float64]string{}
	for at, id := range places {
		prefix := "/api/tasks"
		if at != "" {
			prefix = "/api/node/" + at + "/tasks"
			cfg := filepath.Join(home, "buckets", id, "home", "config.json")
			var c map[string]any
			b, _ := os.ReadFile(cfg)
			if err := json.Unmarshal(b, &c); err != nil {
				t.Fatal(err)
			}
			c["profiles"], c["defaultProfile"] = profile, "local"
			writeJSONFile(t, cfg, c)
			f.call("POST", "/api/node/"+at+"/config", nil, nil)
		}
		var st struct {
			K float64 `json:"k"`
		}
		f.call("POST", prefix+"/fix-login/stack/up", map[string]any{"force": true}, &st)
		if other, taken := slots[st.K]; taken || st.K == 0 {
			t.Errorf("%s got slot %v, which %s holds", id, st.K, other)
		}
		slots[st.K] = id
	}

	// The engine answers its front and nobody else.
	engineLog, _ := os.ReadFile(filepath.Join(home, "buckets", "work", "engine.log"))
	m := regexp.MustCompile(`engine of the bucket work, .* on (127\.0\.0\.1:\d+)`).FindSubmatch(engineLog)
	if m == nil {
		t.Fatalf("no address in the engine's log: %s", engineLog)
	}
	for name, h := range map[string]http.Header{"no key": {}, "wrong key": {"Authorization": {"Bearer 00"}}} {
		for _, host := range []string{"fride", string(m[1])} {
			req, _ := http.NewRequest("GET", "http://"+string(m[1])+"/api/tasks", nil)
			req.Host, req.Header = host, h
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusForbidden {
				t.Errorf("%s, Host %s: the engine answers %s", name, host, res.Status)
			}
		}
	}

	// Asleep, its tasks stay on the board, and reading does not wake it.
	f.call("POST", "/api/buckets/work/stop", nil, nil)
	if e := board()["work"]; e == nil || e["asleep"] != true || e["name"] != "Fix login" || e["stack"] != nil {
		t.Errorf("asleep, the board has %v", e)
	}
	if code, raw := f.try("GET", "/api/node/@work/tasks", nil); code != http.StatusConflict {
		t.Errorf("reading a bucket that sleeps: %d %s", code, raw)
	}
	if b := f.bucket("work"); b.State != "asleep" || b.Tasks != 1 {
		t.Errorf("asleep: %+v", b)
	}
	f.call("POST", "/api/buckets/work/start", nil, nil)
	f.call("GET", "/api/node/@work/tasks/fix-login", nil, nil)

	// A restart, into companion mode and then into a fleet: the buckets that
	// were awake come back by themselves, with their work.
	loop := filepath.Join(root, "net")
	for _, mode := range [][]string{{"--under-fridolin"}, {"--fleet", "--name", "alpha"}} {
		f.stop()
		f = serveFride(t, bin, home, port, append(env, "FRIDE_FLEET_LOOPBACK="+loop), mode...)
		f.awake("work")
		f.awake("private")
		for at, id := range places {
			if at == "" {
				continue
			}
			if got := f.shell(at, "fix-login", "git -C app log -1 --format=%ae"); !strings.Contains(got, id+"@example.com") {
				t.Errorf("%v: in %s the last commit is by %s", mode, id, got)
			}
		}
		if n := len(board()); n != 3 {
			t.Errorf("%v: the board has %d buckets", mode, n)
		}
	}
	for at := range places {
		prefix := "/api/tasks"
		if at != "" {
			prefix = "/api/node/" + at + "/tasks"
		}
		f.call("POST", prefix+"/fix-login/stack/down", nil, nil)
	}
}

// eventually waits for something that happens beside the requests.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited in vain for %s", what)
		}
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
