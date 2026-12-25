package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ewtodd/son-of-anton/daemon/internal/approval"
	"github.com/ewtodd/son-of-anton/daemon/internal/check"
	"github.com/ewtodd/son-of-anton/daemon/internal/lsp"
	"github.com/ewtodd/son-of-anton/daemon/internal/mcp"
	"github.com/ewtodd/son-of-anton/daemon/internal/memory"
	"github.com/ewtodd/son-of-anton/daemon/internal/paths"
	"github.com/ewtodd/son-of-anton/daemon/internal/prompt"
	"github.com/ewtodd/son-of-anton/daemon/internal/provider"
	"github.com/ewtodd/son-of-anton/daemon/internal/sandbox"
	"github.com/ewtodd/son-of-anton/daemon/internal/store"
	"github.com/ewtodd/son-of-anton/daemon/internal/tools"
)

// PromptBuilder produces the system prompt for a new session. It is called
// exactly once per NewSession and never again for that session.
type PromptBuilder func(ctx context.Context, s store.Session) (string, error)

// Loop defaults.
const (
	// DefaultMaxSteps bounds the tool steps per turn before a final
	// tool_choice=none request.
	DefaultMaxSteps = 500
	// maxRepeatedSteps is how many steps in a row may make exactly the same
	// tool calls (same names and argument bytes, in order) before the next
	// request is a tool_choice=none one, like the step budget's: a model that
	// polls the same call over and over answers in text instead.
	maxRepeatedSteps = 8
	// DefaultMaxToolResultChars caps a tool result's size in context.
	DefaultMaxToolResultChars = 100_000
	// maxEmptyRetries bounds how many times a step's request is sent again
	// after a reply with nothing in it.
	maxEmptyRetries = 2
)

// How a turn that did not end with a final answer is closed in the
// transcript, so it always ends on an assistant row.
const (
	InterruptedText = "[response interrupted]"
	FailedText      = "[response failed]"
)

// ErrStopped is Send's error after Stop.
var ErrStopped = errors.New("agent: the turn was stopped")

// ErrEmptyReply is Send's error when the model's replies stayed empty.
var ErrEmptyReply = errors.New("the model sent back an empty reply")

// Runner creates and drives sessions against one client and model.
type Runner struct {
	Store              *store.Store
	Client             *provider.Client
	Model              string
	ReasoningEffort    string
	Prompt             PromptBuilder
	Source             string
	Tools              *tools.Registry
	MaxSteps           int
	MaxToolResultChars int
	Policy             paths.Policy
	CommandHome        string // HOME of the commands tools run ("" keeps the daemon's)
	// Sandbox, when set, makes every session of this runner a sandboxed one:
	// commands run inside it, the file tools reach only its roots, the mode is
	// yolo, and only the sandbox tool set is offered.
	Sandbox   *sandbox.Policy
	Mode      approval.Mode
	Approver  approval.Approver
	Allowlist approval.Allowlist
	// AsyncDelivery says whether a background completion notice can ever be
	// delivered in this run; Ask answers AskUserQuestion (nil: nobody can).
	AsyncDelivery bool
	Ask           tools.Questioner
	// Compaction configures summarizing a long transcript.
	Compaction Compaction
	// MessageTimestamps prefixes each user message's API copy with its send
	// time, "[Sat 2026-10-24 14:32 CDT]", in the host's zone; the stored
	// content stays clean. Off by default when a Runner is built by hand.
	// A stamp goes out only while the session's prompt carries the rule that
	// explains it (prompt.SentTimeRule): a resumed session's stored prompt
	// keeps the stamp out until compaction rebuilds the prompt, and a
	// --system prompt may lack the rule altogether.
	MessageTimestamps bool
	// Recall returns the block of remembered facts and notes relevant to a
	// turn's text, "" for none; nil for lean runs.
	Recall func(ctx context.Context, text string) string
	// Memory backs the memory tool (nil: unavailable) for sessions of
	// MemoryScope; MemoryApproval is memory.write_approval.
	Memory         *memory.Store
	MemoryScope    string
	MemoryApproval bool
	// SearchMessages adds meaning-based matches to session_search (nil: off).
	SearchMessages tools.MessageSearch
	// Rerank orders session_search's matches by relevance (nil: off).
	Rerank tools.Reranker
	// Check reviews a reply that would end the turn, served by model (nil:
	// off): a non-empty note sends the draft back with the note as the next
	// message, for that request only (neither is stored). attempt counts the
	// drafts of this turn sent back so far. It owns its own policy (which
	// models, how many retries) and lets a draft stand when it cannot answer.
	Check func(ctx context.Context, model string, in check.Input, attempt int) (note string)
	// SessionState gives session_search each session's state (tools.Env.SessionState).
	SessionState func(ctx context.Context, id string) string
	// WallChat walls session_search to one chat (tools.Env.WallChat).
	WallChat string
	// Web configures WebSearch and WebFetch (tools.Env.Web).
	Web *tools.Web
	// Vision reports whether a model takes image parts: a read image is
	// attached to its tool result and a user message's images are sent as
	// image parts. nil: no model does. A turn whose transcript carries
	// images the active model cannot take fails with that as its error.
	Vision    func(model string) bool
	NoScripts string
	// Fallback, when set, takes a request that fails on Model after the
	// client's own retries (before any output); the next request tries Model
	// again. A session switched to another model has no fallback.
	Fallback *Fallback
	// Default is the route a session of this runner starts on. A request that
	// fails with HTTP 404 on another model means that model is gone: the
	// session is set back to Default, OnDeadPin is told, and the request is
	// sent again, once.
	Default   *Fallback
	OnDeadPin func(old string, def Fallback)
	// ListNote, when set, returns a note for the turn (the models a chat may
	// hand an agent), "" for none. It rides the user message like the model note.
	ListNote func() string
	// ModelNote, when set, returns the model that answered the last reply (""
	// before any); the turn's context then ends with a line naming it.
	// OnReply is told the model that answered each response.
	ModelNote func() string
	OnReply   func(served string)
	// MCP reaches the MCP servers (tools.Env.MCP).
	MCP *mcp.Manager
	// Cron backs the cronjob tool for this session (nil: unavailable).
	Cron *tools.Cron
	// LSP reports the errors an edit introduced (tools.Env.LSP).
	LSP *lsp.Service
	// Relay answers the relay tool (tools.Env.Relay).
	Relay func(ctx context.Context, args json.RawMessage) string
	// SendFile sends a file to the session's chat (tools.Env.SendFile).
	SendFile func(ctx context.Context, text, name, mime string, data []byte) error
	// Owner stamps the sessions NewSession creates with the chat that started them.
	Owner string
	// Scope and Chat stamp the sessions NewSession creates ("" Scope is common).
	Scope, Chat string
}

