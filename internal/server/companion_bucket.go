package server

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/companion"
	"github.com/Icewater1337/fride/internal/orchestrator"
	"github.com/Icewater1337/fride/internal/store"
)

// The companion and the buckets (docs/COMPANION.md, "Buckets").
//
// A bucket is closed to the companion until its owner opens it
// (bucket.Companion). The companion then talks to the front as always, which
// checks its token and passes a short list of requests on to the bucket's
// engine; the engine never learns the token. News goes the other way with the
// front's own rounds: an engine opens no connection to it.
//
// Inside, the companion has what it started: threads of its own and the tasks
// those went to. What else is in the bucket it can neither list nor read.
// Nothing leaves as a file: a bucket's task is not exported to it.

// companionSource marks the threads of a bucket that the companion began.
const companionSource = "companion/"

// openBucket is a bucket the companion may use.
func (s *Server) openBucket(id string) (bucket.Bucket, error) {
	if s.buckets != nil && id != bucket.Default {
		if b, err := s.buckets.m.Get(id); err == nil && b.Companion {
			return b, nil
		}
	}
	// The same words for one that exists and is closed: that is not the
	// companion's to know.
	return bucket.Bucket{}, fmt.Errorf("no bucket %q is open to the companion", id)
}

// companionBuckets serves /api/companion/buckets and what is below it.
func (s *Server) companionBuckets(w http.ResponseWriter, r *http.Request, rest string) {
	if rest == "" && r.Method == http.MethodGet {
		out := []map[string]any{}
		if s.buckets != nil {
			for _, v := range s.buckets.m.List() {
				if !v.Companion || v.ID == bucket.Default {
					continue
				}
				repos := []string{}
				for _, u := range v.Repos {
					if n, err := bucket.RepoName(u); err == nil {
						repos = append(repos, n)
					}
				}
				out = append(out, map[string]any{"id": v.ID, "title": v.Label(), "state": v.State, "walled": v.Walled(), "repos": repos})
			}
		}
		writeJSON(w, 200, map[string]any{"buckets": out})
		return
	}
	id, rest, _ := strings.Cut(rest, "/")
	if _, err := s.openBucket(id); err != nil {
		writeErr(w, 404, err)
		return
	}
	if err := cleanRest(rest); err != nil {
		writeErr(w, 400, err)
		return
	}
	if !forCompanion(r.Method, strings.Split(rest, "/")) {
		writeErr(w, 404, fmt.Errorf("no route for %s %s", r.Method, r.URL.Path))
		return
	}
	if r.Method == http.MethodGet {
		// Reading wakes nobody, here as on the board.
		rem, err := s.bucketRemote(id)
		if errors.Is(err, errAsleep) {
			writeJSON(w, 409, map[string]any{"error": err.Error(), "asleep": true})
			return
		}
		if err != nil {
			writeErr(w, 502, err)
			return
		}
		rem.proxy(w, r, "/engine/companion/"+rest)
		return
	}
	e, err := s.buckets.m.Start(r.Context(), id)
	if err != nil {
		// Later may be better: no memory free, its place not ready.
		writeErr(w, 503, fmt.Errorf("the bucket %s does not start: %w", id, err))
		return
	}
	s.buckets.use(id)
	s.buckets.remote(e).proxy(w, r, "/engine/companion/"+rest)
}

// forCompanion is the short list: what the companion may ask of a bucket.
func forCompanion(method string, parts []string) bool {
	switch {
	case len(parts) == 1 && parts[0] == "tasks":
		return method == http.MethodPost
	case len(parts) == 2 && parts[0] == "tasks":
		// "import" is the one word there that is not a task's id.
		return parts[1] != "import" && (method == http.MethodGet || method == http.MethodDelete)
	case len(parts) == 3 && parts[0] == "tasks":
		return parts[2] == "close" && method == http.MethodPost
	case len(parts) == 2 && parts[0] == "threads":
		return method == http.MethodGet
	case len(parts) == 3 && parts[0] == "threads":
		return parts[2] == "reply" && method == http.MethodPost
	}
	return false
}

// ---------------------------------------------------------------- the engine's side

// handleEngineCompanion is where the front passes the companion on to.
func (s *Server) handleEngineCompanion(w http.ResponseWriter, r *http.Request) {
	s.engine.mu.Lock()
	open := s.engine.bucket.Companion
	s.engine.mu.Unlock()
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/engine/companion/"), "/"), "/")
	if !open || !forCompanion(r.Method, parts) {
		writeErr(w, 404, fmt.Errorf("not open to the companion"))
		return
	}
	if len(parts) > 1 {
		if err := s.companionsOwn(parts[0], parts[1]); err != nil {
			writeErr(w, 404, err)
			return
		}
	}
	switch {
	case len(parts) == 1:
		s.companionCreate(w, r)
	case parts[0] == "threads" && len(parts) == 2:
		s.companionThread(w, parts[1])
	case parts[0] == "threads":
		s.companionReply(w, r, parts[1])
	case len(parts) == 3:
		s.companionClose(w, parts[1])
	case r.Method == http.MethodDelete:
		// As from the board: a copy stays in the bucket, or nothing goes.
		q := r.URL.Query()
		q.Del("notrash")
		r.URL.Path, r.URL.RawQuery = "/api/tasks/"+parts[1], q.Encode()
		s.handleTask(w, r)
	default:
		s.companionTask(w, parts[1])
	}
}

