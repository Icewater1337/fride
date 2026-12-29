package bucket

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Icewater1337/fride/internal/settings"
)

func work() Bucket {
	return Bucket{ID: "work", RunsIn: Sbx, Commit: Person{"Jane Doe", "jane@example.com"}}
}

func login(id, kind, host string) Identity {
	return Identity{GitIdentity: settings.GitIdentity{ID: id, Kind: kind, Host: host, Name: "Jane", Email: "jane@example.com"}, SignIn: SignInToken}
}

func TestValidate(t *testing.T) {
	minus := -1
	for name, c := range map[string]struct {
		change func(*Bucket)
		want   string // in the error, "" for valid
	}{
		"as it is":       {func(*Bucket) {}, ""},
		"no commit name": {func(b *Bucket) { b.Commit.Name = " " }, "commit"},
		"no commit mail": {func(b *Bucket) { b.Commit.Email = "" }, "commit"},
		"bad mail":       {func(b *Bucket) { b.Commit.Email = "jane" }, "email"},
		"id with a path": {func(b *Bucket) { b.ID = "../x" }, "id"},
		"no place":       {func(b *Bucket) { b.RunsIn = "" }, "runs_in"},
		"unknown place":  {func(b *Bucket) { b.RunsIn = "moon" }, "runs_in"},
		"color":          {func(b *Bucket) { b.Color = "url(x)" }, "color"},
		"title lines":    {func(b *Bucket) { b.Title = "a\nb" }, "title"},
		"two logins": {func(b *Bucket) {
			b.Git.Identities = []Identity{login("gh", "github", "github.com"), login("gl", "gitlab", "git.example.com")}
		}, ""},
		"two for a host": {func(b *Bucket) {
			b.Git.Identities = []Identity{login("a", "github", "github.com"), login("b", "github", "GitHub.com:443")}
		}, "one login per server"},
		"same id": {func(b *Bucket) {
			b.Git.Identities = []Identity{login("a", "github", "github.com"), login("a", "gitlab", "gitlab.com")}
		}, "used twice"},
		"login unnamed": {func(b *Bucket) {
			l := login("a", "github", "github.com")
			l.Email = ""
			b.Git.Identities = []Identity{l}
		}, "commit name and email"},
		"default login":  {func(b *Bucket) { b.Git.Default = "gh" }, "git.default"},
		"repos":          {func(b *Bucket) { b.Repos = []string{"https://github.com/a/app", "git@github.com:a/web.git"} }, ""},
		"same folder":    {func(b *Bucket) { b.Repos = []string{"https://github.com/a/app", "https://github.com/b/App.git"} }, "both be the folder"},
		"repo as a flag": {func(b *Bucket) { b.Repos = []string{"--upload-pack=x"} }, "repository"},
		"network":        {func(b *Bucket) { b.Network = []string{"*.example.com", "git.example.com:8443"} }, ""},
		"any host":       {func(b *Bucket) { b.Network = []string{"*"} }, "network"},
		"a rule list":    {func(b *Bucket) { b.Network = []string{"a.example.com,b.example.com"} }, "network"},
		"memory":         {func(b *Bucket) { b.MemoryMB = 100 }, "memory_mb"},
		"idle":           {func(b *Bucket) { b.IdleStopMinutes = &minus }, "idle_stop_minutes"},
		"cjk title":      {func(b *Bucket) { b.Title = strings.Repeat("日", 25) }, ""},
		"long title":     {func(b *Bucket) { b.Title = strings.Repeat("日", 61) }, "title"},
	} {
		b := work()
		c.change(&b)
		err := b.Validate()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want it to say %q", name, err, c.want)
		}
	}
	if err := (Bucket{ID: Default, Title: "Mine", Color: "red"}).Validate(); err != nil {
		t.Errorf("default with a name: %v", err)
	}
	if err := (Bucket{ID: Default, Commit: Person{"a", "a@b"}}).Validate(); err == nil {
		t.Error("default takes a commit identity; that belongs in config.json")
	}
}

func TestAddresses(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/a/app.git":         "https://github.com/a/app.git",
		"git@github.com:a/app.git":             "https://github.com/a/app.git",
		"ssh://git@git.example.com:2222/a/app": "https://git.example.com/a/app",
		"https://git.example.com:8443/a/app":   "https://git.example.com:8443/a/app",
		"https://jane:secret@github.com/a/app": "",
		"file:///etc":                          "",
		"/srv/git/app":                         "",
		"ext::sh -c x":                         "",
		"https://github.com/a/app?x=1":         "",
	} {
		got, err := CloneURL(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("CloneURL(%q) = %q, %v; want %q", in, got, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("the error shows the password: %v", err)
		}
	}
	for in, want := range map[string]string{"My work": "my-work", "  Größe 2 ": "gr-e-2", "42": "", "Default": "default"} {
		if got := IDFor(in); got != want {
			t.Errorf("IDFor(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"Registry.example.com": "registry.example.com:443", "*.example.com:80": "*.example.com:80", "a b": "", "x.example.com:0": "", "https://x": ""} {
		if got, _ := NetworkRule(in); got != want {
			t.Errorf("NetworkRule(%q) = %q, want %q", in, got, want)
		}
	}
}

// The file is what the plan of a bucket looks like to a person: flat logins,
// and nothing that was not set.
func TestSettingsFile(t *testing.T) {
	b := work()
	b.Git = Git{Identities: []Identity{login("gl", "gitlab", "git.example.com")}, Default: "gl"}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"id":"work","runs_in":"sbx","commit":{"name":"Jane Doe","email":"jane@example.com"},` +
		`"git":{"identities":[{"id":"gl","kind":"gitlab","host":"git.example.com","name":"Jane","email":"jane@example.com","sign_in":"token"}],"default":"gl"}}`
	if string(raw) != want {
		t.Errorf("bucket.json is\n%s\nwant\n%s", raw, want)
	}
}
