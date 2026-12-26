package server

// The relay (phase 5c). A chat hands work to agents. An agent is not a kind
// of session: it is an interactive session with no terminal attached, whose
// Owner is the chat that drives it. A chat gets one by starting it or, on a
// single-user instance, by sending to any terminal session, which stays what
// it was, with its prompt, history and directory.
//
// A terminal that attaches to one as driver has picked it up: its approvals
// and questions go to the terminal, and chat sends queue. Except that on a
// single-user instance the chat and the terminal are one person, so there a
// send takes the session back from the terminal, and relay detach lets it go.
//
// A chat can also put fiona aside and talk to the bound agent itself
// (/agents, chat_modes); the agent's reports then come straight to Signal.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ewtodd/son-of-anton/daemon/internal/approval"
	"github.com/ewtodd/son-of-anton/daemon/internal/paths"
	"github.com/ewtodd/son-of-anton/daemon/internal/prompt"
	"github.com/ewtodd/son-of-anton/daemon/internal/signal"
	"github.com/ewtodd/son-of-anton/daemon/internal/store"
	"github.com/ewtodd/son-of-anton/daemon/internal/tools"
)

const (
	lastReplyMax  = 500
	titleMax      = 60
	hoursEvery    = time.Minute
	whenTerminal  = "when the terminal that picked it up gets to it"
	whenAfterTurn = "after the current turn"
	noAgentBound  = "no agent is bound to this chat: start one with new_in (a directory), or pick one from list"
	agentUntitled = "untitled"
	idleListed    = 10 // idle sessions in relay list, newest first; busy ones always show
)

// ---- hours ----

// agentZone is the zone agent hours are read in: SON_OF_ANTON_TIMEZONE,
// else the machine's.
func agentZone() *time.Location {
	if name := strings.TrimSpace(os.Getenv("SON_OF_ANTON_TIMEZONE")); name != "" {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		}
	}
	return prompt.LocalZone()
}

// inAgentHours says whether agents may start work at t. With no hours
// configured they may at any time.
func (s *Server) inAgentHours(t time.Time) bool {
	start, end, ok, _ := s.cfg.AgentHours()
	if !ok {
		return true
	}
	h := t.In(agentZone()).Hour()
	if start < end {
		return h >= start && h < end
	}
	return h >= start || h < end
}

// whenHours is what a send outside the hours is told ("" within them).
func (s *Server) whenHours(t time.Time) string {
	if s.inAgentHours(t) {
		return ""
	}
	start, _, _, _ := s.cfg.AgentHours()
	return fmt.Sprintf("queued until %02d:00", start)
}

// watchAgentHours starts the queues of idle agents now and then every
// minute, so a queue held back by the hours (or left by a restart) runs once
// they begin.
func (s *Server) watchAgentHours() {
	s.turns.Add(1)
	go func() {
		defer s.turns.Done()
		t := time.NewTicker(hoursEvery)
		defer t.Stop()
		for {
			s.startWaitingAgents()
			select {
			case <-s.base.Done():
				return
			case <-t.C:
			}
		}
	}()
}

func (s *Server) startWaitingAgents() {
	if s.base.Err() != nil || !s.inAgentHours(time.Now()) {
		return
	}
	ids, err := s.st.QueuedAgents(s.base)
	if err != nil {
		log.Printf("relay: listing agents with a queue: %v", err)
		return
	}
	for _, id := range ids {
		l, err := s.load(s.base, id)
		if err != nil {
			log.Printf("relay: loading agent %s: %v", id, err)
			continue
		}
		l.startQueue()
		s.maybeUnload(l)
	}
}

// startQueue runs the oldest queued message of an idle agent nobody has
// picked up.
func (l *live) startQueue() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unloaded || l.closing || l.running || l.compacting || l.driver != nil {
		return
	}
	l.waiting = false
	l.next()
}

// ---- the agent's side ----

// agentLink is a live agent's chatSink: it tells the chat that owns the
// agent how its turns end, straight to Signal, and asks the chat for its
// approvals and questions unless a terminal has picked the agent up.
type agentLink struct {
	cs *chatState
	l  *live
}

func (k *agentLink) label() string {
	t := []rune(k.l.title)
	if len(t) == 0 {
		return agentUntitled
	}
	if len(t) > titleMax {
		t = t[:titleMax]
	}
	return string(t)
}

