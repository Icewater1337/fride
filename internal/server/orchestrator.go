package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Icewater1337/fride/internal/agent"
	"github.com/Icewater1337/fride/internal/journal"
	"github.com/Icewater1337/fride/internal/orchestrator"
	"github.com/Icewater1337/fride/internal/review"
	"github.com/Icewater1337/fride/internal/stack"
	"github.com/Icewater1337/fride/internal/store"
	"github.com/Icewater1337/fride/internal/term"
	"github.com/Icewater1337/fride/internal/workspace"
)

// orchHost is the server seen from the orchestrator: the small, closed set of
// things a supervising agent is allowed to do. Everything goes through the same
// code the UI's own buttons call, so an action it takes is one the user could
// have taken by clicking.
type orchHost struct{ s *Server }

func (h orchHost) Repos() []orchestrator.RepoInfo {
	out := []orchestrator.RepoInfo{}
	for _, r := range h.s.cfg.Repos {
		info := orchestrator.RepoInfo{Name: r.Name, Core: r.Core}
		if fi, err := os.Stat(r.Main); err == nil && fi.IsDir() {
			info.Exists = true
			info.Base = workspace.DefaultBase(r.Main)
		}
		out = append(out, info)
	}
	return out
}

func (h orchHost) Profiles() []string {
	if !h.s.cfg.Configured() {
		return nil
	}
	st := h.s.cfg.Settings
	def := st.DefaultProfileName()
	out := []string{def}
	for _, n := range st.ProfileNames() {
		if n != def {
			out = append(out, n)
		}
	}
	return out
}

func (h orchHost) GitIdentities() []orchestrator.GitIdentity {
	var out []orchestrator.GitIdentity
	for _, g := range h.s.cfg.Settings.GitIdentities() {
		out = append(out, orchestrator.GitIdentity{ID: g.ID, Label: g.Label, Host: g.Host})
	}
	return out
}

func (h orchHost) Tasks() []orchestrator.TaskInfo {
	tasks, err := h.s.st.List()
	if err != nil {
		return nil
	}
	out := make([]orchestrator.TaskInfo, 0, len(tasks))
	for _, t := range tasks {
		// Done tasks are finished work. Listing them would invite the
		// orchestrator to reopen something that has already been written up.
		if t.Status == store.StatusDone {
			continue
		}
		info := orchestrator.TaskInfo{
			Slug: t.Slug, Name: t.Name, Status: string(t.Status),
			Agent: string(agent.Normalize(t.Agent)), Profile: t.Profile, Hidden: t.Hidden,
			Attention: h.s.terms.Attention(t.Slug),
		}
		for _, r := range t.Repos {
			info.Repos = append(info.Repos, r.Name)
			if info.Branch == "" {
				info.Branch = r.Branch
			}
		}
		if st := stack.Get(h.s.cfg, t.Slug); st != nil && st.Up {
			info.StackUp, info.Entry = true, st.EntryURL
		}
		out = append(out, info)
	}
	return out
}

func (h orchHost) Finished() []orchestrator.TaskInfo {
	tasks, err := h.s.st.List()
	if err != nil {
		return nil
	}
	var out []orchestrator.TaskInfo
	for _, t := range tasks {
		if t.Status == store.StatusDone {
			out = append(out, orchestrator.TaskInfo{Slug: t.Slug, Name: t.Name, Status: string(t.Status)})
		}
	}
	return out
}

func (h orchHost) CreateTask(n orchestrator.NewTask) (orchestrator.TaskInfo, error) {
	if !agent.Valid(n.Agent) {
		return orchestrator.TaskInfo{}, fmt.Errorf("unknown agent %q", n.Agent)
	}
	kind := agent.Normalize(n.Agent)
	if n.Agent == "" {
		// The remembered choice, exactly as the New task dialog would prefill it.
		kind = agent.Normalize(h.s.cfg.Settings.Agent())
	}
	specs := make([]repoSpec, 0, len(n.Repos))
	for _, r := range n.Repos {
		specs = append(specs, repoSpec{Name: r.Name, BaseRef: r.BaseRef})
	}
	// Unless it said, the orchestrator's task skips permission checks only when
	// config.json opts into that (orchestrator.dangerous).
	dangerous := h.s.cfg.Settings.OrchestratorDangerous()
	if n.Dangerous != nil {
		dangerous = *n.Dangerous
	}
	v, err := h.s.createTask(n.Name, specs, kind, n.StartAgent, dangerous, n.Branch, n.Profile, n.GitIdentity)
	if err != nil {
		return orchestrator.TaskInfo{}, err
	}
	info := orchestrator.TaskInfo{
		Slug: v.Slug, Name: v.Name, Status: string(v.Status),
		Agent: string(v.Agent), Profile: v.Profile,
	}
	for _, r := range v.Repos {
		info.Repos = append(info.Repos, r.Name)
		if info.Branch == "" {
			info.Branch = r.Branch
		}
	}
	return info, nil
}

