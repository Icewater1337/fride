package bucket

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// The states of a bucket's engine.
const (
	Asleep   = "asleep"
	Starting = "starting"
	Awake    = "awake"
	Stopping = "stopping"
	Failed   = "failed"
)

// StartTimeout bounds a start: a first one may have to make the virtual
// machine.
const StartTimeout = 10 * time.Minute

// stopFor is how long an engine may take to stop its stacks and terminals.
var stopFor = 45 * time.Second

// Engine is a bucket's running engine, as the front reaches it.
type Engine struct {
	*Process
	Bucket string
	Key    string
	// Walled: it runs in a place of its own, not here.
	Walled bool
}

// View is a bucket as the front shows it.
type View struct {
	Bucket
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	// Isolated is false where the bucket only sorts (Here).
	Isolated bool `json:"isolated"`
}

// Manager keeps the buckets of one FrIDE folder and runs their engines.
type Manager struct {
	stateDir string
	places   map[string]Place
	owner    *os.File // the lock; nil when another server has it

	// Prepare fills in what an engine is told at its start (its logins). Nil
	// for nothing. Set before the first start.
	Prepare func(ctx context.Context, b Bucket, h *Hello) error
	// Started is called once an engine runs, before anybody else may use it.
	// An error ends it again.
	Started func(ctx context.Context, e *Engine) error
	// AskStop asks an engine to end in good order. Nil only ends its input.
	AskStop func(ctx context.Context, e *Engine) error
	// Ended is called when an engine is gone, however it ended.
	Ended func(id string)

	mu      sync.Mutex
	running map[string]*slot
	closing bool
}

// slot is one bucket's engine and what is happening to it.
type slot struct {
	// op serialises start, stop and delete of the bucket.
	op     sync.Mutex
	state  string
	err    error
	engine *Engine
}

// Open is the manager for the FrIDE folder stateDir. It adds the folder
// buckets/ and nothing else. places are the ones a bucket can run in here.
func Open(stateDir string, places map[string]Place) (*Manager, error) {
	if err := os.MkdirAll(Dir(stateDir), 0o700); err != nil {
		return nil, err
	}
	m := &Manager{stateDir: stateDir, places: places, running: map[string]*slot{}}
	f, err := lock(stateDir)
	if err != nil && !errors.Is(err, ErrNotOwner) {
		return nil, err
	}
	m.owner = f
	return m, nil
}

// Owner reports whether this server runs the engines (see lock).
func (m *Manager) Owner() bool { return m.owner != nil }

// Files is the folder of a bucket.
func (m *Manager) Files(id string) Files { return FilesOf(m.stateDir, id) }

func (m *Manager) slot(id string) *slot {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.running[id]
	if s == nil {
		s = &slot{state: Asleep}
		m.running[id] = s
	}
	return s
}

func (m *Manager) set(s *slot, state string, err error) {
	m.mu.Lock()
	s.state, s.err = state, err
	m.mu.Unlock()
}

// Get reads a bucket's settings.
func (m *Manager) Get(id string) (Bucket, error) {
	if !ValidID(id) {
		return Bucket{}, fmt.Errorf("%q cannot be a bucket", id)
	}
	b, err := load(m.stateDir, id)
	if errors.Is(err, os.ErrNotExist) {
		return Bucket{}, fmt.Errorf("no bucket %q", id)
	}
	return b, err
}

// List is every bucket, Default first. One whose settings cannot be read is
// listed with the reason instead of left out: it still holds work.
func (m *Manager) List() []View {
	all, _ := ids(m.stateDir)
	out := make([]View, 0, len(all))
	for _, id := range all {
		b, err := load(m.stateDir, id)
		v := View{Bucket: b, State: Awake, Isolated: b.Walled()}
		if id != Default {
			s := m.slot(id)
			m.mu.Lock()
			v.State = s.state
			if s.err != nil {
				v.Error = s.err.Error()
			}
			m.mu.Unlock()
		}
		if err != nil {
			v.State, v.Error = Failed, err.Error()
		}
		out = append(out, v)
	}
	return out
}

// Others lists the ids of the buckets beside Default.
func (m *Manager) Others() []string {
	all, _ := ids(m.stateDir)
	return all[1:]
}

// Save changes a bucket's settings. Where it runs is fixed: its files are
// there.
func (m *Manager) Save(b Bucket) error {
	old, err := m.Get(b.ID)
	if err != nil {
		return err
	}
	if b.ID != Default && b.RunsIn != old.RunsIn {
		return errors.New("runs_in cannot be changed: the bucket's files are where it runs")
	}
	b.Created = old.Created
	return save(m.stateDir, b)
}

