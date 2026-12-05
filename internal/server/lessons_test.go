package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/journal"
	"github.com/Icewater1337/fride/internal/lessons"
	"github.com/Icewater1337/fride/internal/settings"
)

// Closing a task that had problems runs the retro: the agent's proposal is
// recorded by code, a third recurrence becomes a follow-up of the task, and
// the API lists it. With the loop off nothing is asked.
func TestRetroOnCloseRecordsLessonsAndReportsRecurrence(t *testing.T) {
	s, _, _ := testServer(t)
	h := s.guard(s.Routes())
	do(t, h, "POST", "/api/tasks", `{"name":"foo","agent":"claude","repos":[{"name":"api","baseRef":"main"}]}`)
	asked := 0
	old := lessons.Ask
	defer func() { lessons.Ask = old }()
	lessons.Ask = func(_ context.Context, _, _, in string) ([]lessons.Proposal, error) {
		asked++
		if !strings.Contains(in, "[issue] CI failed on lint") {
			t.Errorf("the issue is not among the signals: %s", in)
		}
		return []lessons.Proposal{{Text: "Run the linter before pushing", Role: "coder"}}, nil
	}
	dir := lessons.Dir(s.cfg.StateDir)
	for _, task := range []string{"x1", "x2"} { // two earlier tasks had it too
		if _, _, _, err := lessons.Record(dir, lessons.Proposal{Text: "Run the linter before pushing", Repo: "api", Role: "coder"}, task, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	task, _ := s.st.Get("foo")

	s.cfg.Settings.Lessons = &settings.Lessons{Enabled: new(bool)}
	s.retro(task)
	if asked != 0 {
		t.Fatal("lessons.enabled=false: nobody is asked")
	}
	s.cfg.Settings.Lessons = nil
	s.retro(task) // no signals yet
	if asked != 0 {
		t.Fatal("a task with no problems needs no retro")
	}
	journal.Append(s.cfg, "foo", journal.Entry{Kind: journal.KindIssue, Text: "CI failed on lint"})
	s.retro(task)
	if asked != 1 {
		t.Fatalf("asked %d", asked)
	}
	fu, _ := journal.Followups(s.cfg, "foo")
	if len(fu) != 1 || !strings.Contains(fu[0].Text, "into a check") {
		t.Fatalf("the third recurrence must be reported: %+v", fu)
	}
	w := do(t, h, "GET", "/api/lessons", "")
	var v struct {
		Lessons []lessons.Lesson
		Checks  []lessons.Lesson
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || len(v.Lessons) != 1 || v.Lessons[0].Count != 3 || len(v.Checks) != 1 {
		t.Fatalf("%v %s", err, w.Body)
	}
}
