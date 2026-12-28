package signin

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/signin/standin"
)

func TestMain(m *testing.M) {
	if tool := os.Getenv(standin.ToolEnv); tool != "" {
		os.Exit(standin.Tool(tool, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// forge is a stand-in server, with a gh and a glab for it on the PATH and a
// TMPDIR that shows what a sign-in leaves behind.
func forge(t *testing.T, s *standin.Server) (host, tmp string) {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	bin, tmp := t.TempDir(), t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := standin.Install(bin, exe); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("TMPDIR", tmp)
	return strings.TrimPrefix(srv.URL, "http://"), tmp
}

func empty(t *testing.T, dir string) {
	t.Helper()
	if l, _ := os.ReadDir(dir); len(l) > 0 {
		t.Errorf("left behind: %v", l)
	}
}

// until waits for the flow to say so.
func until(t *testing.T, f *Flow, what string, ok func(View) bool) View {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if v := f.View(); ok(v) {
			return v
		} else if time.Now().After(end) {
			t.Fatalf("%s: %+v", what, v)
		}
	}
}

func begin(t *testing.T, kind, host string) (*Flow, View) {
	t.Helper()
	f, err := Start(context.Background(), Server{kind, host}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Cancel)
	return f, until(t, f, "no code", func(v View) bool { return v.Code != "" && v.URL != "" })
}

func TestSignInWithACode(t *testing.T) {
	for _, kind := range []string{settings.GitHub, settings.GitLab} {
		t.Run(kind, func(t *testing.T) {
			s := &standin.Server{}
			host, tmp := forge(t, s)
			f, v := begin(t, kind, host)
			if v.State != Waiting || v.URL != "http://"+host+"/device" {
				t.Errorf("%+v", v)
			}
			if _, ok := f.Login(); ok {
				t.Error("a login before you confirmed it")
			}
			if s.Confirm("WRONG-CODE", true) {
				t.Fatal("the server took a wrong code")
			}
			time.Sleep(100 * time.Millisecond)
			if got := f.View(); got.State != Waiting || got.Code != v.Code {
				t.Errorf("after a wrong code: %+v", got)
			}
			s.Confirm(v.Code, true)
			v = until(t, f, "not done", func(v View) bool { return v.State != Waiting })
			l, ok := f.Login()
			if v.State != Done || !ok || l.Token == "" || !l.OAuth || l.Account != "jane" || v.Account.Name != "Jane of the server" {
				t.Fatalf("%+v %v", v, ok)
			}
			if gl := kind == settings.GitLab; gl != (l.Refresh != "") || gl != !l.Expires.IsZero() {
				t.Errorf("refresh %v, expires %v", l.Refresh != "", l.Expires)
			}
			<-f.over
			empty(t, tmp)
		})
	}
}

func TestSignInsThatFail(t *testing.T) {
	s := &standin.Server{}
	host, tmp := forge(t, s)
	f, v := begin(t, settings.GitLab, host)
	s.Confirm(v.Code, false)
	if v = until(t, f, "declined", func(v View) bool { return v.State != Waiting }); v.State != Failed || !strings.Contains(v.Error, "access_denied") || v.Code != "" {
		t.Errorf("declined: %+v", v)
	}
	f, _ = begin(t, settings.GitHub, host)
	f.Cancel()
	if v := f.View(); v.State != Failed || v.Error != "cancelled" {
		t.Errorf("cancelled: %+v", v)
	}
	empty(t, tmp)
}

// What a server or this computer lacks is said before any code is shown.
func TestWhatASignInNeeds(t *testing.T) {
	s := &standin.Server{Apps: []string{"mine"}}
	host, tmp := forge(t, s)
	ctx := context.Background()
	gl := Server{settings.GitLab, host}
	var app *NeedsApp
	if _, err := Start(ctx, gl, ""); !errors.As(err, &app) || !strings.HasPrefix(app.Page, "http://"+host+"/") {
		t.Errorf("a server without the application: %v", err)
	}
	if _, err := Start(ctx, gl, "other"); err == nil || errors.As(err, &app) || !strings.Contains(err.Error(), "application ID") {
		t.Errorf("a wrong application: %v", err)
	}
	f, err := Start(ctx, gl, "mine")
	if err != nil {
		t.Fatal(err)
	}
	v := until(t, f, "no code", func(v View) bool { return v.Code != "" })
	s.Confirm(v.Code, true)
	until(t, f, "not done", func(v View) bool { return v.State == Done })
	if l, _ := f.Login(); l.ClientID != "mine" {
		t.Errorf("the login forgot its application: %q", l.ClientID)
	}
	s.Old = true
	if _, err := Start(ctx, gl, ""); err == nil || !strings.Contains(err.Error(), "17.9") {
		t.Errorf("an old server: %v", err)
	}
	if _, err := Start(ctx, Server{settings.Generic, host}, ""); err == nil {
		t.Error("a server that is neither")
	}
	t.Setenv("PATH", tmp)
	t.Setenv("HOME", tmp)
	defer func(p []string) { toolPlaces = p }(toolPlaces)
	toolPlaces = nil
	var miss *Missing
	if _, err := Start(ctx, gl, ""); !errors.As(err, &miss) || miss.Command == "" {
		t.Errorf("without glab: %v", err)
	}
	empty(t, tmp)
}

func TestAccessTokens(t *testing.T) {
	s := &standin.Server{}
	host, _ := forge(t, s)
	ctx := context.Background()
	end := time.Now().Add(200 * time.Hour).UTC().Truncate(24 * time.Hour)
	s.AddToken("glpat-x", end)
	for _, kind := range []string{settings.GitHub, settings.GitLab} {
		f, err := WithToken(ctx, Server{kind, host}, "glpat-x")
		if err != nil {
			t.Fatal(err)
		}
		if v := f.View(); v.State != Done || v.Account.Login != "jane" || !v.Account.Expires.Equal(end) {
			t.Errorf("%s: %+v, want it to end %s", kind, v, end)
		}
		f.Cancel() // does nothing, and does not hang
		if _, err := WithToken(ctx, Server{kind, host}, "wrong"); !errors.Is(err, ErrRefused) {
			t.Errorf("%s, a wrong token: %v", kind, err)
		}
	}
	if _, err := WithToken(ctx, Server{settings.GitHub, "127.0.0.1:1"}, "secret-x"); err == nil || strings.Contains(err.Error(), "secret-x") {
		t.Errorf("a server that is not there: %v", err)
	}
}

func TestRenewing(t *testing.T) {
	s := &standin.Server{}
	host, _ := forge(t, s)
	ctx := context.Background()
	gl := Server{settings.GitLab, host}
	f, v := begin(t, settings.GitLab, host)
	s.Confirm(v.Code, true)
	until(t, f, "not done", func(v View) bool { return v.State == Done })
	old, _ := f.Login()
	l, err := gl.Renew(ctx, old)
	if err != nil || l.Token == old.Token || l.Refresh == old.Refresh || time.Until(l.Expires) < time.Hour || l.Account != "jane" {
		t.Fatalf("%v; new token %v, new refresh %v, until %v", err, l.Token != old.Token, l.Refresh != old.Refresh, l.Expires)
	}
	if _, err := gl.Who(ctx, old.Token, true); !errors.Is(err, ErrRefused) {
		t.Errorf("the old token: %v", err)
	}
	if _, err := gl.Renew(ctx, old); !errors.Is(err, ErrRefused) {
		t.Errorf("the old refresh token: %v", err)
	}
	if err := gl.Revoke(ctx, l); err != nil {
		t.Fatal(err)
	}
	if _, err := gl.Who(ctx, l.Token, true); !errors.Is(err, ErrRefused) {
		t.Errorf("after it was ended: %v", err)
	}
}

func bare(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, n := range names {
		if out, err := exec.Command("git", "init", "-q", "--bare", filepath.Join(root, n+".git")).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
}

func TestWhatALoginMayDo(t *testing.T) {
	root := t.TempDir()
	bare(t, root, "shop/api", "shop/web")
	s := &standin.Server{Repos: root, ReadOnly: []string{"shop/web"}}
	host, _ := forge(t, s)
	ctx := context.Background()
	s.AddToken("tok", time.Time{})
	for repo, want := range map[string]Access{"shop/api.git": {true, true}, "shop/web.git": {true, false}} {
		if a, err := Try(ctx, "http://"+host+"/"+repo, "x", "tok"); err != nil || a != want {
			t.Errorf("%s: %+v %v", repo, a, err)
		}
	}
	if a, err := Try(ctx, "http://"+host+"/shop/api.git", "x", "wrong"); err != nil || a.Read || a.Push {
		t.Errorf("a wrong token: %+v %v", a, err)
	}
	for _, kind := range []string{settings.GitHub, settings.GitLab} {
		l, err := Server{kind, host}.Repos(ctx, "tok", false)
		if err != nil || len(l) != 2 || l[0].Name != "shop/api" || !l[0].Push || l[1].Push {
			t.Errorf("%s: %+v %v", kind, l, err)
		}
	}
}