// Fallback is the route a request is sent again on.
type Fallback struct {
	Client *provider.Client
	Model  string
	Effort string
}

// NewSession builds the prompt (exactly once), stores it, and creates the
// session row. The prompt builder sees the session it is building for: the
// kind, cwd, model and source that will be created.
func (r *Runner) NewSession(ctx context.Context, kind, cwd string) (*Session, error) {
	pending := store.Session{
		Kind:      kind,
		Source:    r.Source,
		Cwd:       cwd,
		Workspace: paths.Workspace(cwd),
		Model:     r.Model,
		Scope:     r.Scope,
		Chat:      r.Chat,
		Owner:     r.Owner,
	}
	text, err := r.Prompt(ctx, pending)
	if err != nil {
		return nil, err
	}
	hash, err := r.Store.PutPrompt(ctx, text)
	if err != nil {
		return nil, err
	}
	pending.PromptHash = hash
	sess, err := r.Store.CreateSession(ctx, pending)
	if err != nil {
		return nil, err
	}
	s, err := r.newSession(sess.ID, text, cwd)
	if err != nil {
		return nil, err
	}
	r.wireStamps(ctx, s)
	return s, nil
}

// Resume loads a stored session and its prompt. The Prompt builder is called
// only for a session stored without a prompt (imported from a store that
// kept none): its prompt is built and stored then, once, as a new session's.
func (r *Runner) Resume(ctx context.Context, id string) (*Session, error) {
	sess, err := r.Store.Session(ctx, id)
	if err != nil {
		return nil, err
	}
	if sess.PromptHash == "" {
		if sess, err = r.fillPrompt(ctx, sess); err != nil {
			return nil, err
		}
	}
	text, err := r.Store.Prompt(ctx, sess.PromptHash)
	if err != nil {
		return nil, err
	}
	s, err := r.newSession(id, text, sess.Cwd)
	if err != nil {
		return nil, err
	}
	r.wireStamps(ctx, s)
	return s, nil
}

// wireStamps gives a fresh session the read stamps its store holds: a chat's
// session is unloaded between turns and recreated for the next message, so
// without this a read in one message would not count for an edit in the next.
// Close saves them again.
func (r *Runner) wireStamps(ctx context.Context, s *Session) {
	if r.Store == nil {
		return
	}
	if records, err := r.Store.ReadStamps(ctx, s.id); err == nil {
		s.state.RestoreStamps(records)
	}
}

// fillPrompt builds and stores the prompt of a session stored without one and
// returns the session as stored after (a prompt stored meanwhile wins).
func (r *Runner) fillPrompt(ctx context.Context, sess store.Session) (store.Session, error) {
	if r.Prompt == nil {
		return sess, fmt.Errorf("agent: session %s has no stored prompt", sess.ID)
	}
	text, err := r.Prompt(ctx, sess)
	if err != nil {
		return sess, err
	}
	hash, err := r.Store.PutPrompt(ctx, text)
	if err != nil {
		return sess, err
	}
	if err := r.Store.FillPrompt(ctx, sess.ID, hash); err != nil {
		return sess, err
	}
	return r.Store.Session(ctx, sess.ID)
}

func (r *Runner) newSession(id, prompt, cwd string) (*Session, error) {
	state, err := tools.NewState(cwd)
	if err != nil {
		return nil, fmt.Errorf("agent: session state: %w", err)
	}
	mode := r.Mode
	if mode == "" {
		mode = approval.Default
	}
	gate := approval.NewGate(mode, r.Approver, r.Allowlist)
	s := &Session{
		runner: r,
		id:     id,
		prompt: prompt,
		state:  state,
		gate:   gate,
		policy: r.Policy,
		reg:    r.Tools,
		client: r.Client,
		model:  r.Model,
		effort: r.ReasoningEffort,
		comp:   compState{ctxLen: r.Compaction.ContextLength, client: r.Compaction.Client, model: r.Compaction.Model},
	}
	if r.Sandbox != nil {
		s.sandboxed(r.Sandbox)
	}
	return s, nil
}

// sandboxToolNames are the tools a sandboxed session is offered: nothing that
// reaches the network, the instance's memory or other sessions, and no
// AskUserQuestion (nobody answers).
var sandboxToolNames = []string{"Bash", "BashOutput", "KillShell", "Read", "Write", "Edit", "Glob", "Grep", "TodoWrite"}

// sandboxed makes s a session that runs inside pol: yolo mode with nobody to
// ask (hardline rules still refuse; a protected write has no approver, so it
// is denied), the file tools confined to the sandbox's roots, and the
// sandbox tool set.
func (s *Session) sandboxed(pol *sandbox.Policy) {
	p := *pol
	s.sandbox = &p
	s.gate = approval.NewGate(approval.Yolo, nil, nil)
	read := strings.Join(p.ReadRoots(), ", ")
	write := "none"
	if w := p.WriteRoots(); len(w) > 0 {
		write = strings.Join(w, ", ")
	}
	s.policy = paths.Policy{
		Home:        p.Home,
		Confine:     p.RunDir,
		ReadAlso:    p.ReadRoots()[1:],
		ConfineNote: "read: " + read + "; write: " + write,
	}
	if s.reg != nil && !p.ReadOnly {
		s.reg = s.reg.Only(sandboxToolNames...)
	}
}

