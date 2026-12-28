package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Icewater1337/fride/internal/agent"
)

// newStubOrch builds an orchestrator whose brain answers every turn with reply.
func newStubOrch(t *testing.T, h Host, reply any) (*Orchestrator, stub) {
	t.Helper()
	st := stubClaude(t, reply)
	o := New(t.TempDir(), t.TempDir(), st.bin, h)
	t.Cleanup(func() { o.Close(); o.Wait() })
	return o, st
}

func threadOf(t *testing.T, o *Orchestrator, id int) ThreadView {
	t.Helper()
	v, err := o.ThreadDetail(id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// settled waits until a thread has been read and its turn is over.
func settled(t *testing.T, o *Orchestrator, id int) ThreadView {
	t.Helper()
	waitFor(t, func() bool {
		v := threadOf(t, o, id)
		return v.Status != ThreadQueued && v.Status != ThreadRouting && !o.Snapshot().Thinking
	})
	return threadOf(t, o, id)
}

func TestInboxRoutesAMessageToANewTask(t *testing.T) {
	h := newFakeHost()
	o, st := newStubOrch(t, h, Reply{
		Say: "Started a task for the search filters.",
		Actions: []Action{{Kind: ActCreateTask, Name: "Search filters",
			Repos: []NewRepo{{Name: "backend"}}, Instruction: "Fix the search filters."}},
	})

	v, existing, err := o.Receive("plaud", "rec-1", "fix the search filters in the backend")
	if err != nil || existing {
		t.Fatalf("Receive = %v, existing %v", err, existing)
	}
	v = settled(t, o, v.ID)

	if v.Status != ThreadActive || len(v.Tasks) != 1 || v.Tasks[0] != "new" {
		t.Fatalf("the thread did not follow the task it created: %+v", v.Thread)
	}
	if created, _, _ := h.counts(); created != 1 {
		t.Fatalf("created %d tasks, want 1", created)
	}
	// The thread's view is its part of the trail: what was sent, what was
	// said about it, and what was done.
	var roles []string
	for _, m := range v.Messages {
		roles = append(roles, m.Role)
	}
	if got := strings.Join(roles, ","); got != "user,orchestrator,event" {
		t.Fatalf("thread trail = %s, want user,orchestrator,event", got)
	}
	in, _ := os.ReadFile(st.stdin)
	if !strings.Contains(string(in), "A MESSAGE ARRIVED IN THE INBOX — thread #1, from plaud") ||
		!strings.Contains(string(in), "fix the search filters in the backend") {
		t.Fatalf("the turn was not told it is reading an inbox message:\n%s", in)
	}

	// The instruction is not typed into an agent that is still starting.
	if _, sent, _ := h.counts(); sent != 0 {
		t.Fatalf("typed into an agent before it was ready: %v", h.sent)
	}
	h.mu.Lock()
	h.obs["new"] = Observation{Running: true, Waiting: true}
	h.mu.Unlock()
	o.tick(context.Background())
	if _, sent, _ := h.counts(); sent != 1 || h.sent[0] != "new: Fix the search filters." {
		t.Fatalf("the held instruction was not delivered once the agent was ready: %v", h.sent)
	}
	if n := len(o.Snapshot().Messages); !strings.Contains(o.Snapshot().Messages[n-1].Text, "ready now") {
		t.Fatalf("the delivery is not in the trail: %q", lastText(o))
	}
	if last := threadOf(t, o, v.ID).Messages; !strings.Contains(last[len(last)-1].Text, "ready now") {
		t.Fatal("the delivery was not filed under the thread")
	}
	// Delivering is not a reason to think: the agent was just told something
	// and has not reacted yet.
	if n := st.count(t); n != 1 {
		t.Fatalf("the brain ran %d times, want only the routing turn", n)
	}
}

func TestInboxRefSentTwiceIsOneThread(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	a, _, err := o.Receive("plaud", "rec-7", "start the thing")
	if err != nil {
		t.Fatal(err)
	}
	b, existing, err := o.Receive("plaud", "rec-7", "start the thing")
	if err != nil {
		t.Fatal(err)
	}
	if !existing || a.ID != b.ID || len(o.Threads()) != 1 {
		t.Fatalf("a retried delivery opened a second thread: %d vs %d (existing %v)", a.ID, b.ID, existing)
	}
	// The same ref from another source is a different message.
	if c, existing, _ := o.Receive("chat", "rec-7", "start the thing"); existing || c.ID == a.ID {
		t.Fatal("refs are only unique per source")
	}
}

func TestInboxWaitsForARunningTurn(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, Reply{Say: "It is on main."})
	o.mu.Lock()
	o.thinking = true // a turn of somebody else's
	o.mu.Unlock()

	v, _, err := o.Receive("cli", "", "which branch is the backend on?")
	if err != nil {
		t.Fatalf("a message arriving during a turn must be queued, not refused: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if v = threadOf(t, o, v.ID); v.Status != ThreadQueued || v.Position != 1 {
		t.Fatalf("thread = %s at %d, want queued first", v.Status, v.Position)
	}

	o.mu.Lock()
	o.thinking = false
	o.mu.Unlock()
	o.kick()
	if v = settled(t, o, v.ID); v.Status != ThreadAnswered {
		t.Fatalf("a question answered in place leaves nothing to follow: %s", v.Status)
	}
}

func TestInboxQuestionIsTheThreadsAndAReplyAnswersIt(t *testing.T) {
	h := newFakeHost()
	o, st := newStubOrch(t, h, Reply{Say: "Which task is this for?", NeedsUser: true})

	v, _, _ := o.Receive("plaud", "", "carry on with it")
	if v = settled(t, o, v.ID); v.Status != ThreadAsking {
		t.Fatalf("status = %s, want needs_reply", v.Status)
	}
	// One unclear message must not stop the loop minding every other task.
	if o.Snapshot().Awaiting {
		t.Fatal("a thread's question froze the whole orchestrator")
	}

	if _, err := o.Reply(v.ID, "the search filters one"); err != nil {
		t.Fatal(err)
	}
	settled(t, o, v.ID)
	in, _ := os.ReadFile(st.stdin)
	for _, want := range []string{"A REPLY IN INBOX THREAD #1", "carry on with it",
		"Which task is this for?", "the search filters one"} {
		if !strings.Contains(string(in), want) {
			t.Fatalf("the reply's turn is missing %q:\n%s", want, in)
		}
	}
	// The recap is what came before the reply, not the reply again.
	if n := strings.Count(string(in), "the search filters one"); n != 1 {
		t.Fatalf("the reply appears %d times in its own turn:\n%s", n, in)
	}
	if _, err := o.Reply(99, "hello"); err == nil {
		t.Fatal("a reply to a thread that does not exist must be refused")
	}
}

func TestInboxRetriesAFailingBrainThenGivesUp(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'not signed in' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := New(t.TempDir(), t.TempDir(), bin, newFakeHost())
	t.Cleanup(func() { o.Close(); o.Wait() })
	o.mu.Lock()
	o.thinking = true // nothing is read until the test says so
	o.mu.Unlock()
	v, _, _ := o.Receive("cli", "", "hello")
	o.mu.Lock()
	o.thinking = false
	o.mu.Unlock()

	for i := 1; i <= maxInboxAttempts; i++ {
		// The backoff is what normally spaces the attempts out.
		o.mu.Lock()
		o.mem.retryAt = time.Time{}
		o.mu.Unlock()
		o.drain()
		waitFor(t, func() bool {
			return !o.Snapshot().Thinking && threadOf(t, o, v.ID).Status != ThreadRouting
		})
		v = threadOf(t, o, v.ID)
		want := ThreadQueued
		if i == maxInboxAttempts {
			want = ThreadFailed
		}
		if v.Status != want {
			t.Fatalf("after attempt %d: status %s, want %s", i, v.Status, want)
		}
		if !strings.Contains(v.Error, "not signed in") {
			t.Fatalf("the reason is not kept on the thread: %q", v.Error)
		}
	}
	if q := o.Snapshot().Queued; q != 0 {
		t.Fatalf("a message that failed for good is still queued (%d)", q)
	}
	// Each attempt's error is in the trail once, and the message itself once.
	users := 0
	for _, m := range threadOf(t, o, v.ID).Messages {
		if m.Role == RoleUser {
			users++
		}
	}
	if users != 1 {
		t.Fatalf("the message was added to the trail %d times", users)
	}
}

func TestFollowedTaskClosingFinishesTheThread(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, Reply{Say: "On it.",
		Actions: []Action{{Kind: ActSendToAgent, Task: "t1", Text: "also cover the empty state"}}})
	v, _, _ := o.Receive("plaud", "", "t1 should also cover the empty state")
	if v = settled(t, o, v.ID); v.Status != ThreadActive || v.Tasks[0] != "t1" {
		t.Fatalf("the thread did not follow the task it was sent to: %+v", v.Thread)
	}

	h.mu.Lock()
	h.obsErr["t1"] = errors.New("task t1 is closed")
	h.mu.Unlock()
	o.tick(context.Background())

	v = threadOf(t, o, v.ID)
	if v.Status != ThreadDone {
		t.Fatalf("status = %s, want done once its only task closed", v.Status)
	}
	if last := v.Messages[len(v.Messages)-1].Text; !strings.Contains(last, "is closed") {
		t.Fatalf("the thread does not say why it is done: %q", last)
	}
}

// A message nobody asked to follow is handed to its task and left there: the
// task is not looked at for the thread again, so nothing is reported on it and
// nothing typed into its agent while nobody watches. Asking for it later
// (a reply with follow) has the thread follow from then on.
func TestAMessageIsOnlyFollowedWhenItsSenderAsks(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, Reply{Say: "Passed it on.",
		Actions: []Action{{Kind: ActSendToAgent, Task: "t1", Text: "also cover the empty state"}}})
	v, _, err := o.ReceiveAs("cli", "", "t1 should also cover the empty state", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if v = settled(t, o, v.ID); v.Status != ThreadHanded || len(v.Tasks) != 1 || v.Tasks[0] != "t1" {
		t.Fatalf("the thread was not handed over to its task: %+v", v.Thread)
	}
	if _, sent, _ := h.counts(); sent != 1 {
		t.Fatalf("the instruction was typed %d times, want 1: %v", sent, h.sent)
	}
	o.mu.Lock()
	followed, threads := o.followed(), o.threadsFor("t1")
	o.mu.Unlock()
	if len(followed) != 0 || len(threads) != 0 {
		t.Fatalf("a thread nobody asked to follow follows %v (threads %v)", followed, threads)
	}

	if err := o.Follow(v.ID); err != nil {
		t.Fatal(err)
	}
	o.mu.Lock()
	followed = o.followed()
	o.mu.Unlock()
	if v = threadOf(t, o, v.ID); v.Status != ThreadActive || len(followed) != 1 || followed[0] != "t1" {
		t.Fatalf("asked to follow, it follows %v with status %s", followed, v.Status)
	}
}

func TestChatModeOnlyProposesForFollowedTasks(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	o.mu.Lock()
	o.st.Threads = []Thread{{ID: 1, Source: "plaud", Follow: true, Status: ThreadActive, Tasks: []string{"t1"}}}
	o.mu.Unlock()

	// Chat mode: nobody handed t1 to the loop, so it may report, not act —
	// beyond nudging its agent on along the brief.
	o.apply(Reply{Actions: []Action{{Kind: ActSetStatus, Task: "t1", Status: "done"}}}, loop)
	if len(h.statuses) != 0 {
		t.Fatalf("the loop acted in chat mode: %v", h.statuses)
	}
	if v := threadOf(t, o, 1); v.Status != ThreadAsking {
		t.Fatalf("a proposal about a followed task must put the question to its thread: %s", v.Status)
	}
	if v := threadOf(t, o, 1); len(v.Messages) == 0 || !strings.Contains(v.Messages[0].Text, "proposed") {
		t.Fatal("the proposal was not filed under the thread")
	}
}

// An agent idle short of its brief is nudged on in chat mode too, not left
// waiting for the user's yes (#372, #374); the loop's send budget still holds.
func TestChatModeNudgesFollowedTasksWithinTheBudget(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	o.mu.Lock()
	o.st.Threads = []Thread{{ID: 1, Source: "plaud", Follow: true, Status: ThreadActive, Tasks: []string{"t1"}}}
	o.mu.Unlock()
	nudge := Reply{Actions: []Action{{Kind: ActSendToAgent, Task: "t1", Text: "open the PR, noting the pre-existing failures"}}}
	for i := 0; i < maxUnansweredNudges+2; i++ {
		o.apply(nudge, loop)
	}
	if _, sent, _ := h.counts(); sent != maxUnansweredNudges {
		t.Fatalf("sent %d nudges in chat mode, want the budget of %d", sent, maxUnansweredNudges)
	}
}

func TestInboxSendsAreGuardedLikeTheLoops(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	reply := Reply{Actions: []Action{{Kind: ActSendToAgent, Task: "t1", Text: "keep going"}}}
	for i := 0; i < maxUnansweredNudges+2; i++ {
		o.apply(reply, turn{origin: fromInbox})
	}
	if _, sent, _ := h.counts(); sent != maxUnansweredNudges {
		t.Fatalf("sent %d, want the budget of %d: nobody is watching an inbox turn", sent, maxUnansweredNudges)
	}
	if !o.Snapshot().Awaiting {
		t.Fatal("a silent agent's refused send must ask the user")
	}
}

func TestSendAfterAStartIsHeldUntilReady(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	o.apply(Reply{Actions: []Action{
		{Kind: ActResumeAgent, Task: "t1"},
		{Kind: ActSendToAgent, Task: "t1", Text: "pick up where you left off"},
	}}, user)
	if _, sent, _ := h.counts(); sent != 0 {
		t.Fatalf("typed into an agent that was still starting: %v", h.sent)
	}
	o.mu.Lock()
	got := o.st.Held["t1"].Text
	o.mu.Unlock()
	if got != "pick up where you left off" {
		t.Fatalf("held = %q", got)
	}
}

func TestHeldInstructionGivesUpOnAnAgentThatNeverStarts(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	o.mu.Lock()
	o.st.Held = map[string]held{"t1": {Text: "go", Since: time.Now().Add(-heldTimeout - time.Second)}}
	o.mu.Unlock()
	o.deliverHeld([]Observation{{Task: TaskInfo{Slug: "t1"}, Running: false}})
	o.mu.Lock()
	_, still := o.st.Held["t1"]
	o.mu.Unlock()
	if still {
		t.Fatal("an instruction outlived its timeout")
	}
	if !strings.Contains(lastText(o), "was not sent") {
		t.Fatalf("giving up is not reported: %q", lastText(o))
	}
	if _, sent, _ := h.counts(); sent != 0 {
		t.Fatal("a stale instruction was typed after all")
	}
}

// A busy agent is not given up on: the instruction waits for its prompt, how
// long its turn takes notwithstanding. Dropping it after ten minutes lost the
// instruction of an agent that went on to finish its work.
func TestHeldInstructionWaitsForABusyAgent(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	o.mu.Lock()
	o.st.Held = map[string]held{"t1": {Text: "go", Since: time.Now().Add(-5 * heldTimeout)}}
	o.mu.Unlock()
	busy := Observation{Task: TaskInfo{Slug: "t1"}, Running: true}
	o.deliverHeld([]Observation{busy})
	o.mu.Lock()
	_, still := o.st.Held["t1"]
	o.mu.Unlock()
	if !still {
		t.Fatalf("an instruction for a working agent was dropped: %q", lastText(o))
	}
	// It exits: the clock starts now, not when the instruction was held.
	gone := Observation{Task: TaskInfo{Slug: "t1"}}
	o.deliverHeld([]Observation{gone})
	o.mu.Lock()
	h1, still := o.st.Held["t1"]
	o.mu.Unlock()
	if !still || h1.Gone.IsZero() {
		t.Fatalf("an agent that just exited lost its instruction at once: %+v", h1)
	}
	// Back at its prompt: delivered.
	busy.Waiting = true
	o.deliverHeld([]Observation{busy})
	if _, sent, _ := h.counts(); sent != 1 {
		t.Fatalf("sent %v, want the held instruction once the agent is ready", h.sent)
	}
}

// A send in a later turn, while an earlier instruction is still held, does not
// overtake it: it joins it, in order.
func TestSendWhileAnInstructionIsHeldJoinsIt(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	o.mu.Lock()
	o.st.Held = map[string]held{"t1": {Text: "write the design", Since: time.Now()}}
	o.mu.Unlock()
	o.apply(Reply{Actions: []Action{{Kind: ActSendToAgent, Task: "t1", Text: "then build it"}}},
		turn{origin: fromInbox})
	if _, sent, _ := h.counts(); sent != 0 {
		t.Fatalf("the later instruction overtook the held one: %v", h.sent)
	}
	o.deliverHeld([]Observation{{Task: TaskInfo{Slug: "t1"}, Running: true, Waiting: true}})
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sent) != 1 || h.sent[0] != "t1: write the design Then: then build it" {
		t.Fatalf("sent %q", h.sent)
	}
}

