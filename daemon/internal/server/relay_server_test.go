package server_test

// Phase 5c through the daemon: fiona hands work to agents with relay
// (daemon/phases/05c-relay.md). Chat requests are told apart in the fake by
// fiona's identity, agent requests by the default identity.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ewtodd/son-of-anton/daemon/internal/fakellm"
)

const (
	asFiona = "You are fiona, the front desk"
	asAgent = "You are Son of Anton, an assistant"
)

func relayCall(id string, args map[string]any) fakellm.ToolCall {
	b, _ := json.Marshal(args)
	return call(id, "relay", string(b))
}

// toolResult finds a tool call's result in any request the fake received.
func toolResult(t *testing.T, fake *fakellm.Server, callID string) map[string]any {
	t.Helper()
	var out map[string]any
	waitUntil(t, "the result of "+callID, func() bool {
		for i := 0; i < fake.Count(); i++ {
			for _, m := range wire(t, fake, i) {
				if str(m, "role") == "tool" && str(m, "tool_call_id") == callID {
					if json.Unmarshal([]byte(str(m, "content")), &out) == nil {
						return true
					}
				}
			}
		}
		return false
	})
	return out
}

// resultText finds a text tool's result (Read, Bash, ...) in any request the
// fake received.
func resultText(t *testing.T, fake *fakellm.Server, callID string) string {
	t.Helper()
	var out string
	waitUntil(t, "the result of "+callID, func() bool {
		for i := 0; i < fake.Count(); i++ {
			for _, m := range wire(t, fake, i) {
				if str(m, "role") == "tool" && str(m, "tool_call_id") == callID {
					out = str(m, "content")
					return true
				}
			}
		}
		return false
	})
	return out
}

func requestWith(t *testing.T, fake *fakellm.Server, marker string) int {
	t.Helper()
	for i := 0; i < fake.Count(); i++ {
		if strings.Contains(string(fake.Bodies()[i]), marker) {
			return i
		}
	}
	return -1
}

func TestARelayedTaskReportsBack(t *testing.T) {
	dir := t.TempDir()
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "fix the build"})}},
		fakellm.Turn{When: asFiona, Content: "On it."},
		fakellm.Turn{When: asAgent, Content: "build fixed: a missing import"},
	)
	r := newChatRig(t, fake, "")
	r.say("please fix the build in that repo")
	r.reply(sigGroup, "On it.")
	r.replyLike(sigGroup, "[agent ", "finished]", "build fixed: a missing import")

	sent := toolResult(t, fake, "r1")
	agent, _ := sent["agent"].(string)
	if sent["success"] != true || sent["status"] != "started" || sent["when"] != "now" || agent == "" {
		t.Fatalf("relay send = %v", sent)
	}
	if note, _ := sent["note"].(string); !strings.Contains(note, "End your turn now") || !strings.Contains(note, "do not check its status") {
		t.Fatalf("a send's result says how waiting works: %v", sent)
	}
	st := openStore(t, r.h.home)
	w, err := st.Session(context.Background(), agent)
	if err != nil || w.Kind != "interactive" || w.Owner == "" || w.Source != "relay" || w.Scope != "common" || w.Chat != "" || w.Cwd != dir {
		t.Fatalf("the agent = %+v, %v", w, err)
	}
	wi := requestWith(t, fake, asAgent)
	if wi < 0 || !strings.HasPrefix(systemPrompt(t, fake, wi), asAgent) || lastUser(t, fake, wi) != "fix the build" {
		t.Fatal("the agent runs as son-of-anton with the user's request")
	}
	names := strings.Join(toolNames(t, fake.Request(wi)), ",")
	if strings.Contains(names, "relay") || !strings.Contains(names, "Bash") {
		t.Fatalf("an agent's tools = %s", names)
	}
	chatNames := strings.Join(toolNames(t, fake.Request(0)), ",")
	if !strings.Contains(chatNames, "relay") {
		t.Fatalf("a chat has relay: %s", chatNames)
	}
}

func TestRelaySaysWhenAnAgentWillRun(t *testing.T) {
	t.Setenv("SON_OF_ANTON_TIMEZONE", "UTC")
	dir := t.TempDir()
	h := time.Now().UTC().Hour()
	start, end := (h+2)%24, (h+3)%24
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "later please"})}},
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r2", map[string]any{"action": "status"})}},
		fakellm.Turn{When: asFiona, Content: "Queued."},
	)
	r := newChatRig(t, fake, fmt.Sprintf("[relay]\nagent_hours = [%d, %d]\n", start, end))
	r.say("do it tonight")
	r.reply(sigGroup, "Queued.")
	sent := toolResult(t, fake, "r1")
	if sent["status"] != "queued" || sent["when"] != fmt.Sprintf("queued until %02d:00", start) {
		t.Fatalf("outside hours = %v", sent)
	}
	status := toolResult(t, fake, "r2")
	q, _ := status["queued"].([]any)
	if status["success"] != true || len(q) != 1 || q[0] != "later please" {
		t.Fatalf("status = %v", status)
	}
	if requestWith(t, fake, asAgent) >= 0 {
		t.Fatal("an agent ran outside its hours")
	}
}