// registry is the tools this session offers and runs.
func (s *Session) registry() *tools.Registry { return s.reg }

// toolNames are the names of the tools the model is offered, in schema order.
func (s *Session) toolNames() []string {
	reg := s.registry()
	if reg == nil {
		return nil
	}
	var names []string
	for _, t := range reg.Schemas() {
		names = append(names, t.Function.Name)
	}
	return names
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Session is one conversation, bound to its stored transcript and prompt.
type Session struct {
	onStep func() // OnStep's; set before the first turn

	runner *Runner
	id     string
	prompt string
	state  *tools.State
	gate   *approval.Gate
	policy paths.Policy
	reg    *tools.Registry
	// sandbox is set for a session that runs inside one.
	sandbox *sandbox.Policy

	mu            sync.Mutex // guards the fields below
	client        *provider.Client
	model, effort string
	served        string // the model the last response reported serving it
	turn          *turnCtl
	comp          compState
}

// turnCtl is the running turn's stop switches. A reserved turn (Begin, no
// Send yet) has no cancel funcs; a Stop on it is recorded for Send to apply.
type turnCtl struct {
	reqCancel, toolCancel context.CancelFunc
	stopped               atomic.Bool
	reserved              bool // Begin, no Send yet (under Session.mu)
	cancelTools           bool // a Stop while reserved did not let tools finish
}

// Begin reserves the next turn: a Stop from now until that Send ends applies
// to it, even one that lands before Send has started. A caller that runs
// Send on another goroutine calls Begin first, so no stop falls in between.
func (s *Session) Begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn == nil {
		s.turn = &turnCtl{reserved: true}
	}
}

