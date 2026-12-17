package mergesafety

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// gitRemote is a bare remote with main, and a worktree cloned from it before
// the forge made a new head on the remote only, as gh pr update-branch does.
func gitRemote(t *testing.T) (dir, head string) {
	t.Helper()
	root := t.TempDir()
	g := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	remote, work, forgeSide := root+"/r.git", root+"/w", root+"/f"
	g(root, "init", "-q", "--bare", "-b", "main", remote)
	g(root, "clone", "-q", remote, work)
	g(work, "commit", "-q", "--allow-empty", "-m", "base")
	g(work, "push", "-q", "origin", "HEAD:main", "HEAD:b")
	g(root, "clone", "-q", "-b", "b", remote, forgeSide)
	if err := os.WriteFile(forgeSide+"/x.txt", []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g(forgeSide, "add", "x.txt")
	g(forgeSide, "commit", "-q", "-m", "Merge branch 'main' into b")
	g(forgeSide, "push", "-q", "origin", "HEAD:b")
	return work, g(forgeSide, "rev-parse", "HEAD")
}

// withGit runs git for real in the worktree and the forge tool through f.
func withGit(f *fake) forge.Runner {
	return func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
		if name == "git" {
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir = dir
			return cmd.Output()
		}
		return f.run(ctx, dir, env, name, args...)
	}
}

// After 'behind -> updated' the head is the forge's, never fetched into the
// worktree; the next merge --auto fetches it and lets the policy decide (#326).
func TestMergeAutoFetchesAHeadTheForgeMade(t *testing.T) {
	dir, head := gitRemote(t)
	f := &fake{list: pr(head, "CLEAN")}
	tgt := forge.Target{Kind: forge.GitHub, Branch: "b", Dir: dir}
	out, err := Merge(context.Background(), forge.Client{Run: withGit(f)}, tgt, Options{MergeSafetyFor: on, Rand: never, Auto: true})
	if err != nil || !out.Merged || f.calls[0] != "gh pr merge 7 --merge --match-head-commit "+head {
		t.Fatalf("%v %+v %v", err, out, f.calls)
	}
}

// A head that no fetch brings in still goes to the owner.
func TestMergeAutoEscalatesAnUnfetchableHead(t *testing.T) {
	dir, _ := gitRemote(t)
	missing := strings.Repeat("1", 40)
	f := &fake{list: pr(missing, "CLEAN")}
	tgt := forge.Target{Kind: forge.GitHub, Branch: "b", Dir: dir}
	_, err := Merge(context.Background(), forge.Client{Run: withGit(f)}, tgt, Options{MergeSafetyFor: on, Rand: never, Auto: true})
	if !errors.Is(err, ErrNeedsOwner) || len(f.calls) != 0 {
		t.Fatalf("%v %v", err, f.calls)
	}
}

// A forge that will not serve the bare SHA is asked for the pull request's head ref.
func TestReadChangeFallsBackToTheHeadRef(t *testing.T) {
	for kind, ref := range map[string]string{forge.GitHub: "pull/7/head", forge.GitLab: "merge-requests/7/head"} {
		var fetches []string
		run := func(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, error) {
			line := name + " " + strings.Join(args, " ")
			switch {
			case strings.HasPrefix(line, "git fetch"):
				fetches = append(fetches, line)
				if strings.HasSuffix(line, " abc") {
					return nil, errors.New("not our ref")
				}
			case strings.HasPrefix(line, "git cat-file") && len(fetches) == 0:
				return nil, errors.New("missing")
			}
			return nil, nil
		}
		_, err := readChange(context.Background(), forge.Client{Run: run}, forge.Target{Kind: kind}, &forge.PR{Number: 7, Base: "main"}, "abc")
		if err != nil || len(fetches) != 2 || fetches[1] != "git fetch --quiet origin main "+ref {
			t.Errorf("%s: %v %v", kind, err, fetches)
		}
	}
}
