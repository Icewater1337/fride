package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/review"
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