// Stop ends the running turn at the next safe point; a no-op when idle. A
// model request in flight is cancelled. With finishTools, running tool calls
// finish and keep their results; without, they are cancelled. Calls that had
// not started are cancelled either way.
func (s *Session) Stop(finishTools bool) {
	s.mu.Lock()
	t := s.turn
	if t != nil && t.reserved {
		t.stopped.Store(true)
		t.cancelTools = t.cancelTools || !finishTools
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	if t == nil {
		return
	}
	t.stopped.Store(true)
	t.reqCancel()
	if !finishTools {
		t.toolCancel()
	}
}

// SetModel changes the model client, name and reasoning effort from the next
// turn; the prompt and tools are untouched.
func (s *Session) SetModel(c *provider.Client, model, effort string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client, s.model, s.effort = c, model, effort
	s.served = "" // known again after the next response
}

// SetMode changes the permission mode at once.
func (s *Session) SetMode(m approval.Mode) { s.gate.SetMode(m) }

// BackgroundRunning counts the running background processes.
func (s *Session) BackgroundRunning() int { return s.state.BackgroundRunning() }

// KillBackground kills the running background processes and returns how many.
func (s *Session) KillBackground() int { return s.state.KillBackground() }

// OnNotify registers f, called (on any goroutine) when a completion notice is
// queued. Drain with TakeNotifications.
func (s *Session) OnNotify(f func()) { s.state.SetNotify(f) }

// OnBackgroundExit registers f, called (on any goroutine) each time one of
// the session's background processes exits.
func (s *Session) OnBackgroundExit(f func()) { s.state.SetOnExit(f) }

// OnStep registers f, called on the turn's goroutine after each tool step is
// stored, before the turn goes on: a Stop from f ends the turn there, with
// nothing running to cut off. Set before the first turn.
func (s *Session) OnStep(f func()) { s.onStep = f }

// ID returns the session ID.
func (s *Session) ID() string { return s.id }

// Close releases the session's tool state, killing its background processes.
func (s *Session) Close() error {
	// A chat's session is unloaded between turns; save the read stamps while
	// the state is still here, so a read in one message counts for an edit in
	// the next.
	if s.runner.Store != nil {
		_ = s.runner.Store.PutReadStamps(context.Background(), s.id, s.state.Stamps())
	}
	return s.state.Close()
}

// Notify queues a completion notice (a background subagent finished) for the
// session.
func (s *Session) Notify(text string) { s.state.Notify(text) }

// TakeNotifications drains the queued background completion notices.
func (s *Session) TakeNotifications() []string { return s.state.TakeNotifications() }

// Event is one streaming update.
type Event struct {
	Kind       string          // "assistant.delta" | "reasoning.delta" | "tool.start" | "tool.end" | "message" | "compaction" | "warning" | "served" | "usage"
	Text       string          // the fragment, the call arguments, the result, the model now serving (served), or the finish reason (usage)
	Tool       string          // tool name (tool.start / tool.end)
	CallID     string          // the call id (tool.start / tool.end)
	Message    *store.Message  // the stored row (message)
	Duration   time.Duration   // how long the call or request ran (tool.end, usage)
	Compaction *CompactResult  // the finished compaction (compaction)
	Usage      *provider.Usage // one request's usage, as it ends (usage)
}

// Result is the finished turn.
type Result struct {
	Content   string
	Reasoning string
	// Usage sums every request of the turn; APICalls counts them.
	Usage    provider.Usage
	APICalls int
	// Last is the latest request's usage alone.
	Last provider.Usage
}

// Send runs one turn and stamps the user message with the time this call
// began.
func (s *Session) Send(ctx context.Context, text string, onEvent func(Event)) (Result, error) {
	return s.SendMediaAt(ctx, text, nil, time.Now(), "", onEvent)
}

// SendAt is Send with the message's own send time.
func (s *Session) SendAt(ctx context.Context, text string, sentAt time.Time, onEvent func(Event)) (Result, error) {
	return s.SendMediaAt(ctx, text, nil, sentAt, "", onEvent)
}

// ReadAt stores text as a user row without running a turn: a message the
// agent reads and does not answer (an unmentioned group message). Its send
// time is stamped as SendMediaAt stamps a turn's, with no recall or notes, and
// the next request joins the row to the user message after it
// (buildStepMessages). It fails while a turn or a compaction runs.
func (s *Session) ReadAt(ctx context.Context, text string, images []store.Image, sentAt time.Time) (store.Message, error) {
	if sentAt.IsZero() {
		sentAt = time.Now()
	}
	s.mu.Lock()
	busy := s.turn != nil || s.comp.compacting
	s.mu.Unlock()
	if busy {
		return store.Message{}, errors.New("agent: a turn or a compaction is running")
	}
	apiText := text
	if s.runner.MessageTimestamps && s.promptHasSentTimeRule() {
		apiText = prompt.FormatSentAt(sentAt) + " " + text
	}
	m := store.Message{Role: "user", Content: text, APIContent: apiText, Images: images, TS: time.Now()}
	seqs, err := s.runner.Store.AppendMessages(context.WithoutCancel(ctx), s.id, m)
	if err != nil {
		return store.Message{}, err
	}
	m.Seq = seqs[0]
	return m, nil
}

// PrefillRequest is the request the session's next turn would start with, up
// to its last stored row, on model and with the session's effort and tools:
// for provider.Prefill, so a server with a prefix cache holds the transcript
// before the turn comes. ok is false when there is nothing to prefill (the
// transcript does not end on rows read without a turn, Session.ReadAt) or a
// turn or a compaction runs.
func (s *Session) PrefillRequest(ctx context.Context, model string) (req provider.Request, ok bool, err error) {
	s.mu.Lock()
	busy := s.turn != nil || s.comp.compacting
	effort := s.effort
	s.mu.Unlock()
	if busy {
		return provider.Request{}, false, nil
	}
	msgs, err := s.build(ctx, "", nil)
	if err != nil {
		return provider.Request{}, false, err
	}
	if msgs[len(msgs)-1].Role != "user" {
		return provider.Request{}, false, nil
	}
	req = provider.Request{Model: model, ReasoningEffort: effort, Messages: msgs}
	if reg := s.registry(); reg != nil {
		req.Tools = reg.Schemas()
	}
	return req, true, nil
}

// SendMediaAt is Send with the images the turn's user message attaches. Each
// becomes an image part after the text on the wire and is stored with the
// user row. A transcript carrying images the active model cannot take fails
// the turn with that as its error. cue, when not "", is the last line of the
// user message's API copy, after every note, and is stored with them (the
// people a group chat's turn answers).
func (s *Session) SendMediaAt(ctx context.Context, text string, images []store.Image, sentAt time.Time, cue string, onEvent func(Event)) (Result, error) {
	// SendAt runs one turn: the request is built from the stored transcript
	// (the system prompt, then every stored message in order), plus the new
	// user message at its send time sentAt. The model may answer directly,
	// or call tools; each tool step is persisted as it completes and the
	// loop continues from the store, so a failure never loses a step. A
	// reply with no text and no tool calls is not an answer: the request
	// goes out again, and a reply that stays empty ends the turn with
	// ErrEmptyReply, so a nil error always comes with a final answer.
	if sentAt.IsZero() {
		sentAt = time.Now()
	}
	r := s.runner
	reqCtx, reqCancel := context.WithCancel(ctx)
	toolCtx, toolCancel := context.WithCancel(ctx)
	t := &turnCtl{reqCancel: reqCancel, toolCancel: toolCancel}
	s.mu.Lock()
	reserved := s.turn
	if s.comp.compacting {
		s.mu.Unlock()
		reqCancel()
		toolCancel()
		return Result{}, errors.New("agent: a compaction is running")
	}
	if reserved != nil && !reserved.reserved {
		s.mu.Unlock()
		reqCancel()
		toolCancel()
		return Result{}, errors.New("agent: a turn is already running")
	}
	s.turn = t
	client, model, effort := s.client, s.model, s.effort
	s.mu.Unlock()
	// A Stop that landed between Begin and here applies now; none can reach
	// the reservation any more.
	if reserved != nil && reserved.stopped.Load() {
		t.stopped.Store(true)
		reqCancel()
		if reserved.cancelTools {
			toolCancel()
		}
	}
	defer func() {
		s.mu.Lock()
		s.turn = nil
		s.mu.Unlock()
		reqCancel()
		toolCancel()
	}()
	emit := func(e Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}

	// What recall returns for this turn rides the user message, stored with it
	// so every later request replays the same bytes. The send time is rendered
	// once here, before any injections, and persisted with the same bytes —
	// only while the session's prompt carries the rule that explains the
	// stamp (a resumed session's stored prompt may predate the rule, and a
	// --system prompt may lack it).
	apiText := text
	if r.MessageTimestamps && s.promptHasSentTimeRule() {
		apiText = prompt.FormatSentAt(sentAt) + " " + text
	}
	if r.Recall != nil {
		if block := r.Recall(ctx, text); block != "" {
			apiText += "\n\n" + block
		}
	}
	if r.ListNote != nil {
		if note := r.ListNote(); note != "" {
			apiText += "\n\n" + note
		}
	}
	if r.ModelNote != nil {
		if served := r.ModelNote(); served != "" {
			apiText += "\n\n[Model: your last reply came from " + served + ".]"
		}
	}
	if cue != "" {
		apiText += "\n\n" + cue
	}
	msgs, err := s.build(ctx, apiText, images)
	if err != nil {
		return Result{}, err
	}
	// began is the turn's start: the user row's ts. The send time itself is
	// the stamp in api_content; the row keeps a time that is never in the
	// future (a fast phone clock) and never goes back over an earlier row's
	// (a queued message stored late).
	began := time.Now()
	s.turnStarted()
	var total Result
	first := true
	retried := false
	// pending is the user message not yet stored.
	pending := func() string {
		if first {
			return apiText
		}
		return ""
	}
	steps, empties := 0, 0
	var turnSteps []check.Step // this turn's tool steps, for Check
	checks := 0                // drafts of this turn Check sent back
	var lastCalls string       // the previous step's tool calls
	repeats := 0               // steps in a row that made exactly lastCalls
	maxSteps := r.MaxSteps
	if maxSteps <= 0 {
		maxSteps = DefaultMaxSteps
	}
	maxChars := r.MaxToolResultChars
	if maxChars <= 0 {
		maxChars = DefaultMaxToolResultChars
	}
	// stopped says whether the turn must end at the next safe point.
	stopped := func() bool { return t.stopped.Load() || ctx.Err() != nil }
	// closeTurn records a turn that did not end with a final answer: the
	// user message if it is not stored yet, then a closing assistant row.
	closeTurn := func(row store.Message, cause error) (Result, error) {
		if err := s.persistStep(ctx, text, apiText, first, began, images, row, nil, emit); err != nil {
			return total, err
		}
		return total, cause
	}
	stopErr := func() error {
		if t.stopped.Load() {
			return ErrStopped
		}
		return ctx.Err()
	}
	for {
		// A long transcript is compacted before the request. A failed summary
		// sets the cooldown and counts against the turn's cap of failed
		// attempts, so a slow step that outlasts the cooldown does not retry
		// on every step; nothing to compact sets neither, so a later step
		// that has stored rows enough to compact can still run it. A
		// successful compaction may be followed by another in the same turn
		// when the threshold is crossed again.
		if s.autoDue() {
			if s.autoCompact(reqCtx, emit) {
				if msgs, err = s.build(ctx, pending(), images); err != nil {
					return closeTurn(store.Message{Role: "assistant", Content: FailedText}, err)
				}
			}
		}
		req := provider.Request{
			Model:           model,
			ReasoningEffort: effort,
			Messages:        msgs,
			OnServed:        func(m string) { s.setServed(m, emit) },
		}
		if reg := s.registry(); reg != nil {
			req.Tools = reg.Schemas()
			if steps >= maxSteps || repeats >= maxRepeatedSteps {
				req.ToolChoice = "none"
			}
		}

		var content, reasoning strings.Builder
		onDelta := func(d provider.Delta) {
			content.WriteString(d.Content)
			reasoning.WriteString(d.Reasoning)
			if d.Content != "" {
				emit(Event{Kind: "assistant.delta", Text: d.Content})
			}
			if d.Reasoning != "" {
				emit(Event{Kind: "reasoning.delta", Text: d.Reasoning})
			}
		}
		reqBegan := time.Now()
		resp, err := client.Complete(reqCtx, req, onDelta)
		var httpErr *provider.HTTPError
		if def := r.Default; err != nil && def != nil && model != def.Model && !stopped() && errors.As(err, &httpErr) && httpErr.Status == 404 {
			old := model
			s.SetModel(def.Client, def.Model, def.Effort)
			client, model, effort = def.Client, def.Model, def.Effort
			if r.OnDeadPin != nil {
				r.OnDeadPin(old, *def)
			}
			req.Model, req.ReasoningEffort = model, effort
			resp, err = client.Complete(reqCtx, req, onDelta)
		}
		if fb := r.Fallback; err != nil && fb != nil && model == r.Model && !stopped() && provider.Fallbackable(err) {
			req.Model, req.ReasoningEffort = fb.Model, fb.Effort
			resp, err = fb.Client.Complete(reqCtx, req, onDelta)
			if err == nil && resp.ServedModel == "" {
				resp.ServedModel = fb.Model
			}
		}
		if err != nil {
			if !stopped() && !retried && s.overflowCompact(reqCtx, err, emit) {
				retried = true
				if msgs, err = s.build(ctx, pending(), images); err == nil {
					continue
				}
				return closeTurn(store.Message{Role: "assistant", Content: FailedText}, err)
			}
			if stopped() {
				// The streamed text, trimmed, closes the turn.
				row := store.Message{Role: "assistant", Content: strings.TrimSpace(content.String()), Reasoning: reasoning.String()}
				if row.Content == "" {
					row.Content = InterruptedText
				}
				return closeTurn(row, stopErr())
			}
			return closeTurn(store.Message{Role: "assistant", Content: FailedText}, err)
		}
		retried = false
		// Unconditional: a request back on the primary route after a fallback
		// must not keep naming the fallback model.
		s.setServed(resp.ServedModel, emit)
		if r.OnReply != nil {
			r.OnReply(s.ServedModel())
		}
		total.APICalls++
		emit(Event{Kind: "usage", Usage: &resp.Usage, Duration: time.Since(reqBegan), Text: resp.FinishReason})
		s.noteResponse(resp.Usage.PromptTokens, emit)
		total.Last = resp.Usage
		total.Usage.PromptTokens += resp.Usage.PromptTokens
		total.Usage.CompletionTokens += resp.Usage.CompletionTokens
		total.Usage.ReasoningTokens += resp.Usage.ReasoningTokens
		total.Usage.CachedTokens += resp.Usage.CachedTokens
		if len(resp.Message.ToolCalls) == 0 || req.ToolChoice == "none" {
			// A server can drop what the model wrote, and a model can end its
			// turn on nothing. Nothing is stored and no message is added, so
			// the same bytes go out again and the prompt stays cached.
			if strings.TrimSpace(resp.Message.Content) == "" {
				log.Printf("agent: session %s: empty reply from %s: %d completion tokens, finish_reason %s",
					s.id, s.ServedModel(), resp.Usage.CompletionTokens, resp.FinishReason)
				if empties == maxEmptyRetries {
					return closeTurn(store.Message{Role: "assistant", Content: FailedText, Reasoning: resp.Reasoning}, ErrEmptyReply)
				}
				empties++
				emit(Event{Kind: "warning", Text: fmt.Sprintf("The model sent back an empty reply (%d tokens generated); trying again (%d of %d).",
					resp.Usage.CompletionTokens, empties, maxEmptyRetries)})
				continue
			}
			// Not under tool_choice none: the notes ask for a tool call. A stop
			// cancels the check, and a draft whose turn was stopped stands.
			if r.Check != nil && req.ToolChoice != "none" && !stopped() {
				in := check.Input{Tools: s.toolNames(), User: apiText, Steps: turnSteps, Draft: resp.Message.Content}
				if note := r.Check(reqCtx, s.ServedModel(), in, checks); note != "" && !stopped() {
					// The draft and the note ride this request only: a retry that
					// calls tools is persisted and the next request is rebuilt from
					// the store, so neither ever enters the transcript.
					checks++
					msgs = append(msgs, provider.Message{Role: "assistant", Content: resp.Message.Content},
						provider.Message{Role: "user", Content: note})
					continue
				}
			}
			assistant := store.Message{
				Role:      "assistant",
				Content:   resp.Message.Content,
				Reasoning: resp.Reasoning,
			}
			if err := s.persistStep(ctx, text, apiText, first, began, images, assistant, nil, emit); err != nil {
				return total, err
			}
			total.Content, total.Reasoning = resp.Message.Content, resp.Reasoning
			return total, nil
		}
		rows := s.runToolCalls(toolCtx, stopped, resp.Message.ToolCalls, emit, maxChars)
		step := check.Step{}
		for _, c := range resp.Message.ToolCalls {
			step.Calls = append(step.Calls, check.Call{Name: c.Function.Name, Arguments: c.Function.Arguments})
		}
		for _, row := range rows {
			step.Results = append(step.Results, firstNonEmpty(row.APIContent, row.Content))
		}
		turnSteps = append(turnSteps, step)
		assistant := store.Message{
			Role:      "assistant",
			Content:   resp.Message.Content,
			Reasoning: resp.Reasoning,
			ToolCalls: marshalToolCalls(resp.Message.ToolCalls),
		}
		if err := s.persistStep(ctx, text, apiText, first, began, images, assistant, rows, emit); err != nil {
			return total, err
		}
		first = false
		steps++
		if calls := callsKey(resp.Message.ToolCalls); calls == lastCalls {
			repeats++
			if repeats == maxRepeatedSteps {
				log.Printf("agent: session %s: %s called with the same arguments %d steps in a row; asking for an answer without tools",
					s.id, resp.Message.ToolCalls[0].Function.Name, repeats)
			}
		} else {
			lastCalls, repeats = calls, 1
		}
		empties = 0
		if s.onStep != nil {
			s.onStep()
		}
		if stopped() {
			return closeTurn(store.Message{Role: "assistant", Content: InterruptedText}, stopErr())
		}
		// Rebuild from the store: the next request replays exactly what
		// was persisted, byte for byte.
		if msgs, err = s.build(ctx, "", nil); err != nil {
			return closeTurn(store.Message{Role: "assistant", Content: FailedText}, err)
		}
	}
}

// runToolCalls executes the calls. A run of consecutive calls to tools that
// are tools.Concurrent runs at the same time; every other call runs alone,
// in order. Rows come back in the calls' order. Once the turn is stopped the
// calls not yet started are not run (each gets a cancellation result); a
// running call keeps whatever its tool returned.
func (s *Session) runToolCalls(ctx context.Context, stopped func() bool, calls []provider.ToolCall, emitEvent func(Event), maxChars int) []store.Message {
	vision := s.hasVision()
	base := tools.Env{Policy: s.policy, Sandbox: s.sandbox, CommandHome: s.runner.CommandHome, Gate: s.gate, State: s.state, Ask: s.runner.Ask, AsyncDelivery: s.runner.AsyncDelivery, Model: s.ServedModel(),
		Vision: vision,
		Memory: s.runner.Memory, MemoryScope: s.runner.MemoryScope, MemoryApproval: s.runner.MemoryApproval,
		Store: s.runner.Store, SessionID: s.id, SearchMessages: s.runner.SearchMessages, Rerank: s.runner.Rerank, SessionState: s.runner.SessionState, WallChat: s.runner.WallChat, Web: s.runner.Web, MCP: s.runner.MCP,
		LSP: s.runner.LSP, NoScripts: s.runner.NoScripts, Cron: s.runner.Cron, Relay: s.runner.Relay, SendFile: s.runner.SendFile}
	var emitMu sync.Mutex
	emit := func(e Event) {
		emitMu.Lock()
		defer emitMu.Unlock()
		emitEvent(e)
	}
	rows := make([]store.Message, len(calls))
	one := func(i int) {
		call := calls[i]
		env := base
		env.CallID = call.ID
		// A script run by execute_code calls the session's tools through
		// here; its images collect into this call's sink.
		var sink *tools.ImageSink
		if vision && s.runner.Store != nil {
			sink = tools.NewImageSink(s.runner.Store)
			env.Attach = sink
		}
		env.Call = func(ctx context.Context, name string, args json.RawMessage) string {
			inner := env
			inner.CallID = call.ID
			inner.Structured = true
			return s.runOneCall(ctx, &inner, provider.ToolCall{ID: call.ID, Function: provider.FunctionCall{Name: name, Arguments: string(args)}}, maxChars)
		}
		emit(Event{Kind: "tool.start", Tool: call.Function.Name, CallID: call.ID, Text: string(call.Function.Arguments)})
		began := time.Now()
		var result string
		if stopped() {
			result = errorJSON("cancelled: the user interrupted before this call ran")
		} else {
			result = s.runOneCall(ctx, &env, call, maxChars)
		}
		emit(Event{Kind: "tool.end", Tool: call.Function.Name, CallID: call.ID, Text: result, Duration: time.Since(began)})
		// Web and MCP results are stored wrapped as data, so they replay byte for byte.
		stored := tools.WrapUntrusted(call.Function.Name, result)
		rows[i] = store.Message{
			Role:       "tool",
			ToolCallID: call.ID,
			ToolName:   call.Function.Name,
			Content:    stored,
			APIContent: stored,
			Images:     sink.Images(),
		}
	}
	for i := 0; i < len(calls); {
		j := i
		for j < len(calls) && s.concurrent(calls[j].Function.Name) {
			j++
		}
		if j == i {
			one(i)
			i++
			continue
		}
		var wg sync.WaitGroup
		for k := i; k < j; k++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				one(k)
			}()
		}
		wg.Wait()
		i = j
	}
	return rows
}