// Create adds a bucket. Nothing of it runs yet.
func (m *Manager) Create(b Bucket) error {
	if !m.Owner() {
		return ErrNotOwner
	}
	if b.ID == Default {
		return errors.New("the bucket default is there already")
	}
	if err := b.Validate(); err != nil {
		return err
	}
	if m.places[b.RunsIn] == nil {
		return fmt.Errorf("this FrIDE cannot run a bucket in %q", b.RunsIn)
	}
	s := m.slot(b.ID)
	s.op.Lock()
	defer s.op.Unlock()
	// Refused whatever the folder holds: it may be what is left of a bucket
	// that went wrong, and with that its work.
	if err := os.Mkdir(m.Files(b.ID).Root, 0o700); errors.Is(err, os.ErrExist) {
		return fmt.Errorf("there is a bucket %q already", b.ID)
	} else if err != nil {
		return err
	}
	b.Created = time.Now().UTC().Truncate(time.Second)
	m.set(s, Asleep, nil)
	return save(m.stateDir, b)
}

// Discard takes back a bucket that was just created and holds nothing yet:
// its creation was cancelled or failed.
func (m *Manager) Discard(id string) error {
	return m.remove(id, func(f Files) error { return os.RemoveAll(f.Root) })
}

// remove ends a bucket's engine, clears its place and lets drop deal with
// its folder.
func (m *Manager) remove(id string, drop func(Files) error) error {
	if id == Default {
		return errors.New("the bucket default cannot be deleted")
	}
	if !m.Owner() {
		return ErrNotOwner
	}
	b, err := m.Get(id)
	if err != nil && b.ID == "" {
		return err
	}
	s := m.slot(id)
	s.op.Lock()
	defer s.op.Unlock()
	m.end(s)
	st := loadState(m.stateDir, id)
	if p := m.places[b.RunsIn]; p != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := p.Remove(ctx, Launch{Bucket: b, Files: m.Files(id), State: &st}); err != nil {
			return err
		}
	}
	if err := drop(m.Files(id)); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.running, id)
	m.mu.Unlock()
	return nil
}

// Engine is the bucket's engine, nil while it does not run.
func (m *Manager) Engine(id string) *Engine {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.running[id]; s != nil && s.state == Awake {
		return s.engine
	}
	return nil
}

// Engines are all that run, by id.
func (m *Manager) Engines() []*Engine {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Engine
	for _, s := range m.running {
		if s.state == Awake && s.engine != nil {
			out = append(out, s.engine)
		}
	}
	slices.SortFunc(out, func(a, b *Engine) int { return strings.Compare(a.Bucket, b.Bucket) })
	return out
}

