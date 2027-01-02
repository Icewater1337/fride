package server

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fride/internal/atomicfile"
	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/gitid"
	"github.com/Icewater1337/fride/internal/handed"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/stack"
	"github.com/Icewater1337/fride/internal/store"
	"github.com/Icewater1337/fride/internal/term"
	"golang.org/x/sys/unix"
)

// The engine's side of buckets (docs/BUCKETS.md): a whole FrIDE that a front
// started for one bucket. It has two listeners. One is the usual one on
// localhost without a key, for the `fride` commands its own agents run. The
// other is for the front alone, which shows the key it handed over at the
// start; an engine never opens a connection to the front.

// engineState is set on a server that is a bucket's engine.
type engineState struct {
	key  string
	stop chan struct{} // closed when the front asks it to end
	once sync.Once

	mu     sync.Mutex
	bucket bucket.Bucket
	// secrets without their values
	secrets []bucket.Secret
	repos   string // the folder of the main checkouts
	busy    map[int]string
	hand    *handed.Hand
	clones  map[string]*engineRepo // by folder name
	deaf    int                    // rounds without a word from the front

	// told is which threads have announced themselves to the companion, and
	// news what waits for the front to take along to it.
	told    *companionState
	news    []engineNews
	newsSeq int64
}

// deafTicks times deafRound is how long an engine waits for its front. The
// front speaks up every few seconds, and an engine without one is of no use to
// anybody and would hold on to the bucket's files. Rounds are counted instead
// of the clock, which jumps when a computer wakes up.
const (
	deafRound = 10 * time.Second
	deafTicks = 12
)

// RunEngine is `fride serve --engine`: it reads what the front says from in,
// answers on out, and serves until the front is done with it.
func RunEngine(in io.Reader, out io.Writer, version string) error {
	fail := func(err error) error {
		b, _ := json.Marshal(bucket.Greeting{Version: version, Error: err.Error()})
		fmt.Fprintln(out, string(b))
		return err
	}
	r := bufio.NewReaderSize(in, 64<<10)
	line, err := r.ReadBytes('\n')
	if err != nil {
		return fail(fmt.Errorf("an engine is started by `fride serve`, not by hand (%w)", err))
	}
	var hello bucket.Hello
	if err := json.Unmarshal(line, &hello); err != nil || hello.Proto != bucket.Proto || hello.Key == "" {
		return fail(fmt.Errorf("this engine (%s) and the FrIDE that started it do not understand each other; restart `fride serve`", version))
	}

	home, _ := os.UserHomeDir()
	stateDir := config.StateDir(home)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fail(err)
	}
	// An engine the last front left behind has a moment to finish: two on one
	// home would write the same tasks and conversations.
	unlock, err := lockEngine(stateDir, 15*time.Second)
	if err != nil {
		return fail(err)
	}
	defer unlock()
	if err := engineConfig(stateDir, hello); err != nil {
		return fail(err)
	}
	e := &engineState{key: hello.Key, stop: make(chan struct{}), repos: hello.Repos,
		busy: map[int]string{}, clones: map[string]*engineRepo{}, told: &companionState{started: map[int]bool{}}}
	if err := e.settle(stateDir, hello); err != nil {
		return fail(err)
	}

	cfg := config.Default()
	if cfg.LoadErr != nil {
		log.Printf("config.json: %v", cfg.LoadErr) // the UI shows it
	}
	st, err := store.New(cfg.StateDir, cfg.WorkspaceRoot)
	if err != nil {
		return fail(err)
	}
	s := New(cfg, st, term.NewManager(), nil, 0)
	s.engine = e
	if e.hand, err = handed.New(stateDir, hello.Bucket.Walled(), s.handTasks); err != nil {
		return fail(fmt.Errorf("the folder for the secrets: %w", err))
	}
	defer e.hand.Close()
	handed.Use(e.hand)
	_ = e.give(hello) // logged; what is still there was there before
	stack.FleetBusy = s.slotTaken

	own, err := s.bind(0)
	if err != nil {
		return fail(err)
	}
	front, err := net.Listen("tcp", hello.Listen)
	if err != nil {
		return fail(err)
	}
	serve := func(ln net.Listener, h http.Handler) {
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		log.Printf("%v", srv.Serve(ln))
	}
	go serve(own, s.guard(s.Routes()))
	go serve(front, s.engineGuard(s.engineRoutes()))
	s.background()
	go s.cloneRepos()

	b, _ := json.Marshal(bucket.Greeting{Proto: bucket.Proto, Addr: front.Addr().String(), Version: version})
	if _, err := fmt.Fprintln(out, string(b)); err != nil {
		return err
	}
	log.Printf("engine of the bucket %s, fride %s, on %s", hello.Bucket.ID, version, front.Addr())

	gone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, r)
		close(gone)
	}()
	s.awaitEnd(gone)
	s.closeSessions()
	return nil
}