// requester is whom the agent works for (Store.Requester). Only a group
// session every member shares names the people its turns answer, so for any
// other chat it is nil and the agent's messages are as they were.
func (k *agentLink) requester() []string {
	who, err := k.l.srv.st.Requester(context.Background(), k.l.id)
	if err != nil {
		log.Printf("relay: whom agent %s works for: %v", k.l.id, err)
	}
	return who
}

// forWho is ", for <people>" naming who, or "" for nobody.
func forWho(who []string) string {
	if len(who) == 0 {
		return ""
	}
	return ", for " + people(who)
}

// prefix leads the agent's approvals and questions in its chat.
func (k *agentLink) prefix() string {
	if who := k.requester(); len(who) > 0 {
		return "Agent " + k.label() + " (for " + people(who) + "): "
	}
	return "Agent " + k.label() + ": "
}

// selected says whether the chat is in agents mode with this agent bound to
// it, so its replies are the conversation and need no report header.
func (k *agentLink) selected() bool {
	return k.cs.getMode() == modeAgents && k.cs.boundID() == k.l.id
}

func (k *agentLink) turnStart() {
	if k.selected() {
		k.cs.typingStart()
	}
}

// turnEnd sends the agent's result straight to Signal as a message of its
// own. No chat model reads it: fiona is not a passthrough. When the chat is
// talking to this agent, its reply is the message; otherwise it is headed
// with the agent's name and what happened.
func (k *agentLink) turnEnd(status, content, errMsg string) {
	if k.l.driver != nil && k.l.srv.cfg.Gateway.SingleUser {
		return // one person: they are at the terminal and saw it there
	}
	cs := k.cs
	selected := k.selected()
	if selected {
		cs.typingStop()
	}
	head := "[agent " + k.label() + " (" + k.l.id + ")"
	switch status {
	case "done":
		text, styles := signal.Format(content)
		if selected {
			// In agents mode the bound agent's reply is the conversation;
			// mark it as SoA's without touching command or system replies.
			text, styles = signal.Prefix("soa: ", text, styles)
			cs.sayStyled(text, styles)
			return
		}
		cs.sayStyled(head+" finished"+forWho(k.requester())+"]\n"+text, styles)
	case "error":
		if selected {
			cs.say("That did not work: " + errMsg)
			return
		}
		cs.say(head + " failed" + forWho(k.requester()) + ": " + errMsg + "]")
	case "interrupted":
		if selected {
			return // /stop already said so
		}
		cs.say(head + " was stopped" + forWho(k.requester()) + "]")
	}
}

func (k *agentLink) approval(id string, req approval.Request, choices []string) {
	if k.l.driver == nil {
		k.cs.askApproval(k.l, id, req, choices, k.prefix())
	}
}

func (k *agentLink) question(id string, q tools.Question) {
	if k.l.driver == nil {
		k.cs.askQuestion(k.l, id, q, k.prefix())
	}
}

func (k *agentLink) closed(id string) { k.cs.dropPending(id) }

// handBack gives an agent back to its chat after its terminal left (mu held):
// the chat is asked again for what was waiting, and the queue runs.
func (l *live) handBack() {
	if l.unloaded || l.closing || l.srv.base.Err() != nil {
		return
	}
	if l.chat != nil {
		for id, p := range l.approvals {
			l.chat.approval(id, p.req, p.choices)
		}
		for id, p := range l.questions {
			l.chat.question(id, p.q)
		}
	}
	l.waiting = false
	l.next()
}

// relayed says a chat drives this session whenever no terminal does (mu held).
func (l *live) relayed() bool {
	_, ok := l.chat.(*agentLink)
	return ok
}

// takeOn links a session to the chat that owns it, and gives the chat whatever
// was waiting for a terminal that has gone.
func (l *live) takeOn(cs *chatState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.chat != nil {
		return
	}
	l.chat = &agentLink{cs: cs, l: l}
	if l.driver == nil {
		l.handBack()
	}
}

// letGo undoes takeOn: the session waits for a terminal again.
func (l *live) letGo() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.relayed() {
		return
	}
	for id := range l.approvals {
		l.chat.closed(id)
	}
	for id := range l.questions {
		l.chat.closed(id)
	}
	l.chat = nil
	l.waiting = true
}

// sendNote rides every relay send's result.
const sendNote = "The agent's report arrives in this chat as a message when its turn ends. " +
	"End your turn now and tell the user when it will run; do not check its status to wait for it."

