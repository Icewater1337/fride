package bucket

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Icewater1337/fride/internal/release"
)

// EngineEnv names the fride that engines in virtual machines run, instead of
// the one LinuxFride finds.
const EngineEnv = "FRIDE_ENGINE_BINARY"

// LinuxFride gives the fride that runs in a virtual machine: for Linux, this
// computer's architecture, and of the version of this one. On Linux that is
// this program itself. Elsewhere a release fetches it from the release it is
// of, once, into the folder of the buckets; one built by hand needs one built
// by hand.
func LinuxFride(stateDir, version string) func(context.Context, io.Writer) (string, error) {
	return func(ctx context.Context, log io.Writer) (string, error) {
		if f := os.Getenv(EngineEnv); f != "" {
			return f, nil
		}
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		if runtime.GOOS == "linux" {
			return exe, nil
		}
		name := "fride_linux_" + runtime.GOARCH
		if !strings.HasPrefix(version, "v") {
			if r, err := filepath.EvalSymlinks(exe); err == nil {
				exe = r
			}
			beside := filepath.Join(filepath.Dir(exe), name)
			if _, err := os.Stat(beside); err != nil {
				return "", Needs{{Text: "this FrIDE was built by hand, so the one for the virtual machines has to be built too, into the same folder",
					Command: fmt.Sprintf("CGO_ENABLED=0 GOOS=linux GOARCH=%s go build -o %s .", runtime.GOARCH, name)}}
			}
			return beside, nil
		}

		dir := filepath.Join(Dir(stateDir), ".engine")
		have := filepath.Join(dir, name+"-"+filepath.Base(version))
		if _, err := os.Stat(have); err == nil {
			return have, nil
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		fmt.Fprintf(log, "fetching FrIDE %s for Linux\n", version)
		rel, err := release.Get(ctx, release.Tag(version))
		if err != nil {
			return "", fmt.Errorf("fetching FrIDE for the virtual machine: %w", err)
		}
		tmp, err := rel.Download(ctx, "linux", runtime.GOARCH, dir)
		if err != nil {
			return "", fmt.Errorf("fetching FrIDE for the virtual machine: %w", err)
		}
		if err := os.Rename(tmp, have); err != nil {
			return "", err
		}
		// Those of earlier versions are of no use any more.
		old, _ := filepath.Glob(filepath.Join(dir, "fride_linux_*"))
		for _, f := range old {
			if f != have {
				_ = os.Remove(f)
			}
		}
		return have, nil
	}
}
