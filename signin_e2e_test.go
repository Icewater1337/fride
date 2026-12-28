package main

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/signin/standin"
)

type signinState struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Code    string `json:"code"`
	URL     string `json:"url"`
	Error   string `json:"error"`
	Account struct {
		Login string `json:"login"`
		Name  string `json:"name"`
		Email string `json:"email"`
	} `json:"account"`
}

// signIn signs in with a code, which yes confirms on the server's page and no
// declines.
func (f *front) signIn(s *standin.Server, kind, host string, yes bool) signinState {
	f.t.Helper()
	var v signinState
	f.call("POST", "/api/signin", map[string]string{"kind": kind, "host": host}, &v)
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(30 * time.Millisecond) {
		f.call("GET", "/api/signin/"+v.ID, nil, &v)
		if v.Code != "" && v.State == "waiting" {
			s.Confirm(v.Code, yes)
		}
		if v.State != "waiting" {
			return v
		}
		if time.Now().After(end) {
			f.t.Fatalf("signing in: %+v%s", v, f.logs())
		}
	}
}

// lab is a computer of its own with a FrIDE on it, whose "default" has one
// repository, and a stand-in GitLab that serves the same one.
type lab struct {
	f              *front
	bin            string
	env            []string
	forge          *standin.Server
	host, address  string // the server, and the repository there
	home, ws, user string
	bare           string // the server's repository
	git            func(dir string, args ...string) string
}

