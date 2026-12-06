package route

import (
	"strings"
	"testing"
	"time"

	"github.com/marcosfons/dbmap/internal/config"
)

func TestBlockedSpeaksToPersonAndAgent(t *testing.T) {
	b := &Blocked{Target: "erp.dev", What: "NetBird is down", Why: "only reachable over NetBird", Fix: "netbird up"}
	if s := b.Error(); !strings.HasPrefix(s, "dbmap: CANNOT REACH erp.dev - NetBird is down.") || !strings.Contains(s, "fix (person): netbird up") || !strings.Contains(s, "agent: stop here and ask") {
		t.Fatal(s)
	}
	b.Person, b.Answered = `chose Stop on the alert and wrote: "use local"`, true
	if s := b.Error(); !strings.Contains(s, `person: chose Stop on the alert and wrote: "use local"`) || !strings.Contains(s, "do not retry") || strings.Contains(s, "ask the person") {
		t.Fatal(s)
	}
}

func TestAlertMode(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("DISPLAY", ":0")
	tg := &config.Target{Alert: AlertDialog}
	t.Setenv("DBMAP_ALERT", "")
	if AlertMode(tg, true) != AlertOff {
		t.Error("a person at a terminal reads the block itself")
	}
	t.Setenv("DBMAP_ALERT", "off")
	if AlertMode(tg, false) != AlertOff {
		t.Error("DBMAP_ALERT=off must win over the config")
	}
	t.Setenv("DBMAP_ALERT", "bogus")
	if AlertMode(tg, false) != AlertOff {
		t.Error("an unknown mode is off")
	}
}

func TestLastAnswerIsPerTargetAndFresh(t *testing.T) {
	t.Setenv("DBMAP_HOME", t.TempDir())
	before := time.Now().Add(-time.Second)
	saveAnswer("erp.dev", false, `chose Stop on the alert and wrote: "later"`)
	if a, ok := lastAnswer("erp.dev", before); !ok || a.retry || !strings.Contains(a.text, "later") {
		t.Fatalf("%+v %v", a, ok)
	}
	if _, ok := lastAnswer("erp.prod", before); ok {
		t.Error("an answer about another target must not count")
	}
	if _, ok := lastAnswer("erp.dev", time.Now().Add(time.Second)); ok {
		t.Error("an answer older than the call must not count")
	}
}

func TestCustomCheckOffersItsRunCommand(t *testing.T) {
	b := custom(t.Context(), "office-vpn", config.Check{Cmd: "false", Why: "the servers answer only inside the office VPN", Run: "true"})
	if b == nil || b.Run != "true" || b.Fix != "true" {
		t.Fatalf("%+v", b)
	}
	if custom(t.Context(), "ok", config.Check{Cmd: "echo Connected", OK: "^Connected"}) != nil {
		t.Error("a passing check must not block")
	}
}

func TestPreconditionsCacheOnlyWhatPassed(t *testing.T) {
	t.Setenv("DBMAP_HOME", t.TempDir())
	tg := &config.Target{Project: "p", DB: "a", Env: "dev", Needs: []string{"vpn"}, Checks: map[string]config.Check{"vpn": {Cmd: "true"}}}
	if b, cached := Preconditions(t.Context(), tg, true); b != nil || cached {
		t.Fatalf("first run: %v %v", b, cached)
	}
	tg.Checks["vpn"] = config.Check{Cmd: "false"}
	if b, cached := Preconditions(t.Context(), tg, true); b != nil || !cached {
		t.Fatalf("a pass within the minute is reused: %v %v", b, cached)
	}
	if b, _ := Preconditions(t.Context(), tg, false); b == nil || b.Target != "a.dev" {
		t.Fatalf("without the cache the check runs: %v", b)
	}
	if _, cached := Preconditions(t.Context(), tg, true); cached {
		t.Fatal("a failure clears the cached pass")
	}
}
