package bucket

import (
	"fmt"
	"strings"
	"testing"
)

func TestSecretValidate(t *testing.T) {
	walled := Bucket{ID: "work", RunsIn: Sbx, Repos: []string{"https://github.com/team/backend"}}
	here := walled
	here.RunsIn = Here
	key := "-----BEGIN OPENSSH PRIVATE KEY-----\n"
	mk := func(kind, name, value string, more ...func(*Secret)) Secret {
		s := Secret{SecretInfo: SecretInfo{Kind: kind, Name: name}, Value: value}
		for _, f := range more {
			f(&s)
		}
		return s
	}
	repo := func(r string) func(*Secret) { return func(s *Secret) { s.Repo = r } }
	task := func(s *Secret) { s.Task = "one" }
	user := func(s *Secret) { s.User = "jane" }
	only := func(h ...string) func(*Secret) { return func(s *Secret) { s.Hosts = h } }
	for _, s := range []Secret{
		mk("env", "API_KEY", "x"), mk("env", "API_KEY", "x", repo("backend")), mk("env", "API_KEY", "x", only("api.example.com")),
		mk("file", ".env", "x"), mk("file", "conf/a.json", "a\x00b", task), mk("file", "~/.npmrc", "x"),
		mk("claude", "", "sk-ant-oat01-x"), mk("codex", "", "sk-x"), mk("codex", "", `{"tokens":{}}`),
		mk("ssh", "git.example.com", key), mk("ssh", "git.example.com:2222", key), mk("registry", "ghcr.io", "x", user),
		mk("git", "github.com", "x", repo("backend")), mk("git", "git.example.com", "x", task),
	} {
		if err := s.Validate(walled); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for name, c := range map[string]struct {
		b Bucket
		s Secret
	}{
		"default has your own":        {Bucket{ID: Default, RunsIn: Here}, mk("env", "A", "x")},
		"no value":                    {here, mk("env", "A", "")},
		"too long":                    {here, mk("env", "A", strings.Repeat("x", maxSecret+1))},
		"unknown kind":                {here, mk("other", "A", "x")},
		"both scopes":                 {here, mk("env", "A", "x", task, repo("backend"))},
		"a repository it has not":     {here, mk("env", "A", "x", repo("other"))},
		"bad name":                    {here, mk("env", "A B", "x")},
		"the way to programs":         {here, mk("env", "PATH", "x")},
		"FrIDE's own":                 {here, mk("env", "FRIDE_HOME", "x")},
		"git's settings":              {here, mk("env", "GIT_SSH_COMMAND", "x")},
		"code into every program":     {here, mk("env", "LD_PRELOAD", "x")},
		"zero byte":                   {here, mk("env", "A", "a\x00b")},
		"out of the workspace":        {here, mk("file", "../x", "x")},
		"from the root":               {here, mk("file", "/etc/x", "x")},
		"into git":                    {here, mk("file", "backend/.git/config", "x")},
		"into FrIDE's folder":         {here, mk("file", ".fride/task.json", "x")},
		"your home folder":            {here, mk("file", "~/.npmrc", "x")},
		"home for one task":           {walled, mk("file", "~/.npmrc", "x", task)},
		"no Claude login":             {here, mk("claude", "", "x")},
		"no Codex login":              {here, mk("codex", "", "x")},
		"no key":                      {here, mk("ssh", "git.example.com", "x")},
		"registry without user":       {here, mk("registry", "ghcr.io", "x")},
		"user of a variable":          {here, mk("env", "A", "x", user)},
		"git token for all":           {here, mk("git", "github.com", "x")},
		"another server":              {here, mk("git", "gitlab.com", "x", repo("backend"))},
		"in the clear":                {Bucket{RunsIn: Here, Repos: []string{"http://github.com/team/backend"}}, mk("git", "github.com", "x", repo("backend"))},
		"two words":                   {here, mk("git", "github.com", "x y", task)},
		"guarded without a wall":      {here, mk("env", "A", "x", only("api.example.com"))},
		"guarded for this computer":   {walled, mk("env", "A", "x", only("localhost"))},
		"guarded for a port":          {walled, mk("env", "A", "x", only("api.example.com:8443"))},
		"guarded for many":            {walled, mk("env", "A", "x", only("*.example.com"))},
		"a file that stays outside":   {walled, mk("file", ".env", "x", only("api.example.com"))},
		"a registry on this computer": {walled, mk("registry", "127.0.0.1:5000", "x", user)},
	} {
		err := c.s.Validate(c.b)
		if err == nil {
			t.Errorf("%s: taken", name)
		} else if len(c.s.Value) > 3 && strings.Contains(err.Error(), c.s.Value) {
			t.Errorf("%s: the error holds the value", name)
		}
	}
}

// TestFewerServersIsLess: a variable that is to go to one server less is
// something taken away, also when the bucket still reaches that server.
func TestFewerServersIsLess(t *testing.T) {
	with := func(hosts ...string) access {
		return accessOf(Hello{Bucket: Bucket{RunsIn: Sbx, Network: []string{"b.example.com"}},
			Secrets: []Secret{{SecretInfo{Kind: SecretEnv, Name: "KEY", Hosts: hosts}, "x"}}})
	}
	if !with("a.example.com", "b.example.com").beyond(with("a.example.com")) {
		t.Error("one server less counts for nothing")
	}
	if with("a.example.com").beyond(with("a.example.com", "b.example.com")) {
		t.Error("one more counts as less")
	}
}

// TestSecretsDoNotPrint: a line in a log that holds a hello has no values.
func TestSecretsDoNotPrint(t *testing.T) {
	s := Secret{SecretInfo: SecretInfo{Kind: "env", Name: "A"}, Value: "hush"}
	h := Hello{Secrets: []Secret{s}}
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		if out := fmt.Sprintf(f+f+f, s, &s, h); strings.Contains(out, "hush") {
			t.Errorf("%s: %s", f, out)
		}
	}
}
