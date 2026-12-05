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
