package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Icewater1337/fride/internal/journal"
	"github.com/Icewater1337/fride/internal/lessons"
	"github.com/Icewater1337/fride/internal/review"
	"github.com/Icewater1337/fride/internal/store"
)

// The learning loop (internal/lessons): the owner's view of the lessons file.
//
//	GET /api/lessons   {dir, file, enabled, lessons (most repeated first), checks, unreadable}

func (s *Server) handleLessons(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, fmt.Errorf("method not allowed"))
		return
	}
	dir := lessons.Dir(s.cfg.StateDir)
	st, err := lessons.Load(dir)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	// Empty, never nil: a nil slice encodes as null, and the view reads .length.
	ls := st.Lessons
	if ls == nil {
		ls = []lessons.Lesson{}
	}
	lessons.Sort(ls)
	checks := []lessons.Lesson{}
	for _, l := range ls {
		if l.ShouldBecomeCheck() {
			checks = append(checks, l)
		}
	}
	writeJSON(w, 200, map[string]any{"dir": dir, "file": lessons.File(dir), "enabled": s.cfg.Settings.LessonsEnabled(),
		"lessons": ls, "checks": checks, "unreadable": len(st.Bad)})
}

// retroSignals is what went wrong in a task, from what FrIDE recorded: the
// issues the agent logged, what the owner decided against it, and review
// rounds past the first. Code collects them; the retro agent only reads.
func (s *Server) retroSignals(t *store.Task) []lessons.Signal {
	var sig []lessons.Signal
	es, _ := journal.Read(s.cfg, t.Slug)
	for _, e := range es {
		switch {
		case e.Kind == journal.KindIssue:
			sig = append(sig, lessons.Signal{Kind: "issue", Text: e.Text})
		case e.Kind == journal.KindDecision && e.Source == journal.SourceUser:
			sig = append(sig, lessons.Signal{Kind: "owner decision", Text: e.Text + " — " + e.Why})
		}
	}
	var rs struct{ Rounds []json.RawMessage }
	if b, err := os.ReadFile(filepath.Join(review.Dir(s.cfg, t.Slug), "rounds.json")); err == nil && json.Unmarshal(b, &rs) == nil && len(rs.Rounds) > 1 {
		sig = append(sig, lessons.Signal{Kind: "review", Text: fmt.Sprintf("the change needed %d review rounds", len(rs.Rounds))})
	}
	return sig
}

// retro runs the retro of a task that has just been closed, in the
// background: it asks a model, which must not hold up closing. A lesson that
// has now recurred often enough becomes a follow-up of this task, which is
// how the owner hears of it: the rationale document, rewritten here, and the
// ledger when it publishes on Done. The companion's done event usually goes
// out before the model answers, so it may not carry it.
func (s *Server) retro(t *store.Task) {
	if !s.cfg.Settings.LessonsEnabled() {
		return
	}
	sig := s.retroSignals(t)
	if len(sig) == 0 {
		return
	}
	repos := make([]string, 0, len(t.Repos))
	for _, r := range t.Repos {
		repos = append(repos, r.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	_, crossed, err := lessons.Retro(ctx, lessons.Dir(s.cfg.StateDir), s.cfg.ClaudeBin, s.cfg.WorkspaceDir(t.Slug), t.Slug, repos, sig, time.Now())
	if err != nil {
		log.Printf("task %s: retro: %v", t.Slug, err)
	}
	for _, l := range crossed {
		_ = journal.Append(s.cfg, t.Slug, journal.Entry{Kind: journal.KindFollowup, Repo: l.Repo, Path: l.Area,
			Text: fmt.Sprintf("Turn lesson %s into a check: %s", l.ID, l.Text),
			Why:  fmt.Sprintf("It has now come up in %d tasks (lessons.json in the FrIDE home): an agent told this %d times keeps forgetting it, so code should enforce it.", l.Count, l.Count)})
	}
	if len(crossed) == 0 {
		return
	}
	// The document and the ledger copy were written at Done, before the model
	// answered: write them again so the follow-up reaches them. journal.Publish
	// serialises with the Done-time publish and composes under its lock, so the
	// last of the two carries the follow-up whichever runs first.
	if _, err := s.writeRationale(t, false); err != nil {
		log.Printf("task %s: could not rewrite the rationale document after the retro: %v", t.Slug, err)
	}
	if journal.PublishOnDone(s.cfg) {
		s.publishLedger(t)
	}
}
