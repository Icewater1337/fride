package bucket

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Proto is the version of what front and engine say to each other. An engine
// is started from the same release as its front, so a difference means a
// half-done update, and the engine is not used.
const Proto = 1

// Hello is what the front tells an engine it starts, one line of JSON on its
// standard input. It carries the key and the logins, so it is never put on a
// command line or in the environment, which other processes can read. The
// input stays open for as long as the front lives: its end is how an engine
// learns that nobody is there any more.
type Hello struct {
	Proto int `json:"proto"`
	// Key is what every request of the front carries, new at every start.
	Key string `json:"key"`
	// Listen is the address the engine listens on for the front.
	Listen string `json:"listen"`
	Bucket Bucket `json:"bucket"`
	// Repos and Workspaces are the folders of the main checkouts and of the
	// task workspaces, in the place the engine runs in.
	Repos      string `json:"repos"`
	Workspaces string `json:"workspaces"`
	// Tokens are the git logins' tokens by identity id, or what stands for
	// them where the wall adds the real one on the way out. "" is a token that
	// was taken away; an identity that is not named here keeps what it has,
	// which may be one set inside the bucket.
	Tokens map[string]string `json:"tokens,omitempty"`
	// Secrets are the bucket's others, all of them. A guarded one has its
	// placeholder for a value.
	Secrets []Secret `json:"secrets,omitempty"`
}

// Greeting is the engine's answer, one line of JSON on its standard output.
type Greeting struct {
	Proto   int    `json:"proto"`
	Addr    string `json:"addr"`
	Version string `json:"version"`
	Error   string `json:"error,omitempty"`
}

// Place is where engines run.
type Place interface {
	// Check says what is missing on this computer for a bucket to run in
	// this place, nil when nothing is.
	Check(ctx context.Context) error
	// Ready brings what guards the bucket outside its engine up to its
	// settings: network rules, logins. It returns the hello as the engine may
	// see it. Start does this itself; it is called on its own when settings
	// change while the engine runs.
	Ready(ctx context.Context, o Launch) (Hello, error)
	// Start runs a bucket's engine and returns once the engine has answered.
	// What the engine prints goes to log.
	Start(ctx context.Context, o Launch) (*Process, error)
	// Remove deletes what the place keeps of a bucket outside its folder.
	// The engine is not running.
	Remove(ctx context.Context, o Launch) error
}

// Launch is what a place needs to know of a bucket.
type Launch struct {
	Bucket Bucket
	Files  Files
	State  *State // a place may write to it
	// Keep writes State down now. What the place makes next can then be found
	// again however this start goes on. Nil in a test.
	Keep  func() error
	Hello Hello
	Log   io.Writer
}

// Process is a running engine.
type Process struct {
	Greeting
	// Dial is where the front reaches it.
	Dial string
	// Done is closed once the engine has ended.
	Done chan struct{}

	stdin io.Closer
	kill  func()
	once  sync.Once
	// halt stops the place itself and everything in it, nil where the engine
	// is all there is.
	halt func(ctx context.Context) error
}

// Attach is a Process for an engine that is reached at dial and was not started
// by a Place: a test's. end is called when it is to end.
func Attach(dial string, end func()) *Process {
	p := &Process{Dial: dial, Done: make(chan struct{})}
	p.stdin = closer(sync.OnceFunc(func() { end(); close(p.Done) }))
	p.kill = func() {}
	return p
}

type closer func()

func (c closer) Close() error { c(); return nil }

// Release ends the engine's input, on which it closes its terminals and
// exits.
func (p *Process) Release() { p.once.Do(func() { p.stdin.Close() }) }

// Kill ends the engine at once.
func (p *Process) Kill() { p.Release(); p.kill() }

// launch starts cmd as an engine: it says hello, waits for the greeting and
// passes everything the engine prints on to log. ctx bounds the start only.
func launch(ctx context.Context, cmd *exec.Cmd, hello Hello, log io.Writer) (*Process, error) {
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, outW := io.Pipe()
	cmd.Stdout = outW
	tail := &lastLines{w: log}
	cmd.Stderr = tail
	// A child that outlives the engine may hold its output open. Waiting for
	// that one would be waiting forever.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &Process{Done: make(chan struct{}), stdin: in, kill: func() { _ = cmd.Process.Kill() }}

	hello.Proto = Proto
	line, err := json.Marshal(hello)
	if err != nil {
		p.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	greeted := make(chan error, 2) // one from each of the first two goroutines
	read := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		outW.Close()
		<-read
		close(p.Done)
	}()
	go func() {
		if _, err := in.Write(append(line, '\n')); err != nil {
			greeted <- fmt.Errorf("the engine did not start: %w", err)
		}
	}()
	go func() {
		defer close(read)
		r := bufio.NewReaderSize(out, 64<<10)
		var g Greeting
		// A place's own tools may print before the engine does.
		for {
			// Never more than the buffer: what prints here is not trusted to
			// ever end a line.
			l, err := r.ReadSlice('\n')
			if json.Unmarshal(l, &g) == nil && (g.Proto != 0 || g.Error != "") {
				break
			}
			if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
				greeted <- errors.New("the engine ended before it answered")
				return
			}
			_, _ = tail.Write(l)
		}
		switch {
		case g.Error != "":
			greeted <- errors.New(g.Error)
		case g.Proto != Proto:
			greeted <- fmt.Errorf("the engine is of another FrIDE version (%s); restart `fride serve`", g.Version)
		default:
			p.Greeting = g
			greeted <- nil
		}
		_, _ = io.Copy(tail, r)
	}()

	select {
	case err = <-greeted:
	case <-ctx.Done():
		err = fmt.Errorf("the engine did not answer in time: %w", ctx.Err())
	}
	if err != nil {
		p.Kill()
		select {
		case <-p.Done: // so that what it printed last is in tail
		case <-time.After(3 * time.Second):
		}
		if said := tail.String(); said != "" {
			err = fmt.Errorf("%w — it said: %s", err, said)
		}
		return nil, err
	}
	return p, nil
}

// lastLines passes on what is written to it and keeps the end, for an error
// message.
type lastLines struct {
	w   io.Writer
	mu  sync.Mutex
	end []byte
}

func (l *lastLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	l.end = append(l.end, p...)
	if len(l.end) > 600 {
		l.end = append([]byte(nil), l.end[len(l.end)-600:]...)
	}
	l.mu.Unlock()
	if l.w != nil {
		_, _ = l.w.Write(p)
	}
	return len(p), nil
}

// lines is that end as it was written.
func (l *lastLines) lines() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.end)
}

func (l *lastLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(strings.Fields(string(l.end)), " ")
}
