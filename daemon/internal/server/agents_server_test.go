package server_test

// Agents mode over Signal: /agents puts fiona aside and the chat's messages
// go to the bound agent; /agents list/use/new/status/stop/detach manage the
// agents from the chat, and the mode survives a restart.

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ewtodd/son-of-anton/daemon/internal/fakellm"
	"github.com/ewtodd/son-of-anton/daemon/internal/signalfake"
)

const groupStamp = "signal:group:" + sigGroup + ":" + sigAccount

// startedAgent is the id /agents new named in its reply.
func startedAgent(t *testing.T, m signalfake.Sent) string {
	t.Helper()
	sub := regexp.MustCompile(`\(([^()]+)\)\. Messages go to it\.`).FindStringSubmatch(m.Text)
	if sub == nil {
		t.Fatalf("the /agents new reply = %q", m.Text)
	}
	return sub[1]
}

func TestAgentsModeTalksToTheBoundAgent(t *testing.T) {
	dir := t.TempDir()
	fake := fakellm.New(t,
		fakellm.Turn{When: asAgent, Content: "fixed the build"},
		fakellm.Turn{When: asAgent, Content: "done again"},
		fakellm.Turn{When: asFiona, Content: "hello from fiona"},
	)
	fake.SetModels("test-model", "other-model")
	r := newChatRig(t, fake, singleUser)

	r.say("/agents new " + dir)
	started := r.replyLike(sigGroup, "Agent started in "+dir, "Messages go to it.")
	agent := startedAgent(t, started)
	st := openStore(t, r.h.home)
	if w, err := st.Session(context.Background(), agent); err != nil || w.Model != "test-model" || w.Owner == "" {
		t.Fatalf("the new agent = %+v, %v; it runs on the instance model and belongs to the chat", w, err)
	}

	// A message goes straight to the agent: no chat model reads it, and the
	// selected agent's reply is the reply, prefixed to mark it as SoA's.
	r.say("fix the build")
	r.reply(sigGroup, "soa: fixed the build")
	if fake.Count() != 1 || requestWith(t, fake, asFiona) >= 0 {
		t.Fatalf("requests = %d; a message in agents mode never reaches fiona", fake.Count())
	}
	ws := agentRequests(t, fake)
	if len(ws) != 1 || lastUser(t, fake, ws[0]) != "fix the build" {
		t.Fatalf("the agent got %q", lastUser(t, fake, 0))
	}

	// /status and /agents list describe the agent, not fiona's session, and
	// command replies carry no SoA prefix.
	r.say("/status")
	status := r.replyLike(sigGroup, "Session: "+agent, "[agent]", "Cwd: "+dir, "State: idle", "Model: test-model")
	if strings.HasPrefix(status.Text, "soa: ") {
		t.Fatalf("command reply got the agent prefix: %q", status.Text)
	}
	r.say("/agents list")
	r.replyLike(sigGroup, "Agents:", "1. ", agent, "["+dir+"]", "idle", "model test-model", "<- selected")

	// /model switches the agent's model from its next turn.
	r.say("/model other-model")
	r.reply(sigGroup, "Model: other-model, from the next turn.")
	r.say("again")
	r.reply(sigGroup, "soa: done again")
	ws = agentRequests(t, fake)
	if len(ws) != 2 || str(fake.Request(ws[1]), "model") != "other-model" {
		t.Fatalf("the agent's second turn = %d model %q", len(ws), str(fake.Request(ws[len(ws)-1]), "model"))
	}

	// /fiona puts fiona back; /agents returns to the same agent.
	r.say("/fiona")
	r.reply(sigGroup, "Fiona here.")
	r.say("hello fiona")
	r.reply(sigGroup, "hello from fiona")
	if requestWith(t, fake, asFiona) < 0 {
		t.Fatal("fiona answered nothing after /fiona")
	}
	r.say("/agents")
	r.replyLike(sigGroup, "Agent mode: ", agent, "Messages go to it")

	// /agents detach lets it go: the agent is unbound and the owner is cleared.
	r.say("/agents detach")
	r.replyLike(sigGroup, agent, "no longer bound", "Fiona is here.")
	st = openStore(t, r.h.home)
	if w, err := st.Session(context.Background(), agent); err != nil || w.Owner != "" {
		t.Fatalf("the detached agent = %+v, %v", w, err)
	}
	if id, err := st.RelayBinding(context.Background(), groupStamp); err == nil && id != "" {
		t.Fatalf("the binding after detach = %q", id)
	}
}

func TestAgentsModeSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	fake := fakellm.New(t,
		fakellm.Turn{When: asAgent, Content: "first answer"},
		fakellm.Turn{When: asAgent, Content: "after restart"},
	)
	r := newChatRig(t, fake, singleUser)
	r.say("/agents new " + dir)
	agent := startedAgent(t, r.replyLike(sigGroup, "Agent started in "+dir))
	r.say("hello agent")
	r.reply(sigGroup, "soa: first answer")

	if err := r.h.stop(); err != nil {
		t.Fatal(err)
	}
	before := r.sig.Connects()
	r.h.start()
	waitUntil(t, "the daemon back on the event stream", func() bool { return r.sig.Connects() > before })
	r.say("still there?")
	r.reply(sigGroup, "soa: after restart")
	ws := agentRequests(t, fake)
	if len(ws) != 2 || lastUser(t, fake, ws[1]) != "still there?" {
		t.Fatalf("after a restart the message went to %v", ws)
	}
	st := openStore(t, r.h.home)
	if w, err := st.Session(context.Background(), agent); err != nil || w.Owner == "" {
		t.Fatalf("the agent after a restart = %+v, %v", w, err)
	}
}

func TestSignalManagesSeveralAgents(t *testing.T) {
	dir1, dir2 := t.TempDir(), t.TempDir()
	fake := fakellm.New(t,
		fakellm.Turn{When: "job two", Content: "two done"},
		fakellm.Turn{When: asAgent, Content: "one again done"},
	)
	r := newChatRig(t, fake, singleUser)
	r.say("/agents new " + dir1)
	one := startedAgent(t, r.replyLike(sigGroup, "Agent started in "+dir1))
	r.say("/agents new " + dir2)
	two := startedAgent(t, r.replyLike(sigGroup, "Agent started in "+dir2))

	// The newest agent is selected; the list holds both, numbered.
	r.say("job two")
	r.reply(sigGroup, "soa: two done")
	r.say("/agents list")
	list := r.replyLike(sigGroup, "Agents:", one, two, "<- selected", "/agents use <number>")
	re := regexp.MustCompile(`(?m)^(\d+)\. .*\(([^()]+)\) \[`)
	byIndex := map[string]string{}
	for _, m := range re.FindAllStringSubmatch(list.Text, -1) {
		byIndex[m[1]] = m[2]
	}
	if len(byIndex) < 2 {
		t.Fatalf("numbered agents in %q: %v", list.Text, byIndex)
	}
	if !strings.Contains(list.Text, "("+two+")") || !strings.Contains(list.Text, "("+one+")") {
		t.Fatalf("the list = %q", list.Text)
	}

	// /agents use <number> picks the agent the list numbered so.
	r.say("/agents use 1")
	r.replyLike(sigGroup, "Agent: ", byIndex["1"], "Messages go to it")
	r.say("one again")
	r.reply(sigGroup, "soa: one again done")

	// /agents use <id> reaches any of them.
	r.say("/agents use " + one)
	r.replyLike(sigGroup, "Agent: ", one)
	r.say("/agents use " + two)
	r.replyLike(sigGroup, "Agent: ", two)
}

func TestAgentsStopStopsTheTurn(t *testing.T) {
	dir := t.TempDir()
	fake := fakellm.New(t, fakellm.Turn{When: asAgent, Hang: true})
	r := newChatRig(t, fake, singleUser)
	r.say("/agents new " + dir)
	r.replyLike(sigGroup, "Agent started in "+dir)
	r.say("something long")
	r.requests(1)
	r.say("/agents stop")
	r.reply(sigGroup, "Stopped. The agent is still here if you want to carry on.")
	r.say("/agents stop")
	r.reply(sigGroup, "There is nothing running to stop.")
	time.Sleep(100 * time.Millisecond)
}