func newLab(t *testing.T, lasts time.Duration) *lab {
	t.Helper()
	bin := buildFride(t)
	root, err := filepath.EvalSymlinks(t.TempDir()) // as Claude Code notes it
	if err != nil {
		t.Fatal(err)
	}
	// A stand-in GitLab with one repository.
	served, src := filepath.Join(root, "served"), filepath.Join(root, "src")
	gitRepo(t, src, map[string]string{"who.txt": "the app\n", ".gitignore": ".env\n"})
	bare := filepath.Join(served, "team", "app.git")
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(root, "clone", "-q", "--bare", src, bare)
	forge := &standin.Server{Repos: served, Lasts: lasts}
	srv := httptest.NewServer(forge)
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	address := srv.URL + "/team/app.git"

	// The computer: its tools, its own git settings, and "default" with a
	// checkout of the same repository.
	tools := filepath.Join(root, "bin")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const claude = "#!/bin/sh\necho \"claude was started with: $*\"\n" +
		`echo "its login: $(printf %s "$CLAUDE_CODE_OAUTH_TOKEN" | git hash-object --stdin)"` + "\nexec sleep 1000\n"
	if err := errors.Join(os.MkdirAll(tools, 0o755), standin.Install(tools, exe),
		os.WriteFile(filepath.Join(tools, "claude"), []byte(claude), 0o755)); err != nil {
		t.Fatal(err)
	}
	repos, ws, home := filepath.Join(root, "repos"), filepath.Join(root, "ws"), filepath.Join(root, "home")
	user := filepath.Join(root, "user")
	git(root, "clone", "-q", bare, filepath.Join(repos, "app"))
	git(filepath.Join(repos, "app"), "remote", "set-url", "origin", address)
	base := freeBase(t)
	writeJSONFile(t, filepath.Join(home, "config.json"), map[string]any{
		"version": 1, "workspaceRoot": ws, "baseFolders": []string{repos},
		"profiles": map[string]any{"local": map[string]any{"services": map[string]any{
			"app": map[string]any{"repo": "app", "run": "exec sleep 1000", "port": base}}}},
	})
	gitconfig := filepath.Join(root, "gitconfig")
	if err := errors.Join(os.MkdirAll(user, 0o700),
		os.WriteFile(gitconfig, []byte("[user]\n\tname = This Computer\n\temail = computer@example.com\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	env := []string{"GIT_CONFIG_GLOBAL=" + gitconfig, "SHELL=/bin/sh", "HOME=" + user, "CLAUDE_CONFIG_DIR=",
		"PATH=" + tools + ":" + os.Getenv("PATH")}
	f := serveFride(t, bin, home, freeBase(t, base), env)
	return &lab{f: f, bin: bin, env: env, forge: forge, host: host, address: address, home: home, ws: ws, user: user, bare: bare, git: git}
}

// A bucket from the sign-in to the push: made with a direct GitLab login,
// which is renewed while a terminal in it works, with a commit identity that
// is not the computer's; a task that moves out of "default" with its commits,
// its uncommitted work and its conversation; a login that is refused and made
// anew. And in no answer, log or file is a token to be read.
func TestABucketWithItsLogin(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary and starts several servers")
	}
	t.Parallel()
	l := newLab(t, 14*time.Second)
	f, forge, host, address, home, ws, user, bare, git := l.f, l.forge, l.host, l.address, l.home, l.ws, l.user, l.bare, l.git

	// A task in "default": a commit, uncommitted work, an ignored file and a
	// conversation.
	f.call("POST", "/api/tasks", map[string]any{"name": "Old work", "agent": "claude", "repos": []map[string]string{{"name": "app"}}}, nil)
	wt := filepath.Join(ws, "old-work", "app")
	f.shell("", "old-work", "cd app; echo one > one.txt; git add -A; git commit -qm one; echo two > two.txt; echo x >> who.txt; echo S3CRET > .env")
	head := git(wt, "rev-parse", "HEAD")
	const talk = "11111111-2222-4333-8444-555555555555"
	folder := func(p string) string {
		return strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
				return r
			}
			return '-'
		}, p)
	}
	workspace := filepath.Join(ws, "old-work")
	talks := filepath.Join(user, ".claude", "projects", folder(workspace))
	line := fmt.Sprintf(`{"type":"user","sessionId":%[1]q,"cwd":%[2]q,"timestamp":"2026-01-02T03:04:05Z","message":{"role":"user","content":"what we said"}}`+"\n"+
		`{"type":"assistant","uuid":"a1","sessionId":%[1]q,"cwd":%[2]q,"timestamp":"2026-01-02T03:04:06Z","message":{"role":"assistant","content":"yes","usage":{"input_tokens":3,"output_tokens":1}}}`+"\n", talk, workspace)
	if err := errors.Join(os.MkdirAll(talks, 0o700), os.WriteFile(filepath.Join(talks, talk+".jsonl"), []byte(line), 0o600)); err != nil {
		t.Fatal(err)
	}

	// Declined on the server's page, and given up here.
	if v := f.signIn(forge, settings.GitLab, host, false); v.State != "failed" || v.Error == "" {
		t.Errorf("declined: %+v", v)
	}
	var given signinState
	f.call("POST", "/api/signin", map[string]string{"kind": settings.GitLab, "host": host}, &given)
	f.call("DELETE", "/api/signin/"+given.ID, nil, nil)
	if code, _ := f.try("GET", "/api/signin/"+given.ID, nil); code != 404 {
		t.Errorf("given up, it answers %d", code)
	}

	v := f.signIn(forge, settings.GitLab, host, true)
	if v.State != "done" || v.Account.Login != "jane" || v.Account.Email == "" {
		t.Fatalf("signed in: %+v%s", v, f.logs())
	}
	var may struct{ Read, Push bool }
	f.call("POST", "/api/signin/"+v.ID+"/try", map[string]string{"repo": address}, &may)
	if !may.Read || !may.Push {
		t.Errorf("the login may %+v", may)
	}
	person := map[string]string{"name": "Jane at work", "email": "jane@work.example.com"}
	settingsOf := map[string]any{
		"title": "My Work", "color": "blue", "runs_in": "here", "commit": person,
		"git": map[string]any{"default": "gitlab", "identities": []map[string]string{
			{"id": "gitlab", "kind": settings.GitLab, "host": host, "name": person["name"], "email": person["email"]}}},
		"signins": map[string]string{"gitlab": v.ID},
	}
	// Without a commit identity there is no bucket, and nothing is left of it.
	settingsOf["commit"] = map[string]string{"name": "Jane"}
	if code, raw := f.try("POST", "/api/buckets", settingsOf); code != 400 || !strings.Contains(string(raw), "commit") {
		t.Errorf("without an email: %d %s", code, raw)
	}
	if l, _ := filepath.Glob(filepath.Join(home, "buckets", "[a-z]*")); len(l) != 0 {
		t.Errorf("left of a bucket that was refused: %v", l)
	}
	settingsOf["commit"] = person
	var made struct{ ID string }
	f.call("POST", "/api/buckets", settingsOf, &made)
	if made.ID != "my-work" {
		t.Fatalf("the bucket is %q", made.ID)
	}

	// Moving the task needs the repository, which is offered.
	var look struct {
		Problems      []string
		Conversations int
		Repos         []struct {
			Name, URL string
			There     bool
		}
	}
	f.call("POST", "/api/tasks/old-work/move", map[string]any{"to": "@my-work", "check": true}, &look)
	if len(look.Problems) != 0 || look.Conversations != 1 || len(look.Repos) != 1 || look.Repos[0].There || look.Repos[0].URL != address {
		t.Errorf("what a move would do: %+v", look)
	}
	var moved struct{ Notes []string }
	if code, _ := f.try("POST", "/api/tasks/old-work/move", map[string]any{"to": "@my-work"}); code != 400 {
		t.Errorf("moved without its repository: %d", code)
	}
	f.call("POST", "/api/tasks/old-work/move", map[string]any{"to": "@my-work", "addRepos": true, "conversation": true, "startAgent": true}, &moved)
	there := filepath.Join(home, "buckets", "my-work", "workspaces", "old-work", "app")
	if got := git(there, "rev-parse", "HEAD"); got != head {
		t.Errorf("the commit is %s, was %s", got, head)
	}
	if got := git(there, "status", "--porcelain"); got != "M who.txt\n?? two.txt" {
		t.Errorf("uncommitted there: %q", got)
	}
	if _, err := os.Stat(filepath.Join(there, ".env")); err == nil {
		t.Error("the ignored file came along")
	}
	if _, err := os.Stat(filepath.Join(ws, "old-work")); err == nil {
		t.Error("the workspace is still in default")
	}
	var trashed []struct{ Slug, MovedTo string }
	f.call("GET", "/api/trash", nil, &trashed)
	if len(trashed) != 1 || trashed[0].Slug != "old-work" || trashed[0].MovedTo != "my-work" {
		t.Errorf("the copy in the trash: %+v", trashed)
	}
	if got := f.agentSays("@my-work", "old-work", "--resume "+talk); got == "" {
		_, raw := f.try("GET", "/api/node/@my-work/tasks/old-work/terminals", nil)
		t.Errorf("the conversation does not go on: %q %s", moved.Notes, raw)
	}

	// Longer than one login lasts, a terminal commits and pushes and calls
	// the server the way glab does.
	const rounds = 7
	got := f.shell("@my-work", "old-work", fmt.Sprintf(`cd app; git push -q origin HEAD; for i in $(seq %d); do `+
		`git commit -q --allow-empty -m "round $i" && git push -q origin HEAD && echo pushed-$i-ok; `+
		`tok=$(sed -n "s/^ *token: '\(.*\)'/\1/p" "$GLAB_CONFIG_DIR/config.yml"); `+
		`curl -s -o /dev/null -w "api-$i-%%{http_code}\n" -H "Authorization: Bearer $tok" "http://$GITLAB_HOST/api/v4/user"; `+
		`sleep 2; done; git log -1 --format='by %%an <%%ae> / %%cn <%%ce>'`, rounds))
	for i := 1; i <= rounds; i++ {
		for _, want := range []string{fmt.Sprintf("pushed-%d-ok", i), fmt.Sprintf("api-%d-200", i)} {
			if !strings.Contains(got, want) {
				t.Fatalf("no %s:\n%s%s", want, got, f.logs())
			}
		}
	}
	if who := person["name"] + " <" + person["email"] + ">"; !strings.Contains(got, "by "+who+" / "+who) {
		t.Errorf("the commits are not by %s:\n%s", who, got)
	}
	if n := forge.Count().Renewed; n < 1 {
		t.Errorf("the login was renewed %d times", n)
	}
	if n := len(git(bare, "log", "--all", "--format=%ae", "--author=computer@example.com")); n == 0 {
		t.Error("the test has no commit of the computer's to tell apart") // "one", made in default
	}
	if l := git(bare, "log", "--all", "--format=%ae", "--grep=round"); strings.Contains(l, "computer") {
		t.Errorf("commits of the bucket by the computer's own person: %s", l)
	}

	// A login the server ended is said, and another one takes its place.
	forge.EndAll()
	var logins struct {
		Logins map[string]struct {
			Warning string
			Refused bool
		}
	}
	f.call("POST", "/api/buckets/my-work/logins/gitlab/check", nil, nil)
	f.call("GET", "/api/buckets/my-work", nil, &logins)
	if l := logins.Logins["gitlab"]; !l.Refused || !strings.Contains(l.Warning, "Sign in again") {
		t.Errorf("after the server ended it: %+v", logins)
	}
	v = f.signIn(forge, settings.GitLab, host, true)
	f.call("PUT", "/api/buckets/my-work/logins/gitlab", map[string]string{"signin": v.ID}, nil)
	if got := f.shell("@my-work", "old-work", "cd app; git commit -q --allow-empty -m again && git push -q origin HEAD && echo pushed-again-ok"); !strings.Contains(got, "pushed-again-ok\r") {
		t.Errorf("with the new login:\n%s", got)
	}

	// Nowhere is a token to be read but where the bucket's own tools need it.
	secrets := forge.Tokens()
	if len(secrets) < 4 {
		t.Fatalf("%d tokens handed out", len(secrets))
	}
	seen := func(where, text string) {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("a token is in %s", where)
				return
			}
		}
	}
	for _, p := range []string{"/api/buckets", "/api/buckets/my-work", "/api/node/@my-work/git/identities", "/api/node/@my-work/config", "/api/fleet/tasks"} {
		_, raw := f.try("GET", p, nil)
		seen(p, string(raw))
	}
	seen("the logs", f.logs())
	inside := filepath.Join(home, "buckets", "my-work", "home", "secrets")
	_ = filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && !strings.HasPrefix(p, inside) {
			b, _ := os.ReadFile(p)
			seen(p, string(b))
		}
		return nil
	})

	// Deleted by its name only, and taken back without its login.
	if code, _ := f.try("DELETE", "/api/buckets/my-work", nil); code != 400 {
		t.Errorf("deleted without its name: %d", code)
	}
	var d bucket.Deleted
	f.call("DELETE", "/api/buckets/my-work?confirm=My+Work", nil, &d)
	for end := time.Now().Add(10 * time.Second); forge.Count().Revoked == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Error("the login goes on after the bucket is deleted")
			break
		}
	}
	f.call("POST", "/api/deleted-buckets/"+d.Entry+"/restore", nil, nil)
	f.call("GET", "/api/buckets/my-work", nil, &logins)
	if l := logins.Logins["gitlab"]; !strings.Contains(l.Warning, "Not signed in") {
		t.Errorf("taken back: %+v", logins)
	}
	f.call("POST", "/api/buckets/my-work/start", nil, nil)
	f.awake("my-work")
	if got := git(there, "log", "-1", "--format=%s"); got != "again" {
		t.Errorf("taken back, the work ends with %q", got)
	}
}