// relaySent is how a send to an agent went; took says it took the session
// from a terminal.
type relaySent struct {
	status, when, title string
	took                bool
}

// relaySend gives an agent the message: queued if a terminal has picked it
// up or it is outside its hours, steered in with now, else run after the
// current turn or at once. On a single-user instance the chat and the
// terminal are one person, and someone writing from the chat is not at the
// terminal they left open: within hours the send takes the session from it,
// turn and waiting approvals included, and the terminal closes and says why.
func (l *live) relaySend(text string, now bool) (relaySent, error) {
	return l.relaySendAt(text, now, time.Now(), nil, nil)
}

// relaySendAt is relaySend with the message's own send time, images and the
// people it is from: an agent fed straight from Signal carries all three.
func (l *live) relaySendAt(text string, now bool, sentAt time.Time, images []store.Image, who []string) (relaySent, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unloaded {
		return relaySent{}, errUnloaded
	}
	if l.closing {
		return relaySent{}, errors.New("the daemon is shutting down")
	}
	took := l.driver != nil && l.srv.cfg.Gateway.SingleUser && l.srv.whenHours(time.Now()) == ""
	if took {
		l.driver.send(eventLine(map[string]any{"session": l.id, "kind": "role", "as": "viewer", "by": "chat"}))
		l.driver = nil
		l.handBack()
	}
	queue := func(when string) (relaySent, error) {
		if _, err := l.srv.st.QueuePushFrom(context.Background(), l.id, "user", text, sentAt, images, who); err != nil {
			return relaySent{}, err
		}
		l.emitQueue()
		return relaySent{"queued", when, l.title, took}, nil
	}
	busy := l.running || l.compacting
	switch {
	case l.driver != nil:
		return queue(whenTerminal)
	case l.srv.whenHours(time.Now()) != "":
		return queue(l.srv.whenHours(time.Now()))
	case busy && now && l.running:
		l.steerAt(text, sentAt, images, who)
		return relaySent{"steered", "now", l.title, took}, nil
	case busy:
		return queue(whenAfterTurn)
	}
	// Idle: the message joins any queue left from before and the oldest runs.
	if _, err := l.srv.st.QueuePushFrom(context.Background(), l.id, "user", text, sentAt, images, who); err != nil {
		return relaySent{}, err
	}
	l.waiting = false
	l.next()
	l.emitQueue()
	return relaySent{"started", "now", l.title, took}, nil
}

// ---- the relay tool ----

type relayArgs struct {
	Action    string `json:"action"`
	Session   string `json:"session"`
	Message   string `json:"message"`
	NewIn     string `json:"new_in"`
	Now       bool   `json:"now"`
	Workspace string `json:"workspace"`
	Model     string `json:"model"`
}

