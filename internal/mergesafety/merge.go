// Package mergesafety holds the brakes on an agent merging its own pull
// request: the pinned merge and base check here, and (see policy.go and
// brake.go) the auto-merge policy and the stall brake.
//
// Every brake is a switch in config.json (settings.MergeSafety). A merge by
// hand is never blocked by one: it is warned about, and goes ahead.
package mergesafety

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"

	"github.com/Icewater1337/fride/internal/forge"
	"github.com/Icewater1337/fride/internal/settings"
)

// ErrNeedsOwner is wrapped by the refusal to merge on an agent's own say-so:
// the policy sends the change to the owner. Its text lists why.
var ErrNeedsOwner = errors.New("needs the owner")

// ErrNotReady is wrapped by every refusal to merge an agent's pull request.
var ErrNotReady = errors.New("not ready to merge")

// Options says how to merge.
type Options struct {
	settings.MergeSafetyFor
	// Auto is an agent merging on its own. Without it a person is at the
	// keyboard, and what would stop an agent only warns.
	Auto bool
	// Method is merge (default), squash or rebase.
	Method string
	// Rand is the spot-check's random source, [0,1). Nil: derived from the
	// head commit, so asking again about the same commit gets the same draw
	// and a retry cannot slip past it.
	Rand func() float64
	// DeleteBranch removes the source branch after the merge.
	DeleteBranch bool
	// Sha is the commit the caller saw pass; "" means the head now.
	Sha string
}

// Outcome is what Merge did.
type Outcome struct {
	Merged bool
	// Updated: the base had moved, the branch was updated and CI has to run
	// again; merge once it is green.
	Updated  bool
	PR       *forge.PR
	Warnings []string
}

