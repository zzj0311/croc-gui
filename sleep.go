package main

import (
	"context"
	"errors"
	"time"
)

const copySleepGrace = 2 * time.Minute

var errSleepNotApplicable = errors.New("system sleep is managed by the host")

func (m *jobs) wakeChangedLocked() {
	select {
	case m.sleepChanged <- struct{}{}:
	default:
	}
}

func (m *jobs) sleepNeededLocked(now time.Time) (bool, time.Time) {
	var until time.Time
	for _, placement := range m.placements {
		if placement.busy {
			return true, time.Time{}
		}
	}
	for _, j := range m.items {
		if j.Kind == "copy" {
			expiry := j.copyConfirmed.Add(copySleepGrace)
			if !terminal(j.State) && expiry.After(now) && expiry.After(until) {
				until = expiry
			}
		} else if !terminal(j.State) || j.running || j.attempt != nil && !j.attempt.finished() {
			return true, time.Time{}
		}
	}
	return !until.IsZero(), until
}

func (m *jobs) keepAwake(acquire func(context.Context) (func(), error)) {
	defer close(m.sleepDone)
	var release func()
	var attempted bool
	var status string
	defer func() {
		if release != nil {
			release()
		}
	}()
	for {
		m.mu.Lock()
		needed, until := m.sleepNeededLocked(time.Now())
		closing := m.closing
		m.mu.Unlock()
		if closing || m.ctx.Err() != nil {
			return
		}
		switch {
		case needed && !attempted:
			attempted = true
			ctx, cancel := context.WithTimeout(m.ctx, 3*time.Second)
			var err error
			release, err = acquire(ctx)
			cancel()
			switch {
			case err == nil:
				status = "Keeping device awake"
			case !errors.Is(err, errSleepNotApplicable):
				status = "Sleep protection unavailable"
			}
		case !needed && attempted:
			if release != nil {
				release()
				release = nil
			}
			attempted, status = false, ""
		}
		m.mu.Lock()
		m.sleepStatus = status
		m.mu.Unlock()

		var timer *time.Timer
		var expiry <-chan time.Time
		if !until.IsZero() {
			timer = time.NewTimer(time.Until(until))
			expiry = timer.C
		}
		select {
		case <-m.ctx.Done():
		case <-m.sleepChanged:
		case <-expiry:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (m *jobs) sleepNotice() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sleepStatus
}
