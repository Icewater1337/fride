package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/agent"
	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/gitid"
	"github.com/Icewater1337/fride/internal/move"
	"github.com/Icewater1337/fride/internal/stack"
	"github.com/Icewater1337/fride/internal/store"
)

// Moving a task out of the bucket default into another one. It is the move
// between computers (moveTask), with three things more: what arrived is
// compared with what was sent before anything here goes, a copy stays in the
// trash, and the agent's conversation goes along only when asked for.

type moveOptions struct {
	StartAgent bool `json:"startAgent"`
	StartStack bool `json:"startStack"`
	// Conversation takes the agent's conversation along into a bucket. To
	// another computer it always goes.
	Conversation bool `json:"conversation"`
	// AddRepos adds the task's repositories to the bucket where it does not
	// have them.
	AddRepos bool `json:"addRepos"`
	// NoTrash leaves no copy, for a task with files too large for one.
	NoTrash bool `json:"noTrash"`
	// Check only says what the move would do.
	Check bool `json:"check"`
}

// noCopyError: nothing was moved, as no copy could be kept.
type noCopyError struct{ error }

func (e noCopyError) Error() string { return "no copy could be kept: " + e.error.Error() }

// moveLook is what a move into a bucket would do.
type moveLook struct {
	Problems      []string   `json:"problems"`
	Repos         []moveRepo `json:"repos"`
	Conversations int        `json:"conversations"`
	Bucket        string     `json:"bucket"`
	Isolated      bool       `json:"isolated"`
}

type moveRepo struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
	// There: the bucket has it already.
	There bool `json:"there"`
}

func (s *Server) lookMove(t *store.Task, to string) (moveLook, error) {
	_, id, ok := strings.Cut(to, "@")
	if !ok || s.buckets == nil || id == bucket.Default {
		return moveLook{}, fmt.Errorf("%q is not a bucket a task can move to", to)
	}
	b, err := s.buckets.m.Get(id)
	if err != nil {
		return moveLook{}, err
	}
	out := moveLook{Problems: []string{}, Repos: []moveRepo{}, Bucket: b.Label(), Isolated: b.Walled(),
		Conversations: len(agent.ClaudeTranscripts(s.cfg.Home, s.cfg.WorkspaceDir(t.Slug)))}
	have := map[string]string{} // folder: address
	for _, u := range b.Repos {
		if n, err := bucket.RepoName(u); err == nil {
			have[n] = u
		}
	}
	for _, tr := range t.Repos {
		r := moveRepo{Name: tr.Name}
		main, ok := s.cfg.Repo(tr.Name)
		if !ok {
			out.Problems = append(out.Problems, tr.Name+" is not a repository of this FrIDE any more")
			continue
		}
		origin, _ := exec.Command("git", "-C", main.Main, "remote", "get-url", "origin").Output()
		if c, err := bucket.CloneURL(string(origin)); err == nil {
			r.URL = c
		}
		u, there := have[tr.Name]
		r.There = there
		out.Repos = append(out.Repos, r)
		switch {
		case there && r.URL != "" && !sameRepo(u, r.URL):
			out.Problems = append(out.Problems, fmt.Sprintf("%s here is %s, and the bucket's is %s", tr.Name, r.URL, u))
		case there:
		case r.URL == "":
			out.Problems = append(out.Problems, tr.Name+" has no address a bucket could clone it from (its remote origin)")
		default:
			if n, err := bucket.RepoName(r.URL); err != nil || n != tr.Name {
				out.Problems = append(out.Problems, fmt.Sprintf("%s is the folder's name here, and %s would be %s in the bucket", tr.Name, r.URL, n))
			}
		}
	}
	return out, nil
}

// sameRepo compares two addresses of repositories.
func sameRepo(a, b string) bool {
	norm := func(u string) string {
		c, err := bucket.CloneURL(u)
		if err != nil {
			return u
		}
		return strings.ToLower(strings.TrimSuffix(strings.TrimRight(c, "/"), ".git"))
	}
	return norm(a) == norm(b)
}

// cloneFor is how long adding a repository to a bucket may take.
const cloneFor = 20 * time.Minute