// An instruction joined to a held one while that one is being typed is not
// dropped with it: Send runs without the lock, a turn can join another
// instruction meanwhile, and that one is typed at the agent's next prompt
// (#157).
func TestAnInstructionJoinedWhileTheHeldOneIsTypedIsKept(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	o.mu.Lock()
	o.st.Held = map[string]held{"t1": {Text: "write the design", Since: time.Now()}}
	o.mu.Unlock()
	h.onSend = func() {
		h.onSend = nil
		o.apply(Reply{Actions: []Action{{Kind: ActSendToAgent, Task: "t1", Text: "then build it"}}},
			turn{origin: fromInbox})
	}
	ready := Observation{Task: TaskInfo{Slug: "t1"}, Running: true, Waiting: true}
	o.deliverHeld([]Observation{ready})
	o.mu.Lock()
	got, still := o.st.Held["t1"]
	o.mu.Unlock()
	if !still || got.Text != "then build it" {
		t.Fatalf("held after typing = %+v (kept: %v), want the joined instruction alone", got, still)
	}

	o.deliverHeld([]Observation{ready})
	h.mu.Lock()
	defer h.mu.Unlock()
	want := []string{"t1: write the design", "t1: then build it"}
	if strings.Join(h.sent, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sent %q, want %q", h.sent, want)
	}
}

