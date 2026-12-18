package review

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/forge"
	"github.com/Icewater1337/fride/internal/journal"
)

// The evidence check before Done. An agent that says it is done is not
// evidence: each point of the task's plan needs a committed file or test, a
// green proof, or a note saying how it was verified by hand, and the change
// must not have weakened the tests. Code decides; the agent supplies the
// evidence notes.

// Point is one thing the plan asked for, numbered P1, P2… in plan order.
type Point struct{ ID, Text string }

// DoneCheck is what is missing before the task can be Done.
type DoneCheck struct {
	Missing  []Point
	Weakened []string
}

// OK reports a task with nothing missing.
func (d DoneCheck) OK() bool { return len(d.Missing) == 0 && len(d.Weakened) == 0 }

const (
	maxPoints = 30 // a plan longer than this is prose, not a checklist
	// shrunkTest is how many more lines a test file may lose than gain
	// before it counts as weakened: refactors shrink tests a little.
	shrunkTest = 5
)

var (
	bullet = regexp.MustCompile(`^\s*(?:[-*]|\d+[.)])\s+(?:\[[ xX]\]\s*)?(\S.*)$`)
	// "evidence P2: file x", "evidence P1, P3: verified by hand: how"
	evidenceNote = regexp.MustCompile(`(?is)^\s*evidence\s+(P\d+(?:\s*,\s*P\d+)*)\s*:\s*(.+)$`)
)

// IsEvidenceNote reports whether text has the shape of an evidence note. It
// says nothing of whether the evidence holds: CheckEvidence decides that.
func IsEvidenceNote(text string) bool { return evidenceNote.MatchString(text) }

// PlanPoints are the bullet or numbered lines of the latest plan entry.
// A task with no plan has no points, and so nothing to check.
func PlanPoints(entries []journal.Entry) []Point {
	var plan string
	for _, e := range entries {
		if e.Kind == journal.KindPlan {
			plan = e.Text
		}
	}
	var out []Point
	for _, l := range strings.Split(plan, "\n") {
		if m := bullet.FindStringSubmatch(l); m != nil && len(out) < maxPoints {
			out = append(out, Point{ID: fmt.Sprintf("P%d", len(out)+1), Text: strings.TrimSpace(m[1])})
		}
	}
	return out
}

// Sources is what evidence claims are checked against besides the change.
type Sources struct {
	// ProofOK says the last proof passed and still describes the trees.
	ProofOK bool
	// Heads are, per repository, the commit file and test claims are read
	// at; HEAD where none is given. Once the task's pull request is merged
	// it is the merged head: a commit made after the merge is not part of the
	// change that landed, and so no evidence of it (#373).
	Heads map[string]string
	// PR looks up a pull request cited as evidence ("pr <url> ..."): the
	// task repository it belongs to and what the forge says about it, or
	// nil when it cannot be verified. Nil: no reference holds.
	PR func(url string) (repo string, ref *forge.Ref)
}

func (s Sources) head(repo string) string {
	if h := s.Heads[repo]; h != "" {
		return h
	}
	return "HEAD"
}

// CheckEvidence looks for evidence of each plan point in the decision log and the
// change c, and for weakened tests.
func CheckEvidence(cfg *config.Config, slug string, entries []journal.Entry, c Changes, src Sources) DoneCheck {
	var d DoneCheck
	covered := map[string]bool{}
	for _, e := range entries {
		if e.Kind != journal.KindNote {
			continue
		}
		m := evidenceNote.FindStringSubmatch(e.Text)
		if m == nil || !evidenceHolds(cfg, slug, strings.TrimSpace(m[2]), c, src) {
			continue
		}
		for _, id := range strings.Split(m[1], ",") {
			covered[strings.ToUpper(strings.TrimSpace(id))] = true
		}
	}
	for _, p := range PlanPoints(entries) {
		if !covered[p.ID] {
			d.Missing = append(d.Missing, p)
		}
	}
	if cfg.Settings.EvidenceWeakenedTests() {
		d.Weakened = weakenedTests(c)
	}
	return d
}

// evidenceHolds verifies one evidence claim: a file committed in a repo of
// the task, a test name found in a committed test file of the change, a green
// proof, a by-hand note that says how, or a merged pull request that contains
// the commit, file or test cited.
func evidenceHolds(cfg *config.Config, slug, what string, c Changes, src Sources) bool {
	kind, arg, _ := strings.Cut(what, " ")
	arg = strings.TrimSpace(arg)
	switch strings.ToLower(strings.TrimSuffix(kind, ":")) {
	case "check":
		return src.ProofOK
	case "verified":
		how, ok := strings.CutPrefix(strings.ToLower(arg), "by hand:")
		return ok && strings.TrimSpace(how) != ""
	case "pr":
		return refHolds(cfg, slug, arg, src)
	case "file":
		for _, r := range c.Repos {
			if arg != "" && !strings.HasPrefix(arg, "-") && gitOK(filepath.Join(cfg.WorkspaceDir(slug), r.Repo), "cat-file", "-e", src.head(r.Repo)+":"+arg) {
				return true
			}
		}
	case "test":
		for _, r := range c.Repos {
			for _, f := range r.Files {
				if f.Status != "D" && IsTest(f.Path) && arg != "" &&
					gitOK(filepath.Join(cfg.WorkspaceDir(slug), r.Repo), "grep", "-qF", "-e", arg, src.head(r.Repo), "--", f.Path) {
					return true
				}
			}
		}
	}
	return false
}