func relayJSON(v map[string]any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"success":false,"error":"unencodable result"}`
	}
	return string(b)
}

func relayFail(msg string) string { return relayJSON(map[string]any{"success": false, "error": msg}) }

// relay answers one relay tool call of the chat with the given stamp, made in
// a turn that answers who (live.answering).
func (s *Server) relay(ctx context.Context, stamp string, who []string, raw json.RawMessage) string {
	var a relayArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return relayFail("invalid arguments: " + err.Error())
	}
	switch a.Action {
	case "list":
		return s.relayList(ctx, stamp, a)
	case "send":
		return s.relaySendTo(ctx, stamp, who, a)
	case "status", "stop", "detach", "report":
		w, errText := s.relayAgent(ctx, stamp, a.Session)
		if errText != "" {
			return relayFail(errText)
		}
		switch a.Action {
		case "status":
			return s.relayStatusFor(ctx, stamp, w)
		case "report":
			return s.relayReport(ctx, stamp, w)
		case "stop":
			stopped := false
			if l := s.loaded(w.ID); l != nil {
				stopped = l.interrupt()
			}
			return relayJSON(map[string]any{"success": true, "stopped": stopped})
		}
		detached := false
		if id, err := s.st.RelayBinding(ctx, stamp); err == nil && id == w.ID {
			if err := s.st.SetRelayBinding(ctx, stamp, ""); err != nil {
				return relayFail(err.Error())
			}
			detached = true
		}
		// On a shared instance the owner is who may see it at all, so it stays.
		if s.cfg.Gateway.SingleUser {
			if err := s.st.SetOwner(ctx, w.ID, ""); err != nil {
				return relayFail(err.Error())
			}
			if l := s.loaded(w.ID); l != nil {
				l.letGo()
			}
		}
		return relayJSON(map[string]any{"success": true, "detached": detached})
	}
	return relayFail("action must be one of list, send, status, stop, detach, report")
}

// mayDrive says whether the chat may see and drive the session: any, on a
// single-user instance; on a shared one, only those it owns.
func (s *Server) mayDrive(stamp string, w store.Session) bool {
	return w.Kind == "interactive" && (s.cfg.Gateway.SingleUser || w.Owner == stamp)
}

// chatAgents are the sessions the chat may drive, newest activity first;
// workspace, when set, keeps those in that directory or below.
func (s *Server) chatAgents(ctx context.Context, stamp, workspace string) ([]store.Summary, error) {
	sums, err := s.st.ListReadableIn(ctx, "common", "", "", []string{"interactive"}, 0)
	if err != nil {
		return nil, err
	}
	var out []store.Summary
	for _, sum := range sums {
		if s.mayDrive(stamp, sum.Session) && within(sum.Session.Cwd, workspace) {
			out = append(out, sum)
		}
	}
	// A session with its first turn in flight holds no stored rows yet, so
	// the store misses it; the run still counts -- the list shows it and a
	// send reaches it.
	s.mu.Lock()
	for id, l := range s.live {
		if seen(id, out) {
			continue
		}
		l.mu.Lock()
		kind, parent, running := l.kind, l.parent, l.running
		l.mu.Unlock()
		if kind != "interactive" || parent != "" || !running {
			continue
		}
		w, err := s.st.Session(ctx, id)
		if err == nil && s.mayDrive(stamp, w) && within(w.Cwd, workspace) {
			out = append(out, store.Summary{Session: w, Updated: time.Now()})
		}
	}
	s.mu.Unlock()
	// An agent just started (or bound) has no turn yet and no stored row the
	// list query sees; the chat's own agents are listed all the same.
	if owned, err := s.st.OwnedSessions(ctx, stamp); err == nil {
		for _, w := range owned {
			if !seen(w.ID, out) && within(w.Cwd, workspace) {
				out = append(out, store.Summary{Session: w, Updated: w.Created})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Updated.Equal(out[j].Updated) {
			return out[i].Updated.After(out[j].Updated)
		}
		return out[i].Session.ID > out[j].Session.ID
	})
	return out, nil
}

// seen says whether the agents list already holds the session.
func seen(id string, out []store.Summary) bool {
	for _, sum := range out {
		if sum.Session.ID == id {
			return true
		}
	}
	return false
}

// claim gives a session nobody has taken on to the chat, and says which chat
// has it.
func (s *Server) claim(ctx context.Context, stamp string, w store.Session) (string, error) {
	if w.Owner != "" {
		return w.Owner, nil
	}
	return stamp, s.st.SetOwner(ctx, w.ID, stamp)
}

// boundAgent is the agent bound to the chat, when it exists and the chat may
// drive it.
func (s *Server) boundAgent(ctx context.Context, stamp string) (store.Session, bool) {
	id, err := s.st.RelayBinding(ctx, stamp)
	if err != nil || id == "" {
		return store.Session{}, false
	}
	w, err := s.st.Session(ctx, id)
	if err != nil || !s.mayDrive(stamp, w) {
		return store.Session{}, false
	}
	return w, true
}

// handoff gives a terminal's session to the chat used last: relay send from
// the other end. The terminal stays open watching, with its driver role
// handed to the chat, so the chat gets the session's approvals, questions
// and reports at once.
func (s *Server) handoff(ctx context.Context, l *live) (any, *rpcError) {
	if s.chats == nil || !s.cfg.Gateway.SingleUser {
		return nil, errf(codeBadParams, "handing off needs Signal on a single-user instance")
	}
	if l.kind != "interactive" {
		return nil, errf(codeBadParams, "a %s session cannot be handed off", l.kind)
	}
	chats, err := s.st.ListSessions(ctx, []string{"chat"}, 1)
	if err != nil {
		return nil, errf(codeInternal, "%v", err)
	}
	if len(chats) == 0 {
		return nil, errf(codeBadParams, "there is no Signal chat to hand off to yet: message fiona first")
	}
	stamp := chats[0].Session.Chat
	w, err := s.st.Session(ctx, l.id)
	if err != nil {
		return nil, errf(codeInternal, "%v", err)
	}
	owner, err := s.claim(ctx, stamp, w)
	if err == nil {
		err = s.st.SetRelayBinding(ctx, stamp, l.id)
	}
	if err != nil {
		return nil, errf(codeInternal, "%v", err)
	}
	cs := s.chats.state(owner)
	l.mu.Lock()
	if l.driver != nil {
		l.driver.send(eventLine(map[string]any{"session": l.id, "kind": "role", "as": "viewer", "by": "handoff"}))
		l.driver = nil
	}
	state, title := "idle", l.title
	if l.running || l.compacting {
		state = "running"
	}
	l.mu.Unlock()
	l.takeOn(cs)
	s.chats.setMode(cs, modeAgents)
	if title == "" {
		title = agentUntitled
	}
	cs.say(fmt.Sprintf("Agent %s (%s) handed to Signal; it is %s. Messages here go to it; /fiona for fiona, /pickup at the terminal to take it back.",
		title, l.id, state))
	return map[string]any{"session": l.id}, nil
}

// pickup takes a session back from Signal for its terminal: the chat's
// binding and ownership are cleared, what the chat was asked is dropped, the
// session waits for its terminal again, and the chat goes back to fiona.
func (s *Server) pickup(ctx context.Context, l *live) (any, *rpcError) {
	if s.chats == nil || !s.cfg.Gateway.SingleUser {
		return nil, errf(codeBadParams, "picking a session up from Signal needs Signal on a single-user instance")
	}
	if l.kind != "interactive" {
		return nil, errf(codeBadParams, "a %s session cannot be picked up", l.kind)
	}
	w, err := s.st.Session(ctx, l.id)
	if err != nil {
		return nil, errf(codeInternal, "%v", err)
	}
	owner := w.Owner
	if owner == "" {
		return map[string]any{"session": l.id, "picked_up": false}, nil
	}
	if id, err := s.st.RelayBinding(ctx, owner); err == nil && id == l.id {
		if err := s.st.SetRelayBinding(ctx, owner, ""); err != nil {
			return nil, errf(codeInternal, "%v", err)
		}
	}
	if err := s.st.SetOwner(ctx, l.id, ""); err != nil {
		return nil, errf(codeInternal, "%v", err)
	}
	l.letGo()
	cs := s.chats.state(owner)
	s.chats.setMode(cs, modeFiona)
	l.mu.Lock()
	title := l.title
	l.mu.Unlock()
	if title == "" {
		title = agentUntitled
	}
	cs.say("Agent " + title + " (" + l.id + ") was picked up at the terminal. Fiona is here.")
	return map[string]any{"session": l.id, "picked_up": true}, nil
}

// runningIn finds a session the chat may drive with a turn running in dir's
// workspace.
func (s *Server) runningIn(ctx context.Context, stamp, dir string) (store.Session, bool, error) {
	ws, err := s.chatAgents(ctx, stamp, "")
	if err != nil {
		return store.Session{}, false, err
	}
	workspace := paths.Workspace(dir)
	for _, sum := range ws {
		w := sum.Session
		if w.Workspace != workspace {
			continue
		}
		if l := s.loaded(w.ID); l != nil {
			l.mu.Lock()
			busy := l.running || l.compacting
			l.mu.Unlock()
			if busy {
				return w, true, nil
			}
		}
	}
	return store.Session{}, false, nil
}

// within says whether dir is root or below it ("" root matches everything).
func within(dir, root string) bool {
	if root == "" {
		return true
	}
	rel, err := filepath.Rel(filepath.Clean(root), dir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// relayAgent finds the agent a call means: ref (an id, or a title matched
// without case) among the chat's agents, else the one bound to the chat.
func (s *Server) relayAgent(ctx context.Context, stamp, ref string) (store.Session, string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		if w, ok := s.boundAgent(ctx, stamp); ok {
			return w, ""
		}
		return store.Session{}, noAgentBound
	}
	if w, err := s.st.Session(ctx, ref); err == nil && s.mayDrive(stamp, w) {
		return w, ""
	}
	ws, err := s.chatAgents(ctx, stamp, "")
	if err != nil {
		return store.Session{}, err.Error()
	}
	for _, sum := range ws {
		if strings.EqualFold(sum.Session.Title, ref) {
			return sum.Session, ""
		}
	}
	return store.Session{}, "no agent " + ref + " for this chat"
}

// agentState is a session's state for list, status and session_search: picked
// up (a terminal drives it), running, queued (with when it will run) or idle.
func (s *Server) agentState(w store.Session, queued int) string {
	running, picked := false, false
	if l := s.loaded(w.ID); l != nil {
		l.mu.Lock()
		running, picked = l.running || l.compacting, l.driver != nil
		l.mu.Unlock()
	}
	switch {
	case picked:
		return "picked up"
	case running:
		return "running"
	case queued > 0 && w.Kind == "interactive" && w.Owner == "":
		return "queued (waiting for a terminal)" // no chat runs its queue
	case queued > 0:
		when := s.whenHours(time.Now())
		if when == "" {
			when = "within a minute"
		}
		return "queued (" + when + ")"
	}
	return "idle"
}

// sessionState is agentState for a session known only by id.
func (s *Server) sessionState(ctx context.Context, id string) string {
	w, err := s.st.Session(ctx, id)
	if err != nil {
		return ""
	}
	items, _ := s.st.QueueItems(ctx, id)
	return s.agentState(w, len(items))
}

func (s *Server) relayList(ctx context.Context, stamp string, a relayArgs) string {
	ws, err := s.chatAgents(ctx, stamp, a.Workspace)
	if err != nil {
		return relayFail(err.Error())
	}
	bound, _ := s.st.RelayBinding(ctx, stamp)
	out := []map[string]any{}
	idle := 0
	for _, sum := range ws {
		w := sum.Session
		items, _ := s.st.QueueItems(ctx, w.ID)
		state := s.agentState(w, len(items))
		if state == "idle" {
			// A session in its first turn has no messages stored yet, so only
			// an idle one counts as empty.
			if sum.Messages == 0 || idle == idleListed {
				continue
			}
			idle++
		}
		entry := map[string]any{"agent": w.ID, "title": w.Title, "cwd": w.Cwd, "state": state,
			"bound": w.ID == bound, "last_active": sum.Updated.Format(time.RFC3339)}
		out = append(out, s.withModel(entry, w))
	}
	return relayJSON(map[string]any{"success": true, "agents": out})
}

// statusSeen remembers, per chat and agent, the last relay status the chat
// got and when it last asked. In memory only: a restart makes the next status
// a full one.
type statusSeen struct {
	mu   sync.Mutex
	seen map[string]seenStatus
}

type seenStatus struct {
	text string
	at   time.Time
}

// relayStatusFor is relayStatus, except that a running or queued agent whose
// status is what this chat already got says so in a line, so a chat that
// polls does not fill its context with the same answer.
func (s *Server) relayStatusFor(ctx context.Context, stamp string, w store.Session) string {
	full, res := s.relayStatus(ctx, w)
	if res == nil {
		return full
	}
	key := stamp + "\x00" + w.ID
	state, _ := res["state"].(string)
	s.polled.mu.Lock()
	defer s.polled.mu.Unlock()
	if state == "idle" {
		delete(s.polled.seen, key)
		return full
	}
	if s.polled.seen == nil {
		s.polled.seen = map[string]seenStatus{}
	}
	prev, ok := s.polled.seen[key]
	now := time.Now()
	s.polled.seen[key] = seenStatus{full, now}
	if !ok || prev.text != full {
		return full
	}
	return relayJSON(map[string]any{"success": true, "agent": w.ID, "state": state, "unchanged": true,
		"note": fmt.Sprintf("Nothing has changed since this chat's last status check of this agent (%s ago). Its result "+
			"arrives in this chat as a notification when its turn ends. End your turn now and tell the user the agent is "+
			"still running; do not check again.", now.Sub(prev.at).Round(time.Second))})
}

func (s *Server) relayStatus(ctx context.Context, w store.Session) (string, map[string]any) {
	items, err := s.st.QueueItems(ctx, w.ID)
	if err != nil {
		return relayFail(err.Error()), nil
	}
	queued := []string{}
	for _, it := range items {
		queued = append(queued, it.Text)
	}
	waiting := 0
	if l := s.loaded(w.ID); l != nil {
		l.mu.Lock()
		waiting = len(l.approvals)
		l.mu.Unlock()
	}
	reply := ""
	if rows, _, err := s.st.MessagesBefore(ctx, w.ID, 0, 40); err == nil {
		for i := len(rows) - 1; i >= 0; i-- {
			if rows[i].Role == "assistant" && strings.TrimSpace(rows[i].Content) != "" {
				reply = rows[i].Content
				break
			}
		}
	}
	if r := []rune(reply); len(r) > lastReplyMax {
		reply = string(r[:lastReplyMax])
	}
	res := map[string]any{"success": true, "agent": w.ID, "title": w.Title, "cwd": w.Cwd,
		"state": s.agentState(w, len(items)), "queued": queued, "approvals_waiting": waiting, "last_reply": reply}
	res = s.withModel(res, w)
	return relayJSON(res), res
}

func (s *Server) relaySendTo(ctx context.Context, stamp string, who []string, a relayArgs) string {
	msg := strings.TrimSpace(a.Message)
	if msg == "" {
		return relayFail("message is required")
	}
	model := strings.TrimSpace(a.Model)
	if model != "" {
		var err error
		if model, err = s.agentModel(model); err != nil {
			return relayFail(err.Error())
		}
	}
	var id, owner string
	if dir := strings.TrimSpace(a.NewIn); dir != "" {
		// A new agent named no model runs on relay.default_model, so it never
		// inherits an instance fallback (model.default "auto").
		if model == "" && s.cfg.Relay.DefaultModel != "" {
			var err error
			if model, err = s.agentDefault(); err != nil {
				return relayFail(err.Error())
			}
		}
		if fi, err := os.Stat(dir); !filepath.IsAbs(dir) || err != nil || !fi.IsDir() {
			return relayFail(fmt.Sprintf("new_in %q must be an absolute path to an existing directory", dir))
		}
		// Two agents in one repository undo each other's work.
		if w, busy, err := s.runningIn(ctx, stamp, dir); err != nil {
			return relayFail(err.Error())
		} else if busy {
			return relayFail(fmt.Sprintf("session %s (%q, in %s) is already running there: send to it with session instead of starting a second one",
				w.ID, w.Title, w.Cwd))
		}
		var err error
		if id, _, err = s.createFor(ctx, stamp, dir, "relay"); err != nil {
			return relayFail("starting the agent: " + err.Error())
		}
		owner = stamp
	} else {
		w, errText := s.relayAgent(ctx, stamp, a.Session)
		if errText != "" {
			return relayFail(errText)
		}
		id = w.ID
		var err error
		if owner, err = s.claim(ctx, stamp, w); err != nil {
			return relayFail(err.Error())
		}
	}
	if err := s.st.SetRelayBinding(ctx, stamp, id); err != nil {
		return relayFail(err.Error())
	}
	// The agent works for the people this turn answers. A send from a chat
	// that does not own it names nobody: its reports go to the owner.
	if owner != stamp {
		who = nil
	}
	if err := s.st.SetRequester(ctx, id, who); err != nil {
		return relayFail(err.Error())
	}
	for range 3 {
		l, err := s.load(ctx, id)
		if err != nil {
			return relayFail(err.Error())
		}
		if s.chats != nil {
			l.takeOn(s.chats.state(owner))
		}
		if model != "" {
			params, _ := json.Marshal(map[string]any{"model": model})
			if _, e := s.set(l, params, func(err error) (any, *rpcError) { return nil, errf(codeBadParams, "%v", err) }); e != nil {
				return relayFail("setting the agent's model: " + e.Message)
			}
		}
		sent, err := l.relaySend(msg, a.Now)
		if errors.Is(err, errUnloaded) {
			continue // another connection's detach closed it first
		}
		if err != nil {
			return relayFail(err.Error())
		}
		res := map[string]any{"success": true, "agent": id, "title": sent.title, "status": sent.status, "when": sent.when,
			// On 2026-11-08 fiona polled status 493 times right after a send,
			// "to wait": the result says how waiting works.
			"note": sendNote}
		if sent.took {
			res["took_from_terminal"] = true
		}
		return relayJSON(res)
	}
	return relayFail("the agent kept unloading")
}

// withModel adds the agent session's model to a list or status entry, and
// the model that served its latest reply when this daemon's life has one.
func (s *Server) withModel(m map[string]any, w store.Session) map[string]any {
	m["model"] = s.agentModelName(w)
	if served := s.lastServed(w.ID); served != "" {
		m["served_model"] = served
	}
	return m
}

// agentModelName is the model the agent session runs on.
func (s *Server) agentModelName(w store.Session) string {
	model := w.Model
	if l := s.loaded(w.ID); l != nil {
		l.mu.Lock()
		model = l.model
		l.mu.Unlock()
	}
	return model
}
