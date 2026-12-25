package server

// A Signal chat's agent mode: /agents puts fiona aside and the chat's messages
// go to the agent bound to it, the way a relay send would. The agent's replies,
// approvals and questions already reach the chat directly (agentLink), so in
// this mode Signal is talking to the agent itself. /fiona goes back to fiona.
// The mode is stored per chat stamp (chat_modes) so a restart keeps it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ewtodd/son-of-anton/daemon/internal/prompt"
	"github.com/ewtodd/son-of-anton/daemon/internal/store"
)

const (
	modeFiona  = "fiona"
	modeAgents = "agents"

	noAgentSelected = "No agent is selected: /agents list, /agents use <number, id or title>, or /agents new <directory>."
	agentListMax    = 20
)

// getMode is the chat's mode: modeFiona unless /agents turned it.
func (cs *chatState) getMode() string {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.mode == "" {
		return modeFiona
	}
	return cs.mode
}

// setMode changes and stores the chat's mode.
func (h *chatHub) setMode(cs *chatState, mode string) {
	cs.mu.Lock()
	cs.mode = mode
	cs.mu.Unlock()
	if err := h.srv.st.SetChatMode(h.srv.base, cs.stamp, mode); err != nil {
		log.Printf("signal: saving %s's mode: %v", cs.stamp, err)
	}
}

// boundID is the id of the agent bound to the chat, "" for none.
func (cs *chatState) boundID() string {
	id, err := cs.hub.srv.st.RelayBinding(cs.hub.srv.base, cs.stamp)
	if err != nil {
		return ""
	}
	return id
}

// agentLabel names an agent in Signal messages: its title and id.
func agentLabel(w store.Session) string {
	return agentTitle(w.Title) + " (" + w.ID + ")"
}

func agentTitle(title string) string {
	if strings.TrimSpace(title) == "" {
		return agentUntitled
	}
	return title
}

// agentsCommand is /agents [list|use|new|status|stop|detach]. Anything else
// is a reference for use, so /agents 2 and /agents my-agent work too.
func (h *chatHub) agentsCommand(cs *chatState, args string) {
	args = strings.TrimSpace(args)
	sub, rest := "", ""
	if fields := strings.Fields(args); len(fields) > 0 {
		sub = strings.ToLower(fields[0])
		rest = strings.TrimSpace(strings.TrimPrefix(args, fields[0]))
	}
	switch sub {
	case "":
		h.enterAgents(cs)
	case "list":
		h.agentsList(cs)
	case "use":
		h.agentUse(cs, rest)
	case "new":
		h.agentNew(cs, rest)
	case "status":
		h.agentStatusCmd(cs, rest)
	case "stop":
		h.agentStop(cs)
	case "detach":
		h.agentDetach(cs)
	default:
		h.agentUse(cs, args)
	}
}

// enterAgents is /agents: switch the chat to its bound agent, selecting the
// only one there is when none is bound yet.
func (h *chatHub) enterAgents(cs *chatState) {
	s := h.srv
	w, ok := s.boundAgent(s.base, cs.stamp)
	if !ok {
		ws, err := s.chatAgents(s.base, cs.stamp, "")
		if err != nil {
			cs.say("That did not work: " + err.Error())
			return
		}
		switch len(ws) {
		case 0:
			cs.say("No agents yet: /agents new <directory> starts one. /fiona goes back to fiona.")
			return
		case 1:
			w = ws[0].Session
			if err := s.st.SetRelayBinding(s.base, cs.stamp, w.ID); err != nil {
				cs.say("That did not work: " + err.Error())
				return
			}
			ok = true
		default:
			cs.say("Which agent? /agents list shows them, then /agents use <number>; /agents new <directory> starts one.")
			return
		}
	}
	if !ok {
		cs.say(noAgentSelected)
		return
	}
	h.setMode(cs, modeAgents)
	cs.say("Agent mode: " + agentLabel(w) + ". Messages go to it; /agents list for others, /fiona for fiona.")
}

