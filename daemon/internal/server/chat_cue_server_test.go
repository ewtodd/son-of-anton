package server_test

// In a group whose one session every member shares, a turn that answers
// people ends its model-facing text with a line naming them, "[Reply to
// Alice.]", after every other note: a small model loses track of a sender
// named only at the start of a long turn. An agent started from such a chat
// works for whoever sent to it last, and its reports, approvals and questions
// name them. DMs and per-member sessions are unchanged.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ewtodd/son-of-anton/daemon/internal/fakellm"
	"github.com/ewtodd/son-of-anton/daemon/internal/signalfake"
)

const (
	sigAlice    = sigMember
	sigBob      = "+15552222222"
	sigCarol    = "+15553333333"
	sharedGroup = "[gateway]\ngroup_sessions_per_user = false\n"
	sharedStamp = "signal:group:" + sigGroup
)

// newPeopleRig is newChatRig with Bob and Carol allowed to write and DMs
// read.
func newPeopleRig(t *testing.T, fake *fakellm.Server, extra string) *chatRig {
	t.Helper()
	sig := signalfake.New(t)
	lock := setSignalEnv(t, sig)
	t.Setenv("SIGNAL_ALLOWED_USERS", strings.Join([]string{sigAccount, sigAlice, sigBob, sigCarol}, ","))
	t.Setenv("SIGNAL_DM_MODE", "allow")
	h := newHarness(t, fake, "[daemon]\nsignal = true\n\n"+extra)
	sig.WaitConnected(t)
	return &chatRig{t: t, h: h, sig: sig, fake: fake, ts: 1_700_000_000_000, lock: lock}
}

// sayAs is number writing text in sigGroup, with name as their Signal name.
func (r *chatRig) sayAs(number, name, text string) { r.sayAsIn(sigGroup, number, name, text) }

// sayAsIn is sayAs in group g.
func (r *chatRig) sayAsIn(g, number, name, text string) {
	r.ts++
	msg := signalfake.GroupMessage(number, g, text, r.ts)
	msg["envelope"].(map[string]any)["sourceName"] = name
	r.sig.Push(msg)
}

// dmAs is number writing text in a DM, with name as their Signal name.
func (r *chatRig) dmAs(number, name, text string) {
	r.ts++
	msg := signalfake.DM(number, text, r.ts)
	msg["envelope"].(map[string]any)["sourceName"] = name
	r.sig.Push(msg)
}

// dmReply waits for text sent to number.
func (r *chatRig) dmReply(number, text string) {
	r.t.Helper()
	r.sig.WaitSend(r.t, "of "+text+" to "+number, func(m signalfake.Sent) bool { return m.To == number && m.Text == text })
}

// noCue fails if any request reached the model with a reply cue.
func noCue(t *testing.T, fake *fakellm.Server) {
	t.Helper()
	for i := 0; i < fake.Count(); i++ {
		if strings.Contains(string(fake.Bodies()[i]), "[Reply to") {
			t.Fatalf("request %d carries a reply cue:\n%s", i, lastUser(t, fake, i))
		}
	}
}