// hexSHA is an abbreviated or full commit id.
var hexSHA = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

// refHolds verifies "<url> commit <sha>", "<url> file <path>" or "<url> test
// <name>" against the forge: the pull request is merged, on a repository of
// the task, and lists the commit or file. A test name must be in one of its
// test files as they are at its head commit, read from the task's clone (a
// commit id names its content, so the local copy is the forge's).
func refHolds(cfg *config.Config, slug, arg string, src Sources) bool {
	f := strings.Fields(arg)
	if len(f) < 3 || src.PR == nil {
		return false
	}
	url, kind, what := f[0], strings.ToLower(f[1]), strings.Join(f[2:], " ")
	repo, ref := src.PR(url)
	if ref == nil || ref.State != forge.Merged {
		return false
	}
	switch kind {
	case "commit":
		if !hexSHA.MatchString(what) {
			return false
		}
		for _, cm := range ref.Commits {
			if strings.HasPrefix(strings.ToLower(cm), strings.ToLower(what)) {
				return true
			}
		}
	case "file":
		for _, p := range ref.Files {
			if p == what {
				return true
			}
		}
	case "test":
		if !hexSHA.MatchString(ref.HeadSHA) || strings.HasPrefix(what, "-") {
			return false
		}
		dir := filepath.Join(cfg.WorkspaceDir(slug), repo)
		for _, p := range ref.Files {
			if IsTest(p) && gitOK(dir, "grep", "-qF", "-e", what, ref.HeadSHA, "--", p) {
				return true
			}
		}
	}
	return false
}

func gitOK(dir string, args ...string) bool {
	_, err := git(dir, args...)
	return err == nil
}

// weakenedTests lists the ways the change makes the tests prove less.
func weakenedTests(c Changes) []string {
	var out []string
	for _, r := range c.Repos {
		for _, f := range r.Files {
			// A rename out of the test paths drops the test from the run, like a delete.
			if f.OldPath != "" && IsTest(f.OldPath) && !IsTest(f.Path) {
				out = append(out, r.Repo+"/"+f.OldPath+" is moved out of the tests (to "+f.Path+")")
				continue
			}
			if !IsTest(f.Path) {
				continue
			}
			where := r.Repo + "/" + f.Path
			switch {
			case f.Status == "D":
				out = append(out, where+" is deleted")
				continue
			case f.Deleted-f.Added >= shrunkTest:
				out = append(out, fmt.Sprintf("%s lost %d lines and gained %d", where, f.Deleted, f.Added))
			}
			for _, h := range f.Hunks {
				for _, l := range h.Lines {
					if strings.HasPrefix(l, "+") && riskyLines[0].re.MatchString(l[1:]) {
						out = append(out, where+" skips a test")
						goto next
					}
				}
			}
		next:
		}
	}
	return out
}

// Instruction is what the agent is told when Done is refused: the missing
// points by name, and how to record the evidence.
func (d DoneCheck) Instruction() string {
	var b strings.Builder
	b.WriteString("Not done yet: FrIDE wants evidence before this task is marked done.")
	for _, p := range d.Missing {
		fmt.Fprintf(&b, " No evidence for %s %q.", p.ID, p.Text)
	}
	for _, w := range d.Weakened {
		fmt.Fprintf(&b, " Tests weakened: %s.", w)
	}
	if len(d.Missing) > 0 {
		id := d.Missing[0].ID
		fmt.Fprintf(&b, " Commit the file or test, then record it: `fride note note \"evidence %[1]s: file <path>\"`, `\"evidence %[1]s: test <name>\"`, `\"evidence %[1]s: check\"` (after a green `fride proof`), or `\"evidence %[1]s: verified by hand: <how>\"`."+
			" Once the pull request is merged, change no code: cite what it contains, `\"evidence %[1]s: pr <url> test <name>\"` (or `file <path>`, `commit <sha>`).", id)
	}
	if len(d.Weakened) > 0 {
		b.WriteString(" Restore the tests, or explain with `fride note decision` why they changed, and ask the owner.")
	}
	return b.String()
}