// concurrent says whether the named tool may run beside its siblings.
func (s *Session) concurrent(name string) bool {
	reg := s.registry()
	if reg == nil {
		return false
	}
	t, ok := reg.Lookup(name)
	if !ok {
		return false
	}
	c, ok := t.(tools.Concurrent)
	return ok && c.Concurrent()
}

func (s *Session) runOneCall(ctx context.Context, env *tools.Env, call provider.ToolCall, maxChars int) string {
	if ctx.Err() != nil {
		return errorJSON("cancelled: the user interrupted before this call ran")
	}
	reg := s.registry()
	if reg == nil {
		return errorJSON("unknown tool: " + call.Function.Name)
	}
	tool, ok := reg.Lookup(call.Function.Name)
	if !ok {
		has := func(n string) bool { _, ok := reg.Lookup(n); return ok }
		if msg := tools.RenamedTool(call.Function.Name, has); msg != "" {
			return errorJSON(msg)
		}
		return errorJSON("unknown tool: " + call.Function.Name)
	}
	if !json.Valid([]byte(call.Function.Arguments)) {
		return errorJSON("invalid arguments: not valid JSON")
	}
	out, err := tool.Run(ctx, env, json.RawMessage(call.Function.Arguments))
	if err != nil {
		return errorJSON(err.Error())
	}
	return truncateToolResult(out, maxChars)
}

