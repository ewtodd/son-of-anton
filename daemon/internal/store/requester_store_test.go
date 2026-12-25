package store_test

// In a group chat several people share, a queued message keeps who it is
// from, and an agent keeps whom it works for until its owner changes.

import (
	"testing"
	"time"

	"github.com/ewtodd/son-of-anton/daemon/internal/store"
)

func TestAQueuedMessageKeepsItsSenders(t *testing.T) {
	st := newStore(t)
	s, _ := st.CreateSession(ctx, store.Session{Kind: "chat", Scope: "gateway", Chat: "signal:group:g"})
	if _, err := st.QueuePushFrom(ctx, s.ID, "user", "Alice: hi", time.Now(), nil, []string{"Alice", "Bob"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.QueuePushAt(ctx, s.ID, "user", "plain", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	items, err := st.QueueItems(ctx, s.ID)
	if err != nil || len(items) != 2 {
		t.Fatalf("the queue = %+v, %v", items, err)
	}
	if !equal(items[0].Senders, []string{"Alice", "Bob"}) || items[1].Senders != nil {
		t.Fatalf("the senders = %q, %q", items[0].Senders, items[1].Senders)
	}
}

func TestAnAgentsRequesterGoesWithItsOwner(t *testing.T) {
	st := newStore(t)
	w, _ := st.CreateSession(ctx, store.Session{Kind: "interactive", Owner: "signal:group:g"})
	if who, err := st.Requester(ctx, w.ID); err != nil || who != nil {
		t.Fatalf("a new agent works for %q, %v", who, err)
	}
	if err := st.SetRequester(ctx, w.ID, []string{"Alice"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRequester(ctx, w.ID, []string{"Bob"}); err != nil {
		t.Fatal(err)
	}
	if who, err := st.Requester(ctx, w.ID); err != nil || !equal(who, []string{"Bob"}) {
		t.Fatalf("the agent works for %q, %v", who, err)
	}
	if err := st.SetOwner(ctx, w.ID, "signal:group:h"); err != nil {
		t.Fatal(err)
	}
	if who, err := st.Requester(ctx, w.ID); err != nil || who != nil {
		t.Fatalf("after a new owner the agent works for %q, %v", who, err)
	}
	if who, err := st.Requester(ctx, "nope"); err != nil || who != nil {
		t.Fatalf("an unknown session works for %q, %v", who, err)
	}
}