// A message from the inbox that joins a held instruction follows the task like
// any other send: its sender hears the delivery, and the task's news after it.
func TestAMessageJoiningAHeldInstructionFollowsTheTask(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, Reply{Say: "On it.",
		Actions: []Action{{Kind: ActSendToAgent, Task: "t1", Text: "then build it"}}})
	o.mu.Lock()
	o.st.Held = map[string]held{"t1": {Text: "write the design", Since: time.Now()}}
	o.mu.Unlock()

	v, _, _ := o.Receive("plaud", "", "t1 should then build it")
	v = settled(t, o, v.ID)
	if v.Status != ThreadActive || len(v.Tasks) != 1 || v.Tasks[0] != "t1" {
		t.Fatalf("the thread did not follow the task: %+v", v.Thread)
	}
	if _, sent, _ := h.counts(); sent != 0 {
		t.Fatalf("the later instruction overtook the held one: %v", h.sent)
	}

	o.deliverHeld([]Observation{{Task: TaskInfo{Slug: "t1"}, Running: true, Waiting: true}})
	o.mu.Lock()
	o.addTo(RoleEvent, "t1", "t1 finished the design")
	o.mu.Unlock()
	var trail []string
	for _, m := range threadOf(t, o, v.ID).Messages {
		trail = append(trail, m.Text)
	}
	got := strings.Join(trail, "\n")
	if !strings.Contains(got, "its agent is ready now") || !strings.Contains(got, "t1 finished the design") {
		t.Fatalf("the thread did not hear the task's news:\n%s", got)
	}
}

