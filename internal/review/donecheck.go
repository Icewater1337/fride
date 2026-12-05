package review

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Icewater1337/fride/internal/config"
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

// CheckEvidence looks for evidence of each plan point in the decision log and the
// change c, and for weakened tests. proofOK says the last proof passed.
func CheckEvidence(cfg *config.Config, slug string, entries []journal.Entry, c Changes, proofOK bool) DoneCheck {
	var d DoneCheck
	covered := map[string]bool{}
	for _, e := range entries {
		if e.Kind != journal.KindNote {
			continue
		}
		m := evidenceNote.FindStringSubmatch(e.Text)
		if m == nil || !evidenceHolds(cfg, slug, strings.TrimSpace(m[2]), c, proofOK) {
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
// proof, or a by-hand note that says how.
func evidenceHolds(cfg *config.Config, slug, what string, c Changes, proofOK bool) bool {
	kind, arg, _ := strings.Cut(what, " ")
	arg = strings.TrimSpace(arg)
	switch strings.ToLower(strings.TrimSuffix(kind, ":")) {
	case "check":
		return proofOK
	case "verified":
		how, ok := strings.CutPrefix(strings.ToLower(arg), "by hand:")
		return ok && strings.TrimSpace(how) != ""
	case "file":
		for _, r := range c.Repos {
			if arg != "" && !strings.HasPrefix(arg, "-") && gitOK(filepath.Join(cfg.WorkspaceDir(slug), r.Repo), "cat-file", "-e", "HEAD:"+arg) {
				return true
			}
		}
	case "test":
		for _, r := range c.Repos {
			for _, f := range r.Files {
				if f.Status != "D" && IsTest(f.Path) && arg != "" &&
					gitOK(filepath.Join(cfg.WorkspaceDir(slug), r.Repo), "grep", "-qF", "-e", arg, "HEAD", "--", f.Path) {
					return true
				}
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
		fmt.Fprintf(&b, " Commit the file or test, then record it: `fride note note \"evidence %[1]s: file <path>\"`, `\"evidence %[1]s: test <name>\"`, `\"evidence %[1]s: check\"` (after a green `fride proof`), or `\"evidence %[1]s: verified by hand: <how>\"`.", id)
	}
	if len(d.Weakened) > 0 {
		b.WriteString(" Restore the tests, or explain with `fride note decision` why they changed, and ask the owner.")
	}
	return b.String()
}
