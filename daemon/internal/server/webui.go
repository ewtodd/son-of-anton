package server

// The read-only web view. A Signal chat sends /web and the daemon answers with
// a one-use code; the browser trades the code for a session cookie and then
// watches the sessions that chat may see. Each signed-in browser owns a
// synthetic view connection (the same default-deny gate as the view socket)
// and this file only exposes reading: a session list, a history, and one
// Server-Sent Events stream per watched session. Nothing a browser sends can
// reach a session, answer an approval, or ask a question.

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/ewtodd/son-of-anton/daemon/internal/client"
	"github.com/ewtodd/son-of-anton/daemon/internal/store"
)

//go:embed webui.html
var webPage []byte

const (
	webCodeLen      = 8
	webCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	webCodeTTL      = 10 * time.Minute
	webSessionTTL   = 12 * time.Hour
	webCookieName   = "soa_view"
	webListLimit    = 100
	webHistoryLimit = 200
	webSubBuffer    = 2048
	webMaxBody      = 4 << 10
	webKeepAlive    = 20 * time.Second
	// webMarkdownEvery bounds how often a streaming assistant delta re-renders
	// its accumulated markdown for the live preview.
	webMarkdownEvery = 100 * time.Millisecond
)

// webUI is the daemon's web view state: pending codes and signed-in browsers.
// A nil *webUI means [webui] listen is not configured.
type webUI struct {
	srv      *Server
	mu       sync.Mutex
	codes    map[string]webCode
	sessions map[string]*webSession
	now      func() time.Time
}

type webCode struct {
	stamp   string
	expires time.Time
}

// webSession is one signed-in browser: its session cookie's token, the chat
// stamp whose visibility it has, and the read-only view client behind it.
type webSession struct {
	ui      *webUI
	token   string
	stamp   string
	c       *client.Client
	expires time.Time

	mu      sync.Mutex
	subs    map[int]chan client.Event
	nextSub int
}

func newWebUI(s *Server) *webUI {
	return &webUI{srv: s, codes: map[string]webCode{}, sessions: map[string]*webSession{}, now: time.Now}
}

func newWebCode() string {
	b := make([]byte, webCodeLen)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	var sb strings.Builder
	for _, x := range b {
		sb.WriteByte(webCodeAlphabet[int(x)%len(webCodeAlphabet)])
	}
	return sb.String()
}

func newWebToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// normalizeWebCode accepts a code as typed: any case, spaces and hyphens.
func normalizeWebCode(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// splitWebCode is a code as /web shows it, in two groups of four.
func splitWebCode(code string) string {
	if len(code) == webCodeLen {
		return code[:4] + "-" + code[4:]
	}
	return code
}

// issueCode makes a one-use code for stamp, dropping expired ones.
func (w *webUI) issueCode(stamp string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	for c, v := range w.codes {
		if !now.Before(v.expires) {
			delete(w.codes, c)
		}
	}
	for range 10 {
		code := newWebCode()
		if code == "" {
			continue
		}
		if _, taken := w.codes[code]; taken {
			continue
		}
		w.codes[code] = webCode{stamp: stamp, expires: now.Add(webCodeTTL)}
		return code
	}
	return ""
}

// consumeCode spends a code: single use even when it has expired.
func (w *webUI) consumeCode(code string) (stamp string, ok bool) {
	code = normalizeWebCode(code)
	if code == "" {
		return "", false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	v, found := w.codes[code]
	if !found {
		return "", false
	}
	delete(w.codes, code)
	if !w.now().Before(v.expires) {
		return "", false
	}
	return v.stamp, true
}

// newSession opens a signed-in browser: an in-process view connection behind
// a JSON-RPC client, so the same view gate guards every call it makes.
func (w *webUI) newSession(stamp string) (*webSession, error) {
	token := newWebToken()
	if token == "" {
		return nil, errors.New("no randomness")
	}
	a, b := net.Pipe()
	w.srv.addConn(a, true)
	c, err := client.NewConn(b, "web")
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	ws := &webSession{ui: w, token: token, stamp: stamp, c: c, expires: w.now().Add(webSessionTTL), subs: map[int]chan client.Event{}}
	go ws.broker()
	w.mu.Lock()
	w.sessions[token] = ws
	w.mu.Unlock()
	return ws, nil
}

// broker fans the view connection's events out to every open stream of this
// browser session. A stream too far behind is closed; the browser reconnects.
func (ws *webSession) broker() {
	defer func() {
		ws.mu.Lock()
		for id, ch := range ws.subs {
			delete(ws.subs, id)
			close(ch)
		}
		ws.mu.Unlock()
	}()
	for ev := range ws.c.Events() {
		ws.mu.Lock()
		for id, ch := range ws.subs {
			select {
			case ch <- ev:
			default:
				delete(ws.subs, id)
				close(ch)
			}
		}
		ws.mu.Unlock()
	}
}

func (ws *webSession) subscribe() (int, chan client.Event) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.nextSub++
	ch := make(chan client.Event, webSubBuffer)
	ws.subs[ws.nextSub] = ch
	return ws.nextSub, ch
}

func (ws *webSession) unsubscribe(id int) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ch, ok := ws.subs[id]; ok {
		delete(ws.subs, id)
		close(ch)
	}
}

