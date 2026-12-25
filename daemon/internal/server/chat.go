package server

// Signal chats (phase 5a). The daemon reads signal-cli's event stream, runs
// each chat as a chat session driven in-process, and answers in the chat. The
// session's approvals and questions go to the chat, never to a socket client,
// and no socket method can reach the session (see socketSession).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/ewtodd/son-of-anton/daemon/internal/agent"
	"github.com/ewtodd/son-of-anton/daemon/internal/approval"
	"github.com/ewtodd/son-of-anton/daemon/internal/check"
	"github.com/ewtodd/son-of-anton/daemon/internal/config"
	"github.com/ewtodd/son-of-anton/daemon/internal/prompt"
	"github.com/ewtodd/son-of-anton/daemon/internal/provider"
	"github.com/ewtodd/son-of-anton/daemon/internal/signal"
	"github.com/ewtodd/son-of-anton/daemon/internal/store"
	"github.com/ewtodd/son-of-anton/daemon/internal/tools"
)

const (
	ackEvery     = 30 * time.Second
	typingEvery  = 5 * time.Second
	quoteMax     = 500
	queuedAck    = "Got it. This will be handled after the current task is done."
	commandsHelp = "/new, /stop, /status, /model, /sendnow, /sendall, /approve, /deny, /image, /fiona, /agents, /chat, /web"
	imageUsage   = "Use /image [WIDTHxHEIGHT] and what to draw, such as /image 1536x1024 a lighthouse at dusk; " +
		"send pictures with it to change them, saying what to change. It goes to the image model as you typed it; " +
		"no chat model reads it."
	noImages      = "Pictures are not set up here: [images] names no model."
	noApproval    = "No approval is pending."
	nothingToStop = "There is nothing running to stop."
)

// chatSink is what a chat session tells its chat. Every method is called with
// the session's lock held, so none may call back into the session or wait on
// the network.
type chatSink interface {
	turnStart()
	turnEnd(status, content, errMsg string)
	approval(id string, req approval.Request, choices []string)
	question(id string, q tools.Question)
	closed(id string)
}

// chatHub serves one instance's Signal chats.
type chatHub struct {
	srv     *Server
	cfg     signal.Config
	typing  bool
	cl      *signal.Client
	in      *signal.Intake
	release func()
	wg      sync.WaitGroup

	mu    sync.Mutex
	chats map[string]*chatState
}

// newChatHub returns the hub when Signal is on and configured, else nil.
func (s *Server) newChatHub() *chatHub {
	if !s.cfg.Daemon.Signal {
		return nil
	}
	cfg := signal.ConfigFromEnv(s.cfg.Getenv)
	if cfg.URL == "" || cfg.Account == "" {
		log.Printf("signal: [daemon] signal is on but SIGNAL_HTTP_URL or SIGNAL_ACCOUNT is not set; Signal stays off")
		return nil
	}
	if v, ok := config.SignalSetting(s.cfg.Platforms.Signal.RequireMention); ok {
		cfg.RequireMention = v
	}
	if v, ok := config.SignalSetting(s.cfg.Platforms.Signal.ReadUnmentioned); ok {
		cfg.ReadUnmentioned = v
	}
	if p := s.cfg.Gateway.GroupSessionsPerUser; p != nil {
		cfg.PerUser = *p
	}
	typing := true
	if v, ok := config.SignalSetting(s.cfg.Platforms.Signal.TypingIndicator); ok {
		typing = v
	}
	return &chatHub{srv: s, cfg: cfg, typing: typing, cl: signal.NewClient(cfg.URL, cfg.Account),
		in: signal.NewIntake(cfg), chats: map[string]*chatState{}}
}

// start takes the account's lock and starts reading events; a live gateway
// holding the lock leaves Signal off.
func (h *chatHub) start() {
	release, err := signal.AcquireLock(h.cfg.Account)
	if err != nil {
		log.Printf("signal: not starting: %v", err)
		return
	}
	h.release = release
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		_ = h.cl.Events(h.srv.base, h.handle)
	}()
}

// stop waits for the hub's goroutines (the server's context is already
// cancelled) and gives the account back.
func (h *chatHub) stop() {
	h.wg.Wait()
	if h.release != nil {
		h.release()
	}
}

// chatState is one chat: its serial queues and what waits for its answer.
type chatState struct {
	hub   *chatHub
	stamp string
	to    string
	out   *outbox // messages to the chat, in order
	work  *outbox // inbound messages, in order
	cmds  *outbox // control commands, in order
	pics  *outbox // /image pictures, in order, so a slow one holds up no command

	sessMu sync.Mutex // picking, creating and replacing the chat's session

	mu      sync.Mutex
	mode    string // modeFiona or modeAgents (see agents.go)
	pending []pendingReq
	ackAt   time.Time
	typing  context.CancelFunc
	// downWarned is the model the chat last warned about (once per outage).
	downWarned string
	// prefill waits for the chat to go quiet (prefillLater); prefillStop
	// cancels the prefill in flight.
	prefill     *time.Timer
	prefillStop context.CancelFunc
}

// pendingReq is an approval or a question waiting for the chat's answer.
type pendingReq struct {
	id       string
	l        *live
	question bool
	choices  []string // an approval's offered choices, or a question's options
	multi    bool     // a question that takes several of its options
}

func (h *chatHub) state(stamp string) *chatState {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cs, ok := h.chats[stamp]; ok {
		return cs
	}
	cs := &chatState{hub: h, stamp: stamp, to: replyTarget(stamp), mode: modeFiona, out: new(outbox), work: new(outbox), cmds: new(outbox),
		pics: new(outbox)}
	if m, err := h.srv.st.ChatMode(h.srv.base, stamp); err == nil && m != "" {
		cs.mode = m
	} else if err != nil {
		log.Printf("signal: %s's mode: %v", stamp, err)
	}
	for _, o := range []*outbox{cs.out, cs.work, cs.cmds, cs.pics} {
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			o.run(h.srv.base)
		}()
	}
	h.chats[stamp] = cs
	return cs
}

// replyTarget is where a chat's replies go, from its stamp:
// signal:dm:<sender> or signal:group:<id>[:<sender>].
func replyTarget(stamp string) string {
	if rest, ok := strings.CutPrefix(stamp, "signal:group:"); ok {
		id, _, _ := strings.Cut(rest, ":")
		return "group:" + id
	}
	return strings.TrimPrefix(stamp, "signal:dm:")
}

// outbox runs functions one at a time, in the order pushed. push never
// blocks, so it is safe under a session's lock.
type outbox struct {
	mu   sync.Mutex
	q    []func()
	wake chan struct{}
	once sync.Once
}

func (o *outbox) init() { o.once.Do(func() { o.wake = make(chan struct{}, 1) }) }