func (h orchHost) SetStatus(slug, status string) error {
	if store.Status(status) == store.StatusDone {
		if err := h.s.evidenceGate(slug); err != nil {
			return err
		}
	}
	_, _, err := h.s.setStatus(slug, store.Status(status))
	return err
}

func (h orchHost) RecordEvidence(slug, text string) error {
	if _, err := h.s.st.Get(slug); err != nil {
		return err
	}
	text = strings.TrimSpace(text)
	if !review.IsEvidenceNote(text) {
		return fmt.Errorf("not an evidence note: want \"evidence P1: pr <url> test <name>\" and the like, got %q", text)
	}
	return journal.Append(h.s.cfg, slug, journal.Entry{Kind: journal.KindNote, Text: text, Source: "orchestrator"})
}

func (h orchHost) StackUp(slug string) error {
	if _, err := h.s.st.Get(slug); err != nil {
		return err
	}
	if _, err := stack.Up(h.s.cfg, slug, stack.UpOptions{}); err != nil {
		return err
	}
	_, _ = h.s.st.Update(slug, func(t *store.Task) error {
		if t.Status == store.StatusOpen {
			t.Status = store.StatusInProgress
		}
		return nil
	})
	return nil
}

func (h orchHost) StackDown(slug string) error {
	if _, err := h.s.st.Get(slug); err != nil {
		return err
	}
	_, err := stack.Down(h.s.cfg, slug)
	return err
}

// StartAgent opens a new agent tab even beside a running one: new work asked
// for in the chat gets its own session rather than being typed into the one the
// user is working in. Whether a turn may do that is the orchestrator's to check.
func (h orchHost) StartAgent(slug string) error {
	_, err := h.s.startAgent(slug, "")
	return err
}

// ResumeAgent reopens a recorded conversation in the task's workspace.
//
// It goes through exactly the checks the resume button does, because the thing
// they prevent is worse when nobody is watching: two processes on one
// transcript interleave their turns into it and neither can see what the other
// wrote. Choosing the conversation is the orchestrator's; deciding whether it
// may be opened is not.
func (h orchHost) ResumeAgent(slug, id string) error {
	if sess := h.s.terms.AgentSession(slug); sess != nil {
		return fmt.Errorf("%s already has an agent session running", slug)
	}
	t, err := h.s.st.Get(slug)
	if err != nil {
		return err
	}
	if kind := agent.Normalize(t.Agent); !agent.Resumable(kind) {
		return fmt.Errorf("%s conversations cannot be reopened by this tool", kind)
	}
	h.s.reconcileClaims(slug)
	all := h.s.resumableAll(slug)
	live := h.s.liveness(slug)

	if id == "" {
		// "Just carry on" means the newest conversation that is free to reopen.
		for _, rec := range all {
			if live.busyReason(rec) == "" {
				id = rec.ID
				break
			}
		}
		if id == "" {
			return fmt.Errorf("%s has no conversation that can be reopened", slug)
		}
	}
	rec, ok := recordedIn(all, id)
	if !ok {
		// A conversation belongs to the workspace it was recorded in, and the
		// CLI resolves --resume against its own working directory. Another
		// task's id would start a process that exits immediately.
		return fmt.Errorf("conversation %s was not recorded in %s", id, slug)
	}
	if why := live.busyReason(rec); why != "" {
		return fmt.Errorf("conversation %s cannot be reopened: %s", id, why)
	}
	_, err = h.s.startAgent(slug, id)
	return err
}