// awaitEnd returns when the front asked this engine to end, went away, or has
// not been heard of for too long.
func (s *Server) awaitEnd(gone <-chan struct{}) {
	tick := time.NewTicker(deafRound)
	defer tick.Stop()
	for {
		select {
		case <-s.engine.stop:
			return
		case <-gone:
			log.Print("the front is gone")
			return
		case <-tick.C:
			s.engine.mu.Lock()
			s.engine.deaf++
			deaf := s.engine.deaf
			s.engine.mu.Unlock()
			if deaf > deafTicks {
				log.Print("nothing heard from the front any more")
				return
			}
		}
	}
}

// closeSessions ends the terminals of every task, agents first being told so
// by the hangup, and the orchestrator's loop.
func (s *Server) closeSessions() {
	s.orch.Close()
	tasks, err := s.st.List()
	if err != nil {
		log.Printf("closing the terminals: %v", err)
	}
	for _, t := range tasks {
		s.terms.CloseTask(t.Slug)
	}
}

// lockEngine takes the lock of an engine's home, waiting for an engine that
// is on its way out.
func lockEngine(stateDir string, wait time.Duration) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(stateDir, "engine.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for end := time.Now().Add(wait); ; time.Sleep(100 * time.Millisecond) {
		if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
			return func() { f.Close() }, nil
		}
		if time.Now().After(end) {
			f.Close()
			return nil, fmt.Errorf("another engine still runs on %s", stateDir)
		}
	}
}

// engineConfig writes the config.json of a new bucket: its two folders, and a
// profile without services, which is what lets tasks be made before anybody
// has described a stack. From then on the file is the bucket's own.
func engineConfig(stateDir string, hello bucket.Hello) error {
	for _, d := range []string{hello.Repos, hello.Workspaces} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	path := filepath.Join(stateDir, "config.json")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return atomicfile.WriteJSON(path, map[string]any{
		"version":        settings.Version,
		"name":           hello.Bucket.Label(),
		"baseFolders":    []string{hello.Repos},
		"workspaceRoot":  hello.Workspaces,
		"defaultProfile": "none",
		"profiles": map[string]any{"none": map[string]any{
			"description": "no stack yet",
			"services":    map[string]any{},
		}},
	}, 0o644)
}

