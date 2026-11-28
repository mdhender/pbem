// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"sync"
	"time"
)

// limiter counts recent events per key and reports when a key has had too
// many. It lives in memory: a restart forgets everything, which is acceptable
// for slowing down password guessing on a single small server.
type limiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	events map[string][]time.Time
	now    func() time.Time
}

// limiterSweepSize is the number of keys at which add discards stale ones.
const limiterSweepSize = 10_000

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, events: make(map[string][]time.Time), now: time.Now}
}

// recent returns the key's events that are still inside the window.
func (l *limiter) recent(key string) []time.Time {
	cutoff := l.now().Add(-l.window)
	events := l.events[key]
	for len(events) > 0 && !events[0].After(cutoff) {
		events = events[1:]
	}
	return events
}

// blocked reports whether key has reached the limit.
func (l *limiter) blocked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(key)) >= l.max
}

// add records an event for key.
func (l *limiter) add(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.events) >= limiterSweepSize {
		for k := range l.events {
			if len(l.recent(k)) == 0 {
				delete(l.events, k)
			}
		}
	}
	l.events[key] = append(l.recent(key), l.now())
}

// reset forgets key's events.
func (l *limiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.events, key)
}