func (o *outbox) push(f func()) {
	o.init()
	o.mu.Lock()
	o.q = append(o.q, f)
	o.mu.Unlock()
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

func (o *outbox) run(ctx context.Context) {
	o.init()
	for {
		o.mu.Lock()
		var f func()
		if len(o.q) > 0 {
			f, o.q = o.q[0], o.q[1:]
		}
		o.mu.Unlock()
		if f != nil {
			f()
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-o.wake:
		}
	}
}

// warnDown says once per outage that the chat's model is not being served —
// and that the instance's model answers anyway when the chat falls back on
// its own. After that the chat stays quiet until the model is reported
// serving again, or a listing arrives that reports no statuses — or the
// chat's model changes. A failed lookup, and any other status ("loading",
// ...), says nothing: the outage is ongoing, and the warning must not repeat.
func (h *chatHub) warnDown(cs *chatState, model string) {
	s := h.srv
	st, known := s.modelStatus(model)
	switch {
	case !known:
		return
	case st == "serving" || st == "":
		cs.mu.Lock()
		cs.downWarned = ""
		cs.mu.Unlock()
		return
	case st != "unavailable":
		// an ongoing outage in another state: the latch stays
		return
	}
	cs.mu.Lock()
	already := cs.downWarned == model
	if !already {
		cs.downWarned = model
	}
	cs.mu.Unlock()
	if !already {
		if s.chatFallsBack(model) {
			cs.say(fallbackDownText(model))
		} else {
			cs.say(downText(model))
		}
	}
}

// say sends plain text to the chat.
func (cs *chatState) say(text string) { cs.sayStyled(text, nil) }

func (cs *chatState) sayStyled(text string, styles []string) {
	cs.out.push(func() {
		h := cs.hub
		ts, err := h.cl.Send(h.srv.base, cs.to, text, styles)
		if err != nil {
			log.Printf("signal: sending to %s: %v", cs.to, err)
		}
		h.in.Sent(ts)
	})
}

// typingStart shows the typing indicator and keeps it up until typingStop.
func (cs *chatState) typingStart() {
	h := cs.hub
	if !h.typing {
		return
	}
	cs.out.push(func() { _ = h.cl.Typing(h.srv.base, cs.to, false) })
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.typing != nil {
		return
	}
	ctx, cancel := context.WithCancel(h.srv.base)
	cs.typing = cancel
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(typingEvery):
				_ = h.cl.Typing(ctx, cs.to, false)
			}
		}
	}()
}

// typingStop ends the indicator, before whatever is sent next.
func (cs *chatState) typingStop() {
	h := cs.hub
	if !h.typing {
		return
	}
	cs.mu.Lock()
	if cs.typing != nil {
		cs.typing()
		cs.typing = nil
	}
	cs.mu.Unlock()
	cs.out.push(func() { _ = h.cl.Typing(h.srv.base, cs.to, true) })
}

// ---- the session's side ----

// chatLink is a live chat session's chatSink.
type chatLink struct {
	cs *chatState
	l  *live
}

func (k *chatLink) turnStart() { k.cs.typingStart() }

func (k *chatLink) turnEnd(status, content, errMsg string) {
	k.cs.typingStop()
	switch status {
	case "done":
		text, styles := signal.Format(content)
		k.cs.sayStyled(text, styles)
	case "error":
		k.cs.say("That did not work: " + errMsg)
	}
}

func (k *chatLink) approval(id string, req approval.Request, choices []string) {
	k.cs.askApproval(k.l, id, req, choices, "")
}

func (k *chatLink) question(id string, q tools.Question) { k.cs.askQuestion(k.l, id, q, "") }

func (k *chatLink) closed(id string) { k.cs.dropPending(id) }

// askApproval puts an approval of session l to the chat; prefix leads the
// message (an agent's approvals say whose they are). An id already asked is
// not asked again.
func (cs *chatState) askApproval(l *live, id string, req approval.Request, choices []string, prefix string) {
	cs.mu.Lock()
	if hasPending(cs.pending, id) {
		cs.mu.Unlock()
		return
	}
	cs.pending = append(cs.pending, pendingReq{id: id, l: l, choices: choices})
	many := len(approvals(cs.pending)) > 1
	cs.mu.Unlock()
	text, styles := approvalText(req, choices, id, many, prefix)
	cs.sayStyled(text, styles)
}

// askQuestion puts a question of session l to the chat.
func (cs *chatState) askQuestion(l *live, id string, q tools.Question, prefix string) {
	cs.mu.Lock()
	if hasPending(cs.pending, id) {
		cs.mu.Unlock()
		return
	}
	cs.pending = append(cs.pending, pendingReq{id: id, l: l, question: true, choices: q.Choices, multi: q.MultiSelect})
	cs.mu.Unlock()
	cs.say(questionText(q, prefix))
}

// dropPending forgets a request that was answered or withdrawn.
func (cs *chatState) dropPending(id string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for i, p := range cs.pending {
		if p.id == id {
			cs.pending = append(cs.pending[:i:i], cs.pending[i+1:]...)
			return
		}
	}
}

func hasPending(list []pendingReq, id string) bool {
	for _, p := range list {
		if p.id == id {
			return true
		}
	}
	return false
}

func approvals(list []pendingReq) []pendingReq {
	var out []pendingReq
	for _, p := range list {
		if !p.question {
			out = append(out, p)
		}
	}
	return out
}

func shortID(id string) string { return strings.TrimPrefix(id, "ap_") }

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// approvalText is the chat's approval request, with the subject in a
// monospace style (a code block). Several waiting approvals each name an id.
func approvalText(req approval.Request, choices []string, id string, many bool, prefix string) (string, []string) {
	what := map[string]string{"command": "run a command", "write": "write a file", "memory": "save to memory"}[req.Kind]
	if what == "" {
		what = req.Kind
	}
	head := prefix + "⚠️ Permission requested: " + what
	if many {
		head += " [" + shortID(id) + "]"
	}
	text, styles := head, []string(nil)
	if req.Subject != "" {
		text += "\n\n"
		styles = []string{fmt.Sprintf("%d:%d:MONOSPACE", utf16Len(text), utf16Len(req.Subject))}
		text += req.Subject
	}
	if len(req.Reasons) > 0 {
		text += "\n"
		for _, r := range req.Reasons {
			text += "\n• " + r
		}
	}
	always := false
	for _, c := range choices {
		always = always || c == "always"
	}
	if always {
		text += "\n\nAnswer with /approve, /approve always or /deny."
	} else {
		text += "\n\nAnswer with /approve or /deny."
	}
	return text, styles
}

