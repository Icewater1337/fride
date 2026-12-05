package mergesafety

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Icewater1337/fride/internal/forge"
	"github.com/Icewater1337/fride/internal/settings"
)

// fake answers `gh pr list` with one open pull request and records the rest.
type fake struct {
	list  string
	paths string
	calls []string
}

func (f *fake) run(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	if strings.HasPrefix(line, "git diff --name-only") {
		return []byte(f.paths), nil
	}
	if strings.HasPrefix(line, "gh pr list") {
		return []byte(f.list), nil
	}
	if strings.HasPrefix(line, "gh pr merge") || strings.HasPrefix(line, "gh pr update") {
		f.calls = append(f.calls, line)
	}
	return nil, nil
}

func pr(sha, state string) string {
	return fmt.Sprintf(`[{"number":7,"url":"https://github.com/o/r/pull/7","state":"OPEN","headRefName":"b",`+
		`"baseRefName":"main","headRefOid":"%s","mergeStateStatus":"%s","statusCheckRollup":[`+
		`{"__typename":"CheckRun","name":"t","status":"COMPLETED","conclusion":"SUCCESS"}]}]`, sha, state)
}

var on = (*settings.Settings)(nil).MergeSafetyOf("x")

func merge(f *fake, o Options) (Outcome, error) {
	return Merge(context.Background(), forge.Client{Run: f.run}, forge.Target{Kind: forge.GitHub, Branch: "b"}, o)
}

func TestMergePinsTheCheckedCommit(t *testing.T) {
	f := &fake{list: pr("abc123", "CLEAN")}
	out, err := merge(f, Options{MergeSafetyFor: on, Rand: never, Auto: true})
	if err != nil || !out.Merged {
		t.Fatalf("%v %+v", err, out)
	}
	if got := f.calls[0]; got != "gh pr merge 7 --merge --match-head-commit abc123" {
		t.Fatalf("got %q", got)
	}
	// Switched off, nothing is pinned.
	f.calls = nil
	_, _ = merge(f, Options{})
	if got := f.calls[0]; got != "gh pr merge 7 --merge" {
		t.Fatalf("got %q", got)
	}
}

func TestMergeRefusesAMovedHead(t *testing.T) {
	f := &fake{list: pr("new", "CLEAN")}
	_, err := merge(f, Options{MergeSafetyFor: on, Rand: never, Auto: true, Sha: "old"})
	if !errors.Is(err, ErrNotReady) || len(f.calls) != 0 {
		t.Fatalf("%v %v", err, f.calls)
	}
}

func TestMergeUpdatesABehindBranchAndWaits(t *testing.T) {
	f := &fake{list: pr("abc", "BEHIND")}
	out, err := merge(f, Options{MergeSafetyFor: on, Rand: never, Auto: true})
	if err != nil || !out.Updated || out.Merged || len(f.calls) != 1 || f.calls[0] != "gh pr update-branch 7" {
		t.Fatalf("%v %+v %v", err, out, f.calls)
	}
}

// By hand, a behind branch is warned about and merged: the brakes never block a person.
func TestMergeByHandOnlyWarns(t *testing.T) {
	f := &fake{list: pr("abc", "BEHIND")}
	out, err := merge(f, Options{MergeSafetyFor: on})
	if err != nil || !out.Merged || len(out.Warnings) != 1 {
		t.Fatalf("%v %+v", err, out)
	}
}

func TestMergeAutoNeedsGreenCI(t *testing.T) {
	f := &fake{list: strings.Replace(pr("abc", "CLEAN"), "SUCCESS", "FAILURE", 1)}
	if _, err := merge(f, Options{MergeSafetyFor: on, Rand: never, Auto: true}); !errors.Is(err, ErrNotReady) {
		t.Fatalf("%v", err)
	}
}

func TestGitLabCommands(t *testing.T) {
	g := forge.Target{Kind: forge.GitLab}
	if got := strings.Join(mergeCmd(g, 3, "squash", "abc", true, false), " "); got != "glab mr merge 3 --yes --squash --sha abc" {
		t.Fatal(got)
	}
	if got := strings.Join(updateCmd(g, 3), " "); got != "glab mr rebase 3" {
		t.Fatal(got)
	}
}

func TestMergeAutoEscalatesAProtectedPath(t *testing.T) {
	f := &fake{list: pr("abc", "CLEAN"), paths: ".github/workflows/ci.yml\n"}
	_, err := merge(f, Options{MergeSafetyFor: on, Rand: never, Auto: true})
	if !errors.Is(err, ErrNeedsOwner) || len(f.calls) != 0 {
		t.Fatalf("%v %v", err, f.calls)
	}
	// By hand the same change merges: the policy never blocks a person.
	if out, err := merge(f, Options{MergeSafetyFor: on}); err != nil || !out.Merged {
		t.Fatalf("%v %+v", err, out)
	}
}

func TestMergeAutoSpotCheckIsDeterministicPerCommit(t *testing.T) {
	f := &fake{list: pr("abc", "CLEAN")}
	a, b := Options{MergeSafetyFor: on, Auto: true}.rand("abc")(), Options{}.rand("abc")()
	if a != b {
		t.Fatal("same commit, different draw")
	}
	if _, err := merge(f, Options{MergeSafetyFor: on, Rand: always, Auto: true}); !errors.Is(err, ErrNeedsOwner) {
		t.Fatalf("%v", err)
	}
}