// agentsList lists the agents the chat can drive, numbered for /agents use.
func (h *chatHub) agentsList(cs *chatState) {
	s := h.srv
	ws, err := s.chatAgents(s.base, cs.stamp, "")
	if err != nil {
		cs.say("That did not work: " + err.Error())
		return
	}
	if len(ws) == 0 {
		cs.say("No agents yet: /agents new <directory> starts one.")
		return
	}
	bound := cs.boundID()
	lines := []string{"Agents:"}
	shown := 0
	for i, sum := range ws {
		if i >= agentListMax {
			break
		}
		w := sum.Session
		items, _ := s.st.QueueItems(s.base, w.ID)
		line := fmt.Sprintf("%d. %s [%s] %s", i+1, agentLabel(w), w.Cwd, s.agentState(w, len(items)))
		if m := s.agentModelName(w); m != "" {
			line += " model " + m
		}
		if w.ID == bound {
			line += " <- selected"
		}
		lines = append(lines, line)
		shown++
	}
	if len(ws) > shown {
		lines = append(lines, fmt.Sprintf("(%d more; /agents use <id or title> reaches them)", len(ws)-shown))
	}
	lines = append(lines, "/agents use <number> selects one; /agents new <directory> starts another; /fiona goes back to fiona.")
	cs.say(strings.Join(lines, "\n"))
}

// agentUse is /agents use <number, id or title>: bind the chat to that agent
// and switch to agents mode.
func (h *chatHub) agentUse(cs *chatState, ref string) {
	s := h.srv
	ref = strings.TrimSpace(ref)
	if ref == "" {
		cs.say("Usage: /agents use <number, id or title>")
		return
	}
	var w store.Session
	if n, err := strconv.Atoi(ref); err == nil {
		ws, err := s.chatAgents(s.base, cs.stamp, "")
		if err != nil {
			cs.say("That did not work: " + err.Error())
			return
		}
		if n < 1 || n > len(ws) {
			cs.say(fmt.Sprintf("There is no agent %d (see /agents list).", n))
			return
		}
		w = ws[n-1].Session
	} else {
		got, errText := s.relayAgent(s.base, cs.stamp, ref)
		if errText != "" {
			cs.say(errText)
			return
		}
		w = got
	}
	if _, err := s.claim(s.base, cs.stamp, w); err != nil {
		cs.say("That did not work: " + err.Error())
		return
	}
	if err := s.st.SetRelayBinding(s.base, cs.stamp, w.ID); err != nil {
		cs.say("That did not work: " + err.Error())
		return
	}
	h.setMode(cs, modeAgents)
	cs.say("Agent: " + agentLabel(w) + ". Messages go to it; /fiona for fiona.")
}

// agentNew is /agents new <directory>: start an agent there and bind the chat
// to it. The agent runs on relay.default_model when one is set.
func (h *chatHub) agentNew(cs *chatState, dir string) {
	s := h.srv
	dir = strings.TrimSpace(dir)
	if dir == "" {
		cs.say("Usage: /agents new <absolute directory>")
		return
	}
	if fi, err := os.Stat(dir); !filepath.IsAbs(dir) || err != nil || !fi.IsDir() {
		cs.say(fmt.Sprintf("/agents new %q: the directory must be an absolute path to an existing directory", dir))
		return
	}
	if w, busy, err := s.runningIn(s.base, cs.stamp, dir); err != nil {
		cs.say("That did not work: " + err.Error())
		return
	} else if busy {
		cs.say(fmt.Sprintf("Session %s (%s) is already running in %s: /agents use %s instead.", w.ID, agentTitle(w.Title), w.Cwd, w.ID))
		return
	}
	model := ""
	if s.cfg.Relay.DefaultModel != "" {
		m, err := s.agentDefault()
		if err != nil {
			cs.say("That did not work: " + err.Error())
			return
		}
		model = m
	}
	id, _, err := s.createFor(s.base, cs.stamp, dir, "relay")
	if err != nil {
		cs.say("That did not work: " + err.Error())
		return
	}
	if err := s.st.SetRelayBinding(s.base, cs.stamp, id); err != nil {
		cs.say("That did not work: " + err.Error())
		return
	}
	if model != "" {
		if err := s.setAgentModel(s.base, id, model); err != nil {
			cs.say("That did not work: " + err.Error())
			return
		}
	}
	h.setMode(cs, modeAgents)
	cs.say("Agent started in " + dir + " (" + id + "). Messages go to it.")
}