// Detail gathers the expensive half of a look: what each repository has to show
// for itself, and which conversations could be picked back up.
func (h orchHost) Detail(slug string) orchestrator.Detail {
	var d orchestrator.Detail
	t, err := h.s.st.Get(slug)
	if err != nil {
		return d
	}
	d.Repos = h.GitState(slug)
	d.Proof = h.s.proofBrief(t, d.Repos)
	// Only worth listing when there is nothing running: while an agent is live,
	// resuming is not an option and the list is noise in every prompt.
	if h.s.terms.AgentSession(slug) != nil {
		return d
	}
	h.s.reconcileClaims(slug)
	live := h.s.liveness(slug)
	for _, rec := range h.s.resumableAll(slug) {
		d.Resumable = append(d.Resumable, orchestrator.Conversation{
			ID: rec.ID, Messages: rec.Messages,
			LastActivity: rec.LastActivity, Busy: live.busyReason(rec),
		})
	}
	return d
}

// GitState reads where each worktree of the task stands, with the same git
// commands the board's own view runs. It only reads.
func (h orchHost) GitState(slug string) []orchestrator.RepoState {
	t, err := h.s.st.Get(slug)
	if err != nil {
		return nil
	}
	base := map[string]string{}
	for _, r := range t.Repos {
		base[r.Name] = r.BaseRef
	}
	var out []orchestrator.RepoState
	for _, st := range workspace.Stats(h.s.cfg, slug, base) {
		head := workspace.HeadOf(h.s.cfg.RepoDir(slug, st.Repo))
		rs := orchestrator.RepoState{
			Name: st.Repo, Branch: st.Branch, Ahead: st.Ahead,
			Dirty: st.DirtyFile, Added: st.Added, Deleted: st.Deleted,
			Head: head.Commit, Subject: head.Subject,
			Upstream: head.Upstream, Unpushed: head.Ahead, Behind: head.Behind,
		}
		for _, c := range st.Changed {
			rs.Changes = append(rs.Changes, strings.TrimSpace(c.Status)+" "+c.Path)
		}
		for _, pr := range h.s.taskPRs(t) {
			if pr.Repo == st.Repo {
				rs.PR = &pr
			}
		}
		out = append(out, rs)
	}
	return out
}

func (h orchHost) Send(slug, text string) error {
	sess := h.s.terms.AgentSession(slug)
	if sess == nil {
		return fmt.Errorf("no agent session is running in %s", slug)
	}
	// Whatever is typed at the folder-trust question, its Enter answers
	// "No, exit" and ends the session.
	if h.atTrustDialog(slug, sess) {
		return fmt.Errorf("%s's agent is asking whether to trust its folder, so nothing can be "+
			"typed at it; %s", slug, h.trustFix())
	}
	dir := h.s.cfg.WorkspaceDir(slug)
	var id, tool string
	if h.s.taskAgent(slug) == agent.Claude {
		id = sess.Claimed()
	}
	if id != "" {
		var err error
		tool, err = agent.Pending(agent.Claude, h.s.cfg.Home, dir, id, sess.Created)
		switch {
		case err != nil && sess.Waiting():
			return fmt.Errorf("%s's agent is stopped and its transcript could not be read (%v), "+
				"so it could be showing a dialog; nothing was typed", slug, err)
		case tool != "" && tool != agent.QuestionTool && sess.Waiting():
			// Checked here, at the moment of typing, and not only from the
			// last look: a look taken while the screen repainted can miss
			// the dialog, and the keystrokes would then pick an option.
			return fmt.Errorf("%s's agent is waiting on a %s confirmation, so nothing can be "+
				"typed at it; answer it in the task's tab", slug, tool)
		}
	}
	text, err := h.carryAttachments(slug, text)
	if err != nil {
		return err
	}
	line, err := h.shortLine(slug, text)
	if err != nil {
		return err
	}
	switch {
	case tool == agent.QuestionTool:
		return h.answerQuestion(slug, sess, dir, id, line)
	case id != "" && sess.Waiting() && !strings.HasPrefix(strings.TrimSpace(line), "/"):
		return h.typeLine(slug, sess, dir, id, line)
	}
	return sess.SendLine(line)
}

