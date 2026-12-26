package server_test

// The read-only web view: /web in Signal gives a one-use code; a browser
// trades it for a cookie and then lists, reads and streams the sessions that
// chat may see. Nothing in the HTTP surface can write to a session.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ewtodd/son-of-anton/daemon/internal/fakellm"
	"github.com/ewtodd/son-of-anton/daemon/internal/signalfake"
)

// webExtra is the config of a web view listening on addr, with url as its
// public base.
func webExtra(addr, url string) string {
	return fmt.Sprintf("[webui]\nlisten = %q\nurl = %q\n", addr, url)
}

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func waitHTTPUp(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(waitFor)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/api/me")
		if err == nil {
			_ = resp.Body.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the web view at %s never came up", base)
}

func newWebClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, Timeout: 10 * time.Second}
}

// webLogin signs in with code; it returns the response and its Set-Cookie.
func webLogin(t *testing.T, hc *http.Client, base, code string) (*http.Response, []*http.Cookie) {
	t.Helper()
	resp, err := hc.Post(base+"/api/login", "application/json", strings.NewReader(`{"code":"`+code+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp, resp.Cookies()
}

var webCodeRe = regexp.MustCompile(`^([A-Z2-9]{4}-[A-Z2-9]{4})$`)

func webCode(t *testing.T, m signalfake.Sent) string {
	t.Helper()
	sub := webCodeRe.FindStringSubmatch(strings.TrimSpace(m.Text))
	if sub == nil {
		t.Fatalf("the /web code message = %q", m.Text)
	}
	return sub[1]
}

func webCodeMessage(t *testing.T, r *chatRig, group string) signalfake.Sent {
	t.Helper()
	return r.sig.WaitSend(t, "a standalone web view code", func(m signalfake.Sent) bool {
		return m.To == "group:"+group && webCodeRe.MatchString(strings.TrimSpace(m.Text))
	})
}

func webGetJSON(t *testing.T, hc *http.Client, url string, out any) int {
	t.Helper()
	resp, err := hc.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("%s: %v", url, err)
		}
	}
	return resp.StatusCode
}

func TestWebViewIsOffWithoutConfig(t *testing.T) {
	fake := fakellm.New(t)
	r := newChatRig(t, fake, singleUser)
	r.say("/web")
	r.reply(sigGroup, "The read-only web view is not enabled on this instance.")
	r.quiet(0)
}

func TestWebViewCodeLoginAndHistory(t *testing.T) {
	addr := freeTCPAddr(t)
	base := "http://" + addr
	fake := fakellm.New(t, fakellm.Turn{Content: "**web answer**"})
	r := newChatRig(t, fake, singleUser+webExtra(addr, "http://example.test/"))
	waitHTTPUp(t, base)

	// The Signal chat gets the URL and then the bare one-use code in its own
	// message, so mobile clients can copy the code without the link.
	r.say("/web")
	r.replyLike(sigGroup, "Read-only web view: http://example.test/")
	code := webCode(t, webCodeMessage(t, r, sigGroup))
	r.quiet(0) // a command never reaches the model

	// A browser with no cookie gets nothing.
	if st := webGetJSON(t, newWebClient(t), base+"/api/me", nil); st != http.StatusUnauthorized {
		t.Fatalf("/api/me without a cookie = %d, want 401", st)
	}
	hc := newWebClient(t)
	if resp, _ := webLogin(t, hc, base, "WRONG-CODE"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a wrong code = %d, want 401", resp.StatusCode)
	}
	resp, cookies := webLogin(t, hc, base, code)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d", resp.StatusCode)
	}
	if len(cookies) != 1 || cookies[0].Name != "soa_view" || !cookies[0].HttpOnly || cookies[0].Path != "/" {
		t.Fatalf("the login cookie = %+v", cookies)
	}
	// The code is spent.
	if resp, _ := webLogin(t, newWebClient(t), base, code); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a reused code = %d, want 401", resp.StatusCode)
	}
	var me map[string]any
	if st := webGetJSON(t, hc, base+"/api/me", &me); st != http.StatusOK || me["read_only"] != true {
		t.Fatalf("/api/me = %d %v", st, me)
	}

	// One terminal session with a turn is listed, readable and its history is
	// served, all read-only.
	c := r.h.dial()
	dir := t.TempDir()
	id := c.create(dir)
	c.attach(id, "driver")
	c.send(id, "web question")
	c.turn()
	var list struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if st := webGetJSON(t, hc, base+"/api/sessions", &list); st != http.StatusOK {
		t.Fatalf("/api/sessions = %d", st)
	}
	found := false
	for _, s := range list.Sessions {
		if str(s, "id") == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("the session list does not hold %s: %v", id, list.Sessions)
	}
	var hist struct {
		Messages []map[string]any `json:"messages"`
	}
	if st := webGetJSON(t, hc, base+"/api/sessions/"+id+"/history", &hist); st != http.StatusOK {
		t.Fatalf("/history = %d", st)
	}
	var texts []string
	for _, m := range hist.Messages {
		texts = append(texts, str(m, "content"))
	}
	joined := strings.Join(texts, "\n")
	if !strings.Contains(joined, "web question") || !strings.Contains(joined, "**web answer**") {
		t.Fatalf("history = %q", joined)
	}
	// The assistant's markdown comes rendered the way the TUI renders it.
	var rendered bool
	for _, m := range hist.Messages {
		if str(m, "role") == "assistant" && strings.Contains(str(m, "html"), "<strong>web answer</strong>") {
			rendered = true
		}
	}
	if !rendered {
		t.Fatalf("history carries no rendered assistant markdown: %v", hist.Messages)
	}
	// A session that does not exist is a 404, not a daemon error.
	if st := webGetJSON(t, hc, base+"/api/sessions/nope/history", nil); st != http.StatusNotFound {
		t.Fatalf("unknown session history = %d, want 404", st)
	}
}