// questionText is the chat's message for a question: its place among the
// call's questions when there are several, its header, the question, and the
// numbered options with what each means.
func questionText(q tools.Question, prefix string) string {
	text := "❓ " + prefix
	if q.Of > 1 {
		text += fmt.Sprintf("(%d of %d) ", q.Number, q.Of)
	}
	if q.Header != "" {
		text += q.Header + ": "
	}
	text += q.Text
	if len(q.Choices) == 0 {
		return text
	}
	text += "\n"
	for i, c := range q.Choices {
		text += "\n  " + strconv.Itoa(i+1) + ". " + c
		if i < len(q.Descriptions) && q.Descriptions[i] != "" {
			text += " — " + q.Descriptions[i]
		}
	}
	if q.MultiSelect {
		return text + "\n\nAnswer with one or more numbers (such as 1, 3), the texts of options, or something else of your own."
	}
	return text + "\n\nAnswer with a number, the text of an option, or something else of your own."
}

// chatAnswers reads a chat message as the answer to a question with these
// options: an option's number, its text in any case, or for a question that
// takes several, a list of those (1, 3 or 1 and 3); anything else is the
// answer in the user's own words.
func chatAnswers(text string, choices []string, multi bool) []string {
	answer := strings.TrimSpace(text)
	pick := func(tok string) (string, bool) {
		tok = strings.TrimSpace(tok)
		if n, err := strconv.Atoi(tok); err == nil && n >= 1 && n <= len(choices) {
			return choices[n-1], true
		}
		for _, c := range choices {
			if strings.EqualFold(c, tok) {
				return c, true
			}
		}
		return "", false
	}
	if c, ok := pick(answer); ok {
		return []string{c}
	}
	if multi {
		toks := strings.FieldsFunc(strings.ReplaceAll(answer, " and ", ","), func(r rune) bool { return r == ',' || r == ';' })
		if len(toks) == 1 {
			toks = strings.Fields(answer)
		}
		var picked []string
		for _, t := range toks {
			c, ok := pick(t)
			if !ok {
				return []string{answer}
			}
			if !slices.Contains(picked, c) {
				picked = append(picked, c)
			}
		}
		if len(picked) > 0 {
			return picked
		}
	}
	return []string{answer}
}

// ---- chat sessions (the server's side) ----

// notesDir is fiona's notes folder: the chat's directory, and with the
// shared folders the only place its file tools reach. Recall indexes it in
// the gateway scope.
func (s *Server) notesDir() string { return filepath.Join(s.opt.Home, "notes", "gateway") }

// sharedFolders is [gateway] shared_folders: folders a chat's file tools, and
// a Signal-bound cron job's, read and write beside the notes folder.
func (s *Server) sharedFolders() []string {
	dirs, warns := s.cfg.SharedFolders()
	for _, w := range warns {
		log.Printf("signal: %s", w)
	}
	return dirs
}

// chatRunner makes r a chat session's runner: gateway scope, the chat
// toolset, file tools confined to the notes folder, fiona's identity, recall
// and session_search as the chat's own, and the default model as the fallback
// when the chat's own route is down.
func (s *Server) chatRunner(r *agent.Runner, stamp string, l *live) {
	r.Scope, r.Chat, r.MemoryScope = "gateway", stamp, "gateway"
	r.Policy.Confine = s.notesDir()
	r.Policy.WriteAlso = s.sharedFolders()
	r.Policy.ReadAlso = []string{filepath.Join(s.opt.Home, "cache", "signal")}
	r.Cron = s.cronHost(stamp)
	if chat := s.cfg.ChatModel(); chat != "" && chat != s.cfg.Model.Default && r.Model == chat {
		if ep, err := s.cfg.Endpoint(""); err == nil {
			r.Fallback = &agent.Fallback{Client: r.Client, Model: ep.Model, Effort: ep.ReasoningEffort}
		}
	}
	r.ModelNote = func() string { return s.lastServed(l.id) }
	r.ListNote = func() string { return s.modelsNote(stamp) }
	r.Default = s.defaultRoute(s.cfg.ChatModel())
	deadPin := r.OnDeadPin
	r.OnDeadPin = func(old string, def agent.Fallback) {
		deadPin(old, def)
		if s.chats != nil {
			s.chats.state(stamp).say(deadPinText(old, def.Model))
		}
	}
	r.Tools = s.regChat
	r.AsyncDelivery = false
	r.Relay = func(ctx context.Context, args json.RawMessage) string {
		return s.relay(ctx, stamp, l.answeringNow(), args)
	}
	if s.chats != nil {
		r.SendFile = func(ctx context.Context, text, name, mime string, data []byte) error {
			return s.chats.state(stamp).sendFile(ctx, text, name, mime, data)
		}
	}
	if !s.cfg.Gateway.SingleUser {
		r.WallChat = stamp
	}
	r.Prompt = func(ctx context.Context, ss store.Session) (string, error) {
		var hours *[2]int
		start, end, ok, warn := s.cfg.AgentHours()
		if ok {
			hours = &[2]int{start, end}
		}
		if warn != "" {
			log.Printf("signal: %s", warn)
		}
		res, err := prompt.Build(prompt.Options{
			Home: s.opt.Home, Cwd: ss.Cwd, Scope: "gateway", Memory: true, Signal: true,
			Identity: prompt.FionaIdentity(strings.TrimSpace(s.cfg.Daemon.Instance), hours, s.chatGroup(ctx, stamp), s.sharedFolders()),
			Now:      time.Now().In(prompt.LocalZone()), RulesCharLimit: s.cfg.Memory.RulesCharLimit,
		})
		for _, w := range res.Warnings {
			log.Printf("signal: prompt: %s", w)
		}
		return res.Text, err
	}
	if s.idx != nil {
		r.Recall = func(ctx context.Context, text string) string { return s.idx.Recall(ctx, "gateway", text) }
		r.SearchMessages = s.searchMessages("gateway")
		r.Rerank = s.reranker()
	}
	r.Check = s.gatewayCheck(stamp)
}

// gatewayCheck is the end-of-turn checker of the chat stamp (nil when
// [checker] is not configured). It reviews only replies served by one of its
// models; a checker that cannot answer lets the reply stand and logs why.
func (s *Server) gatewayCheck(stamp string) func(ctx context.Context, model string, in check.Input, attempt int) string {
	if s.chk == nil {
		return nil
	}
	return func(ctx context.Context, model string, in check.Input, attempt int) string {
		if !s.chk.Config().Applies(model) {
			return ""
		}
		in.Chat, in.Model = stamp, model
		note, flags, err := s.chk.Review(ctx, in, attempt)
		switch {
		case err != nil:
			log.Printf("check: %v; the reply stands", err)
		case note != "":
			log.Printf("check: %s's reply sent back (attempt %d): %s", model, attempt+1, strings.Join(flags, ", "))
		case len(flags) > 0:
			log.Printf("check: %s's reply would have been sent back (log_only): %s", model, strings.Join(flags, ", "))
		}
		return note
	}
}