// carryAttachments copies every chat screenshot the text names into the task's
// workspace sidecar, next to long instructions, and points the text at the copy.
// The agent works in its workspace, so it opens the copy without a permission
// prompt; the chat's own folder is outside it. Only names the orchestrator gave
// out are copied.
func (h orchHost) carryAttachments(slug, text string) (string, error) {
	src := orchestrator.AttachmentsDir(h.s.cfg.StateDir) + string(filepath.Separator)
	if !strings.Contains(text, src) {
		return text, nil
	}
	dst := filepath.Join(h.s.cfg.WorkspaceDir(slug), ".fride", "attachments")
	var failed error
	out := regexp.MustCompile(regexp.QuoteMeta(src)+orchestrator.AttachmentPattern).ReplaceAllStringFunc(text, func(path string) string {
		b, err := os.ReadFile(h.s.orch.AttachmentPath(filepath.Base(path)))
		if err == nil {
			if err = os.MkdirAll(dst, 0o700); err == nil {
				err = os.WriteFile(filepath.Join(dst, filepath.Base(path)), b, 0o600)
			}
		}
		if err != nil {
			failed = err
			return path
		}
		return filepath.Join(dst, filepath.Base(path))
	})
	if failed != nil {
		return text, fmt.Errorf("a screenshot could not be given to %s's agent: %w", slug, failed)
	}
	return out, nil
}

// longInstruction is how many characters are still typed at an agent. Longer
// text pasted into Claude Code's prompt arrived cut off, in pieces, or as a
// block nobody submitted (#119).
const longInstruction = 400

// shortLine returns what to type for an instruction: the text itself, or for a
// long one a line pointing at a file holding it. The file is in the workspace's
// sidecar folder, outside every repository, so it cannot be committed, and
// removing the workspace removes it. A slash command has to be typed to run.
func (h orchHost) shortLine(slug, text string) (string, error) {
	if utf8.RuneCountInString(text) <= longInstruction || strings.HasPrefix(strings.TrimSpace(text), "/") {
		return text, nil
	}
	dir := filepath.Join(h.s.cfg.WorkspaceDir(slug), ".fride", "instructions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("could not write the instruction for %s to a file: %w", slug, err)
	}
	for n := 1; ; n++ {
		path := filepath.Join(dir, strconv.Itoa(n)+".md")
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err == nil {
			_, err = f.WriteString(text + "\n")
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				return fmt.Sprintf("Read and follow %s: instruction %d from the orchestrator.", path, n), nil
			}
			// Half an instruction must not stay where a later look could take it for one.
			_ = os.Remove(path)
		}
		return "", fmt.Errorf("could not write the instruction for %s to a file: %w", slug, err)
	}
}

// typeLine types text at a Claude Code agent sitting at its prompt and makes
// sure it arrives. An agent can stop taking input altogether while it looks
// idle, and nothing typed gets through until it is restarted (#119). So one that
// did not take the line is restarted, once, and the line typed again; the
// worktrees are not touched. The error still wraps ErrNotSeen when that fails
// too, so that callers keep counting it against their budgets, which is what
// bounds the restarts.
func (h orchHost) typeLine(slug string, sess *term.Session, dir, id, text string) error {
	err := h.tryLine(slug, sess, dir, id, text)
	if !errors.Is(err, orchestrator.ErrNotSeen) {
		return err
	}
	log.Printf("task %s: restarting its agent: %v", slug, err)
	fresh, rerr := h.restartAgent(slug, sess, id)
	if rerr != nil {
		return fmt.Errorf("the instruction did not arrive: %w, and restarting the agent failed: %v", err, rerr)
	}
	if err := h.tryLine(slug, fresh, dir, fresh.Claimed(), text); err != nil {
		return fmt.Errorf("the instruction did not arrive, not even after FrIDE restarted the agent: %w", err)
	}
	return nil
}