// agentSays waits until an agent's terminal of the task shows want.
func (f *front) agentSays(at, slug, want string) string {
	f.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		var tabs []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		}
		f.call("GET", "/api/node/"+at+"/tasks/"+slug+"/terminals", nil, &tabs)
		for _, tab := range tabs {
			if got := f.terminal(at, tab.ID, want); strings.Contains(got, want) {
				return got
			}
		}
	}
	return ""
}

// fride runs a command against the lab's server and returns what it printed.
func (l *lab) fride(answers string, args ...string) (string, error) {
	cmd := exec.Command(l.bin, args...)
	cmd.Env = append(append(os.Environ(), "FRIDE_HOME="+l.home, "FRIDE_PORT="+fmt.Sprint(l.f.port)), l.env...)
	cmd.Stdin = strings.NewReader(answers)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// The same from a terminal: the questions of `fride bucket new`, a task in the
// bucket, sleep, and deleting it by its name.
func TestBucketCommands(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary and starts several servers")
	}
	t.Parallel()
	l := newLab(t, time.Hour)
	l.forge.AddToken("made-on-its-page", time.Now().Add(5*24*time.Hour))
	confirm := func(stop chan struct{}) { // you, at the server's page
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				l.forge.ConfirmAny(2 * time.Second)
			}
		}
	}
	must := func(answers string, args ...string) string {
		t.Helper()
		out, err := l.fride(answers, args...)
		if err != nil {
			t.Fatalf("fride %v: %v\n%s%s", args, err, out, l.f.logs())
		}
		return out
	}
	have := func(out string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("no %q in:\n%s", w, out)
			}
		}
	}

	// Broken off at the end: nothing is left.
	stop := make(chan struct{})
	go confirm(stop)
	out, err := l.fride("Work\ngitlab\n"+l.host+"\ncode\n\n\n1\nn\n", "bucket", "new", "--no-wall")
	if err == nil {
		t.Errorf("made without a yes:\n%s", out)
	}
	have(out, "Enter  ", "Signed in at "+l.host+" as jane", "team/app", "can be read and pushed to", "commits are made by", "not isolated", "nothing was made")
	if left, _ := filepath.Glob(filepath.Join(l.home, "buckets", "[a-z]*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	for end := time.Now().Add(5 * time.Second); l.forge.Count().Revoked == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the login that was confirmed and then not wanted still holds at the server")
		}
	}
	// The email is never this computer's, and never missing.
	if out, err := l.fride("", "bucket", "new", "x", "--no-wall", "--login", "none", "--commit-name", "Jane", "--yes"); err == nil || strings.Contains(out, "computer@example.com") {
		t.Errorf("without an email: %v\n%s", err, out)
	}

	have(must("\n\n\n\n", "bucket", "new", "Work", "--no-wall", "--login", "gitlab", "--host", l.host, "--code", "--repo", l.address),
		"The bucket work is made", "It is awake")
	close(stop)
	l.f.awake("work")
	have(must("", "bucket"), "work", "awake", "not isolated", "default")
	have(must("", "task", "new", "--bucket", "work", "In a bucket", "--agent", "claude"), "the task in-a-bucket is in the bucket work")
	have(must("", "task", "new", "Another one", "app", "--bucket=work", "--agent", "claude"), "the task another-one is in the bucket work")
	if out, err := l.fride("", "task", "new", "No wall by mistake", "app", "--bucket", ""); err == nil {
		t.Errorf("an empty --bucket is default:\n%s", out)
	}
	have(must("", "bucket", "new", "--help"), "--commit-email", "--no-wall")
	if out := must("", "task", "ls"); strings.Contains(out, "in-a-bucket") {
		t.Errorf("default has the bucket's task:\n%s", out)
	}
	must("", "task", "new", "To move", "app", "--agent", "claude")
	have(must("", "task", "move", "to-move", "@work", "--no-agent"), "is now on @work", "the agent's conversation stays in the copy")

	// An access token in place of the first login, and one the server refuses.
	if out, err := l.fride("t\nwrong\n", "bucket", "sign-in", "work"); err == nil || strings.Contains(out, "is signed in") {
		t.Errorf("signed in with a wrong token: %v\n%s", err, out)
	}
	have(must("t\nmade-on-its-page\n", "bucket", "sign-in", "work"), "Work is signed in")
	have(must("", "bucket", "list"), "ends in 4 days")
	have(must("other\n"+strings.Replace(l.host, "127.0.0.1", "localhost", 1)+"\nmade-on-its-page\nJane\njane@other.example.com\n", "bucket", "sign-in", "work", "--add"), "Work is signed in")
	if out, err := l.fride("", "bucket", "sign-in", "work"); err == nil || !strings.Contains(out, "git, gitlab") && !strings.Contains(out, "gitlab, git") {
		t.Errorf("which of two logins is not asked: %v\n%s", err, out)
	}

	have(must("", "bucket", "stop", "work"), "Work is asleep")
	if out, err := l.fride("Wrok\n", "bucket", "delete", "work"); err == nil {
		t.Errorf("deleted by a wrong name:\n%s", out)
	}
	out = must("Work\n", "bucket", "delete", "work")
	have(out, "3 task(s)", "fride bucket restore ")
	entry := strings.TrimSpace(out[strings.LastIndex(out, " ")+1:])
	have(must("", "bucket", "list"), "deleted: Work")
	have(must("", "bucket", "restore", entry), "Work is back, asleep")
	have(must("", "bucket", "start", "work"), "Work is awake")
}
