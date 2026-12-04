package proxy

import (
	"testing"
	"time"
)

func TestBreakerHealthyToSuspect(t *testing.T) {
	b := NewBreakers()
	var pid int64 = 1
	model := "gpt-5"

	if s := b.GetState(routeKey{pid, model, "chat"}); s != BreakerHealthy {
		t.Fatalf("initial state = %d, want BreakerHealthy", s)
	}

	b.RecordFailure(routeKey{pid, model, "chat"})
	if s := b.GetState(routeKey{pid, model, "chat"}); s != BreakerHealthy {
		t.Fatalf("after 1 failure = %d, want BreakerHealthy", s)
	}

	b.RecordFailure(routeKey{pid, model, "chat"})
	if s := b.GetState(routeKey{pid, model, "chat"}); s != BreakerSuspect {
		t.Fatalf("after 2 failures = %d, want BreakerSuspect", s)
	}
}

func TestBreakerSuspectToOpen(t *testing.T) {
	b := NewBreakers()
	var pid int64 = 1
	model := "gpt-5"

	b.RecordFailure(routeKey{pid, model, "chat"})
	b.RecordFailure(routeKey{pid, model, "chat"})
	b.RecordFailure(routeKey{pid, model, "chat"})

	if s := b.GetState(routeKey{pid, model, "chat"}); s != BreakerOpen {
		t.Fatalf("after 3 failures = %d, want BreakerOpen", s)
	}
}

func TestBreakerOpenToHalfOpen(t *testing.T) {
	b := NewBreakers()
	var pid int64 = 1
	model := "gpt-5"

	// Drive to Open
	b.RecordFailure(routeKey{pid, model, "chat"})
	b.RecordFailure(routeKey{pid, model, "chat"})
	b.RecordFailure(routeKey{pid, model, "chat"})

	// Manually set cooldownUntil to past to simulate time passing
	e := b.getOrCreate(routeKey{pid, model, "chat"})
	e.mu.Lock()
	e.cooldownUntil = e.cooldownUntil.Add(-cooldownDuration - 1)
	e.mu.Unlock()

	if s := b.GetState(routeKey{pid, model, "chat"}); s != BreakerHalfOpen {
		t.Fatalf("after cooldown = %d, want BreakerHalfOpen", s)
	}
}

func TestBreakerHalfOpenSuccess(t *testing.T) {
	b := NewBreakers()
	var pid int64 = 1
	model := "gpt-5"

	b.ForceState(routeKey{pid, model, "chat"}, BreakerHalfOpen)

	b.RecordSuccess(routeKey{pid, model, "chat"})
	if s := b.GetState(routeKey{pid, model, "chat"}); s != BreakerHealthy {
		t.Fatalf("after halfopen success = %d, want BreakerHealthy", s)
	}
}

func TestBreakerHalfOpenFailure(t *testing.T) {
	b := NewBreakers()
	var pid int64 = 1
	model := "gpt-5"

	b.ForceState(routeKey{pid, model, "chat"}, BreakerHalfOpen)

	b.RecordFailure(routeKey{pid, model, "chat"})
	if s := b.GetState(routeKey{pid, model, "chat"}); s != BreakerOpen {
		t.Fatalf("after halfopen failure = %d, want BreakerOpen", s)
	}
}

func TestAcquireProbeAtomicity(t *testing.T) {
	b := NewBreakers()
	var pid int64 = 1
	model := "gpt-5"

	b.ForceState(routeKey{pid, model, "chat"}, BreakerHalfOpen)

	first := b.AcquireProbe(routeKey{pid, model, "chat"})
	second := b.AcquireProbe(routeKey{pid, model, "chat"})

	if !first {
		t.Error("first AcquireProbe should return true")
	}
	if second {
		t.Error("second AcquireProbe should return false")
	}
}

func TestBreakerForceState(t *testing.T) {
	b := NewBreakers()
	var pid int64 = 1
	model := "gpt-5"

	b.RecordFailure(routeKey{pid, model, "chat"})
	b.RecordFailure(routeKey{pid, model, "chat"})
	b.RecordFailure(routeKey{pid, model, "chat"})

	b.ForceState(routeKey{pid, model, "chat"}, BreakerHealthy)
	if s := b.GetState(routeKey{pid, model, "chat"}); s != BreakerHealthy {
		t.Fatalf("after ForceState(Healthy) = %d, want BreakerHealthy", s)
	}
}