func TestABusyAgentQueuesOrSteers(t *testing.T) {
	dir := t.TempDir()
	hold := make(chan struct{})
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "long job"})}},
		fakellm.Turn{When: asFiona, Content: "Started."},
		fakellm.Turn{When: asAgent, Content: "working", Release: hold},
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{
			relayCall("r2", map[string]any{"action": "send", "message": "and also this"}),
			relayCall("r3", map[string]any{"action": "send", "message": "actually stop and do that", "now": true}),
		}},
		fakellm.Turn{When: asFiona, Content: "Passed on."},
		fakellm.Turn{When: asAgent, Content: "steer-done"},
		fakellm.Turn{When: asAgent, Content: "queue-done"},
	)
	r := newChatRig(t, fake, "")
	r.say("start the long job")
	r.reply(sigGroup, "Started.")
	waitUntil(t, "the agent's request", func() bool { return requestWith(t, fake, asAgent) >= 0 })
	r.say("two more things")
	r.reply(sigGroup, "Passed on.")
	if q := toolResult(t, fake, "r2"); q["status"] != "queued" || q["when"] != "after the current turn" {
		t.Fatalf("a send to a busy agent = %v", q)
	}
	if s := toolResult(t, fake, "r3"); s["status"] != "steered" || s["when"] != "now" {
		t.Fatalf("now = %v", s)
	}
	close(hold)
	r.replyLike(sigGroup, "[agent ", "finished]", "steer-done")
	r.replyLike(sigGroup, "[agent ", "finished]", "queue-done")
	for _, m := range r.sig.Sends() {
		if strings.Contains(m.Text, "working") {
			t.Fatal("a steered agent turn reported back")
		}
	}
}

func TestEachChatDrivesOnlyItsAgents(t *testing.T) {
	dir := t.TempDir()
	var aAgent string
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "chat A's job"})}},
		fakellm.Turn{When: asFiona, Content: "A started."},
		fakellm.Turn{When: asAgent, Content: "A done"},
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{
			relayCall("r2", map[string]any{"action": "list"}),
			{ID: "r3", Name: "relay", ArgumentsFunc: func() string { return `{"action":"send","session":"` + aAgent + `","message":"hijack"}` }},
		}},
		fakellm.Turn{When: asFiona, Content: "B listed."},
	)
	r := newChatRig(t, fake, "")
	r.sayIn(sigGroup, "start A's job")
	r.replyLike(sigGroup, "[agent ", "finished]", "A done")
	aAgent = toolResult(t, fake, "r1")["agent"].(string)
	r.sayIn(sigGroup2, "what agents are there?")
	r.reply(sigGroup2, "B listed.")
	if ws, _ := toolResult(t, fake, "r2")["agents"].([]any); len(ws) != 0 {
		t.Fatalf("chat B sees chat A's agent on a shared instance: %v", ws)
	}
	if hijack := toolResult(t, fake, "r3"); hijack["success"] != false || hijack["error"] != "no agent "+aAgent+" for this chat" {
		t.Fatalf("chat B drove chat A's agent: %v", hijack)
	}
}

func TestAnAgentsApprovalAsksItsChat(t *testing.T) {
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
	r := newChatRig(t, fake, "")
	r.say("make f.txt writable")
	r.replyLike(sigGroup, "Agent ", "⚠️ Permission requested", "chmod 777")
	r.say("/approve")
	r.replyLike(sigGroup, "[agent ", "finished]", "it is writable now")
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o777 {
		t.Fatal("the approved command ran")
	}
}

func TestAPickedUpAgentAsksTheTerminal(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := fakellm.New(t,
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r1", map[string]any{"action": "send", "new_in": dir, "message": "first job"})}},
		fakellm.Turn{When: asFiona, Content: "Started."},
		fakellm.Turn{When: asAgent, Content: "first done"},
		fakellm.Turn{When: asFiona, ToolCalls: []fakellm.ToolCall{relayCall("r2", map[string]any{"action": "send", "message": "second job"})}},
		fakellm.Turn{When: asFiona, Content: "Queued for the terminal."},
		fakellm.Turn{When: asAgent, ToolCalls: []fakellm.ToolCall{bashCall("c1", "chmod 777 f.txt")}},
		fakellm.Turn{When: asAgent, Content: "second done"},
	)
	r := newChatRig(t, fake, "")
	r.say("first job please")
	r.reply(sigGroup, "Started.")
	r.replyLike(sigGroup, "[agent ", "finished]", "first done")
	agent := toolResult(t, fake, "r1")["agent"].(string)

	c := r.h.dial()
	var listed bool
	for _, s := range objs(c.ok("session.list", map[string]any{}), "sessions") {
		listed = listed || str(s, "id") == agent
	}
	if !listed {
		t.Fatal("the terminal lists agents")
	}
	c.attach(agent, "driver")
	r.say("now the second job")
	r.reply(sigGroup, "Queued for the terminal.")
	if q := toolResult(t, fake, "r2"); q["status"] != "queued" || q["when"] != "when the terminal that picked it up gets to it" {
		t.Fatalf("a send to a picked-up agent = %v", q)
	}
	c.ok("queue.steer", map[string]any{"session": agent})
	req := c.await("approval.request")
	if !strings.Contains(str(req, "subject"), "chmod 777") {
		t.Fatalf("approval = %v", req)
	}
	for _, m := range r.sig.Sends() {
		if strings.Contains(m.Text, "Permission requested") {
			t.Fatal("a picked-up agent's approval went to the chat")
		}
	}
	c.ok("approval.answer", map[string]any{"session": agent, "approval_id": str(req, "approval_id"), "choice": "once"})
	c.turn()
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o777 {
		t.Fatal("the terminal approved the command")
	}
	r.replyLike(sigGroup, "[agent ", "finished]", "second done")
}
