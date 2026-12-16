package server

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/Icewater1337/fride/internal/forge"
	"github.com/Icewater1337/fride/internal/gitid"
	"github.com/Icewater1337/fride/internal/store"

	"github.com/Icewater1337/fride/internal/journal"
	"github.com/Icewater1337/fride/internal/review"
)

// evidenceCheck is what is missing before a task can be Done (review.CheckEvidence);
// zero while evidence.enabled is off or the task is gone.
func (s *Server) evidenceCheck(slug string) review.DoneCheck {
	t, err := s.st.Get(slug)
	if err != nil || !s.cfg.Settings.EvidenceEnabled() {
		return review.DoneCheck{}
	}
	entries, _ := journal.Read(s.cfg, slug)
	// A green proof is evidence only while it still describes the task's trees
	// as they are now; with no repository to compare it with, it is not.
	var targets []review.Target
	for _, sp := range s.repoSpecs(t) {
		targets = append(targets, review.Target{RepoSpec: sp})
	}
	src := review.Sources{
		ProofOK: len(targets) > 0 && review.LoadProof(s.cfg, slug).Holds(targets),
		PR:      s.prRef(t),
	}
	// After the merge, a file or test counts as it was in the merged change,
	// not as the branch has it since (#373).
	for _, pr := range s.taskPRs(t) {
		if pr.State == forge.Merged && pr.HeadSHA != "" {
			if src.Heads == nil {
				src.Heads = map[string]string{}
			}
			src.Heads[pr.Repo] = pr.HeadSHA
		}
	}
	return review.CheckEvidence(s.cfg, slug, entries, s.changes(t), src)
}

// prRef looks up a pull request that evidence cites, on whichever of the
// task's repositories it belongs to, as the task's git identity; each URL
// once per check.
func (s *Server) prRef(t *store.Task) func(url string) (string, *forge.Ref) {
	type answer struct {
		repo string
		ref  *forge.Ref
	}
	seen := map[string]answer{}
	return func(url string) (string, *forge.Ref) {
		if a, ok := seen[url]; ok {
			return a.repo, a.ref
		}
		var a answer
		if s.prs != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			ids := s.cfg.Settings.GitIdentities()
			env, _ := gitid.ForID(s.cfg.Settings, s.cfg.StateDir, t.GitIdentity)
			for _, r := range t.Repos {
				dir := s.cfg.RepoDir(t.Slug, r.Name)
				kind, host, project := forge.Locate(ids, gitid.Origin(dir))
				if kind == "" {
					continue
				}
				ref, err := s.prs.watch.Client.Ref(ctx, forge.Target{Repo: r.Name, Dir: dir, Branch: r.Branch,
					Kind: kind, Host: host, Project: project, Env: env}, url)
				if err == nil {
					a = answer{r.Name, ref}
					break
				}
			}
		}
		seen[url] = a
		return a.repo, a.ref
	}
}

// evidenceGate is for an agent's move to Done (the orchestrator, the
// companion): it refuses while evidence is missing, and sends the task's agent
// the instruction naming the missing points. A move by hand never goes
// through it: the board only warns (see evidenceCheck's other caller).
func (s *Server) evidenceGate(slug string) error {
	d := s.evidenceCheck(slug)
	if d.OK() {
		return nil
	}
	msg := d.Instruction()
	if err := (orchHost{s}).Send(slug, msg); err != nil {
		log.Printf("task %s: evidence instruction not delivered: %v", slug, err)
	}
	return errors.New(msg)
}
