package server

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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

// The view reads .length of both lists: with no lessons file, and with
// lessons none of which reached the threshold, they are [] and never null.
func TestLessonsAPISendsEmptyListsNotNull(t *testing.T) {
	s, _, _ := testServer(t)
	h := s.guard(s.Routes())
	check := func(when string, want ...string) {
		t.Helper()
		body := do(t, h, "GET", "/api/lessons", "").Body.String()
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: want %s in %s", when, w, body)
			}
		}
		if strings.Contains(body, "null") {
			t.Errorf("%s: null in %s", when, body)
		}
	}
	check("no lessons file", `"lessons":[]`, `"checks":[]`)
	if _, _, _, err := lessons.Record(lessons.Dir(s.cfg.StateDir), lessons.Proposal{Text: "Run the linter before pushing"}, "x1", time.Now()); err != nil {
		t.Fatal(err)
	}
	check("no lesson at the threshold", `"checks":[]`)
}

// A retro that raises a lesson to the threshold writes the follow-up into
// the rationale document and the ledger copy, both written at Done before
// the model answered.
func TestRetroCrossingReachesRationaleAndLedger(t *testing.T) {
	s, _, _ := testServer(t)
	h := s.guard(s.Routes())
	do(t, h, "POST", "/api/tasks", `{"name":"foo","agent":"claude","repos":[{"name":"api","baseRef":"main"}]}`)
	bare := filepath.Join(t.TempDir(), "ledger.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", "-b", "main", bare).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	s.cfg.Settings.Ledger = &settings.Ledger{Remote: bare, Push: "direct", Author: "Ledger Bot <ledger@example.com>"}
	old := lessons.Ask
	defer func() { lessons.Ask = old }()
	lessons.Ask = func(context.Context, string, string, string) ([]lessons.Proposal, error) {
		return []lessons.Proposal{{Text: "Run the linter before pushing", Role: "coder"}}, nil
	}
	dir := lessons.Dir(s.cfg.StateDir)
	for _, task := range []string{"x1", "x2"} {
		if _, _, _, err := lessons.Record(dir, lessons.Proposal{Text: "Run the linter before pushing", Repo: "api", Role: "coder"}, task, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	journal.Append(s.cfg, "foo", journal.Entry{Kind: journal.KindIssue, Text: "CI failed on lint"})
	task, _ := s.st.Get("foo")

	// What Done does first: the document and the ledger copy, without the follow-up.
	path, err := s.writeRationale(task, false)
	if err != nil {
		t.Fatal(err)
	}
	s.publishLedger(task)
	s.retro(task)

	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "into a check") {
		t.Errorf("the rationale document lacks the follow-up:\n%s", b)
	}
	rel := "rationale/" + time.Now().Format("2006") + "/foo.md"
	out, err := exec.Command("git", "-C", bare, "show", "main:"+rel).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "into a check") {
		t.Errorf("the ledger copy lacks the follow-up: %v\n%s", err, out)
	}
}
