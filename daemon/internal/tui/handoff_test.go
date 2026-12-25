package tui_test

import (
	"strings"
	"testing"

	"github.com/ewtodd/son-of-anton/daemon/internal/fakellm"
	"github.com/ewtodd/son-of-anton/daemon/internal/signalfake"
	"github.com/ewtodd/son-of-anton/daemon/internal/tui"
)

// /handoff gives the session to Signal and leaves the TUI open watching; the
// terminal is no longer the driver until /pickup takes it back.
func TestHandoffStaysOpenAndPickupTakesItBack(t *testing.T) {
	const account, group = "+15550000000", "gW"
	sig := signalfake.New(t)
	t.Setenv("SIGNAL_HTTP_URL", sig.URL)
	t.Setenv("SIGNAL_ACCOUNT", account)
	t.Setenv("SIGNAL_ALLOWED_USERS", account)
	t.Setenv("SIGNAL_GROUP_ALLOWED_USERS", group)
	t.Setenv("SIGNAL_DM_MODE", "ignore")
	t.Setenv("SIGNAL_REQUIRE_MENTION", "")
	t.Setenv("SON_OF_ANTON_GATEWAY_LOCK_DIR", t.TempDir())
	fake := fakellm.New(t,
		fakellm.Turn{When: "You are fiona, the front desk", Content: "Hello."},
		fakellm.Turn{When: "start at the desk", Content: "desk work done"},
		fakellm.Turn{When: "back at the desk", Content: "desk work again"},
	)
	d := newDaemon(t, fake)
	restartWith(t, d, "\n[daemon]\nsignal = true\n\n[gateway]\nsingle_user = true\n")
	sig.WaitConnected(t)
	sig.Push(signalfake.OwnerInGroup(account, group, "hello", 1_700_000_000_001))
	said := func(text string) func(signalfake.Sent) bool {
		return func(m signalfake.Sent) bool { return m.Text == text }
	}
	sig.WaitSend(t, "the greeting", said("Hello."))

	a := open(t, d, tui.Options{})
	send(a, "start at the desk")
	waitScreen(t, a, "desk work done")
	idle(t, a)
	id := a.Session()
	send(a, "/handoff")
	waitScreen(t, a, "Handed session "+id+" to Signal", "stays open watching", "/pickup takes it back")
	sig.WaitSend(t, "the handoff notice", func(m signalfake.Sent) bool {
		return strings.Contains(m.Text, "handed to Signal") && strings.Contains(m.Text, id)
	})

	// While handed over this terminal is only watching: a message it is given
	// runs nothing, and says how to take the session back.
	before := fake.Count()
	send(a, "not now")
	waitScreen(t, a, "This session is handed to Signal", "/pickup takes it back")
	if fake.Count() != before {
		t.Fatalf("a message in the watching terminal reached the model (%d -> %d)", before, fake.Count())
	}

	send(a, "/pickup")
	waitScreen(t, a, "Took session "+id+" back from Signal")
	send(a, "back at the desk")
	waitScreen(t, a, "desk work again")
}

func TestHandoffSaysWhyItCannot(t *testing.T) {
	fake := fakellm.New(t)
	d := newDaemon(t, fake)
	a := open(t, d, tui.Options{})
	send(a, "/handoff")
	waitScreen(t, a, "/handoff: ", "Signal")
	idle(t, a) // still here
}
