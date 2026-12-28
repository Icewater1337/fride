package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Icewater1337/fride/internal/release"
)

func cmdUpdate() {
	exe, err := os.Executable()
	check(err)
	// fride is usually reached through a symlink on PATH: replace the file it
	// points to, not the link.
	exe, err = filepath.EvalSymlinks(exe)
	check(err)
	tag, err := selfUpdate(release.Latest(), exe, version)
	check(err)
	if tag == "" {
		fmt.Println("fride " + version + " is the latest version")
		return
	}
	fmt.Printf("fride %s → %s\n", version, tag)
	fmt.Println("a running `fride serve` keeps the old version until it is restarted")
}

// selfUpdate replaces exe with the latest release's binary for this platform,
// unless current is that release already. It returns the new tag, or "" when
// there was nothing to do.
func selfUpdate(api, exe, current string) (string, error) {
	ctx := context.Background()
	rel, err := release.Get(ctx, api)
	if err != nil {
		return "", err
	}
	if rel.Tag == current {
		return "", nil
	}
	// Download next to exe and rename over it. The rename is atomic, so a
	// failed update never leaves a broken fride behind, and a running
	// `fride serve` keeps the file it has open. Writing into exe in place
	// would also trip macOS, which kills a binary whose signed pages change.
	tmp, err := rel.Download(ctx, runtime.GOOS, runtime.GOARCH, filepath.Dir(exe))
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp) // nothing left to remove after the rename
	// Run it before trusting it: a cut-off download or a binary this machine
	// cannot execute fails here, while the old fride is still in place.
	out, err := exec.Command(tmp, "version").Output()
	if got := strings.TrimSpace(string(out)); err != nil || got != "fride "+rel.Tag {
		return "", fmt.Errorf("the downloaded %s does not run here (%v): %q", rel.Tag, err, got)
	}
	return rel.Tag, os.Rename(tmp, exe)
}
