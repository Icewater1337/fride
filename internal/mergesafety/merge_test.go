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
	diff  string
	calls []string
}

func (f *fake) run(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	if strings.HasPrefix(line, "git diff --name-only") {
		return []byte(f.paths), nil
	}
	if strings.HasPrefix(line, "git diff -U0") {
		return []byte(f.diff), nil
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

// A cancelled run never finished testing the change, so an agent may not merge it (#293).
func TestMergeAutoRefusesCancelledCI(t *testing.T) {
	f := &fake{list: strings.Replace(pr("abc", "CLEAN"), "SUCCESS", "CANCELLED", 1)}
	if _, err := merge(f, Options{MergeSafetyFor: on, Rand: never, Auto: true}); !errors.Is(err, ErrNotReady) || len(f.calls) != 0 {
		t.Fatalf("%v %v", err, f.calls)
	}
}

// A required status that never reported keeps the gate closed, alone or
// beside a failure, though it no longer holds back the failure's nudge (#311).
func TestMergeAutoRefusesAnExpectedStatus(t *testing.T) {
	expected := `{"__typename":"StatusContext","context":"legacy-ci","state":"EXPECTED"}`
	for name, list := range map[string]string{
		"alone":          strings.Replace(pr("abc", "CLEAN"), "]}]", ","+expected+"]}]", 1),
		"beside failure": strings.Replace(strings.Replace(pr("abc", "CLEAN"), "SUCCESS", "FAILURE", 1), "]}]", ","+expected+"]}]", 1),
	} {
		f := &fake{list: list}
		if _, err := merge(f, Options{MergeSafetyFor: on, Rand: never, Auto: true}); !errors.Is(err, ErrNotReady) || len(f.calls) != 0 {
			t.Errorf("%s: %v %v", name, err, f.calls)
		}
	}
}

// The diff's own '+' must not become the '+' of a phone number (#296).
func TestMergeAutoScansAddedContentWithoutDiffMarker(t *testing.T) {
	f := &fake{list: pr("abc", "CLEAN"), diff: "+++ b/data.csv\n+2026-12-06,ok\n"}
	if out, err := merge(f, Options{MergeSafetyFor: on, Rand: never, Auto: true}); err != nil || !out.Merged {
		t.Fatalf("date-led line: %v %+v", err, out)
	}
	f = &fake{list: pr("abc", "CLEAN"), diff: "+++ b/x.txt\n+call +49 170 1234567\n"}
	if _, err := merge(f, Options{MergeSafetyFor: on, Rand: never, Auto: true}); !errors.Is(err, ErrNeedsOwner) {
		t.Fatalf("real number: %v", err)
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
