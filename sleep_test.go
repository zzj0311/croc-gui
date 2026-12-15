package main

import (
	"context"
	"testing"
	"time"
)

func TestSleepRequestFollowsConcurrentJobs(t *testing.T) {
	m := &jobs{ctx: t.Context(), items: make(map[string]*job),
		sleepChanged: make(chan struct{}, 1), sleepDone: make(chan struct{})}
	events := make(chan string, 4)
	go m.keepAwake(func(context.Context) (func(), error) {
		events <- "acquired"
		return func() { events <- "released" }, nil
	})
	change := func(id, kind, state string, confirmed time.Time) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.items[id] = &job{jobView: jobView{Kind: kind, State: state}, copyConfirmed: confirmed}
		m.wakeChangedLocked()
	}
	expect := func(want string) {
		t.Helper()
		select {
		case got := <-events:
			if got != want {
				t.Fatalf("sleep request: got %s, wanted %s", got, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("sleep request: did not observe %s", want)
		}
	}
	change("sender", "send", "preparing", time.Time{})
	expect("acquired")
	change("controller", "copy", "transferring", time.Now())
	change("sender", "send", "complete", time.Time{})
	change("receiver", "receive", "waiting", time.Time{})
	change("controller", "copy", "waiting", time.Now().Add(-copySleepGrace))
	change("receiver", "receive", "failed", time.Time{})
	expect("released")
	change("controller", "copy", "transferring", time.Now())
	expect("acquired")
	change("controller", "copy", "complete", time.Time{})
	expect("released")
}