func TestASharedGroupTurnEndsWithAReplyCue(t *testing.T) {
	fake := fakellm.New(t, fakellm.Turn{Content: "one"}, fakellm.Turn{Content: "two"})
	r := newPeopleRig(t, fake, sharedGroup)
	r.sayAs(sigAlice, "Alice", "hello")
	r.reply(sigGroup, "one")
	r.sayAs(sigBob, "Bob", "and me")
	r.reply(sigGroup, "two")
	if got := lastUser(t, fake, 0); got != "Alice: hello\n\n[Reply to Alice.]" {
		t.Fatalf("Alice's turn reached fiona as %q", got)
	}
	if got := lastUser(t, fake, 1); got != "Bob: and me\n\n[Model: your last reply came from test-model.]\n\n[Reply to Bob.]" {
		t.Fatalf("Bob's turn reached fiona as %q; the cue comes last, after the model note", got)
	}
	// Stored with the other injections: the next request replays the bytes.
	first := func(i int) string {
		for _, m := range rawWire(t, fake, i) {
			if str(m, "role") == "user" {
				return str(m, "content")
			}
		}
		return ""
	}
	if a, b := first(0), first(1); a != b || !strings.HasSuffix(a, "[Reply to Alice.]") {
		t.Fatalf("request 1 replays Alice's message as %q, sent as %q", b, a)
	}
	st := openStore(t, r.h.home)
	id, err := st.ChatSession(context.Background(), sharedStamp)
	if err != nil {
		t.Fatal(err)
	}
	ms, err := st.Messages(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	cues := map[string]string{"Alice: hello": "\n\n[Reply to Alice.]", "Bob: and me": "\n\n[Reply to Bob.]"}
	var users []string
	for _, m := range ms {
		if m.Role != "user" {
			continue
		}
		users = append(users, m.Content)
		if !strings.HasSuffix(m.APIContent, cues[m.Content]) || cues[m.Content] == "" {
			t.Fatalf("the user row %q is stored for the model as %q", m.Content, m.APIContent)
		}
	}
	if len(users) != 2 {
		t.Fatalf("the stored user rows = %q", users)
	}
	for _, m := range r.sig.Sends() {
		if strings.Contains(m.Text, "[Reply to") {
			t.Fatalf("the chat was shown the cue: %q", m.Text)
		}
	}
}

func TestADMHasNoReplyCue(t *testing.T) {
	fake := fakellm.New(t, fakellm.Turn{Content: "noted"})
	r := newPeopleRig(t, fake, sharedGroup)
	r.dmAs(sigAlice, "Alice", "Note: the bins go out tonight")
	r.dmReply(sigAlice, "noted")
	if got := lastUser(t, fake, 0); got != "Note: the bins go out tonight" {
		t.Fatalf("a DM reached fiona as %q", got)
	}
	noCue(t, fake)
}

func TestANoteIsNotTakenForASender(t *testing.T) {
	fake := fakellm.New(t, fakellm.Turn{Content: "noted"})
	r := newPeopleRig(t, fake, sharedGroup)
	r.sayAs(sigAlice, "Alice", "Note: the bins go out tonight")
	r.reply(sigGroup, "noted")
	if got := lastUser(t, fake, 0); got != "Alice: Note: the bins go out tonight\n\n[Reply to Alice.]" {
		t.Fatalf("a note reached fiona as %q", got)
	}
}

// A steer answers the people of the turn it cut off, then its own.
func TestASteerNamesBothSenders(t *testing.T) {
	hold := make(chan struct{})
	fake := fakellm.New(t,
		fakellm.Turn{Content: "cut off", Release: hold},
		fakellm.Turn{Content: "answered both"},
	)
	r := newPeopleRig(t, fake, sharedGroup)
	r.sayAs(sigAlice, "Alice", "plan the weekend")
	r.requests(1)
	r.sayAs(sigBob, "Bob", "/sendnow include Sunday")
	r.reply(sigGroup, "Your queued message was added to the turn in progress.")
	close(hold)
	r.reply(sigGroup, "answered both")
	got := lastUser(t, fake, 1)
	if !strings.HasPrefix(got, "Bob: include Sunday\n\n") || !strings.HasSuffix(got, "\n\n[Reply to Alice and Bob.]") {
		t.Fatalf("the steer turn = %q", got)
	}
}

// A message that waits in the queue keeps its sender for its own turn.
func TestAQueuedMessageKeepsItsSender(t *testing.T) {
	hold := make(chan struct{})
	fake := fakellm.New(t,
		fakellm.Turn{Content: "to Alice", Release: hold},
		fakellm.Turn{Content: "to Bob"},
	)
	r := newPeopleRig(t, fake, sharedGroup)
	r.sayAs(sigAlice, "Alice", "first")
	r.requests(1)
	r.sayAs(sigBob, "Bob", "second")
	r.reply(sigGroup, queuedAck)
	close(hold)
	r.reply(sigGroup, "to Bob")
	if got := lastUser(t, fake, 1); !strings.HasPrefix(got, "Bob: second\n\n") || !strings.HasSuffix(got, "\n\n[Reply to Bob.]") {
		t.Fatalf("the queued turn = %q", got)
	}
}

// Two steers while a tool waits on an approval join; the turn they cut off
// answered Alice, so the joined one answers her first.
func TestTwoSteersJoinAfterTheCutTurnsSender(t *testing.T) {
	fake := fakellm.New(t,
		fakellm.Turn{ToolCalls: []fakellm.ToolCall{call("m1", "memory", `{"kind":"rule","action":"add","text":"Answer briefly"}`)}},
		fakellm.Turn{Content: "answered all three"},
	)
	r := newPeopleRig(t, fake, sharedGroup)
	r.sayAs(sigAlice, "Alice", "remember: answer briefly")
	r.replyLike(sigGroup, "⚠️ Permission requested", "Answer briefly")
	r.sayAs(sigBob, "Bob", "/sendnow one")
	r.sayAs(sigCarol, "Carol", "/sendnow two")
	r.sayAs(sigAlice, "Alice", "/approve")
	r.reply(sigGroup, "answered all three")
	got := lastUser(t, fake, 1)
	if !strings.HasPrefix(got, "Bob: one\n\nCarol: two\n\n") || !strings.HasSuffix(got, "\n\n[Reply to Alice, Bob and Carol.]") {
		t.Fatalf("the joined steer turn = %q", got)
	}
}

// /sendall joins the queued messages: everyone once, in the order they
// wrote, after the people of the turn it steers.
func TestJoinedMessagesNameEachSenderOnce(t *testing.T) {
	hold := make(chan struct{})
	fake := fakellm.New(t,
		fakellm.Turn{Content: "cut off", Release: hold},
		fakellm.Turn{Content: "answered everyone"},
	)
	r := newPeopleRig(t, fake, sharedGroup)
	r.sayAs(sigBob, "Bob", "first")
	r.requests(1)
	r.sayAs(sigAlice, "Alice", "second")
	r.sayAs(sigBob, "Bob", "third")
	r.sayAs(sigCarol, "Carol", "fourth")
	st := openStore(t, r.h.home)
	waitUntil(t, "three queued messages", func() bool {
		id, err := st.ChatSession(context.Background(), sharedStamp)
		if err != nil {
			return false
		}
		items, _ := st.QueueItems(context.Background(), id)
		return len(items) == 3
	})
	r.sayAs(sigAlice, "Alice", "/sendall")
	r.reply(sigGroup, "Added 3 queued messages to the turn in progress.")
	close(hold)
	r.reply(sigGroup, "answered everyone")
	got := lastUser(t, fake, 1)
	if !strings.HasPrefix(got, "Alice: second\n\nBob: third\n\nCarol: fourth\n\n") ||
		!strings.HasSuffix(got, "\n\n[Reply to Bob, Alice and Carol.]") || strings.Count(got, "[Reply to") != 1 {
		t.Fatalf("the joined turn = %q", got)
	}
}

// An agent Alice started and Bob fed reports for Bob, the newest. Its first
// report waits in the chat's queue behind fiona's turn.
func TestAnAgentReportNamesWhoSentToItLast(t *testing.T) {
	dir := t.TempDir()
	hold := make(chan struct{})
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "build it"})}},
		fakellm.Turn{When: asFiona, Content: "Started.", Release: hold},
		fakellm.Turn{When: asAgent, Content: "build report one"},
		fakellm.Turn{When: "Bob: now the tests", ToolCalls: []fakellm.ToolCall{relayCall("r2", map[string]any{"action": "send", "message": "run the tests"})}},
		fakellm.Turn{When: asFiona, Content: "Passed on."},
		fakellm.Turn{When: asAgent, Content: "test report two"},
	)
	r := newPeopleRig(t, fake, sharedGroup)
	r.sayAs(sigAlice, "Alice", "start the build")
	// The report goes straight to Signal, while fiona's turn is still held:
	// no chat model reads or relays it.
	r.replyLike(sigGroup, "[agent ", "finished, for Alice]", "build report one")
	close(hold)
	r.sayAs(sigBob, "Bob", "now the tests")
	r.reply(sigGroup, "Passed on.")
	st := openStore(t, r.h.home)
	agent, _ := toolResult(t, fake, "r1")["agent"].(string)
	if fed := toolResult(t, fake, "r2"); fed["agent"] != agent {
		t.Fatalf("Bob's send went to %v, not %s", fed["agent"], agent)
	}
	r.replyLike(sigGroup, "[agent ", "("+agent+") finished, for Bob]", "test report two")
	if wi := requestWith(t, fake, asAgent); lastUser(t, fake, wi) != "build it" {
		t.Fatalf("the agent, which is no chat, got %q", lastUser(t, fake, wi))
	}
	if who, err := st.Requester(context.Background(), agent); err != nil || len(who) != 1 || who[0] != "Bob" {
		t.Fatalf("the agent works for %q, %v", who, err)
	}
}

