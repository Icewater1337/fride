package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/forge"
	"github.com/Icewater1337/fride/internal/gitid"
	"github.com/Icewater1337/fride/internal/handed"
	"github.com/Icewater1337/fride/internal/mergesafety"
	"github.com/Icewater1337/fride/internal/store"
)

// cmdMerge is `fride merge [task] [--auto] [--squash|--rebase] [--sha <sha>]`:
// merge the task's pull requests, pinned to the commit that was checked
// (internal/mergesafety). --auto is an agent merging on its own, which the
// brakes may refuse; without it a person is merging and they only warn.
func cmdMerge(cfg *config.Config, st *store.Store, args []string) {
	auto, args := flagBool(args, "--auto")
	squash, args := flagBool(args, "--squash")
	rebase, args := flagBool(args, "--rebase")
	del, args := flagBool(args, "--delete-branch")
	sha, args := flagValue(args, "--sha")
	method := "merge"
	if squash {
		method = "squash"
	} else if rebase {
		method = "rebase"
	}
	t := resolveTask(cfg, st, args)
	env, err := gitid.ForID(cfg.Settings, cfg.StateDir, t.GitIdentity)
	check(err)
	if handed.Has(t.Slug) {
		env = nil // this process has it, with tokens of its own on top
	}
	ctx, stop := interruptible()
	defer stop()
	failed := false
	for _, r := range t.Repos {
		dir := cfg.RepoDir(t.Slug, r.Name)
		kind, host, project := forge.Locate(cfg.Settings.GitIdentities(), gitid.Origin(dir))
		if kind == "" {
			continue
		}
		tg := forge.Target{Repo: r.Name, Dir: dir, Branch: r.Branch, Kind: kind, Host: host, Project: project, Env: env}
		o := mergesafety.Options{MergeSafetyFor: cfg.Settings.MergeSafetyOf(r.Name), Auto: auto, Method: method, DeleteBranch: del, Sha: sha}
		out, err := mergesafety.Merge(ctx, forge.Client{Run: forge.Exec}, tg, o)
		for _, w := range out.Warnings {
			fmt.Fprintf(os.Stderr, "fride: warning (%s): %s\n", r.Name, w)
		}
		switch {
		case out.Merged:
			fmt.Printf("%s: merged %s\n", r.Name, out.PR.Name())
		case out.Updated:
			fmt.Printf("%s: %s was behind %s; updated its branch. Wait for CI to pass again on the new head, then run `fride merge --auto` again.\n",
				r.Name, out.PR.Name(), out.PR.Base)
		case errors.Is(err, mergesafety.ErrNeedsOwner):
			// The agent stops; the owner hears of it and merges by hand.
			msg := fmt.Sprintf("%s (%s): an agent may not merge this on its own: %v. Review it and merge it by hand (`fride merge %s`).",
				t.Slug, r.Name, err, t.Slug)
			if e := serverCall(http.MethodPost, "/api/orchestrator/escalate", map[string]string{"task": t.Slug, "text": msg}, nil, 10*time.Second); e != nil {
				fmt.Fprintf(os.Stderr, "fride: could not tell the owner (%v)\n", e)
			}
			fmt.Fprintf(os.Stderr, "fride: %s: %v\nThe owner has been told. Stop here: do not merge it another way.\n", r.Name, err)
			failed = true
		case err != nil:
			fmt.Fprintf(os.Stderr, "fride: %s: %v\n", r.Name, err)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}
