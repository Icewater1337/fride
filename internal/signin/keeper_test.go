package signin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/signin/standin"
	"github.com/Icewater1337/fride/internal/vault"
)

func keeper(t *testing.T) (*Keeper, *vault.Vault, string) {
	t.Helper()
	dir := t.TempDir()
	v := vault.Open(dir, vault.KeyFile(filepath.Join(dir, "key")))
	return NewKeeper(v), v, dir
}

// A login is renewed once however many ask for it at the same time, and what
// the vault holds is always the one that works.
func TestKeeperRenews(t *testing.T) {
	s := &standin.Server{Lasts: 4 * time.Second}
	host, _ := forge(t, s)
	ctx := context.Background()
	gl := Server{settings.GitLab, host}
	f, v := begin(t, settings.GitLab, host)
	s.Confirm(v.Code, true)
	until(t, f, "not done", func(v View) bool { return v.State == Done })
	first, _ := f.Login()

	k, kv, dir := keeper(t)
	if err := k.Set("work", "gl", first); err != nil {
		t.Fatal(err)
	}
	if l, renewed, err := k.Fresh(ctx, "work", "gl", gl); err != nil || renewed || l.Token != first.Token {
		t.Errorf("a new one was renewed: %v %v", renewed, err)
	}
	time.Sleep(time.Until(first.Expires) - 800*time.Millisecond)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			l, _, err := k.Fresh(ctx, "work", "gl", gl)
			if err != nil || l.Token == first.Token {
				t.Errorf("not renewed: %v", err)
			}
		})
	}
	wg.Wait()
	if s.Renewed != 1 {
		t.Errorf("renewed %d times", s.Renewed)
	}
	l, err := Read(kv, "work", "gl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gl.Who(ctx, l.Token, true); err != nil {
		t.Errorf("the vault's login: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "work", "vault.json")); len(b) == 0 || strings.Contains(string(b), l.Token) || strings.Contains(string(b), l.Refresh) {
		t.Error("the login is readable in the file")
	}

	// A server that ended it says so, and FrIDE does not go on asking.
	s.EndAll()
	time.Sleep(time.Until(l.Expires) - 800*time.Millisecond)
	if _, renewed, err := k.Fresh(ctx, "work", "gl", gl); err != nil || renewed {
		t.Errorf("%v %v", renewed, err)
	}
	if st := k.Status("work", "gl"); !st.Set || !st.Refused || !st.Renews || st.Account != "jane" {
		t.Errorf("%+v", st)
	}
	if st := NewKeeper(kv).Status("work", "gl"); !st.Refused {
		t.Error("after a restart it is forgotten that the login was refused")
	}
}

func TestKeeperWithoutTheServer(t *testing.T) {
	k, _, _ := keeper(t)
	ctx := context.Background()
	gone := Server{settings.GitLab, "127.0.0.1:1"}
	l := Login{Token: "a", OAuth: true, Refresh: "b", Expires: time.Now().Add(time.Minute)}
	if err := k.Set("work", "gl", l); err != nil {
		t.Fatal(err)
	}
	if got, renewed, err := k.Fresh(ctx, "work", "gl", gone); err != nil || renewed || got.Token != "a" {
		t.Errorf("%+v %v %v", got, renewed, err)
	}
	if st := k.Status("work", "gl"); st.Refused || st.Note == "" {
		t.Errorf("a server that is away: %+v", st)
	}
	if _, err := k.Check(ctx, "work", "gl", gone); err == nil || k.Status("work", "gl").Refused {
		t.Errorf("checked: %v, %+v", err, k.Status("work", "gl"))
	}
	if err := k.Set("work", "gl", Login{}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Login("work", "gl"); !errors.Is(err, vault.ErrNone) || k.Status("work", "gl").Set {
		t.Errorf("removed: %v", err)
	}
}

func TestKeeperChecks(t *testing.T) {
	s := &standin.Server{}
	host, _ := forge(t, s)
	ctx := context.Background()
	gh := Server{settings.GitHub, host}
	end := time.Now().Add(100 * time.Hour).UTC().Truncate(time.Second)
	s.AddToken("tok", end)
	k, _, _ := keeper(t)
	_ = k.Set("work", "gh", Login{Token: "tok"})
	if _, err := k.Check(ctx, "work", "gh", gh); err != nil {
		t.Fatal(err)
	}
	if st := k.Status("work", "gh"); !st.Expires.Equal(end) || st.Account != "jane" || st.Refused {
		t.Errorf("%+v", st)
	}
	s.EndAll()
	if _, err := k.Check(ctx, "work", "gh", gh); !errors.Is(err, ErrRefused) || !k.Status("work", "gh").Refused {
		t.Errorf("ended at the server: %v %+v", err, k.Status("work", "gh"))
	}
}