// agentStatusCmd is /agents status [ref].
func (h *chatHub) agentStatusCmd(cs *chatState, ref string) {
	s := h.srv
	w, ok := s.boundAgent(s.base, cs.stamp)
	if strings.TrimSpace(ref) != "" {
		got, errText := s.relayAgent(s.base, cs.stamp, ref)
		if errText != "" {
			cs.say(errText)
			return
		}
		w, ok = got, true
	}
	if !ok {
		cs.say(noAgentSelected)
		return
	}
	cs.say(s.agentStatusText(w))
}

// agentStatusText is an agent's status for /status and /agents status.
func (s *Server) agentStatusText(w store.Session) string {
	items, _ := s.st.QueueItems(context.Background(), w.ID)
	state := s.agentState(w, len(items))
	waiting := 0
	if l := s.loaded(w.ID); l != nil {
		l.mu.Lock()
		waiting = len(l.approvals)
		l.mu.Unlock()
	}
	model := s.agentModelName(w)
	if served := s.lastServed(w.ID); served != "" && served != model {
		model += " (served: " + served + ")"
	}
	lines := []string{
		"Session: " + w.ID + " (" + agentTitle(w.Title) + ") [agent]",
		"Cwd: " + w.Cwd,
		"Model: " + model,
		"State: " + state,
		"Queued: " + strconv.Itoa(len(items)),
		"Approvals waiting: " + strconv.Itoa(waiting),
	}
	return strings.Join(lines, "\n")
}

// agentStop is /agents stop (and /stop in agents mode): drop the bound
// agent's queue and stop its running turn.
func (h *chatHub) agentStop(cs *chatState) {
	w, ok := h.srv.boundAgent(h.srv.base, cs.stamp)
	if !ok {
		cs.say(noAgentSelected)
		return
	}
	if l := h.srv.loaded(w.ID); l != nil && l.stopChat() {
		cs.say("Stopped. The agent is still here if you want to carry on.")
		return
	}
	cs.say(nothingToStop)
}

// agentDetach is /agents detach: unbind the agent from this chat and go back
// to fiona. On a single-user instance the agent stops reporting here.
func (h *chatHub) agentDetach(cs *chatState) {
	s := h.srv
	w, ok := s.boundAgent(s.base, cs.stamp)
	if err := s.st.SetRelayBinding(s.base, cs.stamp, ""); err != nil {
		cs.say("That did not work: " + err.Error())
		return
	}
	if ok && s.cfg.Gateway.SingleUser {
		if err := s.st.SetOwner(s.base, w.ID, ""); err != nil {
			cs.say("That did not work: " + err.Error())
			return
		}
		if l := s.loaded(w.ID); l != nil {
			l.letGo()
		}
	}
	h.setMode(cs, modeFiona)
	if ok {
		cs.say("Agent " + agentLabel(w) + " is no longer bound. Fiona is here.")
		return
	}
	cs.say("No agent was bound. Fiona is here.")
}

// sendBoundAgent gives text to the agent bound to the chat, the way the relay
// tool's send would: from who, at sentAt, with images; now steers a running
// turn instead of queueing. A status the user needs to know about (queued,
// steered, taken from a terminal) is said in the chat.
func (h *chatHub) sendBoundAgent(cs *chatState, text string, images []store.Image, sentAt time.Time, who []string, now bool) {
	s := h.srv
	w, ok := s.boundAgent(s.base, cs.stamp)
	if !ok {
		cs.say(noAgentSelected)
		return
	}
	owner, err := s.claim(s.base, cs.stamp, w)
	if err != nil {
		cs.say("That did not work: " + err.Error())
		return
	}
	if owner != cs.stamp {
		who = nil
	}
	if err := s.st.SetRequester(s.base, w.ID, who); err != nil {
		cs.say("That did not work: " + err.Error())
		return
	}
	for range 3 {
		l, err := s.load(s.base, w.ID)
		if err != nil {
			cs.say("That did not work: " + err.Error())
			return
		}
		if s.chats != nil {
			l.takeOn(s.chats.state(owner))
		}
		// who is kept as the requester (for reports and approvals); the turn
		// text itself already names the sender in a shared group.
		sent, err := l.relaySendAt(text, now, sentAt, images, nil)
		if errors.Is(err, errUnloaded) {
			continue // another connection's detach closed it first
		}
		if err != nil {
			cs.say("That did not work: " + err.Error())
			return
		}
		title := agentTitle(sent.title)
		switch sent.status {
		case "queued":
			cs.say("Queued for " + title + " (" + sent.when + ").")
		case "steered":
			cs.say("Steered into " + title + "'s running turn.")
		case "started":
			if sent.took {
				cs.say("Took " + title + " from the terminal.")
			}
		}
		return
	}
	cs.say("That did not work: the agent kept unloading")
}

