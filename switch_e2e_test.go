package main

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The promise of the switch to buckets, on a FrIDE folder that the last
// release really made: everything is in "default", no file from before is
// touched but the ones any restart touches, and the last release starts on
// the folder again and shows the same tasks.
//
// FRIDE_LAST_RELEASE is the last release's binary; CI fetches it. Without it
// the test is skipped, as nothing else can stand in for it.
func TestSwitchFromTheLastRelease(t *testing.T) {
	old := os.Getenv("FRIDE_LAST_RELEASE")
	if testing.Short() || old == "" {
		t.Skip("needs the last release's binary in FRIDE_LAST_RELEASE")
	}
	now := buildFride(t)
	// A program sees its folder without the symlink macOS has in TMPDIR, and
	// conversations are found by that path.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, claude := filepath.Join(root, "home"), filepath.Join(root, "claude")
	repos, ws := filepath.Join(root, "repos"), filepath.Join(root, "ws")
	gitRepo(t, filepath.Join(repos, "app"), map[string]string{"main.txt": "v1\n"})
	base := freeBase(t)
	port := freeBase(t, base)
	writeJSONFile(t, filepath.Join(home, "config.json"), map[string]any{
		"version": 1, "workspaceRoot": ws, "baseFolders": []string{repos}, "coreRepos": []string{"app"},
		"profiles": map[string]any{"local": map[string]any{"entry": "app", "services": map[string]any{
			"app": map[string]any{"repo": "app", "run": "exec python3 -m http.server --bind 127.0.0.1 {{port}}",
				"port": base}}}},
		"git": map[string]any{"default": "forge", "identities": []map[string]string{{
			"id": "forge", "kind": "gitlab", "host": "git.example.com", "name": "Jane Doe", "email": "jane@example.com"}}},
	})
	bins := filepath.Join(root, "bin")
	fakeClaude(t, bins)
	env := []string{"PATH=" + bins + string(os.PathListSeparator) + os.Getenv("PATH"),
		"CLAUDE_CONFIG_DIR=" + claude, "FRIDE_HOME=" + home, fmt.Sprintf("FRIDE_PORT=%d", port)}
	run := func(bin, stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env, cmd.Stdin = append(os.Environ(), env...), strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("fride %v: %v\n%s", args, err, out)
		}
		return string(out)
	}

	// A folder in use: a task of every state, work that is not committed, a
	// conversation, a git token, a pairing.
	f := serveFride(t, old, home, port, env, "--under-fridolin")
	tasks := []string{"open", "running", "finished", "hidden", "deleted"}
	for _, name := range tasks {
		f.call("POST", "/api/tasks", map[string]any{"name": name, "agent": "claude", "startAgent": name == "running",
			"repos": []map[string]string{{"name": "app"}}}, nil)
	}
	run(old, "glpat-not-a-real-token\n", "git", "token", "set", "forge")
	code := regexp.MustCompile(`pairing code: (\S+)`).FindStringSubmatch(run(old, "", "pair-companion"))
	if code == nil {
		t.Fatal("no pairing code")
	}
	var pair struct {
		Token string `json:"token"`
	}
	f.call("POST", "/api/companion/pair", map[string]string{"code": code[1]}, &pair)
	writeFile := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(ws, "running", "app", "main.txt"), "v1\nnot committed\n")
	writeFile(filepath.Join(ws, "running", "app", "new.txt"), "not added\n")
	writeFile(filepath.Join(ws, "deleted", "app", "lost.txt"), "in the trash\n")
	f.call("POST", "/api/tasks/running/stack/up", map[string]any{"force": true}, nil)
	f.call("PUT", "/api/tasks/finished/status", map[string]string{"status": "done"}, nil)
	f.call("PUT", "/api/tasks/hidden/hidden", map[string]bool{"hidden": true}, nil)
	f.call("DELETE", "/api/tasks/deleted?force=1", nil, nil)

	// What of the folder a person sees, without what a clock or a running
	// terminal changes.
	type look struct {
		Tasks, Trash, Git, Resumable, Info string
	}
	see := func(f *front) look {
		t.Helper()
		var l look
		var list []map[string]any
		f.call("GET", "/api/tasks", nil, &list)
		for _, e := range list {
			st, _ := e["stack"].(map[string]any)
			l.Tasks += fmt.Sprint(e["slug"], e["name"], e["status"], e["hidden"], e["k"], e["gitIdentity"], e["agent"], e["created"], st["up"], "\n")
		}
		for path, to := range map[string]*string{"/api/trash": &l.Trash, "/api/tasks/running/git": &l.Git, "/api/tasks/running/resumable": &l.Resumable} {
			_, raw := f.try("GET", path, nil)
			*to = string(raw)
		}
		cmd := exec.Command("curl", "-s", "-H", "Authorization: Bearer "+pair.Token, f.url("/api/companion/info"))
		out, _ := cmd.Output()
		// What a version adds to its description of itself is no change to a
		// companion, which looks for what it knows.
		l.Info = regexp.MustCompile(`"(version":"[^"]*"|buckets":true),?`).ReplaceAllString(string(out), "")
		return l
	}
	f.stop()

	// What any restart of the last release writes is not the switch's doing.
	before := snapshot(t, home, ws, repos, claude)
	f = serveFride(t, old, home, port, env, "--under-fridolin")
	was := see(f)
	f.stop()
	usual := changed(before, snapshot(t, home, ws, repos, claude))
	if !strings.Contains(was.Tasks, "running") || !strings.Contains(was.Resumable, "conversation of running") || !strings.Contains(was.Git, "new.txt") && !strings.Contains(was.Git, `"dirty":2`) {
		out, _ := exec.Command("find", claude).CombinedOutput()
		t.Fatalf("the folder to switch is not what it should be: %+v\n%s%s", was, out, f.logs())
	}

	before = snapshot(t, home, ws, repos, claude)
	f = serveFride(t, now, home, port, env, "--under-fridolin")
	if is := see(f); is != was {
		t.Errorf("the new version shows\n%+v\nthe last release showed\n%+v", is, was)
	}
	var b struct {
		Buckets []bucketState `json:"buckets"`
	}
	f.call("GET", "/api/buckets", nil, &b)
	if len(b.Buckets) != 1 || b.Buckets[0].ID != "default" || b.Buckets[0].Tasks != 4 {
		t.Errorf("the buckets are %+v", b.Buckets)
	}
	if got, want := run(now, "", "task", "ls"), run(old, "", "task", "ls"); got != want {
		t.Errorf("`task ls` shows\n%s\nit was\n%s", got, want)
	}
	if got := run(now, "protocol=https\nhost=git.example.com\n\n", "git", "credential", "forge", "get"); !strings.Contains(got, "glpat-not-a-real-token") {
		t.Errorf("the git identity's token: %s", got)
	}
	f.stop()
	for _, p := range changed(before, snapshot(t, home, ws, repos, claude)) {
		if !slices.Contains(usual, p) && !strings.HasPrefix(p, filepath.Join(home, "buckets")) {
			t.Errorf("the switch wrote %s", p)
		}
	}

	// Work goes on in the new version: the conversation resumes, a deleted
	// task comes back.
	f = serveFride(t, now, home, port, env, "--under-fridolin")
	var rec []struct {
		ID string `json:"id"`
	}
	f.call("GET", "/api/tasks/running/resumable", nil, &rec)
	if len(rec) != 1 {
		t.Fatalf("conversations of running: %+v", rec)
	}
	f.call("POST", "/api/tasks/running/terminals", map[string]string{"kind": "agent", "resumeId": rec[0].ID}, nil)
	eventually(t, "the conversation to be resumed", func() bool {
		b, _ := os.ReadFile(filepath.Join(claude, "resumed"))
		return strings.TrimSpace(string(b)) == rec[0].ID
	})
	var gone []struct {
		ID string `json:"id"`
	}
	f.call("GET", "/api/trash", nil, &gone)
	if len(gone) != 1 {
		t.Fatalf("the trash holds %+v", gone)
	}
	f.call("POST", "/api/trash/"+gone[0].ID+"/restore", nil, nil)
	if b, _ := os.ReadFile(filepath.Join(ws, "deleted", "app", "lost.txt")); string(b) != "in the trash\n" {
		t.Errorf("the restored task has %q", b)
	}
	f.call("POST", "/api/tasks/running/stack/down", nil, nil)
	with := see(f)
	with.Resumable = was.Resumable // open in a tab just now, free again after the stop
	f.stop()

	// The way back.
	f = serveFride(t, old, home, port, env, "--under-fridolin")
	if is := see(f); is != with {
		t.Errorf("the last release, started again, shows\n%+v\nwant\n%+v", is, with)
	}
}