// settle takes over the bucket's identity: whom its commits are by, its git
// logins and their tokens. Everything goes into this process's environment
// and FrIDE home, so that whatever the engine starts has it and has nothing
// of the computer's.
func (e *engineState) settle(stateDir string, hello bucket.Hello) error {
	b := hello.Bucket
	git := settings.Git{Default: b.Git.Default}
	for _, id := range b.Git.Identities {
		id.OAuth = id.Kind == settings.GitLab && id.SignIn == bucket.SignInBrowser
		git.Identities = append(git.Identities, id.GitIdentity)
		tok, told := hello.Tokens[id.ID]
		if tok != "" {
			if err := gitid.SetTokenFor(stateDir, id.GitIdentity, tok); err != nil {
				return fmt.Errorf("the token of %s: %w", id.ID, err)
			}
		} else if told {
			if err := gitid.RemoveToken(stateDir, id.ID); err != nil {
				return err
			}
		}
	}
	// A login the bucket no longer has leaves nothing behind.
	if old, _ := settings.LoadBucketGit(stateDir); old != nil {
		for _, id := range old.Identities {
			if _, ok := b.Identity(id.ID); !ok && settings.ValidGitID(id.ID) {
				if err := gitid.RemoveToken(stateDir, id.ID); err != nil {
					return err
				}
			}
		}
	}
	if err := settings.SaveBucketGit(stateDir, git); err != nil {
		return err
	}
	gitconfig := filepath.Join(stateDir, "gitconfig")
	if err := atomicfile.Write(gitconfig, []byte(gitConfig(hello)), 0o600); err != nil {
		return err
	}
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": gitconfig, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": b.Commit.Name, "GIT_AUTHOR_EMAIL": b.Commit.Email,
		"GIT_COMMITTER_NAME": b.Commit.Name, "GIT_COMMITTER_EMAIL": b.Commit.Email,
	} {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	secrets := slices.Clone(hello.Secrets)
	for i := range secrets {
		secrets[i].Value = ""
	}
	e.mu.Lock()
	e.bucket, e.secrets = b, secrets
	e.mu.Unlock()
	return nil
}

// give hands the bucket's secrets on. What cannot be is a problem to show and
// no reason for the bucket not to run. The error is one that could not be taken
// back.
func (e *engineState) give(hello bucket.Hello) error {
	err := e.hand.Set(hello.Bucket, hello.Secrets)
	if err != nil {
		log.Printf("secrets: %v", err)
	}
	for _, p := range e.hand.Problems() {
		log.Printf("secrets: %s", p)
	}
	return err
}

// handTasks are this engine's tasks, for the scopes of the secrets.
func (s *Server) handTasks() ([]handed.Task, error) {
	tasks, err := s.st.List()
	if err != nil {
		return nil, err
	}
	out := make([]handed.Task, 0, len(tasks))
	for _, t := range tasks {
		h := handed.Task{Slug: t.Slug, Created: t.Created, Dir: s.cfg.WorkspaceDir(t.Slug)}
		for _, r := range t.Repos {
			h.Repos = append(h.Repos, handed.Repo{Name: r.Name, Dir: s.cfg.RepoDir(t.Slug, r.Name)})
		}
		out = append(out, h)
	}
	return out, nil
}

// gitConfig is the bucket's global git configuration. The addresses with
// git@ become https for the hosts it has to do with, since its logins are
// tokens and your SSH keys stay outside. Not where it has a key of its own.
func gitConfig(hello bucket.Hello) string {
	b := hello.Bucket
	// A key for some tasks alone changes the addresses for those (handed).
	all := slices.DeleteFunc(slices.Clone(hello.Secrets), func(s bucket.Secret) bool { return s.Rank() > 0 })
	var out strings.Builder
	out.WriteString("# Written by FrIDE from the bucket's settings at every start.\n")
	fmt.Fprintf(&out, "[user]\n\tname = %s\n\temail = %s\n\tuseConfigOnly = true\n", gitQuote(b.Commit.Name), gitQuote(b.Commit.Email))
	hosts := map[string]bool{}
	add := func(h string) {
		h = settings.HostKey(h)
		if h == "" || hosts[h] || b.BySSH(all, h) {
			return
		}
		hosts[h] = true
		name, _, _ := strings.Cut(h, ":") // an ssh address has ssh's port, or none
		fmt.Fprintf(&out, "[url %s]\n\tinsteadOf = %s\n\tinsteadOf = %s\n",
			gitQuote(settings.HostURL(h)+"/"), gitQuote("git@"+name+":"), gitQuote("ssh://git@"+name+"/"))
	}
	for _, id := range b.Git.Identities {
		add(id.Host)
	}
	add("github.com")
	add("gitlab.com")
	for _, u := range b.Repos {
		if c, err := bucket.CloneURL(u); err == nil {
			if pu, err := url.Parse(c); err == nil && pu.Scheme == "https" {
				add(pu.Host)
			}
		}
	}
	return out.String()
}