// agentSendNow is /sendnow in agents mode: text steered into the bound
// agent's running turn, or with no text the oldest queued message.
func (h *chatHub) agentSendNow(cs *chatState, text string, ts int64, who []string) {
	s := h.srv
	w, ok := s.boundAgent(s.base, cs.stamp)
	if !ok {
		cs.say(noAgentSelected)
		return
	}
	if text != "" {
		var sentAt time.Time
		if ts > 0 {
			sentAt = time.UnixMilli(ts).In(prompt.LocalZone())
		}
		h.sendBoundAgent(cs, text, nil, sentAt, who, true)
		return
	}
	l := s.loaded(w.ID)
	if l == nil || !l.chatRunning() {
		cs.say("No turn is in progress.")
		return
	}
	started, steered, err := l.steerQueue(false)
	switch {
	case err != nil:
		cs.say("That did not work: " + err.Error())
	case !started && !steered:
		cs.say("No messages are queued.")
	default:
		reply := "Added the oldest queued message to the turn in progress."
		if items, err := s.st.QueueItems(s.base, l.id); err == nil && len(items) > 0 {
			reply += " (" + strconv.Itoa(len(items)) + " still queued)"
		}
		cs.say(reply)
	}
}

// agentSendAll is /sendall in agents mode: every queued message of the bound
// agent joins its running turn.
func (h *chatHub) agentSendAll(cs *chatState) {
	s := h.srv
	w, ok := s.boundAgent(s.base, cs.stamp)
	if !ok {
		cs.say(noAgentSelected)
		return
	}
	l := s.loaded(w.ID)
	if l == nil || !l.chatRunning() {
		cs.say("No turn is in progress.")
		return
	}
	items, _ := s.st.QueueItems(s.base, l.id)
	started, steered, err := l.steerQueue(true)
	switch {
	case err != nil:
		cs.say("That did not work: " + err.Error())
	case !started && !steered:
		cs.say("No messages are queued.")
	default:
		cs.say("Added " + strconv.Itoa(len(items)) + " queued messages to the turn in progress.")
	}
}

// agentModelCommand is /model in agents mode: the bound agent's model, or
// switch it from its next turn.
func (h *chatHub) agentModelCommand(cs *chatState, name string) string {
	s := h.srv
	w, ok := s.boundAgent(s.base, cs.stamp)
	if !ok {
		return noAgentSelected
	}
	if name == "" {
		model := s.agentModelName(w)
		served := s.lastServed(w.ID)
		text := "Model: " + model
		if served != "" && served != model {
			text += "; the last reply came from " + served
		}
		return text + ". /model <name> switches this agent (e.g. /model auto); /model default follows relay.default_model again."
	}
	m, err := s.agentModel(name)
	if err != nil {
		return err.Error()
	}
	if err := s.setAgentModel(s.base, w.ID, m); err != nil {
		return "Sorry, that failed: " + err.Error()
	}
	return "Model: " + m + ", from the next turn."
}

// setAgentModel sets the agent session's model from its next turn: the same
// session.set the relay tool's send uses.
func (s *Server) setAgentModel(ctx context.Context, id, model string) error {
	l, err := s.load(ctx, id)
	if err != nil {
		return err
	}
	params, _ := json.Marshal(map[string]any{"model": model})
	if _, e := s.set(l, params, func(err error) (any, *rpcError) { return nil, errf(codeBadParams, "%v", err) }); e != nil {
		return errors.New(e.Message)
	}
	return nil
}
