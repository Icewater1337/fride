package review

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A file over the line cap has no hunks in the diff, but the AI pass must
// still be told about it, so the model reads it from disk (#347).
func TestTruncatedFileReachesTheAIPass(t *testing.T) {
	cfg := aiCfg(t)
	bin, dir := fakeClaudeIn(t)
	c := version("h1", "v1", Hunk{ID: "aaa", Lines: []string{"+x := compute()"}})
	c.Repos[0].Files = append(c.Repos[0].Files, File{Path: "big.go", Hash: "b1", Truncated: true, Hunks: []Hunk{}})

	setAnswer(t, dir, groupModel, map[string]any{"groups": []any{
		map[string]any{"title": "Compute", "intent": "x", "hunks": []string{"aaa"}}}})
	setAnswer(t, dir, rateModel, map[string]any{"groups": []any{}, "findings": []any{}})
	setAnswer(t, dir, verifyModel, map[string]any{"verdicts": []any{}})
	if err := StartAI(cfg, "t1", bin, c); err != nil {
		t.Fatal(err)
	}
	a := waitAI(t, cfg, "t1")
	in, _ := os.ReadFile(filepath.Join(dir, groupModel+".in"))
	if !strings.Contains(string(in), "api/big.go") || !strings.Contains(string(in), "line cap") {
		t.Errorf("the truncated file must be listed for the model to read:\n%s", in)
	}
	if a.State != "done" || a.Read != 2 || len(a.NotReviewed) != 0 {
		t.Errorf("the truncated file is read and placed in a group: %+v", a)
	}
}

// Only truncated files count, and a version of the file no group covers is
// reported as not reviewed rather than silently taken as covered.
func TestTruncatedFileNoGroupCoversIsNotReviewed(t *testing.T) {
	c := version("h1", "v1", Hunk{ID: "aaa", Lines: []string{"+x"}})
	c.Repos[0].Files = append(c.Repos[0].Files, File{Path: "big.go", Hash: "b1", Truncated: true})
	hunks := catalog(c)
	if len(hunks) != 2 || !hunks[1].Truncated || len(hunks[1].Lines) != 0 {
		t.Fatalf("catalog: %+v", hunks)
	}
	p := planPass(AI{}, hunks, 1)
	if got := notReviewed(p.truncated, []Group{{Hunks: []string{"aaa"}}}); !slices.Equal(got, []string{"api/big.go"}) {
		t.Errorf("uncovered: %v", got)
	}
	if got := notReviewed(p.truncated, []Group{{Hunks: []string{"aaa", hunks[1].ID}}}); len(got) != 0 {
		t.Errorf("covered: %v", got)
	}
}