// An instruction that never showed up is a failure, said as one, but the sender
// still follows the task: its news, what becomes of it, is theirs to hear.
func TestAnUnseenInstructionFromTheInboxFollowsTheTask(t *testing.T) {
	h := newFakeHost()
	h.sendErr = fmt.Errorf("t1's agent did not take the instruction: %w", ErrNotSeen)
	o, _ := newStubOrch(t, h, Reply{Say: "On it.",
		Actions: []Action{{Kind: ActSendToAgent, Task: "t1", Text: "cover the empty state"}}})

	v, _, _ := o.Receive("plaud", "", "t1 should cover the empty state")
	v = settled(t, o, v.ID)
	if v.Status != ThreadActive || len(v.Tasks) != 1 || v.Tasks[0] != "t1" {
		t.Fatalf("the thread did not follow the task: %+v", v.Thread)
	}
	failed := false
	for _, m := range v.Messages {
		failed = failed || m.Role == RoleError && strings.Contains(m.Text, ErrNotSeen.Error())
		if m.Role == RoleEvent {
			t.Fatalf("reported as passed on: %+v", m)
		}
	}
	if !failed {
		t.Fatalf("the failure was not said in the thread: %+v", v.Messages)
	}
}

// Any other failed send reached nothing, so there is no task to follow.
func TestAFailedSendFromTheInboxDoesNotFollowTheTask(t *testing.T) {
	h := newFakeHost()
	h.sendErr = errors.New("no such session")
	o, _ := newStubOrch(t, h, Reply{Say: "On it.",
		Actions: []Action{{Kind: ActSendToAgent, Task: "t1", Text: "cover the empty state"}}})

	v, _, _ := o.Receive("plaud", "", "t1 should cover the empty state")
	if v = settled(t, o, v.ID); v.Status != ThreadAnswered || len(v.Tasks) != 0 {
		t.Fatalf("the thread follows a task nothing reached: %+v", v.Thread)
	}
}

func TestClosingAThreadWithdrawsWhatIsQueued(t *testing.T) {
	o := newTestOrch(t, newFakeHost())
	o.mu.Lock()
	o.thinking = true
	o.mu.Unlock()
	v, _, _ := o.Receive("cli", "", "never mind this")
	if _, err := o.CloseThread(v.ID); err != nil {
		t.Fatal(err)
	}
	if v = threadOf(t, o, v.ID); v.Status != ThreadClosed || o.Snapshot().Queued != 0 {
		t.Fatalf("status %s, %d queued", v.Status, o.Snapshot().Queued)
	}
}

func TestInboxSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	h := newFakeHost()
	o := New(dir, t.TempDir(), "/nonexistent-claude", h)
	o.mu.Lock()
	o.thinking = true
	o.mu.Unlock()
	v, _, _ := o.Receive("plaud", "rec-1", "first")
	// A message that was being read when the process stopped.
	o.mu.Lock()
	o.st.Reading = &inboxItem{Thread: v.ID, Text: "first", Attempts: 1}
	o.st.Queue = nil
	o.save()
	o.mu.Unlock()
	o.Close()
	o.Wait()

	again := New(dir, t.TempDir(), "/nonexistent-claude", h)
	again.mu.Lock()
	again.thinking = true // keep it from being read in this test
	again.mu.Unlock()
	t.Cleanup(func() { again.Close(); again.Wait() })
	got := again.Threads()
	if len(got) != 1 || got[0].Ref != "rec-1" {
		t.Fatalf("threads after restart: %+v", got)
	}
	if v := threadOf(t, again, v.ID); v.Position != 1 {
		t.Fatalf("the message being read at the restart was not queued again: %+v", v)
	}
	// And a retried delivery still finds it.
	if _, existing, _ := again.Receive("plaud", "rec-1", "first"); !existing {
		t.Fatal("the ref was forgotten across the restart")
	}
}

