package server

import (
	"strings"
	"testing"
	"time"

	"github.com/ewtodd/son-of-anton/daemon/internal/config"
)

func TestWebCodeIsOneUseAndExpires(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	w := &webUI{codes: map[string]webCode{}, sessions: map[string]*webSession{}, now: func() time.Time { return now }}
	code := w.issueCode("signal:group:g")
	if len(code) != webCodeLen || strings.ContainsAny(code, "01IO") {
		t.Fatalf("a code = %q", code)
	}
	// As typed on a phone: lowercase, hyphenated.
	typed := strings.ToLower(code[:4] + "-" + code[4:])
	if stamp, ok := w.consumeCode(typed); !ok || stamp != "signal:group:g" {
		t.Fatalf("consuming %q = %q, %v", typed, stamp, ok)
	}
	if _, ok := w.consumeCode(code); ok {
		t.Fatal("a code was spent twice")
	}
	code = w.issueCode("signal:group:g")
	now = now.Add(webCodeTTL + time.Second)
	if _, ok := w.consumeCode(code); ok {
		t.Fatal("an expired code was accepted")
	}
	if _, ok := w.codes[code]; ok {
		t.Fatal("an expired code was left in the store")
	}
}

func TestWebCookiePathFollowsThePublicURL(t *testing.T) {
	for _, c := range []struct{ url, want string }{
		{"", "/"},
		{"https://soa.ethanwtodd.com/", "/"},
		{"https://soa.ethanwtodd.com/ricky/", "/ricky"},
		{"https://soa.ethanwtodd.com/ricky", "/ricky"},
		{"not a url", "/"},
	} {
		cfg := &config.Config{}
		cfg.WebUI.URL = c.url
		w := &webUI{srv: &Server{cfg: cfg}}
		if got := w.cookiePath(); got != c.want {
			t.Errorf("cookiePath(%q) = %q, want %q", c.url, got, c.want)
		}
	}
}

func TestWebMessageRendersAssistantMarkdownSafely(t *testing.T) {
	m := webMessage(map[string]any{
		"role":    "assistant",
		"content": "## Title\n\n**bold** and `code`\n\n- one\n- two\n\n<script>alert(1)</script>\n\n[x](javascript:alert(2))",
	})
	html, _ := m["html"].(string)
	for _, want := range []string{"<h2>Title</h2>", "<strong>bold</strong>", "<code>code</code>", "<li>one</li>"} {
		if !strings.Contains(html, want) {
			t.Errorf("rendered html lacks %q:\n%s", want, html)
		}
	}
	for _, bad := range []string{"<script>alert(1)</script>", "javascript:alert(2)"} {
		if strings.Contains(html, bad) {
			t.Errorf("rendered html carries %q:\n%s", bad, html)
		}
	}
	if m["content"] != "## Title\n\n**bold** and `code`\n\n- one\n- two\n\n<script>alert(1)</script>\n\n[x](javascript:alert(2))" {
		t.Errorf("content changed: %q", m["content"])
	}
	u := webMessage(map[string]any{"role": "user", "content": "**not markdown**"})
	if _, ok := u["html"]; ok {
		t.Error("a user message got rendered markdown")
	}
	if len(u) != 2 {
		t.Errorf("user message = %v", u)
	}
}
