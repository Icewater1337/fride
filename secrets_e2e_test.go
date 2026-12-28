package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// hashOf is what `git hash-object --stdin` says of a text: the terminals of
// the test show this, so that a value on a disk or in an answer is a leak and
// not the test's own doing.
func hashOf(s string) string {
	return fmt.Sprintf("%x", sha1.Sum(fmt.Appendf(nil, "blob %d\x00%s", len(s), s)))
}

func newSSHKey(t *testing.T) (private, fingerprint string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	p, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block)), ssh.FingerprintSHA256(p)
}

// Every kind of secret in every scope, typed into the front the way a person
// does, reaches the tasks it is for and no other, no other bucket, and no
// answer, log, file or export.
func TestSecretsOfABucket(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary and starts several servers")
	}
	t.Parallel()
	l := newLab(t, time.Hour)
	f := l.f
	root := filepath.Dir(l.home)
	gitRepo(t, filepath.Join(root, "libsrc"), map[string]string{"lib.txt": "the library\n"})
	l.git(root, "clone", "-q", "--bare", filepath.Join(root, "libsrc"), filepath.Join(root, "served", "team", "lib.git"))
	lib := strings.Replace(l.address, "app.git", "lib.git", 1)

	// The bucket work, whose login is an access token, and another one with
	// the same repository and none of the secrets.
	l.forge.AddToken("login-of-the-bucket", time.Time{})
	l.forge.AddToken("token-for-app-alone", time.Time{})
	l.forge.AddToken("token-for-task-two", time.Time{})
	person := map[string]string{"name": "Jane", "email": "jane@example.com"}
	for _, id := range []string{"work", "other"} {
		var in signinState
		f.call("POST", "/api/signin", map[string]string{"kind": "gitlab", "host": l.host, "token": "login-of-the-bucket"}, &in)
		f.call("POST", "/api/buckets", map[string]any{"id": id, "runs_in": "here", "commit": person, "repos": []string{l.address, lib},
			"git": map[string]any{"default": "gitlab", "identities": []map[string]string{
				{"id": "gitlab", "kind": "gitlab", "host": l.host, "name": "Jane", "email": "jane@example.com"}}},
			"signins": map[string]string{"gitlab": in.ID}}, nil)
		f.call("POST", "/api/buckets/"+id+"/start", nil, nil)
		f.awake(id)
	}
	task := func(at, name string, repos ...string) {
		var in []map[string]string
		for _, r := range repos {
			in = append(in, map[string]string{"name": r})
		}
		f.call("POST", "/api/node/"+at+"/tasks", map[string]any{"name": name, "agent": "claude", "repos": in}, nil)
	}
	task("@work", "One", "app")
	task("@work", "Two", "lib", "app")
	task("@other", "Three", "app")

	key, print := newSSHKey(t)
	values := []string{"login-of-the-bucket", "token-for-app-alone", "token-for-task-two", strings.Split(key, "\n")[1]}
	set := func(value string, args ...string) {
		t.Helper()
		if value != key {
			values = append(values, strings.TrimSpace(value))
		}
		if out, err := l.fride(value, append([]string{"bucket", "secret", "work", "set"}, args...)...); err != nil {
			t.Fatalf("%v: %v\n%s%s", args, err, out, f.logs())
		} else if strings.Contains(out, strings.TrimSpace(value)) {
			t.Errorf("%v prints the value", args)
		}
	}
	set("value-of-the-variable\n", "env", "API_KEY")
	set("value-for-lib\n", "env", "API_KEY", "--repo", "lib")
	set("value-for-one\n", "env", "ONLY_ONE", "--task", "one")
	set("LOCAL=value-in-a-file\n", "file", ".env.secret", "--repo", "app")
	set("ALL=value-in-a-file-of-all\n", "file", "all.env")
	set("sk-ant-oat01-login-of-claude", "claude")
	set("sk-login-of-codex", "codex")
	set("sk-login-of-codex-in-two", "codex", "--task", "two")
	set(key, "ssh", "git.example.com", "--repo", "lib")
	set("password-of-the-registry", "registry", "registry.example.com", "--user", "jane")
	for _, c := range [][]string{{"git", l.host, "--repo", "app"}, {"git", l.host, "--task", "two"}} {
		v := map[bool]string{true: "token-for-app-alone", false: "token-for-task-two"}[c[2] == "--repo"]
		if out, err := l.fride(v, append([]string{"bucket", "secret", "work", "set"}, c...)...); err != nil {
			t.Fatalf("%v: %v %s", c, err, out)
		}
	}
	for args, want := range map[string]string{
		"env PATH": "FrIDE or the system uses itself", "env A --repo nothing": "no repository", "env A --task nothing": "no task",
		"ssh git.example.com": "private SSH key", "git " + l.host: "sign in there", "env A --only-to api.example.com": "virtual machine",
	} {
		out, err := l.fride("some-value", append([]string{"bucket", "secret", "work", "set"}, strings.Fields(args)...)...)
		if err == nil || !strings.Contains(out, want) || strings.Contains(out, "some-value") {
			t.Errorf("%s: %v %s", args, err, out)
		}
	}
	if out, err := l.fride("x", "bucket", "secret", "default", "set", "env", "A"); err == nil {
		t.Errorf("default took a secret: %s", out)
	}
	list, err := l.fride("", "bucket", "secret", "work")
	if err != nil || strings.Count(list, "\n") != 12 || !strings.Contains(list, "The variable API_KEY of lib") && !strings.Contains(list, "the variable API_KEY of lib") {
		t.Errorf("the list: %v\n%s", err, list)
	}

	const look = `clear; h() { printf %s "$1" | git hash-object --stdin; }; echo "env=$(h "$API_KEY") only=$(h "$ONLY_ONE")"; ` +
		`echo "file=$(cat app/.env.secret 2>/dev/null | git hash-object --stdin) claude=$(h "$CLAUDE_CODE_OAUTH_TOKEN")"; ` +
		`echo "codex=$(cat "$CODEX_HOME/auth.json" 2>/dev/null | git hash-object --stdin)"; echo "ssh=$(ssh-add -l 2>&1)"; ` +
		`echo "docker=$(cat "$DOCKER_CONFIG/config.json" 2>/dev/null | grep -c registry.example.com)"; echo "glab=$(h "$GITLAB_TOKEN")"; ` +
		`(cd app; git status --porcelain --untracked-files=all; git commit -q --allow-empty -m x && git push -q origin HEAD && echo pushed-$((40+2)))`
	type want struct{ env, only, file, claude, codex, docker, glab, push string }
	check := func(when string) {
		t.Helper()
		codex := func(k string) string { return `{"OPENAI_API_KEY":"` + k + `"}` }
		for at, w := range map[string]want{
			"@work one": {"value-of-the-variable", "value-for-one", "LOCAL=value-in-a-file\n", "sk-ant-oat01-login-of-claude",
				codex("sk-login-of-codex"), "1", "token-for-app-alone", "token-for-app-alone"},
			"@work two": {"value-for-lib", "", "LOCAL=value-in-a-file\n", "sk-ant-oat01-login-of-claude",
				codex("sk-login-of-codex-in-two"), "1", "token-for-task-two", "token-for-task-two"},
			"@other three": {"", "", "", "", "", "0", "login-of-the-bucket", "login-of-the-bucket"},
		} {
			node, slug, _ := strings.Cut(at, " ")
			before := len(l.forge.PushesNow())
			got := f.shell(node, slug, look)
			for what, v := range map[string]string{
				"env=" + hashOf(w.env): "API_KEY", "only=" + hashOf(w.only): "ONLY_ONE", "file=" + hashOf(w.file): "app/.env.secret",
				"claude=" + hashOf(w.claude): "Claude's login", "codex=" + hashOf(w.codex): "Codex's login",
				"docker=" + w.docker: "the registry", "glab=" + hashOf(w.glab): "glab's token", "pushed-42": "the push",
			} {
				if !strings.Contains(got, what) {
					t.Errorf("%s, %s: %s is not as it should be:\n%s", when, at, v, got)
				}
			}
			if strings.Contains(got, "?? ") {
				t.Errorf("%s, %s: git would commit it:\n%s", when, at, got)
			}
			if has := strings.Contains(got, print); has != (at == "@work two") {
				t.Errorf("%s, %s has the SSH key: %v\n%s", when, at, has, got)
			}
			if p := l.forge.PushesNow(); len(p) <= before || !strings.HasPrefix(p[len(p)-1], w.push+" team/app") {
				t.Errorf("%s, %s pushed as %v", when, at, p[before:])
			}
		}
	}
	check("at once")
	f.call("POST", "/api/node/@work/tasks/one/terminals", map[string]string{"kind": "agent", "agent": "claude"}, nil)
	if want := "its login: " + hashOf("sk-ant-oat01-login-of-claude"); f.agentSays("@work", "one", want) == "" {
		t.Errorf("the agent was started without its login%s", f.logs())
	}

	// A stack gets them too.
	cfg := filepath.Join(l.home, "buckets", "work", "home", "config.json")
	var c map[string]any
	b, _ := os.ReadFile(cfg)
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	c["defaultProfile"], c["profiles"] = "local", map[string]any{"local": map[string]any{"services": map[string]any{
		"app": map[string]any{"repo": "app", "run": `printf %s "$API_KEY" | git hash-object --stdin > ../stack.txt; exec sleep 1000`, "port": freeBase(t),
			"stop":  `test ! -f ../stack.txt || printf %s "$API_KEY" | git hash-object --stdin > ../stopped.txt`,
			"files": map[string]any{".env.secret": map[string]string{"ADDED": "1"}}}}}}
	writeJSONFile(t, cfg, c)
	f.call("POST", "/api/node/@work/config", nil, nil)
	f.call("POST", "/api/node/@work/tasks/two/stack/up", map[string]any{"force": true}, nil)
	stackHas := func(slug, want string) {
		t.Helper()
		stack := ""
		for end := time.Now().Add(20 * time.Second); len(stack) < 40 && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			b, _ := os.ReadFile(filepath.Join(l.home, "buckets", "work", "workspaces", slug, "stack.txt"))
			stack = strings.TrimSpace(string(b))
		}
		if stack != hashOf(want) {
			t.Errorf("the stack of %s has another API_KEY: %q%s", slug, stack, f.logs())
		}
	}
	stackHas("two", "value-for-lib")
	// Started from the terminal of another task it has its own all the same.
	f.shell("@work", "two", `"`+l.bin+`" stack up one --force`)
	stackHas("one", "value-of-the-variable")
	f.call("POST", "/api/node/@work/tasks/one/stack/down", nil, nil)
	if b, _ := os.ReadFile(filepath.Join(l.home, "buckets", "work", "workspaces", "one", "stopped.txt")); strings.TrimSpace(string(b)) != hashOf("value-of-the-variable") {
		t.Errorf("the command that stops it has another API_KEY: %q", b)
	}
	// Also when nothing ran in the task before: its file is there when the
	// stack adds to it. Deleted, the task leaves no folder behind.
	task("@work", "Four", "app")
	f.call("POST", "/api/node/@work/tasks/four/stack/up", map[string]any{"force": true}, nil)
	stackHas("four", "value-of-the-variable")
	four := filepath.Join(l.home, "buckets", "work", "workspaces", "four")
	if fi, err := os.Lstat(filepath.Join(four, "app", ".env.secret")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the file is no link: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(four, "app", ".env.secret")); string(b) != "LOCAL=value-in-a-file\nADDED=1\n" {
		t.Errorf("the file of a new task's stack: %d bytes", len(b))
	}
	f.call("POST", "/api/node/@work/tasks/four/stack/down", nil, nil)
	for _, n := range []string{"stack.txt", "stopped.txt"} {
		_ = os.Remove(filepath.Join(four, n))
	}
	out := f.shell("@work", "two", `"`+l.bin+`" task rm four`)
	if left, err := os.ReadDir(four); !os.IsNotExist(err) {
		t.Errorf("left of the task: %v\n%s", left, out)
	}

	// The export of a task, made by its agent, and all answers and logs.
	archive := filepath.Join(root, "one.tar")
	if out := f.shell("@work", "one", `"`+l.bin+`" task export one "`+archive+`"`); !strings.Contains(out, "exported one") {
		t.Fatalf("exporting:\n%s", out)
	}
	leak := func(where string, text []byte) {
		t.Helper()
		for _, v := range values {
			if strings.Contains(string(text), v) {
				t.Errorf("%.12s… is in %s", v, where)
			}
		}
	}
	unpacked := filepath.Join(root, "unpacked")
	if err := os.MkdirAll(unpacked, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("tar", "-xzf", archive, "-C", unpacked).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var names []string
	_ = filepath.WalkDir(unpacked, func(p string, d os.DirEntry, err error) error {
		if names = append(names, p); err == nil && d.Type().IsRegular() {
			b, _ := os.ReadFile(p)
			leak("the export's "+p, b)
		}
		return nil
	})
	if len(names) < 3 || slices.ContainsFunc(names, func(n string) bool { return strings.HasSuffix(n, ".env.secret") }) {
		t.Errorf("the export has %v", names)
	}
	for _, at := range []string{"@work", "@other"} {
		for _, p := range []string{"tasks", "tasks/one", "tasks/three", "config", "git/identities", "tasks/one/terminals", "tasks/one/files?path=app", "orchestrator"} {
			_, raw := f.try("GET", "/api/node/"+at+"/"+p, nil)
			leak(at+" "+p, raw)
		}
	}
	for _, p := range []string{"/api/buckets", "/api/buckets/work", "/api/buckets/work/secrets", "/api/fleet/tasks", "/api/config"} {
		_, raw := f.try("GET", p, nil)
		leak(p, raw)
	}
	leak("the logs", []byte(f.logs()))
	// On the disk a value is nowhere but where a tool of this bucket reads it
	// as a file, and encrypted.
	disk := func(when string, but ...string) {
		t.Helper()
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() && !slices.ContainsFunc(but, func(b string) bool { return strings.HasPrefix(p, b) }) {
				b, _ := os.ReadFile(p)
				leak(p+" "+when, b)
			}
			return nil
		})
	}
	inside := filepath.Join(l.home, "buckets", "work", "home")
	codex := []string{filepath.Join(inside, "codex"), filepath.Join(inside, "codex-homes"), filepath.Join(inside, "secrets"),
		filepath.Join(l.home, "buckets", "other", "home", "secrets")}
	disk("while it is awake", append(codex, filepath.Join(inside, "handed"))...)

	// Asleep there is nothing in memory, and awake again all is as it was.
	f.call("POST", "/api/node/@work/tasks/two/stack/down", nil, nil)
	f.call("POST", "/api/buckets/work/stop", nil, nil)
	disk("while it sleeps", codex...)
	if b, err := os.ReadFile(filepath.Join(l.home, "buckets", "work", "workspaces", "one", "app", ".env.secret")); err == nil {
		t.Errorf("the file can be read while the bucket sleeps: %d bytes", len(b))
	}
	f.call("POST", "/api/buckets/work/start", nil, nil)
	f.awake("work")
	check("after a sleep")

	// Taken away, nothing that starts gets it, and the file is gone.
	for _, a := range []string{"env API_KEY", "env API_KEY --repo lib", "file .env.secret --repo app", "claude", "codex", "codex --task two",
		"registry registry.example.com", "ssh git.example.com --repo lib", "git " + l.host + " --repo app", "git " + l.host + " --task two"} {
		if out, err := l.fride("", append([]string{"bucket", "secret", "work", "rm"}, strings.Fields(a)...)...); err != nil {
			t.Fatalf("rm %s: %v %s", a, err, out)
		}
	}
	got := f.shell("@work", "one", look)
	for _, want := range []string{"env=" + hashOf(""), "only=" + hashOf("value-for-one"), "file=" + hashOf(""), "claude=" + hashOf(""),
		"codex=" + hashOf(""), "docker=0", "glab=" + hashOf("login-of-the-bucket"), "pushed-42"} {
		if !strings.Contains(got, want) {
			t.Errorf("after they were taken away, no %s:\n%s", want, got)
		}
	}
	// Deleted, awake or asleep, the bucket leaves none behind, in the trash
	// either.
	for _, state := range []string{"awake", "asleep"} {
		set("sk-login-of-codex", "codex")
		set("sk-login-of-codex-in-two", "codex", "--task", "two")
		set("LOCAL=value-in-a-file\n", "file", ".env.secret", "--repo", "app")
		f.shell("@work", "two", "true")
		if state == "asleep" {
			f.call("POST", "/api/buckets/work/stop", nil, nil)
		}
		var d struct{ Entry string }
		f.call("DELETE", "/api/buckets/work?confirm=work", nil, &d)
		disk("after it was deleted "+state, filepath.Join(l.home, "buckets", "other", "home", "secrets"))
		f.call("POST", "/api/deleted-buckets/"+d.Entry+"/restore", nil, nil)
		f.call("POST", "/api/buckets/work/start", nil, nil)
		f.awake("work")
	}
	f.call("DELETE", "/api/buckets/work?confirm=work", nil, nil)
	if found, _ := filepath.Glob(filepath.Join(l.home, "*", "*", "vault.json")); len(found) != 1 {
		t.Errorf("vaults left: %v", found)
	}
}