// persistStep stores one completed step and announces each stored row. It
// uses a context that is not cancelled: an interrupted turn must still keep
// its steps.
func (s *Session) persistStep(ctx context.Context, text, apiText string, first bool, began time.Time, userImages []store.Image, assistant store.Message, toolRows []store.Message, emit func(Event)) error {
	msgs := make([]store.Message, 0, 2+len(toolRows))
	if first {
		msgs = append(msgs, store.Message{Role: "user", Content: text, APIContent: apiText, Images: userImages, TS: began})
	}
	msgs = append(msgs, assistant)
	msgs = append(msgs, toolRows...)
	if _, err := s.runner.Store.AppendMessages(context.WithoutCancel(ctx), s.id, msgs...); err != nil {
		return err
	}
	for i := range msgs {
		m := msgs[i]
		emit(Event{Kind: "message", Message: &m})
	}
	return nil
}

// build loads the transcript and its latest compaction and returns the wire
// form of the next request. userText is the new user message and userImages
// its images (both "", nil after), for the turn's first request.
func (s *Session) build(ctx context.Context, userText string, userImages []store.Image) ([]provider.Message, error) {
	stored, err := s.runner.Store.Messages(ctx, s.id)
	if err != nil {
		return nil, err
	}
	comps, err := s.runner.Store.Compactions(ctx, s.id)
	if err != nil {
		return nil, err
	}
	var last *store.Compaction
	if n := len(comps); n > 0 {
		last = &comps[n-1]
	}
	vision := s.hasVision()
	media := viper{store: s.runner.Store}
	load := media.loader(ctx)
	msgs, err := buildStepMessages(s.promptText(), stored, last, userText, userImages, vision, load)
	if err != nil {
		return nil, err
	}
	return msgs, nil
}