// Merge merges the pull request of t's branch: only the commit that passed
// (gh pr merge --match-head-commit; glab mr merge --sha), so a push that
// landed after CI was read cannot ride along.
func Merge(ctx context.Context, c forge.Client, t forge.Target, o Options) (Outcome, error) {
	// Lookup can return a pull request with an error when only part of it
	// (review threads, a log) could be read; state, head and CI are enough.
	pr, err := c.Lookup(ctx, t, nil, false)
	if pr == nil && err != nil {
		return Outcome{}, err
	}
	if pr == nil {
		return Outcome{}, fmt.Errorf("%w: branch %s has no pull request", ErrNotReady, t.Branch)
	}
	out := Outcome{PR: pr}
	if pr.State != forge.Open {
		return out, fmt.Errorf("%w: %s is %s", ErrNotReady, pr.Name(), pr.State)
	}
	if o.Sha != "" && pr.HeadSHA != "" && o.Sha != pr.HeadSHA {
		return out, fmt.Errorf("%w: %s is at %s, not the %s that was checked", ErrNotReady, pr.Name(), short(pr.HeadSHA), short(o.Sha))
	}
	sha := pr.HeadSHA
	if o.Sha != "" {
		sha = o.Sha
	}
	// stop refuses an agent and only warns a person.
	stop := func(msg string) error {
		if o.Auto {
			return fmt.Errorf("%w: %s", ErrNotReady, msg)
		}
		out.Warnings = append(out.Warnings, msg)
		return nil
	}
	if pr.CI != forge.CIPassed {
		if err := stop(fmt.Sprintf("CI of %s is %q, not passed", pr.Name(), pr.CI)); err != nil {
			return out, err
		}
	}
	if o.Auto {
		c2, err := readChange(ctx, c, t, pr, sha)
		d := Decide(o.MergeSafetyFor, c2, o.rand(sha))
		if err != nil {
			// What cannot be read cannot be cleared.
			d.Auto, d.Reasons = false, append(d.Reasons, "the change could not be read: "+err.Error())
		}
		if !d.Auto {
			return out, fmt.Errorf("%w: %w: %s", ErrNotReady, ErrNeedsOwner, strings.Join(d.Reasons, "; "))
		}
	}
	if o.BaseCheck && pr.Behind {
		if o.Auto {
			if _, err := run(ctx, c, t, updateCmd(t, pr.Number)); err != nil {
				return out, err
			}
			out.Updated = true
			return out, nil
		}
		out.Warnings = append(out.Warnings, pr.Name()+" is behind "+pr.Base+"; CI did not run on what merging makes")
	}
	_, err = run(ctx, c, t, mergeCmd(t, pr.Number, o.Method, sha, o.PinnedMerge, o.DeleteBranch))
	out.Merged = err == nil
	return out, err
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// updateCmd brings the branch up to date with its base.
func updateCmd(t forge.Target, n int) []string {
	if t.Kind == forge.GitLab {
		return []string{"glab", "mr", "rebase", strconv.Itoa(n)}
	}
	return []string{"gh", "pr", "update-branch", strconv.Itoa(n)}
}

func mergeCmd(t forge.Target, n int, method, sha string, pin, del bool) []string {
	if method == "" {
		method = "merge"
	}
	num := strconv.Itoa(n)
	if t.Kind == forge.GitLab {
		cmd := []string{"glab", "mr", "merge", num, "--yes"}
		switch method {
		case "squash":
			cmd = append(cmd, "--squash")
		case "rebase":
			cmd = append(cmd, "--rebase")
		}
		if del {
			cmd = append(cmd, "--remove-source-branch")
		}
		if pin {
			cmd = append(cmd, "--sha", sha)
		}
		return cmd
	}
	cmd := []string{"gh", "pr", "merge", num, "--" + method}
	if del {
		cmd = append(cmd, "--delete-branch")
	}
	if pin {
		cmd = append(cmd, "--match-head-commit", sha)
	}
	return cmd
}

func run(ctx context.Context, c forge.Client, t forge.Target, cmd []string) ([]byte, error) {
	return c.Run(ctx, t.Dir, t.Env, cmd[0], cmd[1:]...)
}

func (o Options) rand(sha string) func() float64 {
	if o.Rand != nil {
		return o.Rand
	}
	h := fnv.New32a()
	h.Write([]byte(sha))
	return func() float64 { return float64(h.Sum32()) / (1 << 32) }
}

// readChange reads what merging sha would land: paths, added lines and commit
// messages through git in the task's worktree, and the description through
// the forge tool. The worktree has sha when the agent pushed it, but not when
// the forge made it (gh pr update-branch, glab mr rebase): then it is fetched,
// with the base, which moved too. Still missing after that, it is an error.
func readChange(ctx context.Context, c forge.Client, t forge.Target, pr *forge.PR, sha string) (Change, error) {
	git := func(args ...string) (string, error) {
		b, err := c.Run(ctx, t.Dir, t.Env, "git", args...)
		return string(b), err
	}
	base := "origin/" + pr.Base
	var ch Change
	var err error
	if _, err = git("cat-file", "-e", sha+"^{commit}"); err != nil {
		if _, err = git("fetch", "--quiet", "origin", pr.Base, sha); err != nil {
			// A forge that will not serve a bare SHA serves the pull request's head ref.
			ref := fmt.Sprintf("pull/%d/head", pr.Number)
			if t.Kind == forge.GitLab {
				ref = fmt.Sprintf("merge-requests/%d/head", pr.Number)
			}
			_, _ = git("fetch", "--quiet", "origin", pr.Base, ref)
		}
		// The ref may have moved past sha; only sha itself is ever judged.
		if _, err = git("cat-file", "-e", sha+"^{commit}"); err != nil {
			return ch, fmt.Errorf("commit %s is not in the worktree, even after a fetch", short(sha))
		}
	}
	var paths, diff string
	if paths, err = git("diff", "--name-only", base+"..."+sha); err != nil {
		return ch, err
	}
	ch.Paths = strings.Fields(paths)
	if diff, err = git("diff", "-U0", base+"..."+sha); err != nil {
		return ch, err
	}
	var added []string
	for _, l := range strings.Split(diff, "\n") {
		if strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++") {
			added = append(added, l[1:]) // the diff's '+' would read as a phone number's
		}
	}
	ch.Added = strings.Join(added, "\n")
	if ch.Messages, err = git("log", "--format=%B", base+".."+sha); err != nil {
		return ch, err
	}
	body := []string{"gh", "pr", "view", fmt.Sprint(pr.Number), "--json", "body", "--jq", ".body"}
	if t.Kind == forge.GitLab {
		body = []string{"glab", "mr", "view", fmt.Sprint(pr.Number)}
	}
	b, err := run(ctx, c, t, body)
	ch.Body = string(b)
	return ch, err
}
