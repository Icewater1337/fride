package review

import (
	"fmt"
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

// A finding on a truncated file quotes the file on disk, where the model read
// it, and survives verification instead of being dropped for citing nothing.
func TestFindingOnTruncatedFileIsVerifiedFromDisk(t *testing.T) {
	cfg := aiCfg(t)
	bin, dir := fakeClaudeIn(t)
	ws := filepath.Join(cfg.WorkspaceDir("t1"), "api")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "big.go"), []byte("package api\n\nfunc open() { skipTLS = true }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := version("h1", "v1", Hunk{ID: "aaa", Lines: []string{"+x := compute()"}})
	c.Repos[0].Files = append(c.Repos[0].Files, File{Path: "big.go", Hash: "b1", Truncated: true})
	big := hunkID("big.go", []string{"b1"})

	setAnswer(t, dir, groupModel, map[string]any{"groups": []any{}})
	setAnswer(t, dir, rateModel, map[string]any{"groups": []any{},
		"findings": []any{finding("red", "TLS check off", big, "skipTLS = true")}})
	setAnswer(t, dir, verifyModel, map[string]any{"verdicts": []any{map[string]any{"index": 0, "real": true, "reason": "r"}}})
	if err := StartAI(cfg, "t1", bin, c); err != nil {
		t.Fatal(err)
	}
	a := waitAI(t, cfg, "t1")
	if a.State != "done" || len(a.Findings) != 1 || a.Findings[0].Path != "big.go" || a.Unverified != 0 {
		t.Fatalf("the finding on the truncated file must be kept: %+v", a)
	}
	in, _ := os.ReadFile(filepath.Join(dir, verifyModel+".in"))
	if !strings.Contains(string(in), "+func open() { skipTLS = true }") {
		t.Errorf("the verifier must see the quoted line from disk:\n%s", in)
	}
}

// Findings on different lines of a file over the line cap are different
// problems: each needs its own agreement, not one shared window line (#354).
func TestFindingsOnDifferentLinesOfTruncatedFileStayApart(t *testing.T) {
	bin, dir := fakeClaudeIn(t)
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	var src strings.Builder
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&src, "v%d := step%d()\n", i, i)
	}
	if err := os.WriteFile(filepath.Join(ws, "api", "big.go"), []byte(src.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	big := hunkRef{ID: "big", Repo: "api", Path: "big.go", Truncated: true}
	setAnswer(t, dir, groupModel, map[string]any{"groups": []any{
		map[string]any{"title": "Big", "intent": "x", "hunks": []string{"big"}}}})
	setAnswer(t, dir, rateModel+"-correctness", rated(3, "c",
		finding("red", "Bug A", "big", "v300 := step300()"), finding("red", "Bug C", "big", "v500 :=")))
	setAnswer(t, dir, rateModel+"-security", rated(3, "s",
		finding("red", "Bug B", "big", "v900 := step900()"), finding("red", "Bug C again", "big", "step500()")))
	setAnswer(t, dir, verifyModel, map[string]any{"verdicts": []any{map[string]any{"index": 0, "real": true, "reason": "r"}}})

	res, err := runAI(t.Context(), bin, ws, []hunkRef{big}, PassOptions{Finders: 2, Agree: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.NoConsensus != 2 {
		t.Errorf("lines 300 and 900, one finder each: want two clusters without agreement, got %d", res.NoConsensus)
	}
	// Different quotes of one line are still one problem.
	if len(res.Findings) != 1 || res.Findings[0].Title != "Bug C" || res.Findings[0].Votes != 2 {
		t.Errorf("line 500, both finders: want one agreed finding, got %+v", res.Findings)
	}
}
