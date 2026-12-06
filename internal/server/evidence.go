package server

import (
	"errors"
	"log"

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
	holds := len(targets) > 0 && review.LoadProof(s.cfg, slug).Holds(targets)
	return review.CheckEvidence(s.cfg, slug, entries, s.changes(t), holds)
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