// createChat makes a chat's session. It keeps the model and effort of prev,
// the session a daily reset replaces (zero for none): /model pins the chat,
// not the day's conversation.
func (s *Server) createChat(ctx context.Context, stamp string, prev store.Session) (string, error) {
	ep, err := s.cfg.Endpoint(s.cfg.ChatModel())
	if err != nil {
		return "", err
	}
	mode := s.cfg.PermissionMode()
	r := s.runner(&live{}, ep, mode, "signal", nil)
	s.chatRunner(r, stamp, &live{})
	cwd := s.notesDir()
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		return "", err
	}
	sess, err := r.NewSession(ctx, "chat", cwd)
	if err != nil {
		return "", err
	}
	defer sess.Close()
	// Model "" follows the instance's chat model.
	if err := s.st.UpdateSessionSettings(ctx, sess.ID(), prev.Model, prev.ReasoningEffort, string(mode)); err != nil {
		return "", err
	}
	return sess.ID(), nil
}

// chatLive returns the chat's current session, loaded, making one if the chat
// has none or its day is over (chatDayOver). The caller holds cs.sessMu.
func (s *Server) chatLive(ctx context.Context, cs *chatState) (*live, error) {
	id, err := s.st.ChatSession(ctx, cs.stamp)
	var prev store.Session
	if err == nil && s.chatDayOver(ctx, id, time.Now()) {
		prev, _ = s.st.Session(ctx, id)
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		if id, err = s.createChat(ctx, cs.stamp, prev); err == nil {
			err = s.st.SetChatSession(ctx, cs.stamp, id)
		}
	}
	if err != nil {
		return nil, err
	}
	return s.load(ctx, id)
}

// chatDayOver says whether a chat's session id gives way to a new one: the
// daily reset is on, no turn is running in it, and nothing has happened in it
// since the reset hour last came round, so a conversation that runs past
// midnight carries on until it goes quiet over the reset hour.
func (s *Server) chatDayOver(ctx context.Context, id string, now time.Time) bool {
	hour, on, warn := s.cfg.ChatResetHour()
	if warn != "" {
		log.Printf("signal: %s", warn)
	}
	if !on {
		return false
	}
	if l := s.loaded(id); l != nil && l.chatRunning() {
		return false
	}
	sum, err := s.st.SessionSummary(ctx, id)
	if err != nil {
		return false
	}
	return sum.Updated.Before(lastReset(now.In(prompt.LocalZone()), hour))
}

// lastReset is the latest time at or before now that the clock in now's zone
// read hour:00.
func lastReset(now time.Time, hour int) time.Time {
	t := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
	if t.After(now) {
		t = time.Date(now.Year(), now.Month(), now.Day()-1, hour, 0, 0, 0, now.Location())
	}
	return t
}

// socketSession is a session as the socket may see it: a chat's (gateway
// scope or stamped) reads as not found, whatever the method.
func (s *Server) socketSession(id string) (store.Session, *rpcError) {
	rec, err := s.st.Session(s.base, id)
	if err != nil {
		return rec, notFound(err, id)
	}
	if store.Readable("common", rec) {
		return rec, nil
	}
	return rec, notFound(store.ErrNotFound, id)
}

// ---- inbound ----

// handle is one event from signal-cli.
func (h *chatHub) handle(data []byte) {
	in, ok := h.in.Accept(data)
	if !ok {
		return
	}
	cs := h.state(in.Chat)
	if in.Unmentioned && cs.getMode() != modeAgents {
		// Fiona mode: a group message that did not mention the account is read
		// into the chat's session when read_unmentioned says so, else dropped.
		// Agents mode needs no mention, so it falls through as a message.
		if h.cfg.ReadUnmentioned {
			cs.work.push(func() { h.read(cs, in) })
		}
		return
	}
	if name, args, ok := parseCommand(in.Text); ok {
		ts := in.Timestamp
		if name == "chat" {
			// /chat <message>: a one-off to fiona, as if this were a regular
			// chat message, without changing the chat's mode. It follows the
			// mention rule like any fiona message: in agents mode an
			// unmentioned /chat is read or dropped, never answered.
			if in.Unmentioned {
				if h.cfg.ReadUnmentioned {
					sub := in
					sub.Text = args
					cs.work.push(func() { h.read(cs, sub) })
				}
				return
			}
			cs.cmds.push(func() { h.chatOneOff(cs, in, args) })
			return
		}
		if name == "sendnow" {
			text, who := fromSender(in, args), senders(in)
			cs.cmds.push(func() {
				if cs.getMode() == modeAgents {
					h.agentSendNow(cs, text, ts, who)
					return
				}
				h.sendnow(cs, text, ts, who)
			})
			return
		}
		if name == "image" {
			atts := in.Attachments
			cs.cmds.push(func() { h.image(cs, args, ts, atts) })
			return
		}
		cs.cmds.push(func() { h.command(cs, name, args, ts) })
		return
	}
	cs.work.push(func() { h.message(cs, in) })
}

// chatOneOff is /chat <message>: one message to fiona through the regular
// chat path, leaving the chat's mode alone. Its sender, quote and attachments
// ride it as they would any chat message.
func (h *chatHub) chatOneOff(cs *chatState, in signal.Inbound, args string) {
	sub := in
	sub.Text = args
	text, images := h.userText(sub)
	if strings.TrimSpace(text) == "" {
		cs.say("Usage: /chat <message>")
		return
	}
	var sentAt time.Time
	if in.Timestamp > 0 {
		sentAt = time.UnixMilli(in.Timestamp).In(prompt.LocalZone())
	}
	h.warnDown(cs, h.chatSessionModel(cs))
	h.deliver(cs, text, images, false, sentAt, senders(in))
}

// parseCommand reads a control command: a first word that is "/" and
// letters. "/etc/hosts looks wrong" is a message.
func parseCommand(text string) (name, args string, ok bool) {
	t := strings.TrimSpace(text)
	end := strings.IndexFunc(t, unicode.IsSpace)
	if end < 0 {
		end = len(t)
	}
	word := t[:end]
	if !commandWord.MatchString(word) {
		return "", "", false
	}
	return strings.ToLower(word[1:]), strings.TrimSpace(t[end:]), true
}

var commandWord = regexp.MustCompile(`^/[A-Za-z]+$`)

