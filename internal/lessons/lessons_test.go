package lessons

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)

func rec(t *testing.T, dir string, p Proposal, task string, at time.Time) (Lesson, bool, bool) {
	t.Helper()
	l, created, crossed, err := Record(dir, p, task, at)
	if err != nil {
		t.Fatal(err)
	}
	return l, created, crossed
}

func TestRecordDedupsCountsOncePerTaskAndFlagsTheThird(t *testing.T) {
	dir := t.TempDir()
	p := Proposal{Text: "Run the linter before pushing.", Repo: "api", Role: "coder", Area: "src/"}
	l, created, _ := rec(t, dir, p, "t1", t0)
	if !created || l.ID != "L1" || l.Count != 1 || l.Area != "src" {
		t.Fatalf("first: %+v created=%v", l, created)
	}
	p.Text = "  run the LINTER before pushing  " // same lesson, other spacing and case
	if l, created, _ = rec(t, dir, p, "t1", t0); created || l.Count != 1 {
		t.Fatalf("the same task counts once: %+v", l)
	}
	if l, _, crossed := rec(t, dir, p, "t2", t0.Add(time.Hour)); l.Count != 2 || crossed {
		t.Fatalf("second task: %+v", l)
	}
	l, _, crossed := rec(t, dir, p, "t3", t0.Add(2*time.Hour))
	if l.Count != 3 || !crossed || !l.ShouldBecomeCheck() {
		t.Fatalf("third task must cross the line: %+v crossed=%v", l, crossed)
	}
	if _, _, crossed := rec(t, dir, p, "t4", t0); crossed {
		t.Fatal("only the third crosses")
	}
	// Another repo is another lesson, and the match id overrides the text.
	if l, created, _ := rec(t, dir, Proposal{Text: "Run the linter before pushing.", Repo: "web"}, "t1", t0); !created || l.ID != "L2" {
		t.Fatalf("other repo: %+v", l)
	}
	if l, created, _ := rec(t, dir, Proposal{Text: "reworded entirely", Match: "L1"}, "t9", t0); created || l.ID != "L1" || l.Count != 5 {
		t.Fatalf("match: %+v", l)
	}
}