func TestAFailedAgentReportNamesWhoAsked(t *testing.T) {
	dir := t.TempDir()
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "try it"})}},
		fakellm.Turn{When: asFiona, Content: "Started."},
		fakellm.Turn{When: asAgent, Status: 400, Body: "no such model here"},
	)
	r := newPeopleRig(t, fake, sharedGroup)
	r.sayAs(sigAlice, "Alice", "try it")
	report := r.replyLike(sigGroup, "[agent ", "failed, for Alice: provider: HTTP 400: no such model here]")
	agent, _ := toolResult(t, fake, "r1")["agent"].(string)
	if !strings.Contains(report.Text, "("+agent+") failed, for Alice: ") {
		t.Fatalf("the failed report = %q", report.Text)
	}
}

func TestAStoppedAgentReportNamesWhoAsked(t *testing.T) {
	dir := t.TempDir()
	hold := make(chan struct{})
	defer close(hold)
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "long job"})}},
		fakellm.Turn{When: asFiona, Content: "Started."},
		fakellm.Turn{When: asAgent, Content: "working", Release: hold},
		fakellm.Turn{When: "Bob: stop it", ToolCalls: []fakellm.ToolCall{relayCall("r2", map[string]any{"action": "stop"})}},
		fakellm.Turn{When: asFiona, Content: "Stopping."},
	)
	r := newPeopleRig(t, fake, sharedGroup)
	r.sayAs(sigAlice, "Alice", "start the long job")
	r.reply(sigGroup, "Started.")
	waitUntil(t, "the agent's request", func() bool { return requestWith(t, fake, asAgent) >= 0 })
	r.sayAs(sigBob, "Bob", "stop it")
	report := r.replyLike(sigGroup, "[agent ", "was stopped, for Alice]")
	agent, _ := toolResult(t, fake, "r1")["agent"].(string)
	if !strings.Contains(report.Text, "("+agent+") was stopped, for Alice]") {
		t.Fatalf("the stopped report = %q", report.Text)
	}
}