// Start wakes a bucket and returns its engine; one that runs is returned as
// it is. ctx is the caller's patience: the start itself goes on without it.
func (m *Manager) Start(ctx context.Context, id string) (*Engine, error) {
	if id == Default {
		return nil, errors.New("the bucket default is this FrIDE itself; it always runs")
	}
	type res struct {
		e   *Engine
		err error
	}
	got := make(chan res, 1)
	go func() {
		e, err := m.start(id)
		got <- res{e, err}
	}()
	select {
	case r := <-got:
		return r.e, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *Manager) start(id string) (e *Engine, err error) {
	if !m.Owner() {
		return nil, ErrNotOwner
	}
	b, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	s := m.slot(id)
	s.op.Lock()
	defer s.op.Unlock()
	if e := m.Engine(id); e != nil {
		return e, nil
	}
	m.mu.Lock()
	closing := m.closing
	m.mu.Unlock()
	if closing {
		return nil, errors.New("FrIDE is stopping")
	}
	place := m.places[b.RunsIn]
	if place == nil {
		return nil, fmt.Errorf("this FrIDE cannot run a bucket in %q", b.RunsIn)
	}
	m.set(s, Starting, nil)
	defer func() {
		if err != nil {
			m.set(s, Failed, err)
			log.Printf("bucket %s: %v", id, err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), StartTimeout)
	defer cancel()
	if err := place.Check(ctx); err != nil {
		return nil, err
	}
	out, err := openLog(m.Files(id).Log())
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	hello := Hello{Key: hex.EncodeToString(key), Bucket: b}
	if m.Prepare != nil {
		if err := m.Prepare(ctx, b, &hello); err != nil {
			out.Close()
			return nil, err
		}
	}
	st := loadState(m.stateDir, id)
	p, err := place.Start(ctx, Launch{Bucket: b, Files: m.Files(id), State: &st, Hello: hello, Log: out})
	if err != nil {
		_ = saveState(m.stateDir, id, st) // a sandbox may have been made
		out.Close()
		return nil, err
	}
	e = &Engine{Process: p, Bucket: id, Key: hello.Key, Walled: b.Walled()}
	if m.Started != nil {
		if err := m.Started(ctx, e); err != nil {
			p.Kill()
			<-p.Done
			out.Close()
			return nil, err
		}
	}
	st.Awake, st.Started = true, time.Now().UTC().Truncate(time.Second)
	if err := saveState(m.stateDir, id, st); err != nil {
		log.Printf("bucket %s: %v", id, err)
	}
	m.mu.Lock()
	s.state, s.err, s.engine = Awake, nil, e
	m.mu.Unlock()
	log.Printf("bucket %s: awake", id)
	go m.watch(s, e, out)
	return e, nil
}

// Check says what is missing on this computer for a bucket to run in a place.
func (m *Manager) Check(ctx context.Context, place string) error {
	p := m.places[place]
	if p == nil {
		return fmt.Errorf("this FrIDE cannot run a bucket in %q", place)
	}
	return p.Check(ctx)
}

// Hello is what a running engine is told when its bucket's settings or logins
// have changed. What guards the bucket outside is brought up to them first.
func (m *Manager) Hello(ctx context.Context, id string) (Hello, error) {
	b, err := m.Get(id)
	if err != nil {
		return Hello{}, err
	}
	place := m.places[b.RunsIn]
	if place == nil {
		return Hello{}, fmt.Errorf("this FrIDE cannot run a bucket in %q", b.RunsIn)
	}
	h := Hello{Bucket: b}
	if m.Prepare != nil {
		if err := m.Prepare(ctx, b, &h); err != nil {
			return h, err
		}
	}
	st := loadState(m.stateDir, id)
	return place.Ready(ctx, Launch{Bucket: b, Files: m.Files(id), State: &st, Hello: h})
}

// watch notices an engine that ends by itself.
func (m *Manager) watch(s *slot, e *Engine, out io.Closer) {
	<-e.Done
	out.Close()
	m.mu.Lock()
	mine := s.engine == e && s.state == Awake && !m.closing // else end or Close is at it
	if mine {
		s.engine = nil
		s.state, s.err = Failed, fmt.Errorf("the engine ended unexpectedly; see %s", m.Files(e.Bucket).Log())
		log.Printf("bucket %s: %v", e.Bucket, s.err)
	}
	m.mu.Unlock()
	if mine && m.Ended != nil {
		m.Ended(e.Bucket)
	}
}

// Stop puts a bucket to sleep: its terminals and stacks end, its files stay.
func (m *Manager) Stop(id string) error {
	if id == Default {
		return errors.New("the bucket default is this FrIDE itself; stop `fride serve` instead")
	}
	if !m.Owner() {
		return ErrNotOwner
	}
	if _, err := m.Get(id); err != nil {
		return err
	}
	s := m.slot(id)
	s.op.Lock()
	defer s.op.Unlock()
	m.end(s)
	st := loadState(m.stateDir, id)
	st.Awake = false
	return saveState(m.stateDir, id, st)
}

// end stops the engine of a slot whose op lock is held, by asking, then by
// ending its input, then by killing it.
func (m *Manager) end(s *slot) {
	m.mu.Lock()
	e := s.engine
	if e != nil {
		s.state = Stopping
	} else {
		s.state, s.err = Asleep, nil
	}
	m.mu.Unlock()
	if e == nil {
		return
	}
	if m.AskStop != nil {
		ctx, cancel := context.WithTimeout(context.Background(), stopFor)
		if err := m.AskStop(ctx, e); err != nil {
			log.Printf("bucket %s: asked to stop: %v", e.Bucket, err)
		}
		cancel()
	}
	e.Release()
	select {
	case <-e.Done:
	case <-time.After(10 * time.Second):
		e.Kill()
		<-e.Done
	}
	m.mu.Lock()
	s.state, s.err, s.engine = Asleep, nil, nil
	m.mu.Unlock()
	if m.Ended != nil {
		m.Ended(e.Bucket)
	}
	log.Printf("bucket %s: asleep", e.Bucket)
}

// StartAgain wakes the buckets that were awake when the front last stopped,
// one after the other.
func (m *Manager) StartAgain() {
	if !m.Owner() {
		return
	}
	for _, id := range m.Others() {
		if loadState(m.stateDir, id).Awake {
			_, _ = m.start(id) // said in the list and the log
		}
	}
}

// Close ends every engine as the front stops. They are started again with
// the next one (StartAgain), and stacks are left running as they are on every
// restart.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closing = true
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, e := range m.Engines() {
		wg.Go(func() {
			e.Release()
			select {
			case <-e.Done:
			case <-time.After(8 * time.Second):
				e.Kill()
			}
		})
	}
	wg.Wait()
	if m.owner != nil {
		m.owner.Close()
	}
}

// maxLog is where an engine's log is moved to engine.log.1.
const maxLog = 4 << 20

func openLog(path string) (*os.File, error) {
	if fi, err := os.Stat(path); err == nil && fi.Size() > maxLog {
		_ = os.Rename(path, path+".1")
	}
	return os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
}