func TestForTagsOrdersAndCaps(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 15; i++ {
		p := Proposal{Text: fmt.Sprintf("lesson %02d", i), Repo: "api", Role: "coder"}
		for n := 0; n <= i%4; n++ { // counts 1..4
			rec(t, dir, p, fmt.Sprintf("t%d", n), t0.Add(time.Duration(i)*time.Minute))
		}
	}
	rec(t, dir, Proposal{Text: "other repo", Repo: "web"}, "t", t0)
	rec(t, dir, Proposal{Text: "reviewers only", Repo: "api", Role: "reviewer"}, "t", t0)
	rec(t, dir, Proposal{Text: "needs db/", Repo: "api", Area: "db"}, "t", t0)
	rec(t, dir, Proposal{Text: "for everyone"}, "t", t0)
	s, _ := Load(dir)

	got := For(s, "api", RoleCoder, func(repo, area string) bool { return area != "db" }, 12)
	if len(got) != 12 {
		t.Fatalf("cap: %d", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Count < got[i].Count {
			t.Fatalf("most repeated first: %v then %v", got[i-1], got[i])
		}
	}
	for _, l := range got {
		if l.Repo == "web" || l.Role == "reviewer" || l.Area == "db" {
			t.Fatalf("does not apply: %+v", l)
		}
	}
	// Among equal counts the newest comes first, then the id: deterministic.
	if got[0].Text != "lesson 11" || got[1].Text != "lesson 07" {
		t.Fatalf("order: %q %q", got[0].Text, got[1].Text)
	}
	all := ForTask(s, []string{"api", "web"}, RoleCoder, nil, 0)
	if len(all) != 15+3 { // 15 api coder lessons + needs db + everyone + other repo
		t.Fatalf("union: %d", len(all))
	}
}

func TestAHandEditedFileNeverCrashesAndKeepsWhatItCannotRead(t *testing.T) {
	dir := t.TempDir()
	hand := `[{"id":"L7","text":"kept","count":0},{"id":"L8"},"junk",{"id":"L9","text":"x","count":"many"}]`
	os.WriteFile(File(dir), []byte(hand), 0o644)
	s, err := Load(dir)
	if err != nil || len(s.Lessons) != 1 || s.Lessons[0].Count != 1 || len(s.Bad) != 3 {
		t.Fatalf("%+v %v", s, err)
	}
	l, _, _ := rec(t, dir, Proposal{Text: "new one"}, "t", t0)
	if l.ID != "L8" { // after the highest readable id
		t.Fatalf("id %s", l.ID)
	}
	b, _ := os.ReadFile(File(dir))
	if !strings.Contains(string(b), `"junk"`) || !strings.Contains(string(b), `"many"`) {
		t.Fatalf("unreadable entries must survive the rewrite: %s", b)
	}
	md, _ := os.ReadFile(filepath.Join(dir, "LESSONS.md"))
	if !strings.Contains(string(md), "3 entries in lessons.json could not be read") || !strings.Contains(string(md), "kept") {
		t.Fatalf("markdown: %s", md)
	}
}

func TestAFileThatIsNotAListIsNeverOverwritten(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(File(dir), []byte(`{oops`), 0o644)
	if _, _, _, err := Record(dir, Proposal{Text: "x"}, "t", t0); err == nil {
		t.Fatal("want an error")
	}
	if b, _ := os.ReadFile(File(dir)); string(b) != `{oops` {
		t.Fatalf("the owner's file was overwritten: %s", b)
	}
}

func TestMarkdownIsGeneratedFromTheJSON(t *testing.T) {
	dir := t.TempDir()
	for _, task := range []string{"a", "b", "c"} {
		rec(t, dir, Proposal{Text: "recurs", Cause: "why", Repo: "api"}, task, t0)
	}
	rec(t, dir, Proposal{Text: "once"}, "a", t0)
	md, _ := os.ReadFile(filepath.Join(dir, "LESSONS.md"))
	i := strings.Index(string(md), "should become a check")
	if i < 0 || !strings.Contains(string(md)[i:], "**L1** [api] (3×) recurs — cause: why") || !strings.Contains(string(md), "**L2** [everywhere] (1×) once") {
		t.Fatalf("%s", md)
	}
}

func TestApplyTagsDeterministicallyAndCaps(t *testing.T) {
	dir := t.TempDir()
	ps := []Proposal{
		{Text: "a", Repo: "nope", Role: "wizard", Area: "../etc"},
		{Text: "b", Repo: "web", Area: "/abs"},
		{Text: "c"}, {Text: "d"},
	}
	added, _, err := Apply(dir, ps, "t", []string{"api", "web"}, t0)
	if err != nil || len(added) != MaxPerTask {
		t.Fatalf("cap: %d %v", len(added), err)
	}
	if a := added[0]; a.Repo != "" || a.Role != "" || a.Area != "" {
		t.Fatalf("a: %+v", a)
	}
	if b := added[1]; b.Repo != "web" || b.Area != "" {
		t.Fatalf("b: %+v", b)
	}
	one, _, _ := Apply(t.TempDir(), []Proposal{{Text: "x", Repo: "elsewhere"}}, "t", []string{"api"}, t0)
	if one[0].Repo != "api" {
		t.Fatalf("a lone repo is the default: %+v", one[0])
	}
}

func TestRetroWithoutSignalsAsksNobodyAndWithThemRecords(t *testing.T) {
	dir := t.TempDir()
	asked := 0
	old := Ask
	defer func() { Ask = old }()
	Ask = func(_ context.Context, _, _, in string) ([]Proposal, error) {
		asked++
		if !strings.Contains(in, "[issue] CI failed") {
			t.Errorf("signals missing: %s", in)
		}
		return []Proposal{{Text: "Run the tests first", Role: "coder"}}, nil
	}
	if a, _, err := Retro(context.Background(), dir, "claude", dir, "t", []string{"api"}, nil, t0); err != nil || a != nil || asked != 0 {
		t.Fatalf("no signals: %v %v %d", a, err, asked)
	}
	a, _, err := Retro(context.Background(), dir, "claude", dir, "t", []string{"api"}, []Signal{{"issue", "CI failed"}}, t0)
	if err != nil || len(a) != 1 || a[0].Repo != "api" || asked != 1 {
		t.Fatalf("%v %v %d", a, err, asked)
	}
}

func TestBrief(t *testing.T) {
	if Brief(nil) != "" {
		t.Fatal("no lessons, no section")
	}
	if b := Brief([]Lesson{{Text: "do x", Area: "db"}}); !strings.Contains(b, "- do x (db)") {
		t.Fatal(b)
	}
}
