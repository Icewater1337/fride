package review

import (
	"reflect"
	"testing"

	"github.com/Icewater1337/fride/internal/journal"
)

func TestPlanPointsAreTheLatestPlansBullets(t *testing.T) {
	es := []journal.Entry{
		{Kind: journal.KindPlan, Text: "- old"},
		{Kind: journal.KindPlan, Text: "Goal\n- [ ] add the endpoint\n* [x] document it\n3. cover errors\nplain prose\n"},
		{Kind: journal.KindNote, Text: "- not a plan"},
	}
	got := PlanPoints(es)
	want := []Point{{"P1", "add the endpoint"}, {"P2", "document it"}, {"P3", "cover errors"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	if PlanPoints(nil) != nil {
		t.Fatal("no plan, no points")
	}
}

func TestWeakenedTests(t *testing.T) {
	c := Changes{Repos: []RepoChanges{{Repo: "api", Files: []File{
		{Path: "a_test.go", Status: "D"},
		{Path: "b_test.go", Status: "M", Added: 1, Deleted: 9},
		{Path: "c_test.go", Status: "M", Added: 3, Deleted: 4, Hunks: []Hunk{{Lines: []string{"+\tt.Skip(\"later\")"}}}},
		{Path: "d_test.go", Status: "M", Added: 10, Deleted: 5}, // grew: fine
		{Path: "main.go", Status: "M", Deleted: 50},             // not a test
	}}}}
	got := weakenedTests(c)
	if len(got) != 3 {
		t.Fatalf("%v", got)
	}
}

// A test moved out of the test paths leaves the test run like a deleted one.
func TestWeakenedTestsMovedOut(t *testing.T) {
	c := Changes{Repos: []RepoChanges{{Repo: "api", Files: []File{
		{Path: "api_test.go.off", OldPath: "api_test.go", Status: "R"},
		{Path: "old/x.py", OldPath: "tests/x.py", Status: "R"},
		{Path: "gone_test.go", Status: "D"},
		{Path: "b_test.go", OldPath: "a_test.go", Status: "R"}, // still a test
	}}}}
	got := weakenedTests(c)
	want := []string{
		"api/api_test.go is moved out of the tests (to api_test.go.off)",
		"api/tests/x.py is moved out of the tests (to old/x.py)",
		"api/gone_test.go is deleted",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%q", got)
	}
}
