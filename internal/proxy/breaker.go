package proxy

import (
	"sync"
	"time"
)

// BreakerState represents the circuit breaker state for a (provider, model) pair.
type BreakerState int

const (
	BreakerHealthy  BreakerState = iota
	BreakerSuspect               // 2+ failures in window, still routed at reduced score
	BreakerOpen                  // not routed, waiting for cooldown
	BreakerHalfOpen              // cooldown expired, one probe allowed
)

func (s BreakerState) String() string {
	switch s {
	case BreakerHealthy:
		return "healthy"
	case BreakerSuspect:
		return "suspect"
	case BreakerOpen:
		return "open"
	case BreakerHalfOpen:
		return "half_open"
	default:
		return "unknown"
	}
}

type breakerEntry struct {
	epoch        uint64
	mu           sync.Mutex
	state        BreakerState
	failures     int       // consecutive failures
	firstFailure time.Time // start of current failure window

	cooldownUntil   time.Time // when OPEN, the earliest time to transition to HALF_OPEN
	forceAttempted  bool
	probeInProgress bool // true while a HALF_OPEN probe is in flight
}

const (
	failureWindow    = 5 * time.Minute
	suspectThreshold = 2
	openThreshold    = 3
	cooldownDuration = 60 * time.Second
)

// Breakers manages per-(provider, model) circuit breaker state.
type Breakers struct {
	entries sync.Map // breakerKey → *breakerEntry
}

func NewBreakers() *Breakers {
	return &Breakers{}
}

func (b *Breakers) ResetProvider(providerID int64) {
	b.entries.Range(func(key, _ any) bool {
		if key.(routeKey).ProviderID == providerID {
			b.entries.Delete(key)
		}
		return true
	})
}

func (b *Breakers) getOrCreate(key routeKey) *breakerEntry {
	k := key
	if v, ok := b.entries.Load(k); ok {
		return v.(*breakerEntry)
	}
	e := &breakerEntry{}
	actual, _ := b.entries.LoadOrStore(k, e)
	return actual.(*breakerEntry)
}

func (e *breakerEntry) refresh(now time.Time) {
	if e.state == BreakerOpen && !e.probeInProgress && now.After(e.cooldownUntil) {
		e.state = BreakerHalfOpen
		e.epoch++
	}
}

func (b *Breakers) GetState(key routeKey) BreakerState {
	e := b.getOrCreate(key)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.refresh(time.Now())
	return e.state
}

type breakerPermit struct {
	entry *breakerEntry
	epoch uint64
	state BreakerState
	probe bool
}

// A late completion from the generation before a trip cannot release a newer
// probe or mark the opened route healthy.
func (b *Breakers) Admit(key routeKey, force bool) (breakerPermit, bool) {
	e := b.getOrCreate(key)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.refresh(time.Now())
	p := breakerPermit{entry: e, epoch: e.epoch, state: e.state}
	switch e.state {
	case BreakerOpen:
		if !force || e.probeInProgress || e.forceAttempted {
			return p, false
		}
		e.forceAttempted = true
	case BreakerHalfOpen:
		if e.probeInProgress {
			return p, false
		}
	default:
		return p, true
	}
	e.probeInProgress = true
	p.probe = true
	return p, true
}
func (p breakerPermit) release() {
	if !p.probe {
		return
	}
	e := p.entry
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.epoch == p.epoch {
		e.probeInProgress = false
	}
}
func (p breakerPermit) success() {
	e := p.entry
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.epoch != p.epoch {
		return
	}
	if p.probe {
		e.epoch++
	}
	e.state = BreakerHealthy
	e.failures = 0
	e.probeInProgress = false
	e.forceAttempted = false
}
func (p breakerPermit) failure() {
	e := p.entry
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.epoch != p.epoch {
		return
	}
	now := time.Now()
	if !p.probe {
		if e.failures == 0 || now.Sub(e.firstFailure) > failureWindow {
			e.failures = 0
			e.firstFailure = now
			e.state = BreakerHealthy
		}
		e.failures++
		if e.failures < openThreshold {
			if e.failures >= suspectThreshold {
				e.state = BreakerSuspect
			}
			return
		}
	}
	e.epoch++
	e.state = BreakerOpen
	e.cooldownUntil = now.Add(cooldownDuration)
	e.forceAttempted = p.probe
	e.probeInProgress = false
}