// viper hydrates media ids to their bytes, once each per request build.
type viper struct {
	store *store.Store
	seen  map[string][]byte
}

// loader binds hydration to one context and returns it as the small function
// the wire builders take.
func (v *viper) loader(ctx context.Context) func(string) ([]byte, error) {
	return func(id string) ([]byte, error) {
		if v.seen == nil {
			v.seen = map[string][]byte{}
		}
		if b, ok := v.seen[id]; ok {
			return b, nil
		}
		b, err := v.store.Media(ctx, id)
		if err != nil {
			return nil, err
		}
		v.seen[id] = b
		return b, nil
	}
}

// buildStepMessages is the wire form of one request: the system prompt, the
// summary of the latest compaction (joined to the first kept user row, which
// keeps roles alternating), the rows after it in order, and (for the first
// request of a turn) the new user message. No other synthetic messages.
// Consecutive user messages (rows read without a turn, Session.ReadAt, then
// the turn's own) go out as one, a paragraph apart, so roles still alternate;
// a turn's user row is always followed by its reply, so nothing else is
// joined. Rows whose images the model cannot take fail the build: sending
// image parts to a text-only model is an error, and the transcript cannot
// quietly lose them.
func buildStepMessages(prompt string, stored []store.Message, comp *store.Compaction,
	userText string, userImages []store.Image, vision bool, load func(string) ([]byte, error)) ([]provider.Message, error) {
	msgs := make([]provider.Message, 0, len(stored)+3)
	msgs = append(msgs, provider.Message{Role: "system", Content: prompt})
	if comp != nil {
		block := summaryBlock(comp.Summary)
		stored = rowsAfter(stored, comp.ThroughSeq)
		switch {
		case len(stored) > 0 && stored[0].Role == "user":
			first, err := toWireMessage(stored[0], vision, load)
			if err != nil {
				return nil, err
			}
			prependBlock(&first, block)
			msgs = append(msgs, first)
			stored = stored[1:]
		case len(stored) == 0 && userText != "":
			userText = block + "\n\n" + userText
		default:
			msgs = append(msgs, provider.Message{Role: "user", Content: block})
		}
	}
	for _, m := range stored {
		w, err := toWireMessage(m, vision, load)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, w)
	}
	if userText != "" {
		w, err := imagesMessage("user", userText, userImages, vision, load)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, w)
	}
	out := msgs[:1]
	for _, m := range msgs[1:] {
		if last := &out[len(out)-1]; m.Role == "user" && last.Role == "user" {
			joinUser(last, m)
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// joinUser adds the user message m to the user message last, as its next
// paragraph: text after its text, and image parts after its parts.
func joinUser(last *provider.Message, m provider.Message) {
	if len(last.Parts) == 0 && len(m.Parts) == 0 {
		last.Content += "\n\n" + m.Content
		return
	}
	parts := asParts(*last)
	next := asParts(m)
	if len(next) > 0 && next[0].Type == "text" {
		next[0].Text = "\n\n" + next[0].Text
	} else {
		next = append([]provider.ContentPart{{Type: "text", Text: "\n\n"}}, next...)
	}
	last.Content, last.Parts = "", append(parts, next...)
}

// asParts is a copy of m's content as parts: its parts, or its text as one.
func asParts(m provider.Message) []provider.ContentPart {
	if len(m.Parts) > 0 {
		return append([]provider.ContentPart(nil), m.Parts...)
	}
	if m.Content == "" {
		return nil
	}
	return []provider.ContentPart{{Type: "text", Text: m.Content}}
}

// prependBlock joins a compaction summary ahead of a message's text, inside
// a content part when it carries images and in Content when it does not.
func prependBlock(m *provider.Message, block string) {
	if len(m.Parts) > 0 {
		m.Parts[0].Text = block + "\n\n" + m.Parts[0].Text
		return
	}
	m.Content = block + "\n\n" + m.Content
}

// imagesMessage is a message whose images follow its text as image parts,
// hydrated from media; without vision, any image is an error.
func imagesMessage(role, text string, images []store.Image, vision bool, load func(string) ([]byte, error)) (provider.Message, error) {
	if len(images) == 0 {
		return provider.Message{Role: role, Content: text}, nil
	}
	if !vision {
		return provider.Message{}, fmt.Errorf(
			"the transcript carries %d images and this session's model takes none; images need a vision-capable model",
			len(images))
	}
	parts := make([]provider.ContentPart, 0, len(images)+1)
	if text != "" {
		parts = append(parts, provider.ContentPart{Type: "text", Text: text})
	}
	for _, img := range images {
		b, err := load(img.ID)
		if err != nil {
			return provider.Message{}, fmt.Errorf("the attached image %s could not be loaded: %v", img.Name, err)
		}
		parts = append(parts, provider.ContentPart{Type: "image_url", ImageURL: &provider.ImageURL{URL: dataURL(img.Mime, b)}})
	}
	return provider.Message{Role: role, Parts: parts}, nil
}

// dataURL is an image part's URL: the bytes inline as a base64 data URL.
func dataURL(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// truncateToolResult caps a tool result at maxChars, keeping the head and
// the tail.
func truncateToolResult(out string, maxChars int) string {
	if maxChars <= 0 || len(out) <= maxChars {
		return out
	}
	head := maxChars * 2 / 5
	tail := maxChars - head
	notice := fmt.Sprintf("\n\n... [TRUNCATED - %d chars omitted out of %d total] ...\n\n", len(out)-head-tail, len(out))
	return out[:head] + notice + out[len(out)-tail:]
}

func errorJSON(msg string) string {
	b, err := json.Marshal(map[string]string{"error": msg})
	if err != nil {
		return `{"error":"internal error"}`
	}
	return string(b)
}

// toWireMessage converts a stored transcript row into the wire form it was
// sent in: user messages replay api_content when present, assistant
// messages keep their tool calls and their reasoning, and a row with images
// carries them as image parts after its text (an image for a model without
// vision is an error here, never a quiet drop). The role's own fields — a
// tool row's call id and name, an assistant row's reasoning and calls — ride
// the image path too, whatever the content's shape. All of it goes back,
// every request, so the prefix stays byte-stable for the prompt cache.
func toWireMessage(m store.Message, vision bool, load func(string) ([]byte, error)) (provider.Message, error) {
	out := provider.Message{Role: m.Role}
	if len(m.Images) > 0 {
		text := m.Content
		if m.Role == "user" && m.APIContent != "" {
			text = m.APIContent
		}
		w, err := imagesMessage(m.Role, text, m.Images, vision, load)
		if err != nil {
			return provider.Message{}, err
		}
		out.Content, out.Parts = w.Content, w.Parts
	} else {
		out.Content = m.Content
		switch m.Role {
		case "user":
			if m.APIContent != "" {
				out.Content = m.APIContent
			}
		}
	}
	switch m.Role {
	case "assistant":
		out.ReasoningContent = m.Reasoning
		if len(m.ToolCalls) > 0 {
			var calls []provider.ToolCall
			if err := json.Unmarshal(m.ToolCalls, &calls); err == nil {
				out.ToolCalls = calls
			}
		}
	case "tool":
		out.ToolCallID = m.ToolCallID
		out.Name = m.ToolName
	}
	return out, nil
}

// hasVision says whether the model a request goes to takes image parts: the
// model that answered last when the endpoint named one, else the session's
// model. No capability reporter at all: false.
func (s *Session) hasVision() bool {
	if s.runner.Vision == nil {
		return false
	}
	return s.runner.Vision(s.ServedModel())
}

func marshalToolCalls(calls []provider.ToolCall) json.RawMessage {
	if len(calls) == 0 {
		return nil
	}
	b, err := json.Marshal(calls)
	if err != nil {
		return nil
	}
	return b
}

// ServedModel is the model that answered the latest request, as the endpoint
// reported it (maitred's x-maitred-model; under auto, the one it routed to),
// else the session's model.
func (s *Session) ServedModel() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.servedLocked()
}

func (s *Session) servedLocked() string {
	if s.served != "" {
		return s.served
	}
	return s.model
}

// setServed records the model answering the current request ("" when the
// endpoint named none) and emits "served" when that changes what
// ServedModel reports.
func (s *Session) setServed(m string, emit func(Event)) {
	s.mu.Lock()
	before := s.servedLocked()
	s.served = m
	after := s.servedLocked()
	s.mu.Unlock()
	if after != before {
		emit(Event{Kind: "served", Text: after})
	}
}

// callsKey is a step's tool calls as one string, to tell whether the next
// step made exactly the same ones.
func callsKey(calls []provider.ToolCall) string {
	var b strings.Builder
	for _, c := range calls {
		fmt.Fprintf(&b, "%d:%s\x00%d:%s\x00", len(c.Function.Name), c.Function.Name, len(c.Function.Arguments), c.Function.Arguments)
	}
	return b.String()
}
