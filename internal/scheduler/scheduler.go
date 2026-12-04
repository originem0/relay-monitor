package scheduler

import (
	"context"
	"sync"
	"time"
)

type Scheduler struct {
	interval time.Duration
	check    func(context.Context)
	mu       sync.Mutex
	next     time.Time
}

func New(interval time.Duration, check func(context.Context)) *Scheduler {
	return &Scheduler{interval: interval, check: check}
}

// A restart resumes the persisted cadence. The first installation has no run
// timestamp and starts immediately.
func (s *Scheduler) Start(ctx context.Context, last time.Time) {
	delay := time.Duration(0)
	if !last.IsZero() {
		delay = max(0, min(s.interval, time.Until(last.Add(s.interval))))
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		s.mu.Lock()
		s.next = time.Now().Add(delay)
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		s.check(ctx)
		delay = s.interval
		timer.Reset(delay)
	}
}
func (s *Scheduler) NextRun() time.Time { s.mu.Lock(); defer s.mu.Unlock(); return s.next }
