package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestStartRunsImmediatelyThenOnIntervalAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var runs atomic.Int32
	started := make(chan struct{}, 3)
	s := New(20*time.Millisecond, func(context.Context) {
		runs.Add(1)
		started <- struct{}{}
	})
	done := make(chan struct{})
	go func() {
		s.Start(ctx, time.Time{})
		close(done)
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatalf("run %d did not start", i+1)
		}
	}
	if next := s.NextRun(); next.IsZero() {
		t.Fatal("scheduler did not publish its next run time")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop after cancellation")
	}
	if got := runs.Load(); got < 2 || got > 2 {
		t.Fatalf("scheduler runs=%d, want exactly 2", got)
	}
}

func TestStartResumesFromPersistedCadence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{}, 1)
	s := New(time.Hour, func(context.Context) { started <- struct{}{} })
	last := time.Now().Add(-time.Hour + 40*time.Millisecond)
	done := make(chan struct{})
	go func() {
		s.Start(ctx, last)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("scheduler did not resume near its persisted cadence")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop")
	}
}