// companionsOwn reports whether a thread, or a task, is one the companion
// began. The answer to "no" is that there is none.
func (s *Server) companionsOwn(kind, name string) error {
	if s.orch == nil {
		return fmt.Errorf("the orchestrator is not running")
	}
	id := 0
	if kind == "threads" {
		n, err := threadID(name)
		if err != nil {
			return err
		}
		id = n
	}
	for _, t := range s.orch.Threads() {
		if strings.HasPrefix(t.Source, companionSource) && (kind == "threads" && t.ID == id || kind == "tasks" && slices.Contains(t.Tasks, name)) {
			return nil
		}
	}
	if kind == "threads" {
		return fmt.Errorf("no inbox thread #%s", name)
	}
	return fmt.Errorf("no task %q", name)
}

// engineRepoState says why a repository the companion names cannot be used
// yet: "" when that is not for its clone.
func (e *engineState) engineRepoState(name string) string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if c := e.clones[name]; c != nil && c.State == cloning {
		return "the repository " + name + " is still being cloned into the bucket"
	}
	return ""
}

// engineNews is one piece of news that waits in an engine for the front.
type engineNews struct {
	Seq   int64           `json:"seq"`
	Event companion.Event `json:"event"`
}

// maxNews is how much news waits in an engine, and how much the front takes of
// one answer.
const maxNews = 100

// keepNews is companionNote in an engine: it waits for the front's next round.
func (s *Server) keepNews(n orchestrator.Note) {
	s.engine.mu.Lock()
	open := s.engine.bucket.Companion
	s.engine.mu.Unlock()
	if !open || !strings.HasPrefix(n.Thread.Source, companionSource) {
		return
	}
	ev := s.companionEvent(s.engine.told, n)
	ev.RationalePath = "" // a path in the bucket means nothing outside
	s.engine.mu.Lock()
	defer s.engine.mu.Unlock()
	s.engine.newsSeq++
	s.engine.news = append(s.engine.news, engineNews{s.engine.newsSeq, ev})
	if over := len(s.engine.news) - maxNews; over > 0 {
		s.engine.news = slices.Delete(s.engine.news, 0, over)
	}
}

// newsAfter drops what the front has had and returns the rest. Called with the
// lock held.
func (e *engineState) newsAfter(had int64) []engineNews {
	e.news = slices.DeleteFunc(e.news, func(n engineNews) bool { return n.Seq <= had })
	return slices.Clone(e.news)
}

// ---------------------------------------------------------------- news, in the front

// relayNews sends on what an engine told. Called with the buckets' lock held,
// so that two rounds at once do not send one piece twice.
func (s *Server) relayNews(e *bucket.Engine, v *engineView, news []engineNews) {
	if v.newsOf != e.Key {
		v.newsOf, v.news = e.Key, 0 // another run of it counts anew
	}
	if len(news) > maxNews {
		news = news[:maxNews]
	}
	b, err := s.openBucket(e.Bucket)
	for _, n := range news {
		if n.Seq <= v.news {
			continue
		}
		if s.companion != nil && s.companionWebhook() != "" && err == nil {
			ev, ok := checkedEvent(n.Event)
			if !ok {
				log.Printf("bucket %s: news that makes no sense is left out", b.ID)
			} else if ev.Bucket = b.ID; !s.companion.sender.Send(ev) {
				return // its queue is full: asked for again in the next round
			}
		}
		v.news = n.Seq
	}
}

// checkedEvent takes an engine's news as data: the shape the companion knows,
// bounded, and without control characters, as it ends up in chats and
// terminals.
func checkedEvent(e companion.Event) (companion.Event, bool) {
	if e.ThreadID <= 0 || e.TaskID != "" && store.ValidateSlug(e.TaskID) != nil {
		return e, false
	}
	switch e.Event {
	case companion.EventStarted, companion.EventQuestion, companion.EventDone, companion.EventFailed:
	default:
		e.Event = companion.EventUpdate
	}
	out := companion.Event{Event: e.Event, ThreadID: e.ThreadID, TaskID: e.TaskID, TS: e.TS,
		Text: plain(e.Text, 16<<10), Status: plain(e.Status, 40), Branch: plain(e.Branch, 250),
		Question: plain(e.Question, 4<<10), Details: plain(e.Details, 16<<10)}
	for _, o := range e.Options[:min(len(e.Options), 20)] {
		out.Options = append(out.Options, plain(o, 400))
	}
	for _, f := range e.Followups[:min(len(e.Followups), 50)] {
		if store.ValidateSlug(f.TaskID) == nil {
			out.Followups = append(out.Followups, companion.Followup{TaskID: f.TaskID, Title: plain(f.Title, 400), Why: plain(f.Why, 4<<10),
				Repo: plain(f.Repo, 100), Path: plain(f.Path, 1<<10), Source: plain(f.Source, 80), TS: f.TS})
		}
	}
	return out, true
}

// plain is text without control characters, cut to n bytes.
func plain(t string, n int) string {
	t = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, t)
	if len(t) <= n {
		return t
	}
	for n > 0 && !utf8.RuneStart(t[n]) {
		n--
	}
	return t[:n] + "…"
}