// #341: a ref cut inside a character was stored with U+FFFD in its place, so
// after a restart the same ref no longer matched and a second thread started.
func TestRetriedRefCutMidCharacterFindsItsThreadAfterARestart(t *testing.T) {
	dir := t.TempDir()
	h := newFakeHost()
	ref := strings.Repeat("r", 79) + "ä"
	o := New(dir, t.TempDir(), "/nonexistent-claude", h)
	o.mu.Lock()
	o.thinking = true
	o.mu.Unlock()
	v, _, _ := o.Receive("plaud", ref, "first")
	o.Close()
	o.Wait()

	again := New(dir, t.TempDir(), "/nonexistent-claude", h)
	again.mu.Lock()
	again.thinking = true
	again.mu.Unlock()
	t.Cleanup(func() { again.Close(); again.Wait() })
	w, existing, _ := again.Receive("plaud", ref, "first")
	if !existing || w.ID != v.ID {
		t.Fatalf("the retried ref started thread %d instead of finding %d", w.ID, v.ID)
	}
}

func TestCleanLabelIsValidUTF8(t *testing.T) {
	for _, s := range []string{
		strings.Repeat("a", 79) + "ä",
		strings.Repeat("a", 78) + "€x",
		strings.Repeat("a", 77) + "😀😀",
		strings.Repeat("ä", 50),
		" spaced \n ref ",
	} {
		got := cleanLabel(s, "")
		if !utf8.ValidString(got) || len(got) > 80 || !strings.HasPrefix(strings.Join(strings.Fields(s), " "), got) {
			t.Errorf("cleanLabel(%q) = %q", s, got)
		}
	}
}

// writeState saves a state as the last process would have left it.
func writeState(t *testing.T, dir string, st state) {
	t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "orchestrator.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRestartSettlesThreadsLeftInRouting(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeState(t, dir, state{
		Threads: []Thread{
			{ID: 1, Source: "cli", Text: "fix it", Follow: true, Status: ThreadRouting, Tasks: []string{"t1"}, Created: now, Updated: now},
			{ID: 2, Source: "cli", Text: "which branch?", Follow: true, Status: ThreadRouting, Created: now, Updated: now},
		},
		ThreadSeq: 2,
		Seq:       2,
		Messages: []Message{
			{ID: 1, Role: RoleOrchestrator, Text: "Started a task.", Threads: []int{1}, Time: now},
			{ID: 2, Role: RoleOrchestrator, Text: "It is on main.", Threads: []int{2}, Time: now},
		},
	})
	h := newFakeHost()
	o := New(dir, t.TempDir(), "/nonexistent-claude", h)
	t.Cleanup(func() { o.Close(); o.Wait() })

	if v := threadOf(t, o, 1); v.Status != ThreadActive {
		t.Fatalf("a thread following a task came back %s, want active", v.Status)
	}
	if v := threadOf(t, o, 2); v.Status != ThreadAnswered {
		t.Fatalf("a thread following nothing came back %s, want answered", v.Status)
	}

	// Saved, so a second restart finds nothing to do.
	var saved state
	b, err := os.ReadFile(filepath.Join(dir, "orchestrator.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Threads[0].Status != ThreadActive || saved.Threads[1].Status != ThreadAnswered {
		t.Fatalf("saved statuses: %s, %s", saved.Threads[0].Status, saved.Threads[1].Status)
	}

	// And the news of its task reaches the sender.
	o.mu.Lock()
	o.addTo(RoleEvent, "t1", "t1's agent is working.")
	o.mu.Unlock()
	o.noteNews()
	waitFor(t, func() bool {
		for _, n := range h.noted() {
			if n.Thread.ID == 1 && strings.Contains(n.Text, "t1's agent is working.") {
				return true
			}
		}
		return false
	})
}

func TestRestartLeavesThreadsStillToBeRead(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	st := state{
		Threads: []Thread{
			{ID: 1, Source: "cli", Text: "being read", Follow: true, Status: ThreadRouting, Tasks: []string{"t1"}, Created: now, Updated: now},
			{ID: 2, Source: "cli", Text: "queued", Follow: true, Status: ThreadQueued, Created: now, Updated: now},
		},
		ThreadSeq: 2,
		Queue:     []inboxItem{{Thread: 2, Text: "queued"}},
		Reading:   &inboxItem{Thread: 1, Text: "being read", Attempts: 1},
	}
	writeState(t, dir, st)
	o := New(dir, t.TempDir(), "/nonexistent-claude", newFakeHost())
	t.Cleanup(func() { o.Close(); o.Wait() })
	// The loop may be reading one already, and that brain cannot run: routing
	// or queued are both still to be read. Settled would lose the message.
	for _, id := range []int{1, 2} {
		if s := threadOf(t, o, id).Status; s != ThreadQueued && s != ThreadRouting {
			t.Fatalf("thread %d came back %s, want it still to be read", id, s)
		}
	}

	// A reply that came in during the turn: routing, with its message queued.
	// Checked without a loop, which would read it at once.
	b := &Orchestrator{st: state{
		Threads: []Thread{{ID: 3, Follow: true, Status: ThreadRouting, Tasks: []string{"t1"}}},
		Queue:   []inboxItem{{Thread: 3, Text: "and also this", Reply: true}},
	}}
	if b.settleStranded() || b.st.Threads[0].Status != ThreadRouting {
		t.Fatalf("a thread with a queued reply was settled: %s", b.st.Threads[0].Status)
	}
}

func TestInboxRejectsEmptyAndHugeMessages(t *testing.T) {
	o := newTestOrch(t, newFakeHost())
	if _, _, err := o.Receive("cli", "", "   "); err == nil {
		t.Fatal("an empty message was accepted")
	}
	if _, _, err := o.Receive("cli", "", strings.Repeat("x", maxInboxText+1)); err == nil {
		t.Fatal("an oversized message was accepted")
	}
}

