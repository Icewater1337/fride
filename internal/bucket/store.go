package bucket

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/Icewater1337/fride/internal/atomicfile"
	"golang.org/x/sys/unix"
)

// Dir holds the buckets of the FrIDE whose folder is stateDir. It is the only
// thing buckets add to that folder, so a FrIDE from before buckets existed
// still starts on it and simply does not see them.
func Dir(stateDir string) string { return filepath.Join(stateDir, "buckets") }

// Files is a bucket's folder on this computer, <stateDir>/buckets/<id>.
type Files struct{ Root string }

// FilesOf is the folder of bucket id. The id is checked by whoever took it
// from outside: it becomes part of a path.
func FilesOf(stateDir, id string) Files { return Files{filepath.Join(Dir(stateDir), id)} }

// Settings is bucket.json.
func (f Files) Settings() string { return filepath.Join(f.Root, "bucket.json") }

// Home is the engine's FRIDE_HOME where it runs on this computer.
func (f Files) Home() string { return filepath.Join(f.Root, "home") }

// Repos holds the main checkouts of an engine on this computer.
func (f Files) Repos() string { return filepath.Join(f.Root, "repos") }

// Workspaces holds the task workspaces of an engine on this computer.
func (f Files) Workspaces() string { return filepath.Join(f.Root, "workspaces") }

// Log is what the engine printed.
func (f Files) Log() string { return filepath.Join(f.Root, "engine.log") }

// Board is the bucket's tasks as last seen, shown while it sleeps.
func (f Files) Board() string { return filepath.Join(f.Root, "board.json") }

func (f Files) state() string { return filepath.Join(f.Root, "state.json") }

// State is what the front remembers of a bucket besides its settings.
type State struct {
	// Awake: its engine ran when the front last stopped, so it is started
	// again with the front.
	Awake bool `json:"awake,omitempty"`
	// Sandbox is the name of its virtual machine, made once and kept.
	Sandbox string `json:"sandbox,omitempty"`
	// Made is set once that machine was ready for the first time. From then on
	// it holds the bucket's work, so when it is not there it is lost, and not
	// quietly made anew.
	Made    bool      `json:"made,omitempty"`
	Started time.Time `json:"started,omitzero"`
}

// load reads the settings of the bucket id. Default needs no file.
func load(stateDir, id string) (Bucket, error) {
	b, err := os.ReadFile(FilesOf(stateDir, id).Settings())
	if errors.Is(err, os.ErrNotExist) && id == Default {
		return Bucket{ID: Default, RunsIn: Here}, nil
	}
	if err != nil {
		return Bucket{ID: id}, err
	}
	out := Bucket{}
	if err := json.Unmarshal(b, &out); err != nil {
		return Bucket{ID: id}, fmt.Errorf("bucket.json: %w", err)
	}
	if out.ID != id {
		return Bucket{ID: id}, fmt.Errorf("bucket.json says id %q, but its folder is %q", out.ID, id)
	}
	if id == Default {
		out.RunsIn = Here
	}
	return out, out.Validate()
}

// save writes a bucket's settings, checked first.
func save(stateDir string, b Bucket) error {
	if err := b.Validate(); err != nil {
		return err
	}
	f := FilesOf(stateDir, b.ID)
	if err := os.MkdirAll(f.Root, 0o700); err != nil {
		return err
	}
	return atomicfile.WriteJSON(f.Settings(), b, 0o600)
}

// loadState reads what the front remembers. A file that cannot be read is an
// error and not an empty state: that would say the bucket never had a machine.
func loadState(stateDir, id string) (State, error) { return FilesOf(stateDir, id).loadState() }

func (files Files) loadState() (State, error) {
	var s State
	f := files.state()
	b, err := os.ReadFile(f)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	if err != nil {
		return State{}, fmt.Errorf("%s: %w", f, err)
	}
	return s, nil
}

// HasMachine is an error unless the bucket's virtual machine is this one.
func HasMachine(stateDir, id, machine string) error {
	st, err := loadState(stateDir, id)
	if err == nil && (machine == "" || st.Sandbox != machine) {
		err = fmt.Errorf("%s is not the virtual machine of %s", machine, id)
	}
	return err
}

func saveState(stateDir, id string, s State) error {
	return atomicfile.WriteJSON(FilesOf(stateDir, id).state(), s, 0o600)
}

// ids lists the buckets that have a folder, Default first and always.
func ids(stateDir string) ([]string, error) {
	entries, err := os.ReadDir(Dir(stateDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return []string{Default}, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) || e.Name() == Default {
			continue
		}
		// A folder without settings is what a crash left of a bucket being
		// made or deleted, not a bucket.
		if _, err := os.Stat(filepath.Join(Dir(stateDir), e.Name(), "bucket.json")); err != nil {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return append([]string{Default}, out...), nil
}

// lock takes the lock that makes one front the only one to run the engines of
// a FrIDE folder. Two servers on one folder have always been possible; two
// engines on one bucket would write the same task store and conversations.
func lock(stateDir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(Dir(stateDir), ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, ErrNotOwner
	}
	return f, nil
}

// ErrNotOwner says that another server of the same folder runs the buckets.
var ErrNotOwner = errors.New("another `fride serve` on this FrIDE folder runs the buckets")
