package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/companion"
	"github.com/Icewater1337/fride/internal/handed"
	"github.com/Icewater1337/fride/internal/orchestrator"
)

// engineOf makes a whole FrIDE the engine of a bucket, without the process.
func engineOf(t *testing.T, id string, open bool) *Server {
	t.Helper()
	s, _, _ := testServer(t)
	s.engine = &engineState{bucket: bucket.Bucket{ID: id, Companion: open}, stop: make(chan struct{}), busy: map[int]string{},
		clones: map[string]*engineRepo{"web": {Name: "web", State: cloning}}, told: &companionState{started: map[int]bool{}}}
	var err error
	if s.engine.hand, err = handed.New(s.cfg.StateDir, false, s.handTasks); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.engine.hand.Close() })
	return s
}

func TestCompanionInABucket(t *testing.T) {
	of77 := make(chan companion.Event, 8)
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var e companion.Event
		_ = json.NewDecoder(r.Body).Decode(&e)
		if e.ThreadID == 2 {
			t.Errorf("news of a thread that is not the companion's: %+v", e)
		}
		if e.ThreadID == 77 {
			of77 <- e
		}
	}))
	defer hook.Close()

	work, private := engineOf(t, "work", true), engineOf(t, "private", false)
	token := ""
	serve := func(s *Server) http.HandlerFunc {
		h := s.engineRoutes()
		return func(w http.ResponseWriter, r *http.Request) {
			if token != "" && strings.Contains(r.Header.Get("Authorization"), token) {
				t.Error("the companion's token reaches an engine")
			}
			h.ServeHTTP(w, r)
		}
	}
	s := front(t, webEngines{"work": serve(work), "private": serve(private)}, "work", "private")
	s.EnableCompanion()
	defer s.companion.sender.Close()
	h := http.HandlerFunc(s.handleCompanion)
	token = pairCompanion(t, s, h, hook.URL)
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		w := companionReq(t, h, method, "/api/companion/"+path, token, rd)
		out := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	// Closed until its owner opens it, and not even named before.
	if code, out := call("GET", "buckets", ""); code != 200 || len(out["buckets"].([]any)) != 0 {
		t.Fatalf("buckets before one is open = %d %v", code, out)
	}
	_, unknown := call("POST", "buckets/nope/tasks", `{"message":"x"}`)
	code, closed := call("POST", "buckets/work/tasks", `{"message":"x"}`)
	if code != 404 || strings.ReplaceAll(unknown["error"].(string), "nope", "work") != closed["error"] {
		t.Fatalf("a closed bucket = %d %v, an unknown one %v", code, closed, unknown)
	}
	if s.buckets.m.Engine("work") != nil {
		t.Fatal("asking for a closed bucket woke it")
	}
	open := func(id string, yes bool) {
		b, err := s.buckets.m.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if b.Companion = yes; s.buckets.m.Save(b) != nil {
			t.Fatal("not saved")
		}
	}
	open("work", true)
	_, out := call("GET", "buckets", "")
	if l := out["buckets"].([]any); len(l) != 1 || l[0].(map[string]any)["id"] != "work" || l[0].(map[string]any)["state"] != "asleep" {
		t.Fatalf("buckets = %v", out)
	}

	// Reading does not wake it, work does.
	if code, out := call("GET", "buckets/work/threads/1", ""); code != 409 || out["asleep"] != true {
		t.Fatalf("a thread of a sleeping bucket = %d %v", code, out)
	}
	if code, _ := call("POST", "buckets/work/tasks", `{"message":"x","repos":["web"]}`); code != 503 {
		t.Errorf("a repository that is being cloned = %d, want 503: later is better", code)
	}
	if code, _ := call("POST", "buckets/work/tasks", `{"message":"x","repos":["nope"]}`); code != 400 {
		t.Errorf("a repository the bucket does not have = %d", code)
	}
	code, out = call("POST", "buckets/work/tasks", `{"message":"fix the empty state","repos":["api"],"ref":"m-1","source":"chat"}`)
	if code != 202 || out["thread_id"].(float64) != 1 || s.buckets.m.Engine("work") == nil {
		t.Fatalf("create = %d %v", code, out)
	}
	if th, _ := work.orch.ThreadDetail(1); th.Source != "companion/chat" {
		t.Errorf("the thread's source is %q", th.Source)
	}
	if code, out := call("POST", "buckets/work/threads/1/reply", `{"text":"the no-results one"}`); code != 202 {
		t.Errorf("reply = %d %v", code, out)
	}

	// What it did not begin is not there for it.
	mine, _, _ := work.orch.ReceiveAs("cli", "", "my own business", "", true)
	if w := do(t, work.Routes(), "POST", "/api/tasks", `{"name":"my own","agent":"claude","repos":[{"name":"api","baseRef":"main"}]}`); w.Code != 201 {
		t.Fatalf("a task of the bucket's owner: %d %s", w.Code, w.Body)
	}
	for _, c := range [][2]string{{"GET", "threads/2"}, {"POST", "threads/2/reply"}, {"GET", "tasks/my-own"}, {"POST", "tasks/my-own/close"}, {"DELETE", "tasks/my-own"}} {
		if code, out := call(c[0], "buckets/work/"+c[1], `{"text":"x"}`); code != 404 {
			t.Errorf("%s %s = %d %v, want 404", c[0], c[1], code, out)
		}
	}
	// Nor is what would carry a task out, or anything else of an engine.
	for _, c := range [][2]string{{"GET", "tasks/my-own/export"}, {"POST", "tasks/import"}, {"GET", "tasks"}, {"GET", "threads"},
		{"GET", "git/identities"}, {"POST", "../stop"}, {"POST", "tasks/../../stop"}} {
		if code, out := call(c[0], "buckets/work/"+c[1], ""); code != 404 && code != 400 {
			t.Errorf("%s %s = %d %v", c[0], c[1], code, out)
		}
	}

	// News comes with the front's rounds, each piece once, only of its own
	// threads, and as data.
	note := func(id int, source, status, text string) orchestrator.Note {
		return orchestrator.Note{Thread: orchestrator.Thread{ID: id, Source: source, Status: status, Tasks: []string{"my-own"}},
			Messages: []orchestrator.Message{{Role: orchestrator.RoleOrchestrator, Text: text}}, Text: text, Asks: status == "needs_reply"}
	}
	// Thread 77, as the orchestrator has its own news of the first.
	for _, n := range []orchestrator.Note{note(77, "companion/chat", "active", "started"), note(mine.ID, "cli", "done", "not for you"),
		note(77, "companion/chat", "needs_reply", "which \x1b[31mone?")} {
		work.companionNote(n)
	}
	e := s.buckets.m.Engine("work")
	for range 3 {
		if err := s.syncEngine(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{companion.EventStarted, companion.EventQuestion} {
		select {
		case ev := <-of77:
			if ev.Event != want || ev.Bucket != "work" || strings.Contains(ev.Text+ev.Question, "\x1b") {
				t.Errorf("news = %+v, want %s", ev, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never arrived", want)
		}
	}
	select {
	case ev := <-of77:
		t.Errorf("one piece too many: %+v", ev)
	case <-time.After(200 * time.Millisecond):
	}
	work.engine.mu.Lock()
	for _, n := range work.engine.news {
		if n.Event.ThreadID == 77 {
			t.Errorf("the engine keeps what was taken: %v", n)
		}
	}
	work.engine.mu.Unlock()

	// Closed again, at once, whatever the engine still believes.
	open("work", false)
	if code, _ := call("GET", "buckets/work/threads/1", ""); code != 404 {
		t.Errorf("closed again = %d", code)
	}
	work.companionNote(note(77, "companion/chat", "done", "too late"))
	if err := s.syncEngine(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-of77:
		t.Errorf("news of a closed bucket: %+v", ev)
	case <-time.After(200 * time.Millisecond):
	}
}

// What an engine reports is data: nonsense is dropped, the rest bounded.
func TestCheckedEvent(t *testing.T) {
	if _, ok := checkedEvent(companion.Event{ThreadID: 1, TaskID: "../x"}); ok {
		t.Error("a task id that is a path is passed on")
	}
	if _, ok := checkedEvent(companion.Event{}); ok {
		t.Error("news of no thread is passed on")
	}
	e, ok := checkedEvent(companion.Event{ThreadID: 1, Event: "merge-everything", Bucket: "private", RationalePath: "/etc/passwd",
		Text: strings.Repeat("ä", 20<<10), Options: make([]string, 500)})
	if !ok || e.Event != companion.EventUpdate || e.Bucket != "" || e.RationalePath != "" || len(e.Text) > 16<<10+8 || len(e.Options) != 20 {
		t.Errorf("checked: %s %q %q, %d bytes, %d options", e.Event, e.Bucket, e.RationalePath, len(e.Text), len(e.Options))
	}
}