func (ws *webSession) close() { _ = ws.c.Close() }

// session looks up a signed-in browser by cookie token, expiring it if due.
func (w *webUI) session(token string) *webSession {
	if token == "" {
		return nil
	}
	w.mu.Lock()
	ws := w.sessions[token]
	var expired *webSession
	if ws != nil && !w.now().Before(ws.expires) {
		delete(w.sessions, token)
		expired, ws = ws, nil
	}
	w.mu.Unlock()
	if expired != nil {
		expired.close()
	}
	return ws
}

func (w *webUI) dropSession(token string) {
	w.mu.Lock()
	ws := w.sessions[token]
	delete(w.sessions, token)
	w.mu.Unlock()
	if ws != nil {
		ws.close()
	}
}

// pruneSessions closes signed-in browsers whose 12 hours are up, freeing
// their view connections for new logins.
func (w *webUI) pruneSessions() {
	now := w.now()
	w.mu.Lock()
	var expired []*webSession
	for token, ws := range w.sessions {
		if !now.Before(ws.expires) {
			delete(w.sessions, token)
			expired = append(expired, ws)
		}
	}
	w.mu.Unlock()
	for _, ws := range expired {
		ws.close()
	}
}

func (w *webUI) closeAll() {
	w.mu.Lock()
	sessions := w.sessions
	w.sessions = map[string]*webSession{}
	w.codes = map[string]webCode{}
	w.mu.Unlock()
	for _, ws := range sessions {
		ws.close()
	}
}

// visible says whether a browser signed in through stamp may watch session
// id: always the session's own wall (common only), and on a shared instance
// only a session that chat owns (or a subagent under it). A single-user
// instance is one person, so every common interactive session is visible, as
// it is on the view socket.
func (w *webUI) visible(stamp, id string) bool {
	rec, err := w.srv.st.Session(w.srv.base, id)
	if err != nil || rec.Scope != "common" || rec.Kind == "chat" {
		return false
	}
	root, err := w.srv.rootSession(w.srv.base, rec)
	if err != nil || root.Kind != "interactive" || root.Scope != "common" {
		return false
	}
	return w.srv.cfg.Gateway.SingleUser || root.Owner == stamp
}

// rootSession walks a session to its top-level ancestor (bounded against a
// broken parent chain).
func (s *Server) rootSession(ctx context.Context, rec store.Session) (store.Session, error) {
	for i := 0; rec.ParentID != "" && i < 32; i++ {
		p, err := s.st.Session(ctx, rec.ParentID)
		if err != nil {
			return store.Session{}, err
		}
		rec = p
	}
	return rec, nil
}

// ---- the chat command ----

// webCommand is /web: a one-use code for the read-only web view, scoped to
// what this chat may see.
func (h *chatHub) webCommand(cs *chatState) {
	s := h.srv
	if s.webui == nil {
		cs.say("The read-only web view is not enabled on this instance.")
		return
	}
	code := s.webui.issueCode(cs.stamp)
	if code == "" {
		cs.say("That did not work: could not make a web view code.")
		return
	}
	link := "Read-only web view"
	if u := strings.TrimSpace(s.cfg.WebUI.URL); u != "" {
		link += ": " + strings.TrimRight(u, "/") + "/"
	}
	cs.say(link)
	// A bare code message copies cleanly on iOS Signal, where a link in the
	// same message takes over long-press.
	cs.say(splitWebCode(code))
}

// webMarkdown is the TUI's markdown parser and extensions (internal/tui), with
// goldmark's safe HTML renderer: raw HTML in model output is omitted and
// dangerous link targets are dropped.
var webMarkdown = goldmark.New(goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.Linkify))

// markdownHTML renders an assistant message's markdown as HTML.
func markdownHTML(src string) string {
	if strings.TrimSpace(src) == "" {
		return ""
	}
	var b bytes.Buffer
	if err := webMarkdown.Convert([]byte(src), &b); err != nil {
		return ""
	}
	return b.String()
}