// message handles an ordinary message: it answers a waiting approval or
// question, or becomes a turn (or a queued turn); in agents mode it goes to
// the agent bound to the chat instead of fiona.
func (h *chatHub) message(cs *chatState, in signal.Inbound) {
	if len(in.Attachments) == 0 && h.answerWaiting(cs, in.Text) {
		return
	}
	text, images := h.userText(in)
	if strings.TrimSpace(text) == "" {
		return
	}
	var sentAt time.Time
	if in.Timestamp > 0 {
		sentAt = time.UnixMilli(in.Timestamp).In(prompt.LocalZone())
	}
	if cs.getMode() == modeAgents {
		h.sendBoundAgent(cs, text, images, sentAt, senders(in), false)
		return
	}
	// A chat has no picker: its model being down is told as a chat message,
	// at most once per outage.
	h.warnDown(cs, h.chatSessionModel(cs))
	h.deliver(cs, text, images, false, sentAt, senders(in))
}

// read keeps a group message that did not mention the account
// (Inbound.Unmentioned) in the chat's session, as the message it would have
// been, with no turn and nothing said to the chat: it answers no approval and
// runs no command. The first one of a chat makes its session. A failure is
// only logged, since nobody asked for anything.
func (h *chatHub) read(cs *chatState, in signal.Inbound) {
	text, images := h.userText(in)
	if strings.TrimSpace(text) == "" {
		return
	}
	var sentAt time.Time
	if in.Timestamp > 0 {
		sentAt = time.UnixMilli(in.Timestamp).In(prompt.LocalZone())
	}
	s := h.srv
	cs.sessMu.Lock()
	defer cs.sessMu.Unlock()
	for range 3 {
		l, err := s.chatLive(s.base, cs)
		if err == nil {
			err = l.readAt(text, sentAt, images)
			if errors.Is(err, errUnloaded) {
				continue // a finishing turn closed it first
			}
			if err == nil {
				s.maybeUnload(l)
				h.prefillLater(cs)
				return
			}
		}
		if s.base.Err() == nil {
			log.Printf("signal: reading a message in %s: %v", cs.stamp, err)
		}
		return
	}
	log.Printf("signal: reading a message in %s: the session kept unloading", cs.stamp)
}

// prefillTimeout bounds a prefill-only request; a cold prefill of a full
// window takes well under it.
const prefillTimeout = 5 * time.Minute