func TestAgentsNewNeedsARealDirectory(t *testing.T) {
	fake := fakellm.New(t)
	r := newChatRig(t, fake, singleUser)
	r.say("/agents new relative/dir")
	r.replyLike(sigGroup, "/agents new", "absolute path to an existing directory")
	r.say("/agents use nothing-like-this")
	r.reply(sigGroup, "no agent nothing-like-this for this chat")
	r.quiet(0)
}

// Agents mode needs no mention, and /chat <message> is a one-off to fiona
// through the regular chat path (so the mention rule still applies to it)
// without leaving agents mode.
func TestChatInAgentsModeIsAOneOffToFiona(t *testing.T) {
	dir := t.TempDir()
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, Content: "fiona reply"},
		fakellm.Turn{When: asAgent, Content: "agent reply"},
		fakellm.Turn{When: asFiona, Content: "fiona again"},
		fakellm.Turn{When: asAgent, Content: "second agent reply"},
	)
	r := newChatRig(t, fake, "[platforms.signal]\nrequire_mention = true\n"+singleUser)
	// Enter agents mode: still fiona mode, so the command needs a mention.
	r.say("@" + sigAccount + " /agents new " + dir)
	r.replyLike(sigGroup, "Agent started in "+dir)

	r.say("@" + sigAccount + " /chat hello fiona")
	r.reply(sigGroup, "fiona reply")
	if got := noModelNote(lastUser(t, fake, 0)); got != "hello fiona" {
		t.Fatalf("fiona got %q", got)
	}

	// Still agents mode: no mention needed, and plain text goes to the agent.
	r.say("plain agent message")
	r.reply(sigGroup, "soa: agent reply")
	if got := noModelNote(lastUser(t, fake, 1)); got != "plain agent message" {
		t.Fatalf("the agent got %q", got)
	}

	// An unmentioned /chat follows the mention rule and is dropped (no
	// read_unmentioned here), not answered and not sent to the agent.
	r.say("/chat not tagged")
	r.quiet(2)

	// A mentioned /chat works again, still without changing the mode.
	r.say("@" + sigAccount + " /chat again")
	r.reply(sigGroup, "fiona again")
	r.say("second agent message")
	r.reply(sigGroup, "soa: second agent reply")
	if got := noModelNote(lastUser(t, fake, 3)); got != "second agent message" {
		t.Fatalf("after the one-offs the agent got %q", got)
	}
}

// In agents mode with read_unmentioned, an untagged /chat is not answered but
// recorded in fiona's history (without the /chat prefix); a later tagged /chat
// carries it into her turn. Plain untagged messages still go to the agent.
func TestUntaggedChatIsRecordedInFionasHistory(t *testing.T) {
	dir := t.TempDir()
	fake := fakellm.New(t,
		fakellm.Turn{When: asAgent, Content: "agent fixed it"},
		fakellm.Turn{When: asFiona, Content: "fiona sees the plan"},
	)
	r := newChatRig(t, fake, "[platforms.signal]\nrequire_mention = true\nread_unmentioned = true\n"+singleUser)
	r.say("@" + sigAccount + " /agents new " + dir)
	r.replyLike(sigGroup, "Agent started in "+dir)

	// Untagged /chat: recorded for fiona, no reply, no model request.
	r.say("/chat let's ask the agent to fix the tests")
	r.quiet(0)
	// A plain untagged message is still the agent's.
	r.say("go fix the tests")
	r.reply(sigGroup, "soa: agent fixed it")
	// A tagged /chat addresses fiona and carries the recorded line in her turn.
	r.say("@" + sigAccount + " /chat what do you think?")
	r.reply(sigGroup, "fiona sees the plan")
	if got, want := joinedUser(t, fake, 1), "let's ask the agent to fix the tests\n\nwhat do you think?"; got != want {
		t.Fatalf("fiona's turn = %q, want %q", got, want)
	}
	if strings.Contains(lastUser(t, fake, 1), "/chat") {
		t.Fatalf("fiona's history carries the /chat prefix: %q", lastUser(t, fake, 1))
	}
}
