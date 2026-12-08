package state

import (
	"testing"

	"github.com/sevana-ou/vq-db/internal/model"
)

func tt(callID string, ts int64, final bool, score float64) model.TurnTaking {
	return model.TurnTaking{CallID: callID, Timestamp: ts, Final: final,
		Parties: []model.TurnTakingParty{{HasScore: true, Score: score, Turns: 3}}}
}

func TestTurnTakingCacheUpdateAndGet(t *testing.T) {
	c := NewTurnTakingCache()
	if _, ok := c.Get("c1"); ok {
		t.Fatal("empty cache answered")
	}
	c.Update(tt("c1", 1000, false, 0.5))
	c.Update(tt("c1", 2000, false, 0.8))
	got, ok := c.Get("c1")
	if !ok || got.Timestamp != 2000 || got.Parties[0].Score != 0.8 {
		t.Fatalf("got %+v %v", got, ok)
	}
	// The returned parties are a copy.
	got.Parties[0].Score = 0
	if again, _ := c.Get("c1"); again.Parties[0].Score != 0.8 {
		t.Error("Get exposed the cached slice")
	}
	c.Update(model.TurnTaking{}) // no call id: ignored
	if c.Len() != 1 {
		t.Errorf("len %d", c.Len())
	}
}

func TestTurnTakingCacheFinalNotReplaced(t *testing.T) {
	c := NewTurnTakingCache()
	c.Update(tt("c1", 1000, true, 0.9))
	c.Update(tt("c1", 2000, false, 0.1))
	if got, _ := c.Get("c1"); !got.Final || got.Timestamp != 1000 {
		t.Errorf("final replaced: %+v", got)
	}
	c.Update(tt("c1", 3000, true, 0.2))
	if got, _ := c.Get("c1"); got.Timestamp != 3000 {
		t.Errorf("later final not taken: %+v", got)
	}
}

func TestTurnTakingCacheChangedClosesOnUpdate(t *testing.T) {
	c := NewTurnTakingCache()
	ch := c.Changed()
	select {
	case <-ch:
		t.Fatal("closed before any update")
	default:
	}
	c.Update(tt("c1", 1000, false, 0.5))
	select {
	case <-ch:
	default:
		t.Fatal("not closed by the update")
	}
	if c.Changed() == ch {
		t.Error("channel not replaced")
	}
	// An ignored update (non-final after final) wakes nobody.
	c.Update(tt("c1", 1000, true, 0.5))
	ch = c.Changed()
	c.Update(tt("c1", 2000, false, 0.5))
	select {
	case <-ch:
		t.Error("woken by an ignored update")
	default:
	}
}

func TestTurnTakingCachePrune(t *testing.T) {
	c := NewTurnTakingCache()
	now := int64(1_000_000_000)
	c.now = func() int64 { return now }
	c.Update(tt("final", 1, true, 0.5))
	c.Update(tt("running", 1, false, 0.5))
	now += turnTakingKeepFinalMs + 1
	c.Update(tt("new", 1, false, 0.5))
	if _, ok := c.Get("final"); ok {
		t.Error("old final kept")
	}
	if _, ok := c.Get("running"); !ok {
		t.Error("running call dropped too early")
	}
	now += turnTakingKeepRunningMs
	c.Update(tt("newer", 1, false, 0.5))
	if _, ok := c.Get("running"); ok {
		t.Error("stale running call kept")
	}
	if _, ok := c.Get("newer"); !ok {
		t.Error("the call just added was dropped")
	}
}

func TestTurnTakingCacheCap(t *testing.T) {
	c := NewTurnTakingCache()
	now := int64(0)
	c.now = func() int64 { now++; return now }
	for i := 0; i <= turnTakingMaxCalls; i++ {
		c.Update(tt(string(rune('a'+i%26))+itoa(i), 1, false, 0.5))
	}
	if n := c.Len(); n > turnTakingMaxCalls || n < turnTakingMaxCalls/2-1 {
		t.Errorf("len %d after overflow", n)
	}
}

func itoa(i int) string { return decimalString(uint64(i)) }