// prefillLater has the chat's prompt prefilled once the chat stays quiet for
// config.PrefillAfter: each read message starts the wait over.
func (h *chatHub) prefillLater(cs *chatState) {
	d := h.srv.cfg.PrefillAfter()
	if d <= 0 {
		return
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.prefill != nil {
		cs.prefill.Stop()
	}
	cs.prefill = time.AfterFunc(d, func() { cs.work.push(func() { h.prefillNow(cs) }) })
}

// prefillNow sends the request the chat's next turn would start with as a
// prefill-only request (provider.Prefill), so the server has the read messages
// prefilled before someone mentions the account. Only on the model that last
// answered the chat, when it takes such requests (config.TakesPrefill), and
// only while the session is idle and ends on read rows; a chat whose day is
// over is left alone, since its next message opens a new session. The
// request runs on its own, so a message that comes meanwhile is not held up
// (the server gives a prefill's slot to a real request), and a newer prefill
// of the chat cancels it.
func (h *chatHub) prefillNow(cs *chatState) {
	s := h.srv
	cs.sessMu.Lock()
	id, err := s.st.ChatSession(s.base, cs.stamp)
	if err != nil || s.chatDayOver(s.base, id, time.Now()) {
		cs.sessMu.Unlock()
		return
	}
	model := s.lastServed(id)
	if model == "" || !s.cfg.TakesPrefill(model) {
		cs.sessMu.Unlock()
		return
	}
	ep, err := s.cfg.Endpoint(model)
	if err != nil {
		cs.sessMu.Unlock()
		log.Printf("signal: prefilling %s: %v", cs.stamp, err)
		return
	}
	l, err := s.load(s.base, id)
	if err != nil {
		cs.sessMu.Unlock()
		log.Printf("signal: prefilling %s: %v", cs.stamp, err)
		return
	}
	req, ok, err := l.prefillRequest(ep.Model)
	cs.sessMu.Unlock()
	s.maybeUnload(l)
	if err != nil {
		log.Printf("signal: prefilling %s: %v", cs.stamp, err)
	}
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(s.base, prefillTimeout)
	cs.mu.Lock()
	if cs.prefillStop != nil {
		cs.prefillStop()
	}
	cs.prefillStop = cancel
	cs.mu.Unlock()
	s.turns.Add(1)
	go func() {
		defer s.turns.Done()
		defer cancel()
		began := time.Now()
		got, err := provider.New(ep.BaseURL, ep.APIKey).Prefill(ctx, req)
		switch {
		case err != nil && ctx.Err() == nil:
			log.Printf("signal: prefilling %s on %s: %v", cs.stamp, model, err)
		case err == nil:
			log.Printf("signal: prefilled %s on %s in %s: %d prompt tokens, %d cached (%d restored), %d held, complete %v",
				cs.stamp, model, time.Since(began).Round(time.Millisecond), got.PromptTokens, got.CachedTokens,
				got.RestoredTokens, got.Positions, got.Complete)
		}
	}()
}

// chatSessionModel is the model the chat follows: the instance's chat model,
// unless /model pinned one.
func (h *chatHub) chatSessionModel(cs *chatState) string {
	model := h.srv.chatModel()
	if lid, err := h.srv.st.ChatSession(h.srv.base, cs.stamp); err == nil {
		if rec, err := h.srv.st.Session(h.srv.base, lid); err == nil && rec.Model != "" {
			model = rec.Model
		}
	}
	return model
}

// deliver gives text to the chat's session: a turn if it is idle, else queued
// (or, with now, steered in). The first message of a chat makes its session.
// images ride the message: image parts on its turn; who are the people it is
// from (senders).
func (h *chatHub) deliver(cs *chatState, text string, images []store.Image, now bool, sentAt time.Time, who []string) (ok bool) {
	s := h.srv
	cs.sessMu.Lock()
	defer cs.sessMu.Unlock()
	mode := "queue"
	if now {
		mode = "now"
	}
	for range 3 {
		l, err := s.chatLive(s.base, cs)
		if err == nil {
			var queued string
			_, queued, _, err = l.sendAt(text, mode, sentAt, images, who)
			if errors.Is(err, errUnloaded) {
				continue // a finishing turn closed it first
			}
			if err == nil {
				if queued != "" {
					h.ack(cs)
				}
				return true
			}
		}
		if s.base.Err() == nil {
			cs.say("That did not work: " + err.Error())
		}
		return false
	}
	cs.say("That did not work: the session kept unloading")
	return false
}

// ack tells the chat its message is queued, at most once per ackEvery.
func (h *chatHub) ack(cs *chatState) {
	cs.mu.Lock()
	due := time.Since(cs.ackAt) >= ackEvery
	if due {
		cs.ackAt = time.Now()
	}
	cs.mu.Unlock()
	if due {
		cs.say(queuedAck)
	}
}

// fromSender starts text with its sender's name (senderName) when in's chat is
// a group session every member shares, so fiona can tell who wrote what.
// Elsewhere the text is unchanged.
func fromSender(in signal.Inbound, text string) string {
	name := senderName(in)
	if text == "" || name == "" {
		return text
	}
	return name + ": " + text
}

// senderName is the name in's sender goes by in a group session every member
// shares: Signal's contact or profile name, on one line and at most
// senderNameMax runes, else the number or UUID. It is "" in any other chat.
func senderName(in signal.Inbound) string {
	if !signal.SharedGroupChat(in.Chat) {
		return ""
	}
	name := strings.Join(strings.Fields(in.SenderName), " ")
	if r := []rune(name); len(r) > senderNameMax {
		name = string(r[:senderNameMax])
	}
	if name == "" {
		name = in.Sender
	}
	return name
}

// senderNameMax caps a sender's name in fromSender's label.
const senderNameMax = 40

// senders is the people in is from, for the turn it becomes (replyCue): its
// sender's name in a group session every member shares, else nobody.
func senders(in signal.Inbound) []string {
	if name := senderName(in); name != "" {
		return []string{name}
	}
	return nil
}

// addNames returns names followed by each of more it does not hold yet, in a
// new slice: everyone once, in the order they first wrote.
func addNames(names []string, more ...string) []string {
	out := slices.Clone(names)
	for _, n := range more {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// replyCue is the line that ends the model-facing text of a turn answering
// who, "[Reply to Alice and Bob.]", or "" for nobody. A small model loses
// track of the sender named at the start of a long turn text; the end is
// where it looks.
func replyCue(who []string) string {
	if len(who) == 0 {
		return ""
	}
	return "[Reply to " + people(who) + ".]"
}

// people names who as a sentence does: "A", "A and B", "A, B and C".
func people(who []string) string {
	if len(who) < 2 {
		return strings.Join(who, "")
	}
	return strings.Join(who[:len(who)-1], ", ") + " and " + who[len(who)-1]
}

// userText is the text the model sees: the sender in a shared group (see
// fromSender), the quote the message replies to, the message, and a line for
// each attachment saved to disk. Image attachments also come back as image
// references, to attach to the turn natively.
func (h *chatHub) userText(in signal.Inbound) (string, []store.Image) {
	text := strings.TrimSpace(in.Text)
	if q := in.Quote; q != nil && strings.TrimSpace(q.Text) != "" {
		quoted := q.Text
		if r := []rune(quoted); len(r) > quoteMax {
			quoted = string(r[:quoteMax])
		}
		lead := "[In reply to the message: \"" + quoted + "\"]"
		if q.Own {
			lead = "[In reply to your earlier message: \"" + quoted + "\"]"
		}
		text = strings.TrimSpace(lead + "\n\n" + text)
	}
	lines := []string{}
	if text != "" {
		lines = append(lines, text)
	}
	var images []store.Image
	for _, a := range in.Attachments {
		path, name, err := h.saveAttachment(in.Timestamp, a)
		if err != nil {
			log.Printf("signal: attachment %s: %v", a.ID, err)
			continue
		}
		if a.Filename != "" {
			name = a.Filename
		}
		kind := a.ContentType
		if kind == "" {
			kind = "unknown type"
		}
		// An image is attached to the turn itself, straight to the
		// model's vision encoder; the file stays on disk with it.
		if img, ok := h.imageAttachment(path, name); ok {
			images = append(images, img)
			lines = append(lines, fmt.Sprintf("[Attachment from the user: %s (%s), attached to this message and stored at %s]", name, kind, path))
			continue
		}
		lines = append(lines, fmt.Sprintf("[Attachment from the user: %s (%s), stored at %s]", name, kind, path))
	}
	return fromSender(in, strings.Join(lines, "\n")), images
}

// imageAttachment turns an image attachment into a media reference, reading
// the copy saved to disk: the bytes by their magic bytes, made into a form
// message parts take. The second return is false for anything that is not an
// image the model can take.
func (h *chatHub) imageAttachment(path, name string) (store.Image, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Printf("signal: image attachment: %v", err)
		return store.Image{}, false
	}
	mime := tools.SniffImage(data)
	if mime == "" {
		return store.Image{}, false
	}
	out, outMime, note, err := tools.PrepareImage(data, mime)
	if err != nil {
		log.Printf("signal: image attachment %s: %v", name, err)
		return store.Image{}, false
	}
	if note != "" {
		log.Printf("signal: image attachment %s: %s", name, note)
	}
	img, err := h.srv.st.PutMedia(h.srv.base, outMime, name, out)
	if err != nil {
		log.Printf("signal: image attachment %s: %v", name, err)
		return store.Image{}, false
	}
	return img, true
}

var extByType = map[string]string{
	"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp",
	"application/pdf": ".pdf", "audio/ogg": ".ogg", "audio/aac": ".aac", "audio/mpeg": ".mp3",
	"video/mp4": ".mp4", "text/plain": ".txt",
}

// saveAttachment fetches an attachment into <home>/cache/signal and returns
// its path and its file name there (without the timestamp).
func (h *chatHub) saveAttachment(ts int64, a signal.Attachment) (path, name string, err error) {
	data, err := h.cl.Attachment(h.srv.base, a.ID)
	if err != nil {
		return "", "", err
	}
	name = safeName(filepath.Base(a.Filename))
	if name == "" {
		ext := extByType[a.ContentType]
		if exts, _ := mime.ExtensionsByType(a.ContentType); ext == "" && len(exts) > 0 {
			ext = exts[0]
		}
		name = safeName(a.ID) + ext
	}
	dir := filepath.Join(h.srv.opt.Home, "cache", "signal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	for n := 1; ; n++ {
		file := strconv.FormatInt(ts, 10) + "_" + name
		if n > 1 {
			file = strconv.FormatInt(ts, 10) + "_" + strconv.Itoa(n) + "_" + name
		}
		path = filepath.Join(dir, file)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		_, werr := f.Write(data)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		return path, name, werr
	}
}

// safeName keeps a file name to letters, digits and . _ - so it cannot leave
// the cache directory or confuse a shell.
func safeName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, s)
	return strings.Trim(s, ".")
}

// ---- approvals and questions answered in the chat ----

var (
	yesWords = map[string]bool{"yes": true, "y": true, "ok": true, "okay": true, "approve": true, "confirm": true, "👍": true}
	noWords  = map[string]bool{"no": true, "n": true, "deny": true, "reject": true, "cancel": true, "👎": true}
)

