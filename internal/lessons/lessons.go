// Package lessons is FrIDE's learning loop: what tasks that had problems
// taught, kept where the owner can read and edit it, and handed to new agents.
//
// Code decides, the agent only recommends. A retro agent proposes the cause
// and the text of a lesson (retro.go); this package does the counting, the
// dedup, the tagging and the capping, so the same inputs always give the same
// brief. The JSON file is the source of truth and the owner's to edit; the
// markdown beside it is generated from it and overwritten.
package lessons

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fride/internal/atomicfile"
)

// Roles a lesson can be for. A lesson with no role is for every role.
const (
	RoleCoder        = "coder"
	RoleReviewer     = "reviewer"
	RoleOrchestrator = "orchestrator"
)

// CheckAfter is how many times a lesson recurs before it is flagged as one
// that should become a check: a rule an agent has to be told three times is
// one the code should enforce.
const CheckAfter = 3

// Lesson is one thing learned. Repo, Role and Area say where it applies; an
// empty one means everywhere.
type Lesson struct {
	ID    string `json:"id"`
	Text  string `json:"text"`
	Cause string `json:"cause,omitempty"`
	Repo  string `json:"repo,omitempty"`
	Role  string `json:"role,omitempty"`
	// Area is a path inside Repo (a folder or file) the lesson is about.
	Area string `json:"area,omitempty"`
	// Count is how many tasks it has come up in.
	Count int `json:"count"`
	// Tasks are the tasks counted, so a retro run twice counts once.
	Tasks   []string  `json:"tasks,omitempty"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

// ShouldBecomeCheck reports a lesson that keeps recurring.
func (l Lesson) ShouldBecomeCheck() bool { return l.Count >= CheckAfter }

// Proposal is what the retro agent recommends. Match names an existing
// lesson's id when it is the same lesson again.
type Proposal struct {
	Text, Cause, Repo, Role, Area, Match string
}

// File is the lessons JSON: <dir>/lessons.json, with LESSONS.md beside it.
func File(dir string) string { return filepath.Join(dir, "lessons.json") }

// Dir is where the lessons live under a FrIDE home.
func Dir(home string) string { return filepath.Join(home, "lessons") }

var mu sync.Mutex // one FrIDE process writes; a second one would at worst lose a count

// Store is the parsed file. Bad holds entries that could not be read: they are
// written back untouched, because the owner's hand edit is theirs to fix.
type Store struct {
	Lessons []Lesson
	Bad     []json.RawMessage
}

// Load reads the file. A missing file is an empty store. An entry that is not
// a lesson (invalid, or with no text) is kept aside in Bad; a count under 1
// reads as 1. A file that is not a JSON array at all is an error, and Record
// refuses to write over it.
func Load(dir string) (Store, error) {
	var s Store
	b, err := os.ReadFile(File(dir))
	if os.IsNotExist(err) || (err == nil && len(strings.TrimSpace(string(b))) == 0) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return s, fmt.Errorf("%s is not a JSON list of lessons: %w", File(dir), err)
	}
	for _, r := range raw {
		var l Lesson
		if json.Unmarshal(r, &l) != nil || strings.TrimSpace(l.Text) == "" {
			s.Bad = append(s.Bad, r)
			continue
		}
		l.Count = max(l.Count, 1)
		s.Lessons = append(s.Lessons, l)
	}
	return s, nil
}

// Save writes the JSON and regenerates LESSONS.md.
func Save(dir string, s Store) error {
	out := make([]any, 0, len(s.Lessons)+len(s.Bad))
	for _, l := range s.Lessons {
		out = append(out, l)
	}
	for _, r := range s.Bad {
		out = append(out, r)
	}
	if err := atomicfile.WriteJSON(File(dir), out, 0o644); err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(dir, "LESSONS.md"), []byte(Markdown(s)), 0o644)
}

var nonWord = regexp.MustCompile(`[^\p{L}\p{N}]+`)

// key is the text compared for dedup: case, punctuation and spacing ignored.
func key(s string) string {
	return strings.TrimSpace(nonWord.ReplaceAllString(strings.ToLower(s), " "))
}

// Record counts one lesson learned in task: it bumps the lesson it matches
// (by id, else by the same text, repo, role and area), or adds a new one.
// created says which; crossed says the count has just reached CheckAfter.
// A task counts once per lesson.
func Record(dir string, p Proposal, task string, now time.Time) (l Lesson, created, crossed bool, err error) {
	mu.Lock()
	defer mu.Unlock()
	p.Role = strings.ToLower(strings.TrimSpace(p.Role))
	p.Repo, p.Area = strings.TrimSpace(p.Repo), strings.Trim(strings.TrimSpace(p.Area), "/")
	if key(p.Text) == "" {
		return l, false, false, fmt.Errorf("a lesson needs some text")
	}
	if !slices.Contains([]string{"", RoleCoder, RoleReviewer, RoleOrchestrator}, p.Role) {
		return l, false, false, fmt.Errorf("unknown role %q (want coder, reviewer, orchestrator, or none)", p.Role)
	}
	s, err := Load(dir)
	if err != nil {
		return l, false, false, err
	}
	i := slices.IndexFunc(s.Lessons, func(e Lesson) bool {
		return p.Match != "" && e.ID == p.Match ||
			key(e.Text) == key(p.Text) && e.Repo == p.Repo && e.Role == p.Role && e.Area == p.Area
	})
	if i < 0 {
		s.Lessons = append(s.Lessons, Lesson{ID: nextID(s), Text: strings.TrimSpace(p.Text), Cause: strings.TrimSpace(p.Cause),
			Repo: p.Repo, Role: p.Role, Area: p.Area, Count: 1, Tasks: nonEmpty(task), Created: now, Updated: now})
		created = true
		i = len(s.Lessons) - 1
	} else if e := &s.Lessons[i]; task == "" || !slices.Contains(e.Tasks, task) {
		e.Count++
		e.Tasks = append(e.Tasks, nonEmpty(task)...)
		e.Updated = now
		crossed = e.Count == CheckAfter
	}
	return s.Lessons[i], created, crossed, Save(dir, s)
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

var idNum = regexp.MustCompile(`^L(\d+)$`)

// nextID is one past the highest numeric id, so a lesson the owner deleted
// never has its id reused for a different one.
func nextID(s Store) string {
	n := 0
	for _, l := range s.Lessons {
		if m := idNum.FindStringSubmatch(l.ID); m != nil {
			var v int
			fmt.Sscan(m[1], &v)
			n = max(n, v)
		}
	}
	return fmt.Sprintf("L%d", n+1)
}

// For is what a new agent's brief carries: the lessons for repo and role whose
// area exists (hasArea says so; nil means every area applies), the most
// repeated first, then the most recently seen, then by id, at most limit.
// A lesson with no repo, role or area applies to all of them.
func For(s Store, repo, role string, hasArea func(repo, area string) bool, limit int) []Lesson {
	var out []Lesson
	for _, l := range s.Lessons {
		switch {
		case l.Repo != "" && l.Repo != repo, l.Role != "" && l.Role != role:
		case l.Area != "" && hasArea != nil && !hasArea(repo, l.Area):
		default:
			out = append(out, l)
		}
	}
	Sort(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Sort orders lessons for display and for the cap, deterministically.
func Sort(ls []Lesson) {
	slices.SortStableFunc(ls, func(a, b Lesson) int {
		switch {
		case a.Count != b.Count:
			return b.Count - a.Count
		case !a.Updated.Equal(b.Updated):
			return b.Updated.Compare(a.Updated)
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// Tags renders where a lesson applies: "repo · role · area/".
func (l Lesson) Tags() string {
	var t []string
	for _, v := range []string{l.Repo, l.Role, l.Area} {
		if v != "" {
			t = append(t, v)
		}
	}
	if len(t) == 0 {
		return "everywhere"
	}
	return strings.Join(t, " · ")
}

// Markdown is LESSONS.md: generated, so a hand edit of it is overwritten; the
// JSON is what to edit.
func Markdown(s Store) string {
	var b strings.Builder
	b.WriteString("# Lessons\n\nWhat finished tasks taught FrIDE. Generated from `lessons.json` next to this file: edit or delete lessons there, not here.\n")
	ls := slices.Clone(s.Lessons)
	Sort(ls)
	line := func(l Lesson) {
		fmt.Fprintf(&b, "- **%s** [%s] (%d×) %s", l.ID, l.Tags(), l.Count, l.Text)
		if l.Cause != "" {
			fmt.Fprintf(&b, " — cause: %s", l.Cause)
		}
		b.WriteString("\n")
	}
	var checks []Lesson
	for _, l := range ls {
		if l.ShouldBecomeCheck() {
			checks = append(checks, l)
		}
	}
	if len(checks) > 0 {
		b.WriteString("\n## Keeps happening: should become a check\n\n")
		for _, l := range checks {
			line(l)
		}
	}
	b.WriteString("\n## All lessons\n\n")
	for _, l := range ls {
		line(l)
	}
	if len(ls) == 0 {
		b.WriteString("None yet.\n")
	}
	if len(s.Bad) > 0 {
		fmt.Fprintf(&b, "\n%d entr%s in lessons.json could not be read and %s kept as they are.\n", len(s.Bad),
			map[bool]string{true: "y", false: "ies"}[len(s.Bad) == 1], map[bool]string{true: "was", false: "were"}[len(s.Bad) == 1])
	}
	return b.String()
}

// Brief renders the section of an agent's guide for the lessons that apply,
// or "" when none do.
func Brief(ls []Lesson) string {
	if len(ls) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n## Lessons from earlier tasks\n\nProblems earlier tasks in this repository ran into, most repeated first. Do not repeat them.\n\n")
	for _, l := range ls {
		fmt.Fprintf(&b, "- %s", l.Text)
		if l.Area != "" {
			fmt.Fprintf(&b, " (%s)", l.Area)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// ForTask is For across every repository of a task's workspace, each lesson
// once, under one cap.
func ForTask(s Store, repos []string, role string, hasArea func(repo, area string) bool, limit int) []Lesson {
	seen := map[string]bool{}
	var out []Lesson
	for _, r := range repos {
		for _, l := range For(s, r, role, hasArea, 0) {
			if k := l.ID + "\x00" + l.Text; !seen[k] {
				seen[k] = true
				out = append(out, l)
			}
		}
	}
	Sort(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
