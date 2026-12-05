package review

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A CI-proof repository opens its pull request as a draft without running its
// (here failing) local test, and says in the description that CI is the proof.
func TestCIProofSkipsTheLocalRunAndOpensADraft(t *testing.T) {
	dir, _, f, fdir := forgeT(t)
	cfg := testCfg(t)
	tg := target(dir, "", "echo local failed; exit 1")
	tg.CI = true
	res, err := OpenPR(context.Background(), cfg, "t1", []Target{tg}, PROptions{Forge: func(string) Forge { return f }})
	if err != nil || !res.Proof.OK {
		t.Fatalf("CI is the proof, so the failing local test must not refuse: %v", err)
	}
	if len(res.Proof.Repos[0].Checks) != 0 || !res.Proof.Repos[0].CI {
		t.Errorf("nothing should have run locally: %+v", res.Proof.Repos[0])
	}
	if log := readFile(t, filepath.Join(fdir, "log")); !strings.Contains(log, "pr create") || !strings.Contains(log, "--draft") {
		t.Errorf("want a draft pull request:\n%s", log)
	}
	if body := readFile(t, filepath.Join(fdir, "body.md")); !strings.Contains(body, "CI is the proof") {
		t.Errorf("the description should say CI is the proof:\n%s", body)
	}
}
