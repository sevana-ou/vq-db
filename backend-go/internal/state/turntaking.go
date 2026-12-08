package state

import (
	"slices"
	"sync"
	"time"

	"github.com/sevana-ou/vq-db/internal/model"
)

// TurnTakingCache keeps vq-core's latest turn-taking estimate per SIP call in
// memory, for GET /agent_detection: the database copy of a running call is
// written at most every 5 s (db.Writer.AddTurnTaking), this one on every event
// (vq-core publishes about once a second). Updated by the bus goroutine, read
// by HTTP handlers; it writes nothing to the database.
type TurnTakingCache struct {
	mu        sync.Mutex
	calls     map[string]turnTakingEntry
	changed   chan struct{} // closed and replaced on every update
	now       func() int64
	lastPrune int64
}

type turnTakingEntry struct {
	estimate model.TurnTaking
	seenAt   int64 // local receive time, ms
}

// A final estimate is kept this long after it arrived; a running call's last
// estimate this long (its final never came: vq-core restarted, a lost event).
// Older calls are answered from the database.
const (
	turnTakingKeepFinalMs   = 10 * 60 * 1000
	turnTakingKeepRunningMs = 60 * 60 * 1000
	turnTakingPruneEveryMs  = 60 * 1000
	turnTakingMaxCalls      = 20000
)

// NewTurnTakingCache constructs an empty cache.
func NewTurnTakingCache() *TurnTakingCache {
	return &TurnTakingCache{
		calls:   map[string]turnTakingEntry{},
		changed: make(chan struct{}),
		now:     func() int64 { return time.Now().UnixMilli() },
	}
}

// Update stores an estimate, replacing the call's previous one. A final
// estimate is never replaced by a later non-final one (a stray event after the
// call ended), as in the database.
func (c *TurnTakingCache) Update(e model.TurnTaking) {
	if e.CallID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if old, ok := c.calls[e.CallID]; ok && old.estimate.Final && !e.Final {
		return
	}
	e.Parties = append([]model.TurnTakingParty(nil), e.Parties...)
	c.calls[e.CallID] = turnTakingEntry{estimate: e, seenAt: now}
	c.prune(now)
	close(c.changed)
	c.changed = make(chan struct{})
}

// Get returns the call's latest estimate, and whether the cache has one.
func (c *TurnTakingCache) Get(callID string) (model.TurnTaking, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.calls[callID]
	if !ok {
		return model.TurnTaking{}, false
	}
	out := e.estimate
	out.Parties = append([]model.TurnTakingParty(nil), out.Parties...)
	return out, true
}

// Changed returns a channel that is closed at the next Update of any call.
// Take it before Get so that no update between the two is missed.
func (c *TurnTakingCache) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

// Len is the number of calls held.
func (c *TurnTakingCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

// prune drops expired calls, at most once a minute unless the cache is over
// its cap. Called with mu held.
func (c *TurnTakingCache) prune(now int64) {
	over := len(c.calls) > turnTakingMaxCalls
	if !over && now-c.lastPrune < turnTakingPruneEveryMs && now >= c.lastPrune {
		return
	}
	c.lastPrune = now
	for id, e := range c.calls {
		keep := int64(turnTakingKeepRunningMs)
		if e.estimate.Final {
			keep = turnTakingKeepFinalMs
		}
		if now-e.seenAt > keep {
			delete(c.calls, id)
		}
	}
	if len(c.calls) <= turnTakingMaxCalls {
		return
	}
	// Still over the cap (a flood of live calls): drop the older half.
	times := make([]int64, 0, len(c.calls))
	for _, e := range c.calls {
		times = append(times, e.seenAt)
	}
	slices.Sort(times)
	cutoff := times[len(times)/2]
	for id, e := range c.calls {
		if e.seenAt < cutoff {
			delete(c.calls, id)
		}
	}
}
