package bucket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/atomicfile"
)

// A deleted bucket is kept for a while, like a deleted task: its folder moves
// to buckets/.trash/<id>-<time>, and its virtual machine stays as it is,
// stopped. Its logins do not stay.

// Keep is how long a deleted bucket can be taken back.
const Keep = 30 * 24 * time.Hour

// Deleted is a bucket in the trash.
type Deleted struct {
	// Entry names it there.
	Entry   string    `json:"entry"`
	Bucket  Bucket    `json:"bucket"`
	Deleted time.Time `json:"deleted"`
	Expires time.Time `json:"expires"`
	Tasks   int       `json:"tasks"`
	// Problem is why it could not be removed for good when its time was over.
	Problem string `json:"problem,omitempty"`
}

var entryRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}-[0-9]{6,}$`)

func (m *Manager) trash() string { return filepath.Join(Dir(m.stateDir), ".trash") }

func (m *Manager) entry(name string) (Files, error) {
	if !entryRe.MatchString(name) {
		return Files{}, fmt.Errorf("no deleted bucket %q", name)
	}
	return Files{filepath.Join(m.trash(), name)}, nil
}

func (f Files) deleted() string { return filepath.Join(f.Root, "deleted.json") }

// Delete puts a bucket to sleep and into the trash, without its logins.
func (m *Manager) Delete(id string, tasks int) (Deleted, error) {
	var d Deleted
	m.forget(id)
	err := m.remove(id, false, func(f Files) error {
		b, err := m.Get(id)
		if err != nil && b.ID == "" {
			return err
		}
		now := time.Now().UTC().Truncate(time.Second)
		d = Deleted{Entry: id + "-" + strconv.FormatInt(now.Unix(), 10), Bucket: b, Deleted: now, Expires: now.Add(Keep), Tasks: tasks}
		to, err := m.entry(d.Entry)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(m.trash(), 0o700); err != nil {
			return err
		}
		// The logins first: what is in the trash is no use to anybody who
		// finds it. All but the first are of an engine that ran here.
		gone := []string{filepath.Join(f.Root, "vault.json"), filepath.Join(f.Home(), "secrets"), filepath.Join(f.Home(), "handed"),
			filepath.Join(f.Home(), "codex", "auth.json")}
		scoped, _ := filepath.Glob(filepath.Join(f.Home(), "codex-homes", "*", "auth.json"))
		for _, p := range append(gone, scoped...) {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
		}
		if err := atomicfile.WriteJSON(f.deleted(), d, 0o600); err != nil {
			return err
		}
		return os.Rename(f.Root, to.Root)
	})
	if err == nil {
		log.Printf("bucket %s: deleted; it can be taken back until %s", id, d.Expires.Format(time.DateOnly))
	}
	return d, err
}

// forget has a bucket that runs take back its logins and secrets. In a machine
// of its own that is the only way to those on its disk. What does not come of
// it is gone when the bucket is taken back, which starts without any, or with
// the machine.
func (m *Manager) forget(id string) {
	e, b := m.Engine(id), Bucket{}
	if e != nil {
		b, _ = m.Get(id)
	}
	if b.ID == "" || m.Tell == nil {
		return
	}
	h := Hello{Bucket: b, Tokens: map[string]string{}}
	for _, i := range b.Git.Identities {
		h.Tokens[i.ID] = ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := m.Tell(ctx, e, h); err != nil {
		log.Printf("bucket %s: its secrets were not taken back before it stops: %v", id, err)
	}
}

// DeletedBuckets lists the trash, the latest first.
func (m *Manager) DeletedBuckets() []Deleted {
	entries, _ := os.ReadDir(m.trash())
	out := []Deleted{}
	for _, e := range entries {
		f, err := m.entry(e.Name())
		if err != nil {
			continue
		}
		var d Deleted
		if b, err := os.ReadFile(f.deleted()); err == nil && json.Unmarshal(b, &d) == nil {
			d.Entry = e.Name()
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b Deleted) int { return b.Deleted.Compare(a.Deleted) })
	return out
}

// Restore takes a bucket back, asleep and without logins.
func (m *Manager) Restore(name string) (string, error) {
	if !m.Owner() {
		return "", ErrNotOwner
	}
	f, err := m.entry(name)
	if err != nil {
		return "", err
	}
	var d Deleted
	b, err := os.ReadFile(f.deleted())
	if err == nil {
		err = json.Unmarshal(b, &d)
	}
	if err != nil {
		return "", fmt.Errorf("no deleted bucket %q", name)
	}
	id := d.Bucket.ID
	if !ValidID(id) || id == Default {
		return "", fmt.Errorf("the deleted bucket %q is damaged", name)
	}
	s := m.slot(id)
	s.op.Lock()
	defer s.op.Unlock()
	to := m.Files(id)
	if _, err := os.Lstat(to.Root); err == nil {
		return "", fmt.Errorf("there is another bucket %q now. Delete that one first; this one can be taken back until %s", id, d.Expires.Format(time.DateOnly))
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(f.Root, to.Root); err != nil {
		return "", err
	}
	if err := os.Remove(to.deleted()); err != nil {
		return "", err
	}
	st, err := loadState(m.stateDir, id)
	if err == nil && st.Awake {
		st.Awake = false
		err = saveState(m.stateDir, id, st)
	}
	m.set(s, Asleep, nil)
	return id, err
}

// Purge removes a deleted bucket for good, its virtual machine included.
func (m *Manager) Purge(name string) error {
	if !m.Owner() {
		return ErrNotOwner
	}
	f, err := m.entry(name)
	if err != nil {
		return err
	}
	// Its id is in the entry's name. Whoever takes it back at the same time
	// comes before or after this.
	s := m.slot(name[:strings.LastIndex(name, "-")])
	s.op.Lock()
	defer s.op.Unlock()
	var d Deleted
	b, err := os.ReadFile(f.deleted())
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no deleted bucket %q", name)
	}
	if err == nil {
		err = json.Unmarshal(b, &d)
	}
	if err == nil && !ValidID(d.Bucket.ID) {
		err = errors.New("it does not say which one it was")
	}
	if err != nil {
		return fmt.Errorf("the deleted bucket %q cannot be read: %w", name, err)
	}
	st, err := f.loadState()
	if err != nil {
		return err
	}
	in := d.Bucket.RunsIn
	if in == "" && st.Sandbox != "" {
		in = Sbx // its settings could not be read when it was deleted
	}
	other := false
	if st.Sandbox != "" {
		if other, err = namedElsewhere(f, st.Sandbox); err != nil {
			return fmt.Errorf("whether another bucket has the virtual machine %s is not clear, so it stays: %w", st.Sandbox, err)
		}
	}
	if p := m.places[in]; p != nil && !other {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		// Its machine is named after the folder it had.
		if err := p.Remove(ctx, Launch{Bucket: d.Bucket, Files: m.Files(d.Bucket.ID), State: &st}); err != nil {
			return err
		}
	}
	return os.RemoveAll(f.Root)
}

// Expire removes what has been in the trash for long enough.
func (m *Manager) Expire(now time.Time) {
	if !m.Owner() {
		return
	}
	for _, d := range m.DeletedBuckets() {
		if now.Before(d.Expires) {
			continue
		}
		if err := m.Purge(d.Entry); err != nil {
			log.Printf("the deleted bucket %s: %v", d.Entry, err)
			d.Problem = err.Error()
			if f, ferr := m.entry(d.Entry); ferr == nil {
				_ = atomicfile.WriteJSON(f.deleted(), d, 0o600)
			}
			continue
		}
		log.Printf("the deleted bucket %s is gone for good", d.Entry)
	}
}

// Renew lets a bucket whose virtual machine is gone make a new, empty one at
// its next start.
func (m *Manager) Renew(id string) error {
	if !m.Owner() {
		return ErrNotOwner
	}
	b, err := m.Get(id)
	if err != nil {
		return err
	}
	if !b.Walled() {
		return fmt.Errorf("the bucket %s has no virtual machine", id)
	}
	s := m.slot(id)
	s.op.Lock()
	defer s.op.Unlock()
	m.mu.Lock()
	gone := s.engine == nil && errors.Is(s.err, ErrGone)
	m.mu.Unlock()
	if !gone {
		return fmt.Errorf("the virtual machine of %s is not known to be gone; start the bucket", id)
	}
	if err := os.Remove(m.Files(id).Board()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := saveState(m.stateDir, id, State{}); err != nil {
		return err
	}
	m.set(s, Asleep, nil)
	return nil
}