// On a single-user instance another chat may feed an agent, but its reports
// still go to the chat that owns it, where nobody named asked: they name
// nobody.
func TestASendFromAnotherChatLeavesTheReportUnnamed(t *testing.T) {
	dir := t.TempDir()
	var agent atomic.Value
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "build it"})}},
		fakellm.Turn{When: asFiona, Content: "Started."},
		fakellm.Turn{When: asAgent, Content: "build report one"},
		fakellm.Turn{When: "Bob: test it too", ToolCalls: []fakellm.ToolCall{{ID: "r2", Name: "relay", ArgumentsFunc: func() string {
			id, _ := agent.Load().(string)
			return `{"action":"send","session":"` + id + `","message":"run the tests"}`
		}}}},
		fakellm.Turn{When: asFiona, Content: "Passed on."},
		fakellm.Turn{When: asAgent, Content: "test report two"},
	)
	r := newPeopleRig(t, fake, sharedGroup+"single_user = true\n")
	r.sayAs(sigAlice, "Alice", "start the build")
	id, _ := toolResult(t, fake, "r1")["agent"].(string)
	agent.Store(id)
	r.replyLike(sigGroup, "[agent ", "("+id+") finished, for Alice]", "build report one")
	r.sayAsIn(sigGroup2, sigBob, "Bob", "test it too")
	r.reply(sigGroup2, "Passed on.")
	report := r.replyLike(sigGroup, "[agent ", "("+id+") finished]", "test report two")
	if strings.Contains(report.Text, ", for ") {
		t.Fatalf("the owner chat heard the other chat's report as %q", report.Text)
	}
}

