package bucket

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakePlace runs engines that are nothing but a handle.
type fakePlace struct {
	starts, removes atomic.Int32
	fail            error
	mu              sync.Mutex
	last            *Process
	launch          Launch
}

func (p *fakePlace) Check(context.Context) error                      { return nil }
func (p *fakePlace) Remove(context.Context, Launch) error             { p.removes.Add(1); return nil }
func (p *fakePlace) Ready(_ context.Context, o Launch) (Hello, error) { return o.Hello, nil }
func (p *fakePlace) Start(_ context.Context, o Launch) (*Process, error) {
	p.starts.Add(1)
	time.Sleep(20 * time.Millisecond)
	if p.fail != nil {
		return nil, p.fail
	}
	o.State.Sandbox = "box"
	pr, pw := io.Pipe()
	proc := &Process{Done: make(chan struct{}), stdin: pw, Dial: "127.0.0.1:1"}
	var once sync.Once
	end := func() { once.Do(func() { close(proc.Done) }) }
	proc.kill = end
	go func() { _, _ = io.Copy(io.Discard, pr); end() }()
	p.mu.Lock()
	p.last, p.launch = proc, o
	p.mu.Unlock()
	return proc, nil
}

func open(t *testing.T) (*Manager, *fakePlace, string) {
	t.Helper()
	dir := t.TempDir()
	p := &fakePlace{}
	m, err := Open(dir, map[string]Place{Sbx: p})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, p, dir
}

func stateOf(m *Manager, id string) View {
	for _, v := range m.List() {
		if v.ID == id {
			return v
		}
	}
	return View{}
}

func TestOpenAddsOnlyItsFolder(t *testing.T) {
	m, _, dir := open(t)
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "buckets" {
		t.Errorf("the FrIDE folder got %v", entries)
	}
	l := m.List()
	if len(l) != 1 || l[0].ID != Default || l[0].State != Awake || l[0].Isolated {
		t.Errorf("a new FrIDE has %+v", l)
	}
	if err := m.Save(Bucket{ID: Default, Title: "Mine"}); err != nil {
		t.Fatal(err)
	}
	if v := stateOf(m, Default); v.Label() != "Mine" || v.RunsIn != Here {
		t.Errorf("default renamed is %+v", v)
	}
	if _, err := m.Start(context.Background(), Default); err == nil {
		t.Error("default was started")
	}
	if err := m.Discard(Default); err == nil {
		t.Error("default was deleted")
	}
}

func TestStartStop(t *testing.T) {
	m, p, dir := open(t)
	if err := m.Create(work()); err != nil {
		t.Fatal(err)
	}
	if err := m.Create(work()); err == nil {
		t.Error("the same bucket was created twice")
	}
	if v := stateOf(m, "work"); v.State != Asleep || !v.Isolated {
		t.Errorf("a new bucket is %+v", v)
	}
	// Two at once are one start.
	var wg sync.WaitGroup
	var got [3]*Engine
	for i := range got {
		wg.Go(func() { got[i], _ = m.Start(context.Background(), "work") })
	}
	wg.Wait()
	if p.starts.Load() != 1 || got[0] == nil || got[0] != got[1] || got[1] != got[2] {
		t.Fatalf("%d starts, engines %v", p.starts.Load(), got)
	}
	first := got[0].Key
	if len(first) != 64 || p.launch.Hello.Key != first {
		t.Errorf("key %q, the engine was told %q", first, p.launch.Hello.Key)
	}
	if err := m.Stop("work"); err != nil {
		t.Fatal(err)
	}
	if m.Engine("work") != nil || stateOf(m, "work").State != Asleep {
		t.Errorf("after stop: %+v", stateOf(m, "work"))
	}
	e, err := m.Start(context.Background(), "work")
	if err != nil {
		t.Fatal(err)
	}
	if e.Key == first {
		t.Error("the second start has the key of the first")
	}
	// An engine that dies is said, not restarted for ever.
	p.last.Kill()
	for end := time.Now().Add(2 * time.Second); stateOf(m, "work").State != Failed; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("after its engine died: %+v", stateOf(m, "work"))
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "buckets", "work", "state.json"))
	if !strings.Contains(string(b), `"sandbox": "box"`) || strings.Contains(string(b), first) {
		t.Errorf("state.json: %s", b)
	}
}