// webMessage copies a message object and adds html: the assistant's markdown
// content rendered the way the TUI renders it. Other roles stay plain text
// (the TUI draws user text, reasoning and tool output as text).
func webMessage(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	if role, _ := out["role"].(string); role == "assistant" {
		if content, _ := out["content"].(string); strings.TrimSpace(content) != "" {
			out["html"] = markdownHTML(content)
		}
	}
	return out
}

// attachForWeb adds the rendered html to every message of an attach reply.
func attachForWeb(attach map[string]any) map[string]any {
	if arr, ok := attach["messages"].([]any); ok {
		for i, item := range arr {
			if m, ok := item.(map[string]any); ok {
				arr[i] = webMessage(m)
			}
		}
	}
	return attach
}

// eventForWeb adds the rendered html to a message event's message, on a copy
// of the params so other subscribers of the same event are untouched.
func eventForWeb(ev client.Event) any {
	if ev.Kind != "message" {
		return ev.Params
	}
	m, ok := ev.Params["message"].(map[string]any)
	if !ok {
		return ev.Params
	}
	p := make(map[string]any, len(ev.Params))
	for k, v := range ev.Params {
		p[k] = v
	}
	p["message"] = webMessage(m)
	return p
}

// ---- the HTTP side ----

func (w *webUI) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", w.index)
	mux.HandleFunc("POST /api/login", w.login)
	mux.HandleFunc("GET /api/me", w.authed(w.apiMe))
	mux.HandleFunc("POST /api/logout", w.authed(w.apiLogout))
	mux.HandleFunc("GET /api/sessions", w.authed(w.apiSessions))
	mux.HandleFunc("GET /api/sessions/{id}/history", w.authed(w.apiHistory))
	mux.HandleFunc("GET /api/sessions/{id}/stream", w.authed(w.apiStream))
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("X-Content-Type-Options", "nosniff")
		rw.Header().Set("X-Frame-Options", "DENY")
		rw.Header().Set("Referrer-Policy", "no-referrer")
		rw.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		mux.ServeHTTP(rw, r)
	})
}

func writeJSON(rw http.ResponseWriter, status int, v any) {
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(status)
	_ = json.NewEncoder(rw).Encode(v)
}

func writeRPCError(rw http.ResponseWriter, err error) {
	var re *client.Error
	if errors.As(err, &re) {
		status := http.StatusBadGateway
		switch re.Code {
		case codeNotFound:
			status = http.StatusNotFound
		case codeReadOnly, codeNotDriver:
			status = http.StatusForbidden
		}
		writeJSON(rw, status, map[string]any{"error": re.Message})
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	writeJSON(rw, http.StatusBadGateway, map[string]any{"error": err.Error()})
}

func (w *webUI) index(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	_, _ = rw.Write(webPage)
}

func (w *webUI) authed(h func(http.ResponseWriter, *http.Request, *webSession)) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		var token string
		if c, err := r.Cookie(webCookieName); err == nil {
			token = c.Value
		}
		ws := w.session(token)
		if ws == nil {
			writeJSON(rw, http.StatusUnauthorized, map[string]any{"error": "login required"})
			return
		}
		h(rw, r, ws)
	}
}

func requestIsHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// cookiePath scopes the browser's login cookie to the web view's public path
// (from [webui] url), so two instances behind one hostname do not overwrite
// each other's login.
func (w *webUI) cookiePath() string {
	u := strings.TrimSpace(w.srv.cfg.WebUI.URL)
	if u == "" {
		return "/"
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return "/"
	}
	p := strings.TrimSuffix(parsed.Path, "/")
	if p == "" || !strings.HasPrefix(p, "/") {
		return "/"
	}
	return p
}

func (w *webUI) login(rw http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(rw, r.Body, webMaxBody)
	var p struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	stamp, ok := w.consumeCode(p.Code)
	if !ok {
		writeJSON(rw, http.StatusUnauthorized, map[string]any{"error": "That code is not valid or has expired."})
		return
	}
	w.pruneSessions()
	ws, err := w.newSession(stamp)
	if err != nil {
		writeJSON(rw, http.StatusServiceUnavailable, map[string]any{"error": "Could not open a viewer connection."})
		return
	}
	http.SetCookie(rw, &http.Cookie{
		Name: webCookieName, Value: ws.token, Path: w.cookiePath(), HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(r), MaxAge: int(webSessionTTL / time.Second),
	})
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "read_only": true})
}

func (w *webUI) apiMe(rw http.ResponseWriter, r *http.Request, ws *webSession) {
	writeJSON(rw, http.StatusOK, map[string]any{"read_only": true, "instance": w.srv.cfg.Daemon.Instance})
}