// An SSE stream first sends the attach snapshot, then the session's live
// events as its turn runs.
func TestWebViewStreamsLiveEvents(t *testing.T) {
	addr := freeTCPAddr(t)
	base := "http://" + addr
	fake := fakellm.New(t,
		fakellm.Turn{Content: "first answer"},
		fakellm.Turn{Content: "**second answer**"},
	)
	r := newChatRig(t, fake, singleUser+webExtra(addr, base+"/"))
	waitHTTPUp(t, base)
	r.say("/web")
	r.replyLike(sigGroup, "Read-only web view: "+base+"/")
	code := webCode(t, webCodeMessage(t, r, sigGroup))
	hc := newWebClient(t)
	if resp, _ := webLogin(t, hc, base, code); resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d", resp.StatusCode)
	}

	c := r.h.dial()
	id := c.create(t.TempDir())
	c.attach(id, "driver")
	c.send(id, "first question")
	c.turn()

	streamCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(streamCtx, "GET", base+"/api/sessions/"+id+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	// No timeout on the streaming client: the body is meant to stay open.
	stream := &http.Client{Jar: hc.Jar}
	resp, err := stream.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	events := make(chan [2]string, 128)
	go func() {
		defer close(events)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		var kind string
		for sc.Scan() {
			line := sc.Text()
			if ev, ok := strings.CutPrefix(line, "event: "); ok {
				kind = ev
			} else if data, ok := strings.CutPrefix(line, "data: "); ok {
				events <- [2]string{kind, data}
			}
		}
	}()
	next := func() [2]string {
		t.Helper()
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("the event stream closed")
			}
			return ev
		case <-time.After(waitFor):
			t.Fatal("no SSE event in time")
			return [2]string{}
		}
	}
	first := next()
	if first[0] != "attach" || !strings.Contains(first[1], "first answer") || !strings.Contains(first[1], "first question") {
		t.Fatalf("first event = %q %.200s", first[0], first[1])
	}

	c.send(id, "second question")
	c.turn()
	sawLiveHTML := false
	deadline := time.After(waitFor)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("the event stream closed before the second answer")
			}
			if ev[0] == "assistant.html" {
				var p map[string]any
				if json.Unmarshal([]byte(ev[1]), &p) == nil && strings.Contains(str(p, "html"), "<strong>second answer</strong>") {
					sawLiveHTML = true
				}
			}
			if ev[0] == "message" && strings.Contains(ev[1], "second answer") {
				var p map[string]any
				if err := json.Unmarshal([]byte(ev[1]), &p); err != nil {
					t.Fatal(err)
				}
				m, _ := p["message"].(map[string]any)
				if !strings.Contains(str(m, "html"), "<strong>second answer</strong>") {
					t.Fatalf("the live message carries no rendered html: %q", ev[1])
				}
				if !sawLiveHTML {
					t.Fatal("no rendered live markdown arrived before the committed message")
				}
				cancel()
				return
			}
		case <-deadline:
			t.Fatal("the live stream did not carry the second answer")
		}
	}
}

// On a shared instance a code from one group reaches only that group's
// agents; another chat's session is a 404 even when its id is known.
func TestWebViewIsScopedToTheChatThatMadeTheCode(t *testing.T) {
	addr := freeTCPAddr(t)
	base := "http://" + addr
	fake := fakellm.New(t,
		fakellm.Turn{When: "one job", Content: "one done"},
		fakellm.Turn{When: "two job", Content: "two done"},
	)
	r := newChatRig(t, fake, sharedGroup+webExtra(addr, base+"/"))
	waitHTTPUp(t, base)

	r.sayIn(sigGroup, "/agents new "+t.TempDir())
	one := startedAgent(t, r.replyLike(sigGroup, "Agent started in "))
	r.sayIn(sigGroup, "one job")
	r.reply(sigGroup, "soa: one done")
	r.sayIn(sigGroup2, "/agents new "+t.TempDir())
	two := startedAgent(t, r.replyLike(sigGroup2, "Agent started in "))
	r.sayIn(sigGroup2, "two job")
	r.reply(sigGroup2, "soa: two done")

	r.sayIn(sigGroup, "/web")
	r.replyLike(sigGroup, "Read-only web view: "+base+"/")
	code := webCode(t, webCodeMessage(t, r, sigGroup))
	hc := newWebClient(t)
	if resp, _ := webLogin(t, hc, base, code); resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d", resp.StatusCode)
	}
	var list struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if st := webGetJSON(t, hc, base+"/api/sessions", &list); st != http.StatusOK {
		t.Fatalf("/api/sessions = %d", st)
	}
	ids := map[string]bool{}
	for _, s := range list.Sessions {
		ids[str(s, "id")] = true
	}
	if !ids[one] || ids[two] {
		t.Fatalf("the ricky group's view shows %v; want only %s (not %s)", ids, one, two)
	}
	if st := webGetJSON(t, hc, base+"/api/sessions/"+two+"/history", nil); st != http.StatusNotFound {
		t.Fatalf("another chat's session history = %d, want 404", st)
	}
	if st := webGetJSON(t, hc, base+"/api/sessions/"+one+"/history", nil); st != http.StatusOK {
		t.Fatalf("own session history = %d, want 200", st)
	}
}