func TestInboxNewsIsToldToTheSender(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, Reply{
		Say: "Started a task for it.",
		Actions: []Action{{Kind: ActCreateTask, Name: "Search filters",
			Repos: []NewRepo{{Name: "backend"}}, Instruction: "Fix the search filters."}},
	})
	v, _, _ := o.Receive("plaud", "rec-1", "fix the search filters")
	settled(t, o, v.ID)
	waitFor(t, func() bool { return len(h.noted()) == 1 })

	n := h.noted()[0]
	// One note for the whole turn: the answer and what was done, together.
	// The sender's own message is not news to them.
	if n.Thread.ID != v.ID || n.Thread.Status != ThreadActive || len(n.Messages) != 2 {
		t.Fatalf("note = %+v", n)
	}
	for _, m := range n.Messages {
		if m.Role == RoleUser {
			t.Fatal("the sender was sent their own message back")
		}
	}
	for _, want := range []string{"inbox #1", "following", "new", "Started a task for it.", "• create task"} {
		if !strings.Contains(n.Text, want) {
			t.Fatalf("the rendered note is missing %q:\n%s", want, n.Text)
		}
	}

	// News from a look without a turn: the instruction reaching its agent.
	h.mu.Lock()
	h.obs["new"] = Observation{Running: true, Waiting: true}
	h.mu.Unlock()
	o.tick(context.Background())
	waitFor(t, func() bool { return len(h.noted()) == 2 })
	if got := h.noted()[1].Text; !strings.Contains(got, "ready now") {
		t.Fatalf("second note = %q", got)
	}

	// Nothing new, nothing sent.
	o.tick(context.Background())
	time.Sleep(50 * time.Millisecond)
	if n := len(h.noted()); n != 2 {
		t.Fatalf("an idle look sent %d notes, want still 2", n)
	}
}

func TestProgressWhileWaitingIsNotTheQuestionAgain(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, Reply{Say: "Which branch?", NeedsUser: true})
	v, _, _ := o.Receive("cli", "", "fix the filters")
	settled(t, o, v.ID)
	waitFor(t, func() bool { return len(h.noted()) == 1 })
	if n := h.noted()[0]; n.Thread.Status != ThreadAsking || !n.Asks {
		t.Fatalf("the question's note = %+v", n)
	}

	// A progress note while the question waits, as the heartbeat writes one.
	o.mu.Lock()
	o.addTo(RoleEvent, "", "new's agent is still working (last active 4m ago).", v.ID)
	o.mu.Unlock()
	o.noteNews()
	waitFor(t, func() bool { return len(h.noted()) == 2 })
	if n := h.noted()[1]; n.Thread.Status != ThreadAsking || n.Asks {
		t.Fatalf("a progress note was sent as the question: %+v", n)
	}
}

func TestNotesSurviveARestartWithoutRepeating(t *testing.T) {
	dir := t.TempDir()
	h := newFakeHost()
	st := stubClaude(t, Reply{Say: "It is on main."})
	o := New(dir, t.TempDir(), st.bin, h)
	v, _, _ := o.Receive("cli", "", "which branch?")
	settled(t, o, v.ID)
	waitFor(t, func() bool { return len(h.noted()) == 1 })
	o.Close()
	o.Wait()

	again := New(dir, t.TempDir(), st.bin, h)
	t.Cleanup(func() { again.Close(); again.Wait() })
	again.noteNews()
	time.Sleep(50 * time.Millisecond)
	if n := len(h.noted()); n != 1 {
		t.Fatalf("a restart re-sent old news: %d notes", n)
	}
}

func TestClosingAThreadIsNotNewsToWhoeverClosedIt(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	o.mu.Lock()
	o.thinking = true
	o.mu.Unlock()
	v, _, _ := o.Receive("cli", "", "never mind")
	if _, err := o.CloseThread(v.ID); err != nil {
		t.Fatal(err)
	}
	o.noteNews()
	time.Sleep(50 * time.Millisecond)
	if n := len(h.noted()); n != 0 {
		t.Fatalf("closing sent %d notes", n)
	}
}

// An agent at Claude Code's folder-trust question has not started: the held
// instruction waits for it instead of answering the question "No, exit", and
// the look tells the brain what to ask the user for.
func TestHeldInstructionWaitsOutTheFolderTrustQuestion(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	o.mu.Lock()
	o.st.Held = map[string]held{"t1": {Text: "go", Since: time.Now()}}
	o.mu.Unlock()
	ob := Observation{Task: TaskInfo{Slug: "t1"}, Running: true, Waiting: true, Blocked: BlockedTrust}
	o.deliverHeld([]Observation{ob})
	if _, sent, _ := h.counts(); sent != 0 {
		t.Fatalf("typed at the trust question: %v", h.sent)
	}
	o.mu.Lock()
	_, still := o.st.Held["t1"]
	o.mu.Unlock()
	if !still {
		t.Fatal("the instruction was dropped instead of waiting")
	}
	if got := renderObservation(ob); !strings.Contains(got, "FOLDER-TRUST") || strings.Contains(got, "asked to use") {
		t.Fatalf("the look does not say it is the trust question: %q", got)
	}
}

