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
