package main

import (
	"testing"
	"time"
)

func TestWdUptimeStuck(t *testing.T) {
	started := time.Now().Add(-time.Hour)
	reset := func() {
		wd.mu.Lock()
		wd.uptime, wd.uptimeAt, wd.uptimeFor = "", time.Time{}, time.Time{}
		wd.mu.Unlock()
	}
	age := func(d time.Duration) { // pretend the value was first seen d ago
		wd.mu.Lock()
		wd.uptimeAt = time.Now().Add(-d)
		wd.mu.Unlock()
	}
	reset()
	if wdUptimeStuck("", started) {
		t.Fatal("no uptime reported must not count as stuck")
	}
	if wdUptimeStuck("00:10:00", started) {
		t.Fatal("first sight must not count as stuck")
	}
	if wdUptimeStuck("00:10:00", started) {
		t.Fatal("the same value for a moment is normal")
	}
	age(wdUptimeFreeze + time.Second)
	if !wdUptimeStuck("00:10:00", started) {
		t.Fatal("same value for longer than the freeze time must count as stuck")
	}
	if wdUptimeStuck("00:10:05", started) {
		t.Fatal("an advancing uptime must clear it")
	}
	age(wdUptimeFreeze + time.Second)
	if wdUptimeStuck("00:10:05", started.Add(time.Minute)) {
		t.Fatal("a new process starts fresh, even with an old value")
	}
	reset()
}