// plainAnswer lowers a message for matching: no case, no trailing ! or ., no
// emoji skin tone or variation selector.
func plainAnswer(text string) string {
	t := strings.Map(func(r rune) rune {
		if r == 0xFE0F || (r >= 0x1F3FB && r <= 0x1F3FF) {
			return -1
		}
		return r
	}, strings.ToLower(strings.TrimSpace(text)))
	return strings.TrimRight(t, "!. ")
}

// answerWaiting treats text as the answer to what waits on the chat: a
// message of only yes/no words answers the oldest approval, and any message
// answers the oldest question. It reports whether text was used up.
func (h *chatHub) answerWaiting(cs *chatState, text string) bool {
	cs.mu.Lock()
	hasApproval := len(approvals(cs.pending)) > 0
	var q *pendingReq
	for i := range cs.pending {
		if cs.pending[i].question {
			q = &cs.pending[i]
			break
		}
	}
	var question pendingReq
	if q != nil {
		question = *q
	}
	cs.mu.Unlock()

	if hasApproval {
		switch t := plainAnswer(text); {
		case yesWords[t]:
			cs.say(h.resolveApproval(cs, "", true, false, ""))
			return true
		case t == "always":
			cs.say(h.resolveApproval(cs, "", true, true, ""))
			return true
		case noWords[t]:
			cs.say(h.resolveApproval(cs, "", false, false, ""))
			return true
		}
	}
	if q == nil {
		return false
	}
	if e := question.l.answerQuestion(question.id, chatAnswers(text, question.choices, question.multi)); e != nil {
		return false // already resolved: the message is an ordinary one
	}
	return true
}

// resolveApproval answers the waiting approval named by the id prefix idTok
// (the oldest when ""), and returns what to tell the chat.
func (h *chatHub) resolveApproval(cs *chatState, idTok string, approve, always bool, reason string) string {
	cs.mu.Lock()
	list := approvals(cs.pending)
	cs.mu.Unlock()
	if len(list) == 0 {
		return noApproval
	}
	target := list[0]
	if idTok != "" {
		var found []pendingReq
		if len(idTok) >= 4 {
			for _, p := range list {
				if strings.HasPrefix(shortID(p.id), strings.ToLower(idTok)) {
					found = append(found, p)
				}
			}
		}
		if len(found) != 1 {
			return "Exactly one pending approval should match " + idTok + ", and none or several do."
		}
		target = found[0]
	}
	choice, reply := "deny", "Denied."
	if approve {
		choice, reply = "once", "Approved."
		for _, c := range target.choices {
			if always && c == "always" {
				choice, reply = "always", "Approved. This choice will be remembered."
			}
		}
	}
	if e := target.l.answerApprovalWith(target.id, choice, reason); e != nil {
		return noApproval
	}
	return reply
}

// ---- control commands ----

// current is the chat's current session, if it is loaded (an unloaded one is
// idle), and its id ("" for none).
func (h *chatHub) current(cs *chatState) (*live, string) {
	id, err := h.srv.st.ChatSession(h.srv.base, cs.stamp)
	if err != nil {
		return nil, ""
	}
	return h.srv.loaded(id), id
}

func (h *chatHub) command(cs *chatState, name, args string, ts int64) {
	agents := cs.getMode() == modeAgents
	switch name {
	case "fiona":
		h.setMode(cs, modeFiona)
		cs.say("Fiona here.")
	case "agents":
		h.agentsCommand(cs, args)
	case "web":
		h.webCommand(cs)
	case "stop":
		if agents {
			h.agentStop(cs)
			return
		}
		if l, _ := h.current(cs); l != nil && l.stopChat() {
			cs.say("Stopped. The session is still here if you want to carry on.")
		} else {
			cs.say(nothingToStop)
		}
	case "new":
		if agents {
			cs.say("In agent mode /new does not apply: /agents new <directory> starts an agent; /fiona goes back to fiona.")
			return
		}
		cs.sessMu.Lock()
		l, _ := h.current(cs)
		err := h.srv.st.SetChatSession(h.srv.base, cs.stamp, "")
		cs.sessMu.Unlock()
		if err != nil {
			cs.say("That did not work: " + err.Error())
			return
		}
		if l != nil {
			l.stopChat()
		}
		cs.say("Fresh session started.")
	case "sendall":
		if agents {
			h.agentSendAll(cs)
			return
		}
		h.sendall(cs)
	case "model":
		if agents {
			cs.say(h.agentModelCommand(cs, args))
			return
		}
		cs.say(h.modelCommand(cs, args))
	case "status":
		if agents {
			h.agentStatusCmd(cs, "")
			return
		}
		cs.say(h.status(cs))
	case "approve":
		always, idTok := false, ""
		for _, t := range strings.Fields(args) {
			if strings.EqualFold(t, "always") {
				always = true
			} else if idTok == "" {
				idTok = t
			}
		}
		cs.say(h.resolveApproval(cs, idTok, true, always, ""))
	case "deny":
		idTok, reason := "", args
		if first, rest, _ := strings.Cut(args, " "); len(first) >= 4 && h.namesApproval(cs, first) {
			idTok, reason = first, strings.TrimSpace(rest)
		}
		cs.say(h.resolveApproval(cs, idTok, false, false, reason))
	default:
		cs.say("/" + name + " is not a command here. Available: " + commandsHelp + ".")
	}
}

// image is /image [WIDTHxHEIGHT] prompt: the prompt goes to the images
// endpoint exactly as typed and the picture comes back as an attachment;
// pictures sent with the command (atts, from the message stamped ts) are the
// ones to change. No model reads it and nothing enters the chat's session,
// so what comes back, or the refusal, is the image server's alone. It runs
// on the chat's pics queue: a picture takes seconds, and /stop must not wait
// for one.
func (h *chatHub) image(cs *chatState, args string, ts int64, atts []signal.Attachment) {
	g := h.srv.img
	if g == nil {
		cs.say(noImages)
		return
	}
	size, prompt := "", strings.TrimSpace(args)
	first, rest := prompt, ""
	if i := strings.IndexFunc(prompt, unicode.IsSpace); i >= 0 {
		first, rest = prompt[:i], strings.TrimSpace(prompt[i:])
	}
	if sizeWord(first) {
		size, prompt = first, rest
	}
	if prompt == "" {
		cs.say(imageUsage)
		return
	}
	cs.pics.push(func() {
		var inputs [][]byte
		for _, a := range atts {
			path, name, err := h.saveAttachment(ts, a)
			if a.Filename != "" {
				name = a.Filename
			}
			var data []byte
			if err == nil {
				data, err = os.ReadFile(path)
			}
			if err != nil {
				cs.say("No picture: the attachment " + name + " could not be fetched: " + err.Error())
				return
			}
			if mime := tools.SniffImage(data); mime == "" || mime == "image/svg+xml" {
				cs.say("No picture: " + name + " is not a picture to change.")
				return
			}
			inputs = append(inputs, data)
		}
		_, sess := h.current(cs)
		pics, err := g.Generate(h.srv.base, sess, tools.ImageRequest{Prompt: prompt, Size: size, N: 1, Inputs: inputs})
		if err != nil {
			cs.say("No picture: " + err.Error())
			return
		}
		for _, p := range pics {
			if err := cs.sendFile(h.srv.base, "", filepath.Base(p.Path), "image/png", p.PNG); err != nil {
				cs.say("The picture was made but could not be sent: " + err.Error())
				return
			}
		}
	})
}