// restartAgent stops a session and reopens its conversation, and returns the new
// session once it sits at its prompt. A new agent that lost its first line has
// recorded nothing and cannot be resumed; it has nothing to lose either, so it
// is started afresh.
func (h orchHost) restartAgent(slug string, sess *term.Session, id string) (*term.Session, error) {
	// With another agent tab alive, ResumeAgent would refuse after this one was
	// closed, leaving the task without it (#135).
	for _, o := range h.s.terms.ForTask(slug) {
		if o.Kind == term.KindAgent && o.Alive() && o.ID != sess.ID {
			return nil, fmt.Errorf("another agent tab of the task is open (%q, %s), so FrIDE did not restart this one; look at the task's tab", o.Title, o.ID)
		}
	}
	// Before anything is stopped: without the CLI there would be no way back.
	if err := agent.Check(agent.Claude); err != nil {
		return nil, err
	}
	_, recorded := recordedIn(h.s.resumableAll(slug), id)
	h.s.terms.Close(sess.ID)
	var err error
	if recorded {
		err = h.ResumeAgent(slug, id)
	} else {
		err = h.StartAgent(slug)
	}
	if err != nil {
		return nil, err
	}
	fresh := h.s.terms.AgentSession(slug)
	deadline := time.Now().Add(restartWait)
	for fresh == nil || !fresh.Waiting() {
		if fresh == nil || !fresh.Alive() {
			return nil, errors.New("it exited straight away")
		}
		if time.Now().After(deadline) {
			return nil, errors.New("it did not get to its prompt")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if h.atTrustDialog(slug, fresh) {
		return nil, fmt.Errorf("it is asking whether to trust its folder; %s", h.trustFix())
	}
	// A resume can carry on under another id, and the line is looked for there.
	h.s.reconcileClaims(slug)
	return fresh, nil
}

// How long restartAgent waits for the new session to get to its prompt.
const restartWait = time.Minute

// tryLine types text at an agent sitting at its prompt and checks that it took
// it. A fresh agent can drop keystrokes without a trace: the first instruction
// to a new node's first task vanished, leaving an empty prompt under Claude
// Code's one-time auto-mode notice (#4). That notice is a line Claude Code
// appends shortly after it starts, not a dialog, so there is no screen to wait
// out; the line itself is checked. When the agent goes quiet without recording
// it as a user turn, Enter is pressed — which submits a line left in the input
// box and does nothing at an empty prompt — and, failing that, the line is typed
// once more. Not for a busy agent, which queues what is typed, nor for a slash
// command, which records no prompt and would run twice.
func (h orchHost) tryLine(slug string, sess *term.Session, dir, id, text string) error {
	_, last := agent.Tail(agent.Claude, h.s.cfg.Home, dir, id, "", 1)
	for _, try := range []func() error{
		func() error { return sess.SendLine(text) },
		func() error { return sess.Write([]byte("\r")) },
		func() error { return sess.SendLine(text) },
	} {
		if err := try(); err != nil {
			return err
		}
		if h.tookLine(sess, dir, id, last, text) {
			return nil
		}
	}
	return fmt.Errorf("%s's agent did not take the instruction: %w; look at the task's tab",
		slug, orchestrator.ErrNotSeen)
}

// tookLine waits for the agent to record the whole of text as a user turn after
// the cursor last, and reports false once it has gone quiet or exited without
// one. A turn holding only a part is what a cut-off line looks like; one holding
// more is several queued lines submitted together. Typing cleared its waiting
// flag, which comes back after a few quiet seconds. An agent still busy at the
// deadline counts as having taken it: typing the line again at an agent that has
// it would run it twice.
func (h orchHost) tookLine(sess *term.Session, dir, id, last, text string) bool {
	want := strings.Join(strings.Fields(text), " ")
	deadline := time.Now().Add(typedWait)
	for {
		turns, _ := agent.Tail(agent.Claude, h.s.cfg.Home, dir, id, last, 1000)
		for _, t := range turns {
			if t.Role == "user" && strings.Contains(strings.Join(strings.Fields(t.Text), " "), want) {
				return true
			}
		}
		if !sess.Alive() || sess.Waiting() {
			return false
		}
		if time.Now().After(deadline) {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// How long tookLine waits at most.
const typedWait = 15 * time.Second

// answerQuestion delivers text as the answer to the multiple-choice question
// the agent is showing. Typed at the dialog itself it would be lost and its
// Enter would pick the highlighted option, whatever the answer said. So the
// dialog is closed with one Esc — the agent records the question as declined
// and returns to its prompt — and the answer is typed there as a message,
// with everything the person said, which an option number could not carry.
func (h orchHost) answerQuestion(slug string, sess *term.Session, dir, id, text string) error {
	if err := sess.Write([]byte{0x1b}); err != nil {
		return err
	}
	deadline := time.Now().Add(questionCloseWait)
	for {
		tool, err := agent.Pending(agent.Claude, h.s.cfg.Home, dir, id, sess.Created)
		if err == nil && tool != agent.QuestionTool {
			break
		}
		if time.Now().After(deadline) {
			// One Esc only: a second one at the prompt opens the rewind menu.
			return fmt.Errorf("%s's agent is asking a question, and closing it to type the answer "+
				"did not work; answer it in the task's tab", slug)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The prompt is drawn after the transcript is written.
	time.Sleep(questionSettle)
	return h.typeLine(slug, sess, dir, id, "Answer to your question: "+text)
}

// How long answerQuestion waits for the dialog to close, and then for the
// prompt to be drawn. Variables so that a test does not wait out the real ones.
var (
	questionCloseWait = 5 * time.Second
	questionSettle    = 400 * time.Millisecond
)

// atTrustDialog reports whether a task's Claude Code agent is stopped at its
// folder-trust question. The screen alone would keep saying so after someone
// answered it in the tab, since the question stays in the scrollback; that
// Claude Code has registered the session settles it (agent.ClaudeStarted).
// Trusting the folder elsewhere does not: this process still shows the
// question.
func (h orchHost) atTrustDialog(slug string, sess *term.Session) bool {
	if h.s.taskAgent(slug) != agent.Claude || !agent.TrustPrompt(sess.Screen(40)) {
		return false
	}
	return !agent.ClaudeStarted(h.s.cfg.Home, sess.Pid(), sess.Dir, sess.Created)
}

// trustFix says how the user lets FrIDE's agents start unattended.
func (h orchHost) trustFix() string {
	return fmt.Sprintf("answer it in the task's tab; to spare the tasks after it the question, "+
		"trust %s once (run `claude` there and choose \"Yes, I trust this folder\")", h.s.cfg.WorkspaceRoot)
}

// Observe reports what has happened in a task since the cursor.
//
// The conversation is read from the agent's own transcript wherever that is
// possible, and only falls back to the terminal when it is not. The terminal is
// a repainting TUI, so what can be recovered from it is an impression rather
// than a quotation — good enough to notice a question, not good enough to
// answer one from.
func (h orchHost) Observe(slug, cursor string) (orchestrator.Observation, error) {
	t, err := h.s.st.Get(slug)
	if err != nil {
		return orchestrator.Observation{}, err
	}
	ob := orchestrator.Observation{Cursor: cursor}
	for _, info := range h.Tasks() {
		if info.Slug == slug {
			ob.Task = info
			break
		}
	}
	if ob.Task.Slug == "" {
		return orchestrator.Observation{}, fmt.Errorf("task %s is closed", slug)
	}

	sess := h.s.terms.AgentSession(slug)
	if sess == nil {
		return ob, nil
	}
	ob.Running = true
	ob.Waiting = sess.Waiting()
	ob.Idle = sess.IdleFor()

	kind := agent.Normalize(t.Agent)
	if agent.Tailable(kind) {
		// The claim is re-read first: /clear moves a live tab onto a new
		// conversation, and following the old id would show a transcript nobody
		// is writing to any more.
		h.s.reconcileClaims(slug)
		if id := sess.Claimed(); id != "" {
			dir := h.s.cfg.WorkspaceDir(slug)
			ob.Turns, ob.Cursor = agent.Tail(kind, h.s.cfg.Home, dir, id, cursor,
				orchestrator.TurnsPerObservation)
			if !ob.Waiting {
				// A TUI that keeps repainting after its final answer never goes
				// quiet, so the transcript decides (#223). An error leaves it
				// working: the stall notice is the safe side.
				ob.Waiting, _ = agent.TurnEnded(kind, h.s.cfg.Home, dir, id)
			}
			if ob.Waiting {
				// An agent that stopped mid-tool-call is sitting on a
				// confirmation, not at a prompt. Only checked when it has
				// stopped: a pending call in a working agent is just a tool
				// that has not finished yet. Only calls made since this
				// process started can be its dialog.
				call, err := agent.PendingCall(kind, h.s.cfg.Home, dir, id, sess.Created)
				tool := call.Name
				if err != nil {
					// Not knowing is not the same as knowing it is clear:
					// typing at a dialog approves whatever it is showing.
					tool = "a tool (its transcript could not be read: " + err.Error() + ")"
				}
				ob.Blocked = tool
				if qs := call.Questions(); tool == agent.QuestionTool && len(qs) > 0 {
					ob.Asked = &orchestrator.AgentQuestion{ID: call.ID, Time: call.Time, Questions: qs}
				}
				if tool == "" {
					// An error here only costs the automatic "continue"; the
					// look still reports the agent as waiting.
					ob.Failed, _ = agent.Failed(kind, h.s.cfg.Home, dir, id, sess.Created)
				}
			}
		}
	}
	if ob.Waiting && ob.Blocked == "" && h.atTrustDialog(slug, sess) {
		ob.Blocked = orchestrator.BlockedTrust
	}
	// The screen is worth its space in two cases: there is no transcript to
	// read, or the agent is waiting and said nothing — which is what a
	// permission prompt or a picker looks like from here.
	if !agent.Tailable(kind) || (ob.Waiting && len(ob.Turns) == 0) || ob.Blocked == orchestrator.BlockedTrust {
		ob.Screen = sess.Screen(40)
	}
	return ob, nil
}

var _ orchestrator.Host = orchHost{}

// ---------------------------------------------------------------- routes

func (s *Server) handleOrchestrator(w http.ResponseWriter, r *http.Request) {
	if s.orch == nil {
		writeErr(w, 503, fmt.Errorf("the orchestrator is not running"))
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/api/orchestrator")
	action = strings.Trim(action, "/")

	switch {
	case action == "" && r.Method == http.MethodGet:
		writeJSON(w, 200, s.orch.Snapshot())

	case action == "say" && r.Method == http.MethodPost:
		var req struct {
			Text string `json:"text"`
			// Images are screenshots, as data: URLs (or bare base64).
			Images []string `json:"images"`
		}
		// Room for the images at their limit, base64 adding a third.
		limit := int64(orchestrator.MaxAttachments*orchestrator.MaxAttachment)*4/3 + 1<<20
		if err := json.NewDecoder(io.LimitReader(r.Body, limit)).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		if len(req.Images) > orchestrator.MaxAttachments {
			writeErr(w, 400, fmt.Errorf("at most %d images go with a message", orchestrator.MaxAttachments))
			return
		}
		var names []string
		// What this request saved goes again when it is refused: nothing will
		// ever point at it.
		drop := func() {
			for _, n := range names {
				_ = os.Remove(s.orch.AttachmentPath(n))
			}
		}
		for _, img := range req.Images {
			if _, after, ok := strings.Cut(img, ","); ok && strings.HasPrefix(img, "data:") {
				img = after
			}
			data, err := base64.StdEncoding.DecodeString(img)
			if err == nil {
				var name string
				if name, err = s.orch.SaveAttachment(data); err == nil {
					names = append(names, name)
					continue
				}
			}
			drop()
			writeErr(w, 400, fmt.Errorf("an image could not be attached: %w", err))
			return
		}
		if err := s.orch.Say(req.Text, names...); err != nil {
			drop()
			writeErr(w, 409, err)
			return
		}
		// 202: the message is accepted, the answer arrives on the next poll.
		writeJSON(w, 202, s.orch.Snapshot())

	case action == "escalate" && r.Method == http.MethodPost:
		// From `fride merge` and the proof: a brake that needs the owner.
		var req struct{ Task, Text string }
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" {
			writeErr(w, 400, fmt.Errorf("task and text, please"))
			return
		}
		s.orch.Escalate(req.Task, req.Text)
		writeJSON(w, 202, map[string]bool{"ok": true})

	case strings.HasPrefix(action, "attachments/") && r.Method == http.MethodGet:
		// A screenshot of the chat, for its thumbnail. Only names the
		// orchestrator gave out resolve, so the URL cannot reach anything else.
		p := s.orch.AttachmentPath(strings.TrimPrefix(action, "attachments/"))
		if p == "" {
			writeErr(w, 404, fmt.Errorf("no such attachment"))
			return
		}
		w.Header().Set("Cache-Control", "private, max-age=86400")
		http.ServeFile(w, r, p)

	case action == "ui-event" && r.Method == http.MethodPost:
		// From a panel's fride.ask. Queued, never 409: a panel's button has
		// nobody to press it again once the turn in progress is over.
		var req struct {
			Panel string          `json:"panel"`
			Text  string          `json:"text"`
			Data  json.RawMessage `json:"data"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		if string(req.Data) == "null" {
			req.Data = nil
		}
		if err := s.orch.UIEvent(req.Panel, req.Text, req.Data); err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 202, map[string]bool{"queued": true})

	case action == "mode" && r.Method == http.MethodPut:
		var req struct {
			Mode     string `json:"mode"`
			Autonomy string `json:"autonomy"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		if err := s.orch.SetMode(req.Mode, req.Autonomy); err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, s.orch.Snapshot())

	case action == "reset" && r.Method == http.MethodPost:
		s.orch.Reset()
		writeJSON(w, 200, s.orch.Snapshot())

	default:
		writeErr(w, 404, fmt.Errorf("no route for %s %s", r.Method, r.URL.Path))
	}
}