func TestAwakeBucketsStartAgain(t *testing.T) {
	m, _, dir := open(t)
	for _, id := range []string{"work", "home"} {
		b := work()
		b.ID = id
		if err := m.Create(b); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Start(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Stop("home"); err != nil {
		t.Fatal(err)
	}
	// A second server on the folder sees them and leaves them alone.
	other, err := Open(dir, map[string]Place{Sbx: &fakePlace{}})
	if err != nil {
		t.Fatal(err)
	}
	if other.Owner() || len(other.List()) != 3 {
		t.Errorf("the second server owns=%v and sees %v", other.Owner(), other.List())
	}
	if _, err := other.Start(context.Background(), "home"); !errors.Is(err, ErrNotOwner) {
		t.Errorf("the second server started a bucket: %v", err)
	}
	m.Close()
	p := &fakePlace{}
	next, err := Open(dir, map[string]Place{Sbx: p})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.StartAgain()
	if next.Engine("work") == nil || next.Engine("home") != nil {
		t.Errorf("after a restart: %+v", next.List())
	}
}

func TestAFailedStartIsSaid(t *testing.T) {
	m, p, _ := open(t)
	if err := m.Create(work()); err != nil {
		t.Fatal(err)
	}
	p.fail = errors.New("no room")
	if _, err := m.Start(context.Background(), "work"); err == nil {
		t.Fatal("started")
	}
	if v := stateOf(m, "work"); v.State != Failed || v.Error != "no room" {
		t.Errorf("%+v", v)
	}
	p.fail = nil
	m.Started = func(context.Context, *Engine) error { return errors.New("does not answer") }
	if _, err := m.Start(context.Background(), "work"); err == nil || m.Engine("work") != nil {
		t.Errorf("an engine that does not answer is used: %v", err)
	}
	if err := m.Discard("work"); err != nil {
		t.Fatal(err)
	}
	if len(m.Others()) != 0 || p.removes.Load() != 1 {
		t.Errorf("after discard: %v, %d removes", m.Others(), p.removes.Load())
	}
}

// A bucket whose settings are broken still holds work, so it is shown.
func TestBrokenSettingsAreShown(t *testing.T) {
	m, _, dir := open(t)
	d := filepath.Join(dir, "buckets", "work")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "bucket.json"), []byte(`{"id":"other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if v := stateOf(m, "work"); v.State != Failed || !strings.Contains(v.Error, "other") {
		t.Errorf("%+v", v)
	}
	if err := m.Create(work()); err == nil {
		t.Error("created over it")
	}
}

// An engine that does not answer cannot keep its bucket from being stopped,
// and what hangs on it is told, however it ends.
func TestStoppingAnEngineThatHangs(t *testing.T) {
	defer func(d time.Duration) { stopFor = d }(stopFor)
	stopFor = 50 * time.Millisecond
	m, p, _ := open(t)
	m.AskStop = func(ctx context.Context, _ *Engine) error { <-ctx.Done(); return ctx.Err() }
	ended := make(chan string, 2)
	m.Ended = func(id string) { ended <- id }
	if err := m.Create(work()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	if err := m.Stop("work"); err != nil || time.Since(at) > 5*time.Second {
		t.Errorf("stopped after %s: %v", time.Since(at), err)
	}
	if id := <-ended; id != "work" {
		t.Errorf("%q ended", id)
	}
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	p.last.Kill()
	<-ended
	if len(ended) != 0 {
		t.Error("told twice")
	}
}

// A child of the engine that keeps its output open does not keep the engine
// from being over.
func TestAnEndedEngineIsOver(t *testing.T) {
	t.Parallel() // it waits for a few seconds
	cmd := exec.Command("/bin/sh", "-c", `read l; echo '{"proto":1,"addr":"127.0.0.1:1"}'; sleep 60 & read l; exit 0`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p, err := launch(context.Background(), cmd, Hello{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }()
	p.Release()
	select {
	case <-p.Done:
	case <-time.After(20 * time.Second):
		t.Fatal("still waiting for the child of an engine that has ended")
	}
}

// A deleted bucket waits in the trash without its logins, its name is free,
// and it goes for good only when its time is over.
func TestDeleteAndTakeBack(t *testing.T) {
	m, p, dir := open(t)
	if err := m.Create(work()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	f := m.Files("work")
	secret := filepath.Join(f.Home(), "secrets", "git", "gl")
	told := 0
	m.Tell = func(_ context.Context, e *Engine, h Hello) error {
		if told++; e == nil || h.Bucket.ID != "work" || h.Secrets != nil {
			t.Errorf("told %+v", h)
		}
		return errors.New("busy")
	}
	for _, n := range []string{filepath.Join(f.Root, "vault.json"), secret, filepath.Join(f.Home(), "codex", "auth.json"),
		filepath.Join(f.Home(), "codex-homes", "ab", "auth.json"), filepath.Join(f.Home(), "handed", "git-ab"), filepath.Join(f.Workspaces(), "a", "file")} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(n), 0o700), os.WriteFile(n, []byte("x"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	d, err := m.Delete("work", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Others()) != 0 || p.removes.Load() != 0 {
		t.Errorf("buckets %v, %d machines removed", m.Others(), p.removes.Load())
	}
	select {
	case <-p.last.Done:
	default:
		t.Error("its engine still runs")
	}
	if l := m.DeletedBuckets(); len(l) != 1 || l[0].Tasks != 3 || l[0].Entry != d.Entry || l[0].Bucket.ID != "work" {
		t.Errorf("the trash: %+v", l)
	}
	if told != 1 {
		t.Errorf("it was told %d times to take back its secrets", told)
	}
	for _, n := range []string{"vault.json", "home/secrets", "home/codex/auth.json", "home/codex-homes/ab/auth.json", "home/handed"} {
		if _, err := os.Stat(filepath.Join(dir, "buckets", ".trash", d.Entry, n)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is in the trash: %v", n, err)
		}
	}

	// Its name can be used again, and then it cannot come back.
	if err := m.Create(work()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Restore(d.Entry); err == nil {
		t.Error("it came back over another one")
	}
	if err := m.Discard("work"); err != nil {
		t.Fatal(err)
	}
	if id, err := m.Restore(d.Entry); err != nil || id != "work" {
		t.Fatalf("%q, %v", id, err)
	}
	if v := stateOf(m, "work"); v.State != Asleep || len(m.DeletedBuckets()) != 0 {
		t.Errorf("back: %+v", v)
	}
	if _, err := os.Stat(filepath.Join(f.Workspaces(), "a", "file")); err != nil {
		t.Error(err)
	}
	if st, err := loadState(dir, "work"); err != nil || st.Sandbox != "box" || st.Awake {
		t.Errorf("its machine: %+v %v", st, err)
	}

	if d, err = m.Delete("work", 0); err != nil {
		t.Fatal(err)
	}
	before := p.removes.Load()
	m.Expire(time.Now().Add(Keep - time.Hour))
	if len(m.DeletedBuckets()) != 1 {
		t.Error("gone too early")
	}
	m.Expire(time.Now().Add(Keep + time.Hour))
	if len(m.DeletedBuckets()) != 0 || p.removes.Load() != before+1 {
		t.Errorf("after its time: %+v, %d machines removed", m.DeletedBuckets(), p.removes.Load()-before)
	}
	for _, n := range []string{"", "..", "work", "../work-1234567"} {
		if err := m.Purge(n); err == nil {
			t.Errorf("%q was removed", n)
		}
	}
	if _, err := m.Delete(Default, 0); err == nil {
		t.Error("default was deleted")
	}
}

// A host nobody can reach from inside is refused before anything is made, and
// again when it is added; one that was there already blocks nothing.
func TestHostsThatNeverWork(t *testing.T) {
	m, err := Open(t.TempDir(), map[string]Place{Sbx: &fakePlace{}, Here: &fakePlace{}})
	if err != nil {
		t.Fatal(err)
	}
	b := Bucket{ID: "work", RunsIn: Sbx, Commit: Person{Name: "J", Email: "j@example.com"}, Repos: []string{"http://127.0.0.1:3000/team/app.git"}}
	if err := m.Create(b); err == nil || !strings.Contains(err.Error(), "127.0.0.1:3000 is this computer") {
		t.Errorf("created: %v", err)
	}
	if _, err := os.Stat(m.Files("work").Root); err == nil {
		t.Error("something was made")
	}
	b.RunsIn = Here // no wall, so it does reach it
	if err := m.Fits(b); err != nil {
		t.Error(err)
	}
	b.RunsIn, b.Repos = Sbx, nil
	if err := m.Create(b); err != nil {
		t.Fatal(err)
	}
	if err := m.Fits(b); err == nil {
		t.Error("it fits twice")
	}
	own := b
	own.Network = []string{"localhost:5432"}
	if err := m.Save(own); err == nil {
		t.Error("localhost was added")
	}
	if err := newHosts(own, own); err != nil {
		t.Errorf("what was there already blocks a change: %v", err)
	}
}
