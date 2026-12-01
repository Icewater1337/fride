package move

import (
	"os"
	"testing"
)

// #276: no test repo may start a background gc.
func TestGitAutoGCIsOff(t *testing.T) {
	repo := t.TempDir()
	run(t, repo, "init", "-q")
	if v := run(t, repo, "config", "gc.auto"); v != "0" {
		t.Fatalf("gc.auto = %q, want 0", v)
	}
	if v := run(t, repo, "config", "maintenance.auto"); v != "false" {
		t.Fatalf("maintenance.auto = %q, want false", v)
	}
}

// Fixtures live under a temporary home: a CLAUDE_CONFIG_DIR from the shell would
// point these tests at the developer's real Claude Code folder instead.
func TestMain(m *testing.M) {
	os.Unsetenv("CLAUDE_CONFIG_DIR")
	// git's detached auto-gc/maintenance (started by a commit) can still be
	// writing into .git/objects/pack when TempDir cleanup runs (#276). The env
	// reaches every git the tests start, the production git() included.
	for k, v := range map[string]string{"GIT_CONFIG_COUNT": "2",
		"GIT_CONFIG_KEY_0": "gc.auto", "GIT_CONFIG_VALUE_0": "0",
		"GIT_CONFIG_KEY_1": "maintenance.auto", "GIT_CONFIG_VALUE_1": "false"} {
		os.Setenv(k, v)
	}
	os.Exit(m.Run())
}
