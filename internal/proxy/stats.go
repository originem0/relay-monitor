package proxy

import (
	"sync"
	"time"
)

// Model and endpoint failures are independent; a missing Responses endpoint
// must not suppress a working Chat route at the same station.
type routeKey struct {
	ProviderID int64
	Model      string
	Endpoint   string
}

type statsBucket struct {
	minute                    int64
	requests, errors, latency int64
}

const windowMinutes = 10

type StatsSnapshot struct {
	ProviderID                     int64
	Model, Endpoint                string
	Requests, Errors, AvgLatencyMs int64
}
type Stats struct {
	mu       sync.Mutex
	counters map[routeKey]*[windowMinutes]statsBucket
	now      func() time.Time
}

func NewStats() *Stats {
	return &Stats{counters: make(map[routeKey]*[windowMinutes]statsBucket), now: time.Now}
}

func (s *Stats) Record(key routeKey, latency int64, failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	minute := s.now().Unix() / 60
	slots := s.counters[key]
	if slots == nil {
		slots = new([windowMinutes]statsBucket)
		s.counters[key] = slots
	}
	b := &slots[minute%windowMinutes]
	if b.minute != minute {
		*b = statsBucket{minute: minute}
	}
	b.requests++
	b.latency += latency
	if failed {
		b.errors++
	}
}

func (s *Stats) snapshotLocked(key routeKey, minute int64) (StatsSnapshot, bool) {
	r := StatsSnapshot{ProviderID: key.ProviderID, Model: key.Model, Endpoint: key.Endpoint}
	slots := s.counters[key]
	if slots == nil {
		return r, false
	}
	var latency int64
	for _, b := range slots {
		if b.minute <= minute-windowMinutes || b.minute > minute {
			continue
		}
		r.Requests += b.requests
		r.Errors += b.errors
		latency += b.latency
	}
	if r.Requests == 0 {
		delete(s.counters, key)
		return r, false
	}
	r.AvgLatencyMs = latency / r.Requests
	return r, true
}

func (s *Stats) snapshot(key routeKey) (StatsSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked(key, s.now().Unix()/60)
}

func (s *Stats) Snapshot() []StatsSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	minute := s.now().Unix() / 60
	out := make([]StatsSnapshot, 0, len(s.counters))
	for k := range s.counters {
		if r, ok := s.snapshotLocked(k, minute); ok {
			out = append(out, r)
		}
	}
	return out
}

func (s *Stats) ResetProvider(providerID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.counters {
		if key.ProviderID == providerID {
			delete(s.counters, key)
		}
	}
}