// A look that has news about two followed tasks tells each thread only its
// own, and a question about one task waits on that task's thread alone. The
// reply is raw JSON, as the brain sends it.
func TestAReportGoesOnlyToItsTasksThreads(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, map[string]any{
		"say": "", "needsUser": false, "actions": []any{},
		"reports": []any{
			map[string]any{"task": "t1", "say": "t1 has finished.", "needsUser": false},
			map[string]any{"task": "t2", "say": "t2 stopped. Should I tell it to go on?", "needsUser": true},
		},
	})
	o.mu.Lock()
	o.st.Threads = []Thread{
		{ID: 1, Source: "chat", Follow: true, Status: ThreadActive, Tasks: []string{"t1"}},
		{ID: 2, Source: "chat", Follow: true, Status: ThreadActive, Tasks: []string{"t2"}},
	}
	gen := o.gen
	o.mu.Unlock()

	if err := o.think(context.Background(), gen, "look", loop, nil); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]string{1: "t1 has finished.", 2: "t2 stopped."} {
		v := threadOf(t, o, id)
		if len(v.Messages) != 1 || !strings.Contains(v.Messages[0].Text, want) {
			t.Fatalf("thread #%d heard %+v, want only %q", id, v.Messages, want)
		}
	}
	if s := threadOf(t, o, 1).Status; s != ThreadActive {
		t.Fatalf("thread #1 was asked about another task's question: %s", s)
	}
	if s := threadOf(t, o, 2).Status; s != ThreadAsking {
		t.Fatalf("thread #2 is %s, want asking", s)
	}
}

// A look whose one "say" names tasks of several threads (#52) is the
// orchestrator's own: it reaches none of them, and asks none of them for a
// reply. A say naming a single thread's task still reaches that thread.
func TestASayNamingSeveralThreadsTasksReachesNone(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, map[string]any{
		"say": "t1 is ready to merge; t2 is finished and idle. What next?", "needsUser": true, "actions": []any{},
	})
	o.mu.Lock()
	o.st.Threads = []Thread{
		{ID: 1, Source: "chat", Follow: true, Status: ThreadActive, Tasks: []string{"t1"}},
		{ID: 2, Source: "chat", Follow: true, Status: ThreadActive, Tasks: []string{"t2"}},
	}
	gen := o.gen
	o.mu.Unlock()

	if err := o.think(context.Background(), gen, "look", loop, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{1, 2} {
		v := threadOf(t, o, id)
		if len(v.Messages) != 0 || v.Status != ThreadActive {
			t.Fatalf("thread #%d got %+v, status %s; want nothing", id, v.Messages, v.Status)
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.mem.awaiting {
		t.Fatal("awaiting set though the question reached nobody: the loop stops for good (#66)")
	}
}

// "login" is a prefix of "login-page": a say about the second is not about
// the first, so it reaches only its own thread and that one is waited on.
func TestASayNamingOneSlugDoesNotMatchItsPrefix(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, map[string]any{
		"say": "login-page is ready to merge — merge it?", "needsUser": true, "actions": []any{},
	})
	o.mu.Lock()
	o.st.Threads = []Thread{
		{ID: 1, Source: "chat", Follow: true, Status: ThreadActive, Tasks: []string{"login"}},
		{ID: 2, Source: "chat", Follow: true, Status: ThreadActive, Tasks: []string{"login-page"}},
	}
	gen := o.gen
	o.mu.Unlock()

	if err := o.think(context.Background(), gen, "look", loop, nil); err != nil {
		t.Fatal(err)
	}
	if v := threadOf(t, o, 1); len(v.Messages) != 0 || v.Status != ThreadActive {
		t.Fatalf("thread #1 got %+v, status %s; want nothing", v.Messages, v.Status)
	}
	if v := threadOf(t, o, 2); len(v.Messages) != 1 || v.Status != ThreadAsking {
		t.Fatalf("thread #2 got %+v, status %s; want the question, asking", v.Messages, v.Status)
	}
}

// A message that comes with a git identity gets it on the task it starts,
// unless the orchestrator names another; the brain is told the identities.
func TestInboxGitIdentityReachesTheTask(t *testing.T) {
	h := newFakeHost()
	o, st := newStubOrch(t, h, Reply{
		Actions: []Action{{Kind: ActCreateTask, Name: "Search filters", Repos: []NewRepo{{Name: "backend"}}}},
	})
	v, _, err := o.ReceiveAs("chat", "m-1", "fix the search filters", "work", true)
	if err != nil {
		t.Fatal(err)
	}
	if v.GitIdentity != "work" {
		t.Fatalf("thread identity = %q", v.GitIdentity)
	}
	settled(t, o, v.ID)
	h.mu.Lock()
	created := append([]NewTask(nil), h.created...)
	h.mu.Unlock()
	if len(created) != 1 || created[0].GitIdentity != "work" {
		t.Fatalf("created %+v, want the thread's identity", created)
	}
	in, _ := os.ReadFile(st.stdin)
	if !strings.Contains(string(in), "GIT IDENTITIES") || !strings.Contains(string(in), "work — gitlab.example.com (Work GitLab)") {
		t.Fatalf("the brain was not told the identities:\n%s", in)
	}

	// The orchestrator's own choice wins over the thread's.
	h2 := newFakeHost()
	o2, _ := newStubOrch(t, h2, Reply{
		Actions: []Action{{Kind: ActCreateTask, Name: "X", Repos: []NewRepo{{Name: "backend"}}, GitIdentity: "github"}},
	})
	v2, _, _ := o2.ReceiveAs("chat", "m-2", "do x as github", "work", true)
	settled(t, o2, v2.ID)
	h2.mu.Lock()
	defer h2.mu.Unlock()
	if len(h2.created) != 1 || h2.created[0].GitIdentity != "github" {
		t.Fatalf("created %+v, want the named identity", h2.created)
	}
}

// A report's question is marked under the lock that adds it, so a tick that
// notes the thread while apply is still running ships it as the question (#64).
func TestQuestionReachesTheSenderWhenATickRunsDuringApply(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, Reply{
		Say:     "On it.",
		Actions: []Action{{Kind: ActCreateTask, Name: "Search filters", Repos: []NewRepo{{Name: "backend"}}, Instruction: "Fix."}},
		Reports: []Report{{Task: "new", Say: "Which DB?", NeedsUser: true}},
	})
	a, _, _ := o.Receive("cli", "a", "fix the filters")
	settled(t, o, a.ID)
	waitFor(t, func() bool { return len(h.noted()) >= 1 })
	before := len(h.noted())

	h.onCreate = o.noteNews // the tick's deferred noteNews, mid-apply
	b, _, _ := o.Receive("cli", "b", "and the sorting")
	settled(t, o, b.ID)
	h.onCreate = nil

	// The first note the thread got after the report is the one the tick sent.
	for _, n := range h.noted()[before:] {
		if n.Thread.ID == a.ID {
			if !n.Asks {
				t.Fatalf("the tick sent the question as a plain update: %+v", n)
			}
			return
		}
	}
	t.Fatal("thread never noted after the report")
}