// The requester lives in the store, as the agent's owner does: an agent
// queued before a restart reports for its requester after it.
func TestAnAgentsRequesterSurvivesARestart(t *testing.T) {
	t.Setenv("SON_OF_ANTON_TIMEZONE", "UTC")
	dir := t.TempDir()
	h := time.Now().UTC().Hour()
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "tonight please"})}},
		fakellm.Turn{When: asFiona, Content: "Queued."},
		fakellm.Turn{When: asAgent, Content: "nightly report"},
	)
	r := newPeopleRig(t, fake, sharedGroup+fmt.Sprintf("\n[relay]\nagent_hours = [%d, %d]\n", (h+2)%24, (h+3)%24))
	r.sayAs(sigAlice, "Alice", "run it tonight")
	r.reply(sigGroup, "Queued.")
	agent, _ := toolResult(t, fake, "r1")["agent"].(string)
	if requestWith(t, fake, asAgent) >= 0 {
		t.Fatal("the agent ran outside its hours")
	}

	// The daemon comes back with no hours, so the queued agent runs.
	if err := r.h.stop(); err != nil {
		t.Fatal(err)
	}
	writeHome(t, r.h.home, fake.URL, "[daemon]\nsignal = true\n\n"+sharedGroup)
	before := r.sig.Connects()
	r.h.start()
	waitUntil(t, "the daemon back on the event stream", func() bool { return r.sig.Connects() > before })
	report := r.replyLike(sigGroup, "[agent ", "finished, for Alice]", "nightly report")
	if !strings.Contains(report.Text, "("+agent+") finished, for Alice]\nnightly report") {
		t.Fatalf("after a restart the report = %q", report.Text)
	}
}

func TestAnAgentsApprovalInASharedGroupNamesWhoAsked(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "make f.txt writable"})}},
		fakellm.Turn{When: asFiona, Content: "Asked the agent."},
		fakellm.Turn{When: asAgent, ToolCalls: []fakellm.ToolCall{bashCall("c1", "chmod 777 f.txt")}},
		fakellm.Turn{When: asAgent, Content: "it is writable now"},
	)
	r := newPeopleRig(t, fake, sharedGroup)
	r.sayAs(sigAlice, "Alice", "make f.txt writable")
	ask := r.replyLike(sigGroup, "⚠️ Permission requested", "chmod 777")
	if !regexp.MustCompile(`^Agent [^\n]+ \(for Alice\): ⚠️ Permission requested: run a command\n`).MatchString(ask.Text) {
		t.Fatalf("a shared group's agent approval = %q", ask.Text)
	}
	r.sayAs(sigBob, "Bob", "/approve")
	r.replyLike(sigGroup, "[agent ", "finished, for Alice]", "it is writable now")
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o777 {
		t.Fatal("the approved command ran")
	}
}

func TestADMsAgentReportIsUnchanged(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "make f.txt writable"})}},
		fakellm.Turn{When: asFiona, Content: "Started."},
		fakellm.Turn{When: asAgent, ToolCalls: []fakellm.ToolCall{bashCall("c1", "chmod 777 f.txt")}},
		fakellm.Turn{When: asAgent, Content: "dm report"},
	)
	r := newPeopleRig(t, fake, sharedGroup)
	r.dmAs(sigAlice, "Alice", "make f.txt writable")
	ask := r.sig.WaitSend(t, "the approval", func(m signalfake.Sent) bool {
		return m.To == sigAlice && strings.Contains(m.Text, "Permission requested")
	})
	if !regexp.MustCompile(`^Agent [^\n(]+: ⚠️ Permission requested: run a command\n`).MatchString(ask.Text) {
		t.Fatalf("a DM's agent approval = %q", ask.Text)
	}
	r.dmAs(sigAlice, "Alice", "/approve")
	agent, _ := toolResult(t, fake, "r1")["agent"].(string)
	got := r.sig.WaitSend(t, "the agent's report", func(m signalfake.Sent) bool {
		return m.To == sigAlice && strings.Contains(m.Text, "dm report")
	})
	if !regexp.MustCompile(`^\[agent [^\n]+ \(` + agent + `\) finished\]\ndm report$`).MatchString(got.Text) {
		t.Fatalf("a DM's agent report = %q", got.Text)
	}
	noCue(t, fake)
}
