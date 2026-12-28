package server

import (
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/move"
	"github.com/Icewater1337/fride/internal/store"
)

// A bucket's repository is the task's only when it comes from the same place:
// two of one name are not, and one without an address cannot follow.
func TestWhatAMoveIntoABucketNeeds(t *testing.T) {
	s := front(t, webEngines{}, "moves")
	main := config.Repo{Name: "api", Main: filepath.Join(t.TempDir(), "api")}
	if out, err := exec.Command("git", "init", "-q", main.Main).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	s.cfg.Repos = []config.Repo{main}
	origin := func(url string) {
		_ = exec.Command("git", "-C", main.Main, "remote", "remove", "origin").Run()
		if url != "" {
			if out, err := exec.Command("git", "-C", main.Main, "remote", "add", "origin", url).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		}
	}
	task := &store.Task{Slug: "t", Repos: []store.TaskRepo{{Name: "api"}}}
	b, err := s.buckets.m.Get("moves")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		here, there string
		has         bool
		problem     string
	}{
		{"git@git.example.com:shop/api.git", "https://git.example.com/shop/api.git", true, ""},
		{"https://git.example.com/shop/API", "https://git.example.com/shop/api.git", true, ""},
		{"https://git.example.com/shop/api.git", "", false, ""},
		{"https://git.example.com/shop/api.git", "https://git.example.com/other/api.git", true, "and the bucket's is"},
		{"https://git.example.com/shop/renamed.git", "", false, "folder's name"},
		{"", "", false, "no address"},
	} {
		origin(c.here)
		b.Repos = nil
		if c.there != "" {
			b.Repos = []string{c.there}
		}
		if err := s.buckets.m.Save(b); err != nil {
			t.Fatal(err)
		}
		look, err := s.lookMove(task, "@moves")
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(look.Problems, "; ")
		if (c.problem == "") != (got == "") || !strings.Contains(got, c.problem) {
			t.Errorf("%+v: %q", c, got)
		}
		if len(look.Repos) == 1 && look.Repos[0].There != c.has {
			t.Errorf("%+v: there=%v", c, look.Repos[0].There)
		}
	}
	for _, to := range []string{"@default", "@none", "studio", ""} {
		if _, err := s.lookMove(task, to); err == nil {
			t.Errorf("a move to %q is possible", to)
		}
	}
	// A name is not enough to delete it, and another's is not either.
	for _, confirm := range []string{"", "Moves", "default"} {
		w := httptest.NewRecorder()
		s.handleBuckets(w, httptest.NewRequest("DELETE", "/api/buckets/moves?confirm="+confirm, nil))
		if w.Code != 400 {
			t.Errorf("deleted with %q: %d", confirm, w.Code)
		}
	}
}

func TestCheckArrival(t *testing.T) {
	want := map[string]move.State{"api": {Head: "a", Tree: "b"}, "web": {Head: "c", Tree: "d"}}
	for _, c := range []struct {
		got map[string]move.State
		say string
	}{
		{map[string]move.State{"api": {Head: "a", Tree: "b"}, "web": {Head: "c", Tree: "d"}}, ""},
		{map[string]move.State{"api": {Head: "a", Tree: "b"}}, "web is at another commit"},
		{map[string]move.State{"api": {Head: "a", Tree: "x"}, "web": {Head: "c", Tree: "d"}}, "uncommitted work in api"},
	} {
		err := checkArrival(remote{}, "t", c.got, want)
		if (c.say == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.say) {
			t.Errorf("%v: %v", c.got, err)
		}
	}
}