// sizeWord says whether w is a WIDTHxHEIGHT word, such as 1536x1024: the
// first word of /image's arguments is its size only then. Whether the size
// is allowed is Generate's to say.
func sizeWord(w string) bool {
	ws, hs, ok := strings.Cut(strings.ToLower(w), "x")
	if !ok || ws == "" || hs == "" {
		return false
	}
	for _, r := range ws + hs {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// namesApproval says whether tok is the id prefix of a waiting approval.
func (h *chatHub) namesApproval(cs *chatState, tok string) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for _, p := range approvals(cs.pending) {
		if strings.HasPrefix(shortID(p.id), strings.ToLower(tok)) {
			return true
		}
	}
	return false
}

// sendnow is /sendnow: text from who (senders) steered into the running turn,
// or with no text the oldest queued message.
func (h *chatHub) sendnow(cs *chatState, text string, ts int64, who []string) {
	l, _ := h.current(cs)
	running := l != nil && l.chatRunning()
	var sentAt time.Time
	if ts > 0 {
		sentAt = time.UnixMilli(ts).In(prompt.LocalZone())
	}
	switch {
	case text != "" && !running:
		h.deliver(cs, text, nil, false, sentAt, who)
	case text != "":
		if h.deliver(cs, text, nil, true, sentAt, who) {
			cs.say("Your queued message was added to the turn in progress.")
		}
	case !running:
		cs.say("No turn is in progress.")
	default:
		started, steered, err := l.steerQueue(false)
		switch {
		case err != nil:
			cs.say("That did not work: " + err.Error())
		case !started && !steered:
			cs.say("No messages are queued.")
		default:
			reply := "Added the oldest queued message to the turn in progress."
			if items, err := h.srv.st.QueueItems(h.srv.base, l.id); err == nil && len(items) > 0 {
				reply += " (" + strconv.Itoa(len(items)) + " still queued)"
			}
			cs.say(reply)
		}
	}
}

func (h *chatHub) sendall(cs *chatState) {
	l, _ := h.current(cs)
	if l == nil || !l.chatRunning() {
		cs.say("No turn is in progress.")
		return
	}
	items, _ := h.srv.st.QueueItems(h.srv.base, l.id)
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

// status is /status: the session, model, context use, state, queue and
// approvals.
func (h *chatHub) status(cs *chatState) string {
	s := h.srv
	cs.mu.Lock()
	waiting := len(approvals(cs.pending))
	cs.mu.Unlock()
	id, err := s.st.ChatSession(s.base, cs.stamp)
	model := s.cfg.ChatModel()
	if model == "" {
		model = s.cfg.Model.Default
	}
	lines := []string{}
	state, queued, tokens, window, served := "idle", 0, 0, 0, ""
	if err != nil {
		lines = append(lines, "Session: none yet (your next message opens one)")
	} else {
		rec, err := s.st.Session(s.base, id)
		if err != nil {
			return "That did not work: " + err.Error()
		}
		model, tokens = rec.Model, rec.ContextTokens
		title := rec.Title
		if title == "" {
			title = "untitled"
		}
		lines = append(lines, "Session: "+id+" ("+title+")")
		if l := s.loaded(id); l != nil {
			l.mu.Lock()
			if l.running {
				state = "running"
			}
			model, tokens, window, served = l.model, l.ctxTokens, l.sess.ContextLength(), l.sess.ServedModel()
			l.mu.Unlock()
		} else if ep, err := s.cfg.Endpoint(rec.Model); err == nil {
			window = s.contextLength(ep, id)
		}
		if items, err := s.st.QueueItems(s.base, id); err == nil {
			queued = len(items)
		}
	}
	m := "Model: " + model
	if served != "" && served != model {
		m += " (served: " + served + ")"
	}
	lines = append(lines, m)
	if err == nil {
		ctx := strconv.Itoa(tokens) + " tokens"
		if window > 0 {
			ctx = fmt.Sprintf("%d of %d tokens (%d%%)", tokens, window, tokens*100/window)
		}
		lines = append(lines, "Context: "+ctx)
	}
	lines = append(lines, "State: "+state, "Queued: "+strconv.Itoa(queued), "Approvals waiting: "+strconv.Itoa(waiting))
	return strings.Join(lines, "\n")
}

// ---- live methods for chats ----

// answeringNow is a copy of who the running turn answers (live.answering).
func (l *live) answeringNow() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.answering)
}

// chatRunning reports whether a turn is running.
func (l *live) chatRunning() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.running
}

// stopChat is /stop: it drops the queue and interrupts the turn, and reports
// whether a turn was running that was not already being stopped.
func (l *live) stopChat() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	active := l.running && l.stop == stopNone
	if err := l.srv.st.QueueClear(context.Background(), l.id); err == nil {
		l.emitQueue()
	}
	l.interruptLocked()
	return active
}

// chatGroup is fiona's view of a shared group chat (nil for any other chat):
// its members as Signal names them on this account, the account itself (the
// one fiona writes from) first, as "you", then the rest by name. They are read
// when a session's prompt is built, so the prompt stays the same for the
// session; a failed read leaves them out and is logged.
func (s *Server) chatGroup(ctx context.Context, stamp string) *prompt.Group {
	if !signal.SharedGroupChat(stamp) {
		return nil
	}
	g := &prompt.Group{}
	if s.chats == nil {
		return g
	}
	ctx, cancel := context.WithTimeout(ctx, groupLookupTimeout)
	defer cancel()
	members, err := s.chats.cl.GroupMembers(ctx, strings.TrimPrefix(stamp, "signal:group:"))
	if err != nil {
		log.Printf("signal: the members of %s: %v", stamp, err)
		return g
	}
	slices.SortStableFunc(members, func(a, b signal.Member) int {
		if a.Own != b.Own {
			if a.Own {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	for _, m := range members {
		if m.Own {
			m.Name = "you"
		}
		g.Members = append(g.Members, m.Name)
	}
	return g
}

// groupLookupTimeout bounds chatGroup's two signal-cli calls, which a new
// session's first reply waits for.
const groupLookupTimeout = 5 * time.Second
