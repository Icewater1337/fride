package main

import (
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"context"
	"encoding/json"
	"fmt"
	"github.com/Icewater1337/fride/internal/atomicfile"
	"github.com/Icewater1337/fride/internal/mergesafety"
	"os"
	"os/signal"
	"syscall"

	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/forge"
	"github.com/Icewater1337/fride/internal/gitid"
	"github.com/Icewater1337/fride/internal/review"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/store"
)

// `fride proof` and `fride pr` run in the agent's own process, inside its
// workspace: the build and the tests are the agent's to wait for and to read,
// and the push and the forge tool act as the task's git identity, which that
// process already carries.

// proofTargets are the task's repositories with a worktree, as the review
// reads them, with their commands from config.json.
func proofTargets(cfg *config.Config, t *store.Task) []review.Target {
	var out []review.Target
	for _, sp := range review.Specs(cfg, t) {
		rs := cfg.Settings.Repo(sp.Name)
		out = append(out, review.Target{RepoSpec: sp, Build: rs.Build, Test: rs.Test, Checks: rs.Checks, CI: rs.CIProof()})
	}
	return out
}

// interruptible is a context a Ctrl-C cancels, so a build killed by hand
// takes its whole process group with it.
func interruptible() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// cmdProof runs the proof and prints it: what ran on stderr, the Markdown for
// a pull request's description on stdout.
func cmdProof(cfg *config.Config, st *store.Store, args []string) {
	asJSON, args := flagBool(args, "--json")
	t := resolveTask(cfg, st, args)
	ctx, stop := interruptible()
	defer stop()
	p, err := proveAndRecord(ctx, cfg, t.Slug, proofTargets(cfg, t))
	check(err)
	if asJSON {
		b, _ := json.MarshalIndent(p, "", "  ")
		fmt.Println(string(b))
	} else {
		fmt.Print(p.Markdown())
	}
	if !p.OK {
		fmt.Fprintln(os.Stderr, "fride: the proof failed: "+proofFailure(p))
		os.Exit(1)
	}
}

// proveAndRecord takes the proof and records it, for the stall brake too. An
// interrupted run is no verdict: it records nothing and is ErrInterrupted.
func proveAndRecord(ctx context.Context, cfg *config.Config, slug string, targets []review.Target) (review.Proof, error) {
	p := review.TakeProof(ctx, targets, os.Stderr)
	if ctx.Err() != nil {
		return p, review.ErrInterrupted
	}
	if err := review.SaveProof(cfg, slug, p); err != nil {
		return p, err
	}
	brakeProof(cfg, slug, p)
	return p, nil
}

func proofFailure(p review.Proof) string {
	if p.Err != "" {
		return p.Err
	}
	for _, r := range p.Repos {
		for _, c := range r.Checks {
			if !c.OK && !c.PreExisting {
				return fmt.Sprintf("%s %s (%s)", r.Repo, c.Kind, c.Command)
			}
		}
		if r.Err != "" {
			return r.Repo + ": " + r.Err
		}
	}
	return "see above"
}

// cmdPR is `fride pr`: prove, push, open or update the pull request.
func cmdPR(cfg *config.Config, st *store.Store, args []string) {
	title, args := flagValue(args, "--title")
	body, args := flagValue(args, "--body")
	bodyFile, args := flagValue(args, "--body-file")
	if bodyFile != "" {
		b, err := os.ReadFile(bodyFile)
		check(err)
		body = string(b)
	}
	t := resolveTask(cfg, st, args)
	env, err := gitid.ForID(cfg.Settings, cfg.StateDir, t.GitIdentity)
	check(err)
	opt := review.PROptions{
		Title: title, Body: body, Env: env, Log: os.Stderr,
		Forge: func(dir string) review.Forge { return forgeFor(cfg.Settings, dir) },
		Gate:  func() review.Gate { return review.GateFor(cfg, t) },
	}
	ctx, stop := interruptible()
	defer stop()
	res, err := review.OpenPR(ctx, cfg, t.Slug, proofTargets(cfg, t), opt)
	if err == review.ErrProofFailed {
		brakeProof(cfg, t.Slug, res.Proof)
		fmt.Print(res.Proof.Markdown())
		check(fmt.Errorf("%v: %s. Fix the cause, commit, and run `fride pr` again", err, proofFailure(res.Proof)))
	}
	check(err)
	if res.Proof.OK {
		brakeProof(cfg, t.Slug, res.Proof) // a green proof clears the count
	}
	// OpenPR has printed each link as it opened its pull request.
	r := res.Proof.PR
	if r.Needs != "" {
		fmt.Printf("\nOpen for review is not approved: %s. The proof counts as no approval; a person gives it "+
			"in the Review tab, and the task is not Done before.\n", r.Needs)
	}
}

// forgeFor picks gh or glab for a worktree the way the pull request watcher
// places its origin (forge.Locate: the kind of the git identity of its host,
// else the host's name), so the pull request opened here is the one followed
// there. A host neither places gets gh, which says so itself if it is wrong.
func forgeFor(st *settings.Settings, dir string) review.Forge {
	if kind, _, _ := forge.Locate(st.GitIdentities(), gitid.Origin(dir)); kind == forge.GitLab {
		return review.Forge{Kind: "glab"}
	}
	return review.Forge{Kind: "gh"}
}

// brakeProof counts a proof run for the stall brake (mergesafety.Ledger):
// a failed run adds to the task's count, a green one clears it. When the same
// failure comes back or the cap is reached it tells the agent to stop and the
// owner as news. It never fails the proof or the command: a person running
// `fride proof` by hand is only warned.
func brakeProof(cfg *config.Config, slug string, p review.Proof) {
	path := filepath.Join(cfg.StateDir, "merge-safety", slug+".json")
	var l mergesafety.Ledger
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &l)
	}
	defer func() { _ = atomicfile.WriteJSON(path, l, 0o644) }()
	if p.OK {
		l.Success()
		return
	}
	repo, failed, parts := "", false, []string{p.Err}
	for _, r := range p.Repos {
		if r.Err != "" {
			parts = append(parts, r.Repo, r.Err)
		}
		for _, c := range r.Checks {
			if !c.OK && !c.PreExisting { // a pre-existing failure is not this proof's, as in passed()
				parts = append(parts, r.Repo, c.Kind, c.Part, c.Command, tailLines(c.Output, 20))
			}
		}
		if len(parts) > 1 && !failed {
			repo, failed = r.Repo, true // the first failing repo's settings apply
		}
	}
	if !failed {
		return // nothing to prove: no repo failed, so there is nothing to count
	}
	b := cfg.Settings.MergeSafetyOf(repo)
	if !b.StallBrake {
		return
	}
	why := l.Failure(mergesafety.Fingerprint(parts...), b.MaxFailedRuns)
	if why == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "fride: NOT CONVERGING (%d failed proof runs): %s. Stop retrying: tell the user what you "+
		"tried and what still fails, and wait for their decision.\n", l.Fails, why)
	text := fmt.Sprintf("%s: not converging: the proof failed %d times, and %s. The agent was told to stop. "+
		"Look at it in the task's tab.", slug, l.Fails, why)
	if err := serverCall(http.MethodPost, "/api/orchestrator/escalate", map[string]string{"task": slug, "text": text}, nil, 10*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "fride: could not tell the owner (%v)\n", err)
	}
}

// tailLines is the last n lines of s.
func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
