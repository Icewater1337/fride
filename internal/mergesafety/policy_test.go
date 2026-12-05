package mergesafety

import (
	"strings"
	"testing"

	"github.com/Icewater1337/fride/internal/settings"
)

var all = (*settings.Settings)(nil).MergeSafetyOf("x")

func never() float64  { return 0.99 }
func always() float64 { return 0 }

func TestPlainChangeAutoMerges(t *testing.T) {
	d := Decide(all, Change{Paths: []string{"internal/forge/forge.go", "main.go"}, Added: "+x := 1"}, never)
	if !d.Auto {
		t.Fatalf("%+v", d)
	}
}

// FrIDE's own repo is not escalated by being FrIDE's own.
func TestOwnRepoIsNotProtectedByItself(t *testing.T) {
	d := Decide(all, Change{Paths: []string{"internal/review/rounds.go", "AGENTS.md", "docs/CONFIG.md"}}, never)
	if !d.Auto {
		t.Fatalf("%+v", d)
	}
}

func TestProtectedPathsEscalate(t *testing.T) {
	for _, p := range []string{".github/workflows/ci.yml", "svc/auth/login.go", "db/migrations/001.sql",
		"config/credentials.json", "sandbox/profile.sb", "api/.env.local", "pkg/oauth_secrets.go"} {
		if d := Decide(all, Change{Paths: []string{p}}, never); d.Auto {
			t.Errorf("%s was not escalated", p)
		}
	}
}

func TestPersonalInfoBlocks(t *testing.T) {
	for name, c := range map[string]Change{
		"email in diff": {Added: "+contact: jane.doe@corp.io"},
		"home path":     {Added: "+dir := \"/Users/jane/src\""},
		"message path":  {Messages: "fix in /home/jane/work"},
		"whatsapp jid":  {Body: "sent to 491701234567@s.whatsapp.net"},
		"phone":         {Added: "+call +49 170 1234567"},
		"private ip":    {Added: "+host = 192.168.1.20"},
		"tailnet ip":    {Body: "box at 100.101.102.103"},
		"token":         {Added: "+ghp_" + strings.Repeat("a", 30)},
		"private key":   {Added: "+-----BEGIN RSA PRIVATE KEY-----"},
		"deny pattern":  {Body: "thanks to Jane"},
	} {
		p := all
		p.DenyPatterns = []string{`\bjane\b`}
		if name == "deny pattern" {
			p.DenyPatterns = []string{`\bjane\b`}
		}
		d := Decide(p, c, never)
		if d.Auto {
			t.Errorf("%s: not blocked", name)
		}
	}
}

func TestPersonalInfoAllowsPlaceholders(t *testing.T) {
	c := Change{Added: "+Co-Authored-By: Claude <noreply@anthropic.com>\n+mail a@example.com, /home/user/x, ssh git@github.com:o/r, 127.0.0.1",
		Messages: "x <12345+bot@users.noreply.github.com>"}
	if f := PersonalInfo(nil, c.Added, c.Messages); len(f) != 0 {
		t.Fatalf("%v", f)
	}
}

func TestPersonalInfoCanBeSwitchedOff(t *testing.T) {
	p := all
	p.PersonalInfoCheck = false
	if d := Decide(p, Change{Added: "+jane@corp.io"}, never); !d.Auto {
		t.Fatalf("%+v", d)
	}
}

func TestBadDenyPatternBlocks(t *testing.T) {
	p := all
	p.DenyPatterns = []string{"("}
	if d := Decide(p, Change{}, never); d.Auto {
		t.Fatal("an unusable pattern must not silently pass")
	}
}

func TestSpotCheckIsInjectedAndOnlyDrawnWhenOtherwiseAuto(t *testing.T) {
	if d := Decide(all, Change{}, always); d.Auto {
		t.Fatal("draw below 20% must escalate")
	}
	if d := Decide(all, Change{}, never); !d.Auto {
		t.Fatal("draw above 20% must merge")
	}
	p := all
	p.SpotCheck = 0
	if d := Decide(p, Change{}, always); !d.Auto {
		t.Fatal("spotCheck 0 is off")
	}
	called := false
	Decide(all, Change{Paths: []string{".github/x"}}, func() float64 { called = true; return 1 })
	if called {
		t.Fatal("no draw when already escalated")
	}
}

func TestAutoMergeOffAlwaysEscalates(t *testing.T) {
	p := all
	p.AutoMerge = false
	if d := Decide(p, Change{}, never); d.Auto {
		t.Fatal("autoMerge false must escalate")
	}
}