func (w *webUI) apiLogout(rw http.ResponseWriter, r *http.Request, ws *webSession) {
	w.dropSession(ws.token)
	http.SetCookie(rw, &http.Cookie{
		Name: webCookieName, Value: "", Path: w.cookiePath(), HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(r), MaxAge: -1,
	})
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true})
}

func (w *webUI) apiSessions(rw http.ResponseWriter, r *http.Request, ws *webSession) {
	var res struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := ws.c.Call(r.Context(), "session.list", map[string]any{"kinds": []string{"interactive"}, "limit": webListLimit}, &res); err != nil {
		writeRPCError(rw, err)
		return
	}
	out := make([]map[string]any, 0, len(res.Sessions))
	for _, s := range res.Sessions {
		id, _ := s["id"].(string)
		if w.visible(ws.stamp, id) {
			out = append(out, s)
		}
	}
	writeJSON(rw, http.StatusOK, map[string]any{"sessions": out, "instance": w.srv.cfg.Daemon.Instance})
}

func (w *webUI) apiHistory(rw http.ResponseWriter, r *http.Request, ws *webSession) {
	id := r.PathValue("id")
	if !w.visible(ws.stamp, id) {
		writeJSON(rw, http.StatusNotFound, map[string]any{"error": "no such session"})
		return
	}
	params := map[string]any{"session": id, "limit": webHistoryLimit}
	if v := r.URL.Query().Get("before"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			params["before_seq"] = n
		}
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			params["limit"] = n
		}
	}
	var res struct {
		Messages   []map[string]any `json:"messages"`
		MoreBefore bool             `json:"more_before"`
	}
	if err := ws.c.Call(r.Context(), "session.history", params, &res); err != nil {
		writeRPCError(rw, err)
		return
	}
	msgs := make([]map[string]any, len(res.Messages))
	for i, m := range res.Messages {
		msgs[i] = webMessage(m)
	}
	writeJSON(rw, http.StatusOK, map[string]any{"messages": msgs, "more_before": res.MoreBefore})
}

// apiStream is one SSE stream for one watched session. Subscribing to the
// browser session's event fan-out happens before session.attach, so the
// running turn's tail events that follow the attach reply are not lost; the
// first SSE event is the attach reply (session and history), then every live
// event of this session in order.
func (w *webUI) apiStream(rw http.ResponseWriter, r *http.Request, ws *webSession) {
	id := r.PathValue("id")
	if !w.visible(ws.stamp, id) {
		writeJSON(rw, http.StatusNotFound, map[string]any{"error": "no such session"})
		return
	}
	fl, ok := rw.(http.Flusher)
	if !ok {
		writeJSON(rw, http.StatusInternalServerError, map[string]any{"error": "streaming unsupported"})
		return
	}
	subID, ch := ws.subscribe()
	defer ws.unsubscribe(subID)

	params := map[string]any{"session": id, "as": "viewer", "limit": webHistoryLimit}
	if v := r.URL.Query().Get("after_seq"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			params["after_seq"] = n
		}
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ws.c.Call(ctx, "session.detach", map[string]any{"session": id}, nil)
	}()
	var attach map[string]any
	if err := ws.c.Call(r.Context(), "session.attach", params, &attach); err != nil {
		writeRPCError(rw, err)
		return
	}
	attachForWeb(attach)

	h := rw.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	rw.WriteHeader(http.StatusOK)
	writeSSE(rw, fl, "attach", attach)

	keep := time.NewTicker(webKeepAlive)
	defer keep.Stop()
	var mdLive strings.Builder
	lastMD := time.Time{}
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.Session != id {
				continue
			}
			writeSSE(rw, fl, ev.Kind, eventForWeb(ev))
			switch ev.Kind {
			case "turn.start":
				mdLive.Reset()
				lastMD = time.Time{}
			case "assistant.delta":
				if text, _ := ev.Params["text"].(string); text != "" {
					mdLive.WriteString(text)
					if now := time.Now(); now.Sub(lastMD) >= webMarkdownEvery {
						lastMD = now
						writeSSE(rw, fl, "assistant.html", map[string]any{"html": markdownHTML(mdLive.String())})
					}
				}
			case "message":
				if m, ok := ev.Params["message"].(map[string]any); ok {
					if role, _ := m["role"].(string); role == "assistant" {
						mdLive.Reset()
						lastMD = time.Time{}
					}
				}
			}
		case <-keep.C:
			fmt.Fprint(rw, ": keepalive\n\n")
			fl.Flush()
		}
	}
}

func writeSSE(rw http.ResponseWriter, fl http.Flusher, event string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	fmt.Fprintf(rw, "event: %s\ndata: %s\n\n", event, b)
	fl.Flush()
}
