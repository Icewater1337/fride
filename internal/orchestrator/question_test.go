package orchestrator

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestSplitQuestion(t *testing.T) {
	short := "Merge PR #12?"
	if q, rest := splitQuestion(short); q != short || rest != "" {
		t.Fatalf("a short question changed: %q, %q", q, rest)
	}

	// A long report that ends on its question keeps only the question.
	report := strings.Repeat("The agent ran the tests and they passed. ", 20)
	q, rest := splitQuestion(report + "Should it merge the pull request now? Thanks.")
	if q != "Should it merge the pull request now?" {
		t.Fatalf("question %q", q)
	}
	if !strings.Contains(rest, "The agent ran the tests") || !strings.Contains(rest, "Thanks.") {
		t.Fatalf("the report was lost: %q", rest)
	}

	// A dot in a version or a URL does not end a sentence (#322).
	pad := strings.Repeat("Report line. ", 30)
	if q, _ := splitQuestion(pad + "Should I bump coder/websocket to 1.8.16?"); q != "Should I bump coder/websocket to 1.8.16?" {
		t.Fatalf("version: question %q", q)
	}
	q, rest = splitQuestion(pad + "Should I rerun the failed job? See https://github.com/o/r/pull/1/checks?tab=all")
	if q != "Should I rerun the failed job?" || !strings.HasSuffix(rest, "checks?tab=all") {
		t.Fatalf("url: question %q, rest %q", q, rest)
	}

	// Closing characters after the mark, and short questions, still end it (#325).
	body := strings.Repeat("The build passed and the report goes on. ", 8)
	for _, want := range []string{
		"**Should I merge it?**",
		"Proceed?",
		"OK to merge?",
		`"Should I merge it?"`,
		"(Should I merge it?)",
		"Should I run `go test`?",
	} {
		q, rest := splitQuestion(body + want)
		if q != want || rest != strings.TrimSpace(body) {
			t.Fatalf("%s: question %q, rest %q", want, q, rest)
		}
	}
	if q, _ := splitQuestion(body + `He said "done." Merge it?`); q != "Merge it?" {
		t.Fatalf("after a closed sentence: question %q", q)
	}

	// No question that fits: cut at a word, whole text kept in the rest.
	long := strings.Repeat("wörd ", 100)
	q, rest = splitQuestion(long)
	if len(q) > QuestionMax || !strings.HasSuffix(q, "…") || strings.Contains(q, "w…") {
		t.Fatalf("cut %q (%d bytes)", q, len(q))
	}
	if rest != strings.TrimSpace(long) {
		t.Fatalf("rest is not the whole text")
	}
}

func TestCleanOptions(t *testing.T) {
	got := cleanOptions([]string{" Yes ", "", "yes", "No", strings.Repeat("x", 200), "a", "b", "c", "d"})
	if len(got) != optionsMax || got[0] != "Yes" || got[1] != "No" || len(got[2]) > optionMax+len("…") {
		t.Fatalf("options %q", got)
	}
}

// The prompt tells the brain the limit the code enforces.
func TestPromptStatesTheQuestionLimit(t *testing.T) {
	if !strings.Contains(systemPrompt, "at most 280") || QuestionMax != 280 {
		t.Fatal("systemPrompt and QuestionMax disagree on the question limit")
	}
}

// A long report-question from the brain reaches its thread as the short
// question with its options; the report waits in the details, and the note a
// phone shows carries the question and the options only (#377).
func TestALongReportQuestionReachesItsThreadShort(t *testing.T) {
	h := newFakeHost()
	report := strings.Repeat("CI ran on every commit and the tests passed. ", 15)
	o, _ := newStubOrch(t, h, map[string]any{"say": "", "needsUser": false, "actions": []any{},
		"reports": []any{map[string]any{"task": "t1", "needsUser": true,
			"say": report + "Merge PR #12 into main?", "options": []any{"Yes", "No"},
			"details": "The diff touches the login page."}},
	})
	o.mu.Lock()
	o.st.Threads = []Thread{{ID: 1, Source: "chat", Follow: true, Status: ThreadActive, Tasks: []string{"t1"}}}
	gen := o.gen
	o.mu.Unlock()

	if err := o.think(context.Background(), gen, "look", loop, nil); err != nil {
		t.Fatal(err)
	}
	v := threadOf(t, o, 1)
	if v.Status != ThreadAsking || len(v.Messages) != 1 {
		t.Fatalf("status %s, messages %+v", v.Status, v.Messages)
	}
	m := v.Messages[0]
	if m.Text != "Merge PR #12 into main?" || !slices.Equal(m.Options, []string{"Yes", "No"}) ||
		!strings.Contains(m.Details, "CI ran on every commit") || !strings.Contains(m.Details, "login page") {
		t.Fatalf("message %+v", m)
	}
	waitFor(t, func() bool { return len(h.noted()) == 1 })
	n := h.noted()[0]
	if !n.Asks || !strings.Contains(n.Text, "Merge PR #12 into main?\n→ Yes · No") || strings.Contains(n.Text, "CI ran") {
		t.Fatalf("note %q", n.Text)
	}
}

// A question the brain puts only in its details is still asked; one with no
// text at all asks nobody, so nothing is left waiting on them (#340).
func TestAQuestionWithAnEmptySayInALoopTurn(t *testing.T) {
	for _, c := range []struct {
		details  string
		awaiting bool
	}{{"Which version should I bump?", true}, {"", false}} {
		h := newFakeHost()
		o, _ := newStubOrch(t, h, map[string]any{"say": "", "needsUser": true, "actions": []any{},
			"details": c.details, "options": []any{"major", "minor"}})
		o.mu.Lock()
		gen := o.gen
		o.mu.Unlock()
		if err := o.think(context.Background(), gen, "look", loop, nil); err != nil {
			t.Fatal(err)
		}
		s := o.Snapshot()
		if s.Awaiting != c.awaiting {
			t.Fatalf("details %q: awaiting %v, want %v", c.details, s.Awaiting, c.awaiting)
		}
		var asked []Message
		for _, m := range s.Messages {
			if m.Role == RoleOrchestrator {
				asked = append(asked, m)
			}
		}
		if c.awaiting && (len(asked) != 1 || asked[0].Text != c.details ||
			!slices.Equal(asked[0].Options, []string{"major", "minor"})) {
			t.Fatalf("details %q: messages %+v", c.details, asked)
		}
		if !c.awaiting && len(asked) != 0 {
			t.Fatalf("an empty question was added: %+v", asked)
		}
	}
}

func TestAQuestionWithAnEmptySayInAnInboxTurn(t *testing.T) {
	for _, c := range []struct {
		details string
		asking  bool
	}{{"Which version should I bump?", true}, {"", false}} {
		h := newFakeHost()
		o, _ := newStubOrch(t, h, map[string]any{"say": "", "needsUser": true, "actions": []any{},
			"details": c.details})
		v, _, _ := o.Receive("plaud", "", "bump the version")
		v = settled(t, o, v.ID)
		if (v.Status == ThreadAsking) != c.asking {
			t.Fatalf("details %q: status %s", c.details, v.Status)
		}
		if c.asking && (len(v.Messages) == 0 || v.Messages[len(v.Messages)-1].Text != c.details) {
			t.Fatalf("the question did not reach the thread: %+v", v.Messages)
		}
	}
}
