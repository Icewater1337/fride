package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/review"
	"github.com/Icewater1337/fride/internal/settings"
)

func failedProof(out string) review.Proof {
	return review.Proof{Repos: []review.ProofRepo{{Repo: "r", Checks: []review.Check{{Kind: "test", Command: "go test", Output: out}}}}}
}

// The same failing proof twice in a row is reported as not converging, and a
// green proof starts the count afresh. Nothing here fails the command.
func TestBrakeProofSameFailureTwice(t *testing.T) {
	cfg := &config.Config{StateDir: t.TempDir()}
	r, w, _ := os.Pipe()
	old := os.Stderr
	os.Stderr = w
	brakeProof(cfg, "t1", failedProof("--- FAIL: TestA (0.1s)"))
	brakeProof(cfg, "t1", failedProof("--- FAIL: TestA (9.9s)"))
	w.Close()
	os.Stderr = old
	b := make([]byte, 4096)
	n, _ := r.Read(b)
	if !strings.Contains(string(b[:n]), "NOT CONVERGING") {
		t.Fatalf("stderr: %q", b[:n])
	}
	brakeProof(cfg, "t1", review.Proof{OK: true})
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "merge-safety", "t1.json")); err != nil {
		t.Fatal(err)
	}
}

// brakeOutput runs the proofs through brakeProof and returns what it printed.
func brakeOutput(t *testing.T, cfg *config.Config, proofs ...review.Proof) string {
	t.Helper()
	r, w, _ := os.Pipe()
	old := os.Stderr
	os.Stderr = w
	for _, p := range proofs {
		brakeProof(cfg, "t1", p)
	}
	w.Close()
	os.Stderr = old
	b, _ := io.ReadAll(r)
	return string(b)
}

func repoErr(repo, err string) review.Proof {
	return review.Proof{Repos: []review.ProofRepo{{Repo: repo, Err: err}}}
}

// Two different repo-level errors are two failures, not the same one twice
// (#295).
func TestBrakeProofDifferentRepoErrors(t *testing.T) {
	cfg := &config.Config{StateDir: t.TempDir()}
	if out := brakeOutput(t, cfg, repoErr("r", "no build or test command"), repoErr("r", "the commands changed the working tree")); strings.Contains(out, "NOT CONVERGING") {
		t.Fatalf("different errors tripped the brake: %q", out)
	}
}

// The same repo-level error twice still trips it.
func TestBrakeProofSameRepoErrorTwice(t *testing.T) {
	cfg := &config.Config{StateDir: t.TempDir()}
	if out := brakeOutput(t, cfg, repoErr("r", "no build or test command"), repoErr("r", "no build or test command")); !strings.Contains(out, "NOT CONVERGING") {
		t.Fatalf("stderr: %q", out)
	}
}

// A proof with nothing to prove is not a failure (#295).
func TestBrakeProofNothingToProve(t *testing.T) {
	cfg := &config.Config{StateDir: t.TempDir()}
	none := review.Proof{Err: "no repository of this task has changed: there is nothing to prove"}
	if out := brakeOutput(t, cfg, none, none); strings.Contains(out, "NOT CONVERGING") {
		t.Fatalf("nothing to prove tripped the brake: %q", out)
	}
}

// A repo's own stallBrake: false applies when its only failure is a repo
// error (#295).
func TestBrakeProofRepoErrorUsesRepoSetting(t *testing.T) {
	off := false
	cfg := &config.Config{StateDir: t.TempDir(), Settings: &settings.Settings{
		Repos: map[string]*settings.Repo{"r": {MergeSafety: &settings.MergeSafety{StallBrake: &off}}},
	}}
	if out := brakeOutput(t, cfg, repoErr("r", "no build or test command"), repoErr("r", "no build or test command")); strings.Contains(out, "NOT CONVERGING") {
		t.Fatalf("stallBrake: false was ignored: %q", out)
	}
}

// A repo whose only failure is pre-existing is not the failing one: the repo
// that really failed picks the settings, and only its output counts (#321).
func TestBrakeProofSkipsPreExisting(t *testing.T) {
	off := false
	cfg := &config.Config{StateDir: t.TempDir(), Settings: &settings.Settings{
		Repos: map[string]*settings.Repo{"a": {MergeSafety: &settings.MergeSafety{StallBrake: &off}}},
	}}
	proof := func(aOut string) review.Proof {
		return review.Proof{Repos: []review.ProofRepo{
			{Repo: "a", Checks: []review.Check{{Kind: "test", Command: "go test", Output: aOut, PreExisting: true}}},
			{Repo: "b", Checks: []review.Check{{Kind: "build", Command: "go build", Output: "undefined: x"}}},
		}}
	}
	if out := brakeOutput(t, cfg, proof("--- FAIL: TestOld 1"), proof("--- FAIL: TestOld 2")); !strings.Contains(out, "NOT CONVERGING") {
		t.Fatalf("b's failure should reach the brake, with a's pre-existing output left out of the fingerprint: %q", out)
	}
}

// An interrupted `fride proof` records nothing (#357): the green proof stays,
// and the stall brake's ledger gets no entry.
func TestAnInterruptedProofIsNoVerdict(t *testing.T) {
	cfg := &config.Config{StateDir: t.TempDir()}
	green := review.Proof{OK: true, Taken: time.Now(), Repos: []review.ProofRepo{{Repo: "r"}}}
	if err := review.SaveProof(cfg, "t1", green); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := proveAndRecord(ctx, cfg, "t1", []review.Target{{RepoSpec: review.RepoSpec{Name: "r", Dir: t.TempDir()}, Test: "true"}}); err != review.ErrInterrupted {
		t.Fatalf("want ErrInterrupted, got %v", err)
	}
	if got := review.LoadProof(cfg, "t1"); !got.OK || !got.Taken.Equal(green.Taken) {
		t.Errorf("the green proof was replaced: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "merge-safety", "t1.json")); !os.IsNotExist(err) {
		t.Errorf("the ledger got an entry: %v", err)
	}
}