// readyBucket wakes a bucket that is to take a task, with the repositories the
// task needs.
func (s *Server) readyBucket(id string, t *store.Task, add bool) error {
	look, err := s.lookMove(t, bucketAt(id))
	if err != nil {
		return err
	}
	if len(look.Problems) > 0 {
		return fmt.Errorf("the bucket %s cannot take it: %s", look.Bucket, strings.Join(look.Problems, "; "))
	}
	var missing, urls []string
	for _, r := range look.Repos {
		if !r.There {
			missing, urls = append(missing, r.Name), append(urls, r.URL)
		}
	}
	if len(missing) > 0 && !add {
		return fmt.Errorf("the bucket %s does not have %s yet", look.Bucket, strings.Join(missing, ", "))
	}
	ctx, cancel := context.WithTimeout(context.Background(), cloneFor)
	defer cancel()
	e, err := s.buckets.m.Start(ctx, id)
	if err != nil {
		return err
	}
	s.buckets.use(id)
	if len(missing) > 0 {
		// Read only now: waking it can take minutes, in which its settings may
		// have changed.
		b, err := s.buckets.m.Get(id)
		if err != nil {
			return err
		}
		b.Repos = slices.Clone(b.Repos)
		for _, u := range urls {
			if !slices.ContainsFunc(b.Repos, func(have string) bool { return sameRepo(have, u) }) {
				b.Repos = append(b.Repos, u)
			}
		}
		if _, err := s.saveBucket(b); err != nil {
			return err
		}
	}
	// Also those that were there: a bucket that was just woken clones what is
	// missing.
	for {
		if err := s.syncEngine(ctx, e); err != nil {
			return err
		}
		wait := false
		state := map[string]engineRepo{}
		for _, r := range s.buckets.view(id).infoNow(s.buckets).Repos {
			state[r.Name] = r
		}
		for _, r := range look.Repos {
			switch c := state[r.Name]; c.State {
			case cloneReady:
			case cloneFailed:
				return fmt.Errorf("the bucket %s could not clone %s: %s", look.Bucket, r.Name, c.Error)
			default:
				wait = true
			}
		}
		if !wait {
			return nil
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return fmt.Errorf("the bucket %s is still cloning; try again later", look.Bucket)
		}
	}
}

func (v *engineView) infoNow(b *bucketsState) engineInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	return v.info
}

// checkArrival compares what a bucket has with what was sent.
func checkArrival(p remote, slug string, got, want map[string]move.State) error {
	if got == nil { // its answer was lost
		if err := p.callWith(p.patient, "POST", "/fleet/import/look", map[string]string{"slug": slug}, &got); err != nil {
			return err
		}
	}
	var bad []string
	for _, n := range slices.Sorted(maps.Keys(want)) {
		switch g, w := got[n], want[n]; {
		case g.Head != w.Head:
			bad = append(bad, fmt.Sprintf("%s is at another commit", n))
		case g.Tree != w.Tree:
			bad = append(bad, fmt.Sprintf("the uncommitted work in %s is not the same", n))
		}
	}
	if len(bad) > 0 {
		return errors.New(strings.Join(bad, "; "))
	}
	return nil
}

func (s *Server) handleImportLook(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Slug string `json:"slug"`
	}
	if !decode(w, r, &req) {
		return
	}
	t, err := s.st.Get(req.Slug)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	look, err := move.Look(s.cfg, t)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, look)
}

// arrivedStart is what to start once the task is known to have arrived whole.
type arrivedStart struct {
	Slug       string `json:"slug"`
	StartAgent bool   `json:"startAgent"`
	StartStack bool   `json:"startStack"`
	Resume     string `json:"resume"`
}

func (s *Server) handleImportStart(w http.ResponseWriter, r *http.Request) {
	var req arrivedStart
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if _, err := s.st.Get(req.Slug); err != nil {
		writeErr(w, 404, err)
		return
	}
	writeJSON(w, 200, map[string]any{"notes": nonNil(s.startImported(req))})
}

// startImported starts the agent and the stack of a task that arrived, and
// says what did not work.
func (s *Server) startImported(o arrivedStart) (notes []string) {
	if o.StartAgent {
		if _, err := s.startAgent(o.Slug, o.Resume); err != nil {
			notes = append(notes, "the agent could not be started: "+err.Error())
		} else if o.Resume != "" {
			notes = append(notes, "resumed the conversation")
		}
	}
	if o.StartStack {
		if _, err := stack.Up(s.cfg, o.Slug, stack.UpOptions{}); err != nil {
			notes = append(notes, "the stack could not be started: "+err.Error())
		}
	}
	return notes
}

func (s *Server) startArrived(p remote, o arrivedStart) []string {
	if !o.StartAgent && !o.StartStack {
		return nil
	}
	var ans struct {
		Notes []string `json:"notes"`
	}
	if err := p.callWith(p.patient, "POST", "/fleet/import/start", o, &ans); err != nil {
		return []string{"starting it there: " + err.Error()}
	}
	return ans.Notes
}

// ownIdentity gives a task that came into this bucket one of its logins. One
// without an identity used this computer's git settings before.
func (s *Server) ownIdentity(slug string) {
	t, err := s.st.Get(slug)
	if err != nil || t.GitIdentity != "" || len(t.Repos) == 0 {
		return
	}
	r, ok := s.cfg.Repo(t.Repos[0].Name)
	if !ok {
		return
	}
	if id, err := gitid.Choose(s.cfg.Settings, "", r.Main); err == nil && id != "" {
		_, _ = s.st.Update(slug, func(t *store.Task) error { t.GitIdentity = id; return nil })
	}
}