// gitQuote writes a value for git's config file.
func gitQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`).Replace(s) + `"`
}

// ---------------------------------------------------------------- the front's listener

type frontKey struct{}

// fromFront reports whether a request came in on the front's listener.
func fromFront(r *http.Request) bool { return r.Context().Value(frontKey{}) != nil }

// engineGuard admits the front alone. The key is what counts; Host and Origin
// are checked as on the fleet's listener, so that a web page cannot even try.
func (s *Server) engineGuard(next http.Handler) http.Handler {
	want := []byte("Bearer " + s.engine.key)
	return fleetGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "forbidden: not the front of this bucket", http.StatusForbidden)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), frontKey{}, true))
		s.auditPanel(r)
		next.ServeHTTP(w, r)
	}))
}

// engineRoutes is what the front may ask: everything the UI needs, what a
// moving task needs, and the engine's own end of the connection.
func (s *Server) engineRoutes() http.Handler {
	mux := http.NewServeMux()
	s.fleetTo(mux)
	s.ownRoutes(mux)
	mux.HandleFunc("/engine/sync", s.handleEngineSync)
	mux.HandleFunc("/engine/idle", s.handleEngineIdle)
	mux.HandleFunc("/engine/bucket", s.handleEngineBucket)
	mux.HandleFunc("/engine/stop", s.handleEngineStop)
	mux.HandleFunc("/engine/companion/", s.handleEngineCompanion)
	return mux
}

// handleEngineSync takes the slots held outside and answers with the state of
// the bucket.
func (s *Server) handleEngineSync(w http.ResponseWriter, r *http.Request) {
	var req engineSync
	if !decode(w, r, &req) {
		return
	}
	e := s.engine
	e.mu.Lock()
	e.deaf = 0
	e.busy = req.Busy
	info := engineInfo{Repos: []engineRepo{}, Problems: e.hand.Problems(), News: e.newsAfter(req.News)}
	for _, c := range e.clones {
		info.Repos = append(info.Repos, *c)
		info.Busy = info.Busy || c.State == cloning
	}
	e.mu.Unlock()
	tasks, err := s.st.List()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	for _, t := range tasks {
		info.Working += s.terms.Working(t.Slug)
		info.Waiting += s.terms.Waiting(t.Slug)
		if st := stack.Get(s.cfg, t.Slug); st != nil && st.Up {
			info.Stacks++
		}
	}
	info.Busy = info.Busy || s.orch.Busy()
	info.Slots = stack.Registry(s.cfg)
	writeJSON(w, 200, info)
}

// handleEngineIdle says whether nothing would be lost by stopping: no command
// is running in a shell tab, however quiet it is.
func (s *Server) handleEngineIdle(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.st.List()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	for _, t := range tasks {
		for _, sess := range s.terms.ForTask(t.Slug) {
			if sess.Kind == term.KindShell && sess.Alive() && hasChild(sess.Pid()) {
				writeJSON(w, 200, map[string]any{"idle": false, "why": "a command runs in a terminal of " + t.Slug})
				return
			}
		}
	}
	writeJSON(w, 200, map[string]any{"idle": true})
}

// hasChild reports whether a process has children. One that cannot be looked
// at counts as having some: stopping is what must not be done by mistake.
func hasChild(pid int) bool {
	err := exec.Command("pgrep", "-P", strconv.Itoa(pid)).Run()
	var ee *exec.ExitError
	return !errors.As(err, &ee) || ee.ExitCode() != 1
}