func TestAcquireForceProbe(t *testing.T) {
	b := NewBreakers()
	var pid int64 = 1
	model := "gpt-5"

	// Healthy → no forced probe
	if b.AcquireForceProbe(routeKey{pid, model, "chat"}) {
		t.Error("AcquireForceProbe should be false when not open")
	}

	// Drive to Open
	b.RecordFailure(routeKey{pid, model, "chat"})
	b.RecordFailure(routeKey{pid, model, "chat"})
	b.RecordFailure(routeKey{pid, model, "chat"})
	if s := b.GetState(routeKey{pid, model, "chat"}); s != BreakerOpen {
		t.Fatalf("expected Open, got %d", s)
	}

	// First probe claims the slot; a concurrent second is rejected (single in-flight)
	if !b.AcquireForceProbe(routeKey{pid, model, "chat"}) {
		t.Error("first AcquireForceProbe on open should return true")
	}
	if b.AcquireForceProbe(routeKey{pid, model, "chat"}) {
		t.Error("second AcquireForceProbe should return false (probe in progress)")
	}

	// A failed probe keeps the slot held (RecordFailure in OPEN doesn't release it),
	// so the dead provider isn't re-probed until its cooldown elapses.
	b.RecordFailure(routeKey{pid, model, "chat"})
	if b.AcquireForceProbe(routeKey{pid, model, "chat"}) {
		t.Error("AcquireForceProbe should stay false after a failed probe within cooldown")
	}

	// Cooldown elapses → GetState transitions to HalfOpen and frees the slot.
	e := b.getOrCreate(routeKey{pid, model, "chat"})
	e.mu.Lock()
	e.cooldownUntil = e.cooldownUntil.Add(-cooldownDuration - 1)
	e.mu.Unlock()
	if s := b.GetState(routeKey{pid, model, "chat"}); s != BreakerHalfOpen {
		t.Fatalf("expected HalfOpen after cooldown, got %d", s)
	}
	if !b.AcquireProbe(routeKey{pid, model, "chat"}) {
		t.Error("half-open probe should be acquirable after cooldown released the slot")
	}
}

// ForceState overrides the breaker state directly. It is a test/diagnostic
// helper for constructing a known state — production code drives breaker
// transitions through Record{Success,Failure} and the time-based GetState
// transition, not through this method. Scheduled checks deliberately do NOT
// reset breakers: a proxy-observed failure is more recent than an 8h check, and
// the 60s cooldown re-admits a recovered provider fast enough on its own.
func (b *Breakers) ForceState(key routeKey, state BreakerState) {
	e := b.getOrCreate(key)
	e.mu.Lock()
	defer e.mu.Unlock()

	e.state = state
	e.epoch++
	e.forceAttempted = false
	if state == BreakerHealthy {
		e.failures = 0
	}
	if state == BreakerOpen {
		e.cooldownUntil = time.Now().Add(cooldownDuration)
	}
	e.probeInProgress = false
}

// Helpers construct completed requests in state-machine tests.
func (b *Breakers) testPermit(k routeKey) breakerPermit {
	e := b.getOrCreate(k)
	e.mu.Lock()
	defer e.mu.Unlock()
	return breakerPermit{entry: e, state: e.state, epoch: e.epoch, probe: e.probeInProgress || e.state == BreakerHalfOpen}
}
func (b *Breakers) RecordFailure(k routeKey) { b.testPermit(k).failure() }
func (b *Breakers) RecordSuccess(k routeKey) { b.testPermit(k).success() }
func (b *Breakers) AcquireForceProbe(k routeKey) bool {
	if b.GetState(k) != BreakerOpen {
		return false
	}
	_, ok := b.Admit(k, true)
	return ok
}
func (b *Breakers) AcquireProbe(k routeKey) bool {
	if b.GetState(k) != BreakerHalfOpen {
		return false
	}
	_, ok := b.Admit(k, false)
	return ok
}
func TestLateSuccessCannotCloseNewBreaker(t *testing.T) {
	b := NewBreakers()
	k := routeKey{1, "m", "responses"}
	late, _ := b.Admit(k, false)
	for i := 0; i < 3; i++ {
		permit, _ := b.Admit(k, false)
		permit.failure()
	}
	late.success()
	if b.GetState(k) != BreakerOpen {
		t.Fatal("old completion closed newly opened breaker")
	}
}
