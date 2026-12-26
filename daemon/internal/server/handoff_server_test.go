package server_test

// /handoff: the terminal gives its session to Signal and stays open watching;
// /pickup takes it back.

import (
	"context"
	"strings"
	"testing"

	"github.com/ewtodd/son-of-anton/daemon/internal/fakellm"
	"github.com/ewtodd/son-of-anton/daemon/internal/signalfake"
)

func TestHandoffGivesARunningSessionToTheChat(t *testing.T) {
	dir := t.TempDir()
	rel := make(chan struct{})
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, Content: "Hello."},
		fakellm.Turn{When: asAgent, Content: "long job done", Release: rel},
	)
	r := newChatRig(t, fake, singleUser)
	r.say("hello")
	r.reply(sigGroup, "Hello.")

	c := r.h.dial()
	desk := c.create(dir)
	c.attach(desk, "driver")
	c.send(desk, "start the long job")
	c.await("turn.start")
	c.ok("session.handoff", map[string]any{"session": desk})
	// The terminal stays open as a viewer; it is not closed.
	role := c.awaitWhere("role", func(e map[string]any) bool { return str(e, "by") == "handoff" })
	if str(role, "as") != "viewer" {
		t.Fatalf("the terminal's role after handoff = %v", role)
	}
	r.replyLike(sigGroup, "Agent ", desk, "handed to Signal", "it is running")
	r.quiet(2) // hello and the desk's running turn; the handoff is a plain message, not a chat model turn

	// The chat is in agents mode with this session selected: its reply is the
	// conversation, straight to Signal.
	close(rel)
	r.reply(sigGroup, "soa: long job done")
	st := openStore(t, r.h.home)
	if s, err := st.Session(context.Background(), desk); err != nil || s.Owner == "" || s.Kind != "interactive" {
		t.Fatalf("the session = %+v, %v", s, err)
	}
	c.close()
}

func TestHandoffMovesAWaitingApproval(t *testing.T) {
	dir := t.TempDir()
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, Content: "Hello."},
		fakellm.Turn{When: asAgent, ToolCalls: []fakellm.ToolCall{bashCall("c1", "chmod 777 f.txt")}},
	)
	r := newChatRig(t, fake, singleUser)
	r.say("hello")
	r.reply(sigGroup, "Hello.")
	c := r.h.dial()
	desk := c.create(dir)
	c.attach(desk, "driver")
	c.send(desk, "open it up")
	c.await("approval.request")
	c.ok("session.handoff", map[string]any{"session": desk})
	r.replyLike(sigGroup, "Agent ", "⚠️ Permission requested", "chmod 777")
	c.close()
}

func TestHandoffNeedsAChatToGoTo(t *testing.T) {
	for name, extra := range map[string]string{"no chat yet": singleUser, "shared instance": ""} {
		t.Run(name, func(t *testing.T) {
			fake := fakellm.New(t)
			r := newChatRig(t, fake, extra)
			c := r.h.dial()
			id := c.create(t.TempDir())
			c.attach(id, "driver")
			c.fails("session.handoff", map[string]any{"session": id}, -32602)
		})
	}
	// Only the driver can give a session away.
	h := newHarness(t, fakellm.New(t), "")
	c := h.dial()
	id := c.create(t.TempDir())
	c.fails("session.handoff", map[string]any{"session": id}, -32010)
}

// One group can reach a single-user instance under more than one stamp, so
// who took a session on says nothing about who may let it go.
func TestAnyChatLetsATerminalSessionGo(t *testing.T) {
	var desk string
	fake := fakellm.New(t,
		fakellm.Turn{When: asAgent, Content: "desk work done"},
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relaySendTo("r1", &desk, "carry on")}},
		fakellm.Turn{When: asFiona, Content: "Sent."},
		fakellm.Turn{When: asAgent, Content: "carried on"},
		fakellm.Turn{When: "let it go", ToolCalls: []fakellm.ToolCall{{ID: "r2", Name: "relay", ArgumentsFunc: func() string {
			return `{"action":"detach","session":"` + desk + `"}`
		}}}},
		fakellm.Turn{When: asFiona, Content: "Let go."},
	)
	r := newChatRig(t, fake, singleUser)
	desk = deskSession(t, r, t.TempDir(), "start at the desk")
	r.say("carry on")
	r.reply(sigGroup, "Sent.")
	r.replyLike(sigGroup, "[agent ", "finished]", "carried on")

	r.ts++
	r.sig.Push(signalfake.GroupMessage(sigMember, sigGroup, "let it go", r.ts))
	r.reply(sigGroup, "Let go.")
	st := openStore(t, r.h.home)
	if s, err := st.Session(context.Background(), desk); err != nil || s.Owner != "" {
		t.Fatalf("the session = %+v, %v", s, err)
	}
}

// /pickup takes a session back from Signal: the chat lets go of it, the mode
// returns to fiona, and the terminal drives it again without Signal being told
// about its turns.
func TestPickupTakesTheSessionBackFromSignal(t *testing.T) {
	dir := t.TempDir()
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, Content: "Hello."},
		fakellm.Turn{When: "start at the desk", Content: "desk work done"},
		fakellm.Turn{When: "back at the desk", Content: "desk work again"},
		fakellm.Turn{When: asFiona, Content: "Fiona again."},
	)
	r := newChatRig(t, fake, singleUser)
	r.say("hello")
	r.reply(sigGroup, "Hello.")
	c := r.h.dial()
	desk := c.create(dir)
	c.attach(desk, "driver")
	c.send(desk, "start at the desk")
	c.turn()
	c.ok("session.handoff", map[string]any{"session": desk})
	c.awaitWhere("role", func(e map[string]any) bool { return str(e, "by") == "handoff" })

	// Attach again as driver (what /pickup does first) and take it back.
	c.ok("session.attach", map[string]any{"session": desk, "as": "driver"})
	res := c.ok("session.pickup", map[string]any{"session": desk})
	if res["picked_up"] != true {
		t.Fatalf("pickup = %v", res)
	}
	r.replyLike(sigGroup, desk, "was picked up at the terminal", "Fiona is here.")
	st := openStore(t, r.h.home)
	if s, err := st.Session(context.Background(), desk); err != nil || s.Owner != "" {
		t.Fatalf("the session after pickup = %+v, %v", s, err)
	}
	if id, err := st.RelayBinding(context.Background(), "signal:group:"+sigGroup+":"+sigAccount); err == nil && id != "" {
		t.Fatalf("the binding after pickup = %q", id)
	}
	if m, err := st.ChatMode(context.Background(), "signal:group:"+sigGroup+":"+sigAccount); err != nil || m != "" {
		t.Fatalf("the chat's mode after pickup = %q, %v", m, err)
	}

	// Signal is back on fiona; the terminal drives the session again and its
	// turn is not reported to Signal.
	r.say("hello again")
	r.reply(sigGroup, "Fiona again.")
	c.send(desk, "back at the desk")
	c.turn()
	for _, m := range r.sig.Sends() {
		if strings.Contains(m.Text, "desk work again") {
			t.Fatalf("after pickup Signal heard the terminal's turn: %q", m.Text)
		}
	}
}