// handleEngineBucket takes the bucket's settings and logins anew. Sessions
// started from now on have them; git asks for a token at every use, so a
// running one gets a new token too.
func (s *Server) handleEngineBucket(w http.ResponseWriter, r *http.Request) {
	var hello bucket.Hello
	if !decode(w, r, &hello) {
		return
	}
	if err := errors.Join(s.engine.settle(s.cfg.StateDir, hello), s.engine.give(hello)); err != nil {
		writeErr(w, 500, err)
		return
	}
	go s.cloneRepos()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// handleEngineStop ends the bucket in good order: stacks, then terminals, then
// this process.
func (s *Server) handleEngineStop(w http.ResponseWriter, r *http.Request) {
	var wg sync.WaitGroup
	for _, e := range stack.Registry(s.cfg) {
		wg.Go(func() {
			if st := stack.Get(s.cfg, e.Name); st == nil || !st.Up {
				return
			}
			if _, err := stack.Down(s.cfg, e.Name); err != nil {
				log.Printf("task %s: stopping its stack: %v", e.Name, err)
			}
		})
	}
	wg.Wait()
	s.closeSessions()
	writeJSON(w, 200, map[string]bool{"ok": true})
	s.engine.once.Do(func() { close(s.engine.stop) })
}

// ---------------------------------------------------------------- repositories

// How far a repository of the bucket is.
const (
	cloning     = "cloning"
	cloneReady  = "ready"
	cloneFailed = "failed"
)

// cloneRepos makes the main checkouts that are missing, one after the other.
func (s *Server) cloneRepos() {
	e := s.engine
	e.mu.Lock()
	b := e.bucket
	var todo []*engineRepo
	names := map[string]bool{}
	unknown := false // a checkout that came some other way
	for _, u := range b.Repos {
		name, err := bucket.RepoName(u)
		if err != nil {
			continue // Validate has refused it at the front
		}
		names[name] = true
		old := e.clones[name]
		if old != nil && old.State != cloneFailed {
			continue
		}
		r := &engineRepo{Name: name, URL: u, State: cloning}
		if _, err := os.Stat(filepath.Join(e.repos, name, ".git")); err == nil {
			r.State = cloneReady
			_, ok := s.cfg.Repo(name)
			unknown = unknown || !ok
		} else {
			todo = append(todo, r)
		}
		e.clones[name] = r
	}
	for name := range e.clones {
		if !names[name] {
			delete(e.clones, name) // no longer the bucket's; the checkout stays
		}
	}
	if unknown {
		s.settingsMu.Lock()
		s.cfg.Reload()
		s.settingsMu.Unlock()
	}
	e.mu.Unlock()

	for _, r := range todo {
		err := s.clone(r.URL, filepath.Join(e.repos, r.Name))
		e.mu.Lock()
		if r.State = cloneReady; err != nil {
			r.State, r.Error = cloneFailed, err.Error()
			log.Printf("repository %s: %v", r.Name, err)
		}
		e.mu.Unlock()
		if err == nil {
			s.settingsMu.Lock()
			s.cfg.Reload()
			s.settingsMu.Unlock()
		}
	}
}

// clone makes a main checkout, beside its place first: a clone that is cut
// short must not look like a repository.
func (s *Server) clone(address, dest string) error {
	from, err := bucket.CloneURL(address)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dest), ".clone-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	e := s.engine
	e.mu.Lock()
	name := filepath.Base(dest)
	mine := slices.DeleteFunc(slices.Clone(e.secrets), func(s bucket.Secret) bool { return s.Rank() > 0 && s.Repo != name })
	if h, ssh := gitid.RemoteHost(address); ssh && e.bucket.BySSH(mine, h) {
		from = strings.TrimSpace(address)
	}
	e.mu.Unlock()
	cmd := exec.Command("git", "clone", "--quiet", "--", from, filepath.Join(tmp, "repo"))
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	id := gitid.Match(s.cfg.Settings.GitIdentities(), from)
	env, err := gitid.ForID(s.cfg.Settings, s.cfg.StateDir, id)
	if err != nil {
		return err
	}
	cmd.Env = handed.AddGit(append(cmd.Env, env...), name)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git clone: %s", lastLine(string(out), err))
	}
	return os.Rename(filepath.Join(tmp, "repo"), dest)
}

func lastLine(out string, err error) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if l := strings.TrimSpace(lines[len(lines)-1]); l != "" {
		return l
	}
	return err.Error()
}