// A report's question about a task the thread being read follows makes that
// thread wait too: it is still routing when the others are marked early, so
// the question has to survive settling (#81).
func TestQuestionForTheThreadBeingReadWaitsForItsReply(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, Reply{
		Say:     "On it.",
		Actions: []Action{{Kind: ActCreateTask, Name: "Search filters", Repos: []NewRepo{{Name: "backend"}}, Instruction: "Fix."}},
		Reports: []Report{{Task: "new", Say: "Which DB?", NeedsUser: true}},
	})
	v, _, _ := o.Receive("cli", "a", "fix the filters")
	if s := settled(t, o, v.ID).Status; s != ThreadActive {
		t.Fatalf("status %s: the thread followed no task when the report came", s)
	}
	waitFor(t, func() bool { return len(h.noted()) >= 1 })
	before := len(h.noted())

	if _, err := o.Reply(v.ID, "and the sorting"); err != nil {
		t.Fatal(err)
	}
	if s := settled(t, o, v.ID).Status; s != ThreadAsking {
		t.Fatalf("status %s, want the thread being read to wait for a reply", s)
	}
	o.noteNews()
	waitFor(t, func() bool { return len(h.noted()) > before })
	if n := h.noted()[before]; n.Thread.ID != v.ID || !n.Asks {
		t.Fatalf("the question went out as a plain update: %+v", n)
	}
}

// A state file written before 3e58248 has no "follow" key: its active and
// companion threads were following then and still are; an explicit false stays.
func TestLoadKeepsPreUpgradeThreadsFollowing(t *testing.T) {
	o := newTestOrch(t, newFakeHost())
	state := `{"threadSeq":4,"threads":[
	 {"id":1,"source":"cli","text":"a","status":"active","tasks":["t1"]},
	 {"id":2,"source":"companion","text":"b","status":"active","tasks":["t2"]},
	 {"id":3,"source":"cli","text":"c","status":"handed_over","tasks":["t3"]},
	 {"id":4,"source":"cli","text":"d","status":"active","tasks":["t4"],"follow":false}]}`
	if err := os.WriteFile(o.path, []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}
	// New already started the monitor loop, which reads o.st under o.mu.
	o.mu.Lock()
	defer o.mu.Unlock()
	o.load()
	for i, want := range []bool{true, true, false, false} {
		if got := o.st.Threads[i].Follow; got != want {
			t.Errorf("thread %d follow = %v, want %v", i+1, got, want)
		}
	}
	o.finish("t1", errors.New("task t1 is closed"))
	o.finish("t2", errors.New("task t2 is closed"))
	if s := o.st.Threads[0].Status; s != ThreadDone {
		t.Errorf("old active thread = %s after its task closed, want done", s)
	}
	if s := o.st.Threads[1].Status; s != ThreadDone {
		t.Errorf("old companion thread = %s after its task closed, want done", s)
	}
}

// An inbox send to a task nobody follows is answered without the loop ever
// looking at it: the answers restore its patience all the same (#339).
func TestInboxSendsToAnAnsweringTaskAreNotRefused(t *testing.T) {
	h := newFakeHost()
	o := newTestOrch(t, h)
	h.turns = map[string][]agent.Turn{}
	for i := 0; i <= maxUnansweredNudges; i++ {
		reply := Reply{Actions: []Action{{Kind: ActSendToAgent, Task: "t1", Text: fmt.Sprintf("message %d", i)}}}
		o.apply(reply, turn{origin: fromInbox})
		h.mu.Lock()
		h.turns["t1"] = append(h.turns["t1"], agent.Turn{UUID: fmt.Sprint(i), Role: "assistant",
			Text: "done", Time: time.Now().Add(time.Millisecond)})
		h.mu.Unlock()
	}
	if _, sent, _ := h.counts(); sent != maxUnansweredNudges+1 {
		t.Fatalf("sent %d, want all %d: the agent answered each one", sent, maxUnansweredNudges+1)
	}
	if o.Snapshot().Awaiting {
		t.Fatal("awaiting set though nobody was asked anything")
	}
}

// A report's question the brain puts only in its details is still asked, as
// the top-level reply's is (#381, #340).
func TestAReportQuestionWithAnEmptySayAsksItsDetails(t *testing.T) {
	h := newFakeHost()
	o, _ := newStubOrch(t, h, Reply{
		Say:     "On it.",
		Actions: []Action{{Kind: ActCreateTask, Name: "Search filters", Repos: []NewRepo{{Name: "backend"}}, Instruction: "Fix."}},
		Reports: []Report{{Task: "new", NeedsUser: true, Details: "Which DB: A or B?"}},
	})
	v, _, _ := o.Receive("cli", "a", "fix the filters")
	settled(t, o, v.ID)
	waitFor(t, func() bool { return len(h.noted()) >= 1 })
	before := len(h.noted())

	if _, err := o.Reply(v.ID, "and the sorting"); err != nil {
		t.Fatal(err)
	}
	v = settled(t, o, v.ID)
	if v.Status != ThreadAsking {
		t.Fatalf("status %s, want the thread to wait on the question", v.Status)
	}
	if !slices.ContainsFunc(v.Messages, func(m Message) bool { return m.Text == "Which DB: A or B?" && m.Task == "new" }) {
		t.Fatalf("the question did not reach the thread: %+v", v.Messages)
	}
	o.noteNews()
	waitFor(t, func() bool { return len(h.noted()) > before })
	if n := h.noted()[before]; !n.Asks || !strings.Contains(n.Text, "Which DB") {
		t.Fatalf("the sender was not asked: %+v", n)
	}
}
