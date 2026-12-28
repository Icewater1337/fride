package bucket

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/settings"
)

// With the real Docker Sandboxes, so only where somebody asks for it:
//
//	FRIDE_TEST_SBX=1 FRIDE_ENGINE_BINARY=<a fride for linux> go test ./internal/bucket -run RealSandbox
//
// It makes one sandbox of 2 GB and removes it again.
func realPlace(t *testing.T) (*SbxPlace, Launch) {
	t.Helper()
	if os.Getenv("FRIDE_TEST_SBX") == "" || os.Getenv(EngineEnv) == "" {
		t.Skip("set FRIDE_TEST_SBX and " + EngineEnv + " to try it with real sandboxes")
	}
	dir := t.TempDir()
	p := &SbxPlace{Engine: LinuxFride(dir, "dev")}
	o := Launch{Bucket: Bucket{ID: "realtest", RunsIn: Sbx, MemoryMB: MinMemoryMB, Commit: Person{"Jane", "jane@example.com"}},
		Files: FilesOf(dir, "realtest"), State: &State{}, Log: testLog{t}, Hello: Hello{Key: "k"}}
	if err := os.MkdirAll(o.Files.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Remove(context.Background(), o); err != nil {
			t.Errorf("removing the sandbox: %v", err)
		}
	})
	return p, o
}

type testLog struct{ t *testing.T }

func (l testLog) Write(b []byte) (int, error) { l.t.Logf("%s", bytes.TrimSpace(b)); return len(b), nil }

// The token of a login never enters the sandbox, and its server gets it all
// the same: from git, which sends it as a password, and from the tools that
// send it as it is. One that was renewed is used without any telling. So do
// other guarded secrets for the same server, each its own.
func TestRealSandboxGuardsLogins(t *testing.T) {
	p, o := realPlace(t)
	var mu sync.Mutex
	var got []string
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("Authorization")+r.Header.Get("Private-Token"))
		mu.Unlock()
	})}
	go srv.Serve(ln) //nolint:errcheck // ends with Close
	defer srv.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	file := filepath.Join(t.TempDir(), "token")
	write := func(tok string) {
		if err := os.WriteFile(file, []byte(tok), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const first, second = "fake-token-one-0123456789", "fake-token-two-0123456789"
	write(first)
	const token, variable = "fake-token-for-a-repository", "fake-value-of-a-variable"
	secrets := []Secret{
		{SecretInfo{Kind: SecretGit, Name: "localhost:" + port, Repo: "app"}, token},
		{SecretInfo{Kind: SecretEnv, Name: "KEY", Hosts: []string{"localhost"}}, variable},
	}
	if err := errors.Join(os.WriteFile(file+"-git", []byte(token), 0o600), os.WriteFile(file+"-env", []byte(variable), 0o600)); err != nil {
		t.Fatal(err)
	}
	p.Token = func(_, id, _ string) string {
		of := map[string]string{"forge": file, secrets[0].TokenID(): file + "-git", secrets[1].TokenID(): file + "-env"}[id]
		return "/bin/cat '" + of + "'"
	}
	// Inside, this computer is host.docker.internal; sbx's proxy and with that
	// its rules and secrets call it localhost.
	p.allow = map[string]string{"localhost:" + port: "localhost:" + port, "localhost": "localhost:" + port}
	o.Bucket.Git = Git{Identities: []Identity{{SignIn: SignInToken, GitIdentity: settings.GitIdentity{
		ID: "forge", Kind: settings.GitLab, Host: "localhost:" + port, Name: "Jane", Email: "jane@example.com"}}}}
	o.Hello.Bucket, o.Hello.Tokens = o.Bucket, map[string]string{"forge": first}
	o.Hello.Secrets = secrets
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	proc, err := p.Start(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Kill()
	h, err := p.Ready(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	stand := h.Tokens["forge"]
	if !strings.HasPrefix(stand, placeholderPrefix) {
		t.Fatalf("the engine gets %q", stand)
	}
	ask := func(stand, want string) {
		t.Helper()
		mu.Lock()
		got = nil
		mu.Unlock()
		out, err := p.exec(ctx, o.State.Sandbox, nil, `u=http://host.docker.internal:$1/
			for h in "Authorization: Bearer $2" "Authorization: token $2" "Private-Token: $2"; do curl -sS -m 10 -H "$h" $u; done
			curl -sS -m 10 -u "oauth2:$2" $u`, port, stand)
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
		mu.Lock()
		defer mu.Unlock()
		all := []string{"Bearer " + want, "token " + want, want, "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+want))}
		if strings.Join(got, "|") != strings.Join(all, "|") {
			t.Errorf("the server got %q, want %q", got, all)
		}
	}
	// sbx says of a login what FrIDE compares it with. If not, every change of
	// settings would take it away and give it back.
	out, err := p.run(ctx, nil, "secret", "ls", "--sandbox", o.State.Sandbox, "--json")
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := sbxSecretNames(out); !ok || len(s.Custom) != 3 || strings.Join(s.Custom[0].Targets, " ") != "localhost" {
		t.Errorf("the sandbox's logins: %+v", s)
	}
	if out, err = p.run(ctx, nil, "policy", "ls", "--json"); err != nil {
		t.Fatal(err)
	}
	rules, _ := sbxRules(out)
	if _, drop, fixed := ruleChanges(rules, o.State.Sandbox, nil); len(drop) == 0 || len(fixed) > 0 {
		t.Errorf("the sandbox's own rules: %d, and %v that cannot be removed", len(drop), fixed)
	}
	ask(stand, first)
	ask(h.Secrets[0].Value, token)
	ask(h.Secrets[1].Value, variable)
	write(second)
	ask(stand, second)

	out, err = p.exec(ctx, o.State.Sandbox, nil, `sudo grep -rlsF -e "$1" -e "$2" -e "$3" -e "$4" /home /root /etc /run /tmp /var/tmp || true
		sudo sh -c 'cat /proc/[0-9]*/environ' 2>/dev/null | tr '\0' '\n' | grep -F -e "$1" -e "$2" -e "$3" -e "$4" | grep -v '^_=' || true`, first, second, token, variable)
	if err != nil || len(bytes.TrimSpace(out)) > 0 {
		t.Errorf("the token is in the sandbox: %v %s", err, out)
	}

	// Without the login the sandbox has no more than anybody.
	o.Hello.Tokens, o.Hello.Secrets = map[string]string{"forge": ""}, nil
	if h, err = p.Ready(ctx, o); err != nil || h.Tokens["forge"] != "" || len(h.Secrets) != 0 {
		t.Errorf("taken away, the engine still gets %q, %v", h.Tokens["forge"], err)
	}
	mu.Lock()
	got = nil
	mu.Unlock()
	_, _ = p.exec(ctx, o.State.Sandbox, nil, `curl -s -m 10 -H "Authorization: Bearer $2" http://host.docker.internal:$1/`, port, stand)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "Bearer "+stand {
		t.Errorf("after the login was taken away the server got %q", got)
	}
}