// fakeClaude puts a program on dir that records a conversation the way the
// real CLI does, and then waits.
func fakeClaude(t *testing.T, dir string) {
	t.Helper()
	const script = `#!/bin/sh
id=
while [ $# -gt 0 ]; do
  case "$1" in
    --session-id) id=$2; new=1; shift ;;
    --resume) id=$2; echo "$2" > "$CLAUDE_CONFIG_DIR/resumed"; shift ;;
  esac
  shift
done
[ -n "$id" ] || exit 0
if [ -n "$new" ]; then
  at="$CLAUDE_CONFIG_DIR/projects/$(pwd | sed 's/[^A-Za-z0-9]/-/g')"
  mkdir -p "$at"
  cat > "$at/$id.jsonl" <<END
{"type":"user","uuid":"u1","sessionId":"$id","cwd":"$(pwd)","timestamp":"2026-01-02T03:04:05Z","message":{"role":"user","content":"hello"}}
{"type":"assistant","uuid":"a1","sessionId":"$id","cwd":"$(pwd)","timestamp":"2026-01-02T03:04:06Z","message":{"role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"output_tokens":1}}}
{"type":"ai-title","sessionId":"$id","aiTitle":"conversation of $(basename "$(pwd)")"}
END
fi
exec cat
`
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// snapshot is every file under the folders with its mode and content.
func snapshot(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, d := range dirs {
		err := filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fi, err := e.Info()
			if err != nil {
				return err
			}
			what := fi.Mode().String()
			if fi.Mode().IsRegular() {
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				what += fmt.Sprintf(" %x", sha256.Sum256(b))
			}
			out[p] = what
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// changed lists what differs between two snapshots.
func changed(a, b map[string]string) []string {
	var out []string
	for p, v := range a {
		if b[p] != v {
			out = append(out, p)
		}
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}
