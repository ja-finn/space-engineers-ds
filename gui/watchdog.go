package main

// Watchdog: keeps the server running while the user wants it running.
//
//   - Torch exits on its own (crash, or a plugin command like Essentials "!restart"): start it again.
//   - Hang detection is dormant until the world has loaded and simulates once. From then on, a server that hangs
//     (TorchRemote not answering, or simulation speed ~0) for longer than the timeout is stopped (graceful if it
//     still answers, otherwise killed) and started again.
//   - TorchRemote can keep answering from a process that is frozen (a crash handler that never finishes), with status
//     and simulation speed unchanged. Its uptime then stops advancing; that counts as a hang as well.
//   - A server that hangs while loading never gets that far, so loading has its own, much longer limit (0 = none).
//   - Restarts that do not lead to a healthy server are counted, with a growing pause between them. After too many
//     in a row the watchdog gives up until someone presses Start (0 = never give up).
//
// The "want running" intent is set by Start and cleared by the user's Stop/Kill (see Sup in main.go), so
// stopping the server from the UI never triggers a restart.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type wdConf struct {
	Enabled     bool
	TimeoutSec  int // unresponsive for this long (after the grace period) -> restart
	GraceSec    int // loading may take this long before it counts as hung; 0 = no limit
	MaxAttempts int // restarts in a row that did not reach a healthy server before giving up; 0 = never
}

func wdDefaults() wdConf { return wdConf{true, 120, 900, 3} }

func wdPath() string { return filepath.Join(stateDir(), "watchdog.json") }

func loadWd() wdConf {
	c := wdDefaults()
	if b, err := os.ReadFile(wdPath()); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	return clampWd(c)
}

func clampWd(c wdConf) wdConf {
	c.TimeoutSec = max(30, min(c.TimeoutSec, 86400))
	if c.GraceSec != 0 {
		c.GraceSec = max(60, min(c.GraceSec, 86400))
	}
	c.MaxAttempts = max(0, min(c.MaxAttempts, 100))
	return c
}

var wd struct {
	mu           sync.Mutex
	badSince     time.Time
	healthySince time.Time
	armedFor     time.Time // start time of the process that has been healthy; hang detection is active for it
	uptime       string    // last uptime TorchRemote reported, and when it last changed (a frozen process keeps answering with the same value)
	uptimeAt     time.Time
	uptimeFor    time.Time // start time of the process the two fields above belong to
	attempts     int
	gaveUp       bool
	last         string
	lastAt       time.Time
}

func wdEvent(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	wd.mu.Lock()
	wd.last, wd.lastAt = msg, time.Now()
	wd.mu.Unlock()
	procLog.add("[gui] watchdog: " + msg)
}

// called when the user presses Start (or at autostart): a fresh try, forget earlier failures
func wdUserStart() {
	wd.mu.Lock()
	wd.gaveUp, wd.attempts = false, 0
	wd.badSince, wd.healthySince = time.Time{}, time.Time{}
	wd.mu.Unlock()
}

func wdStatus() map[string]any {
	c := loadWd()
	sup.mu.Lock()
	up, started := sup.up, sup.started
	sup.mu.Unlock()
	wd.mu.Lock()
	defer wd.mu.Unlock()
	m := map[string]any{"enabled": c.Enabled, "attempts": wd.attempts, "max": c.MaxAttempts, "gaveUp": wd.gaveUp, "armed": up && wd.armedFor.Equal(started)}
	if !wd.badSince.IsZero() {
		m["unhealthySec"] = int(time.Since(wd.badSince).Seconds())
	}
	if wd.last != "" {
		m["last"], m["lastAt"] = wd.last, wd.lastAt
	}
	return m
}

func watchdog() {
	t := time.NewTicker(5 * time.Second)
	for range t.C {
		wdTick()
	}
}

func wdWant() bool {
	sup.mu.Lock()
	defer sup.mu.Unlock()
	return sup.want
}

// wdIdle: still waiting to restart, i.e. nobody pressed Stop or Start or switched the watchdog off meanwhile
func wdIdle() bool {
	sup.mu.Lock()
	up := sup.up
	sup.mu.Unlock()
	return wdWant() && !up && loadWd().Enabled
}

// wdPause: 5 s before the first restart, doubling up to 5 minutes
func wdPause(attempt int) time.Duration {
	return min(5*time.Second<<min(attempt-1, 10), 5*time.Minute)
}

func wdTick() {
	c := loadWd()
	sup.mu.Lock()
	want, up, stopping, started, code := sup.want, sup.up, sup.stopping, sup.started, sup.exitCode
	sup.mu.Unlock()
	wd.mu.Lock()
	gaveUp := wd.gaveUp
	wd.mu.Unlock()
	if !c.Enabled || !want || stopping || gaveUp {
		wd.mu.Lock()
		wd.badSince = time.Time{}
		wd.mu.Unlock()
		return
	}
	if !up {
		if code == 3 { // bootstrap says there is nothing to run (e.g. no world); retrying cannot help
			wdGiveUp("the start script exited with code 3 (see the log: usually no world); not retrying")
			return
		}
		wdRecover(c, fmt.Sprintf("Torch exited by itself (exit code %d)", code), false)
		return
	}
	var v struct {
		Status   int
		SimSpeed float64
		Uptime   string
	}
	b, err := remoteDo("GET", "/server/status", nil, 3*time.Second)
	answered := err == nil && json.Unmarshal(b, &v) == nil
	stuck := answered && wdUptimeStuck(v.Uptime, started)
	// status 2 = running; the simulation speed is ~0 when the game loop is stuck
	if answered && v.Status == 2 && v.SimSpeed >= 0.02 && !stuck {
		wd.mu.Lock()
		wd.badSince, wd.armedFor = time.Time{}, started
		if wd.healthySince.IsZero() {
			wd.healthySince = time.Now()
		}
		if wd.attempts > 0 && time.Since(wd.healthySince) >= 2*time.Minute {
			wd.attempts = 0
		}
		wd.mu.Unlock()
		return
	}
	wd.mu.Lock()
	wd.healthySince = time.Time{}
	if !wd.armedFor.Equal(started) { // not loaded yet
		wd.mu.Unlock()
		if c.GraceSec > 0 && time.Since(started) >= time.Duration(c.GraceSec)*time.Second {
			wdRecover(c, fmt.Sprintf("the world did not load within %ds", c.GraceSec), answered)
		}
		return
	}
	if wd.badSince.IsZero() {
		wd.badSince = time.Now()
	}
	bad := time.Since(wd.badSince)
	wd.mu.Unlock()
	if bad < time.Duration(c.TimeoutSec)*time.Second {
		return
	}
	reason := fmt.Sprintf("no healthy server for %ds", int(bad.Seconds()))
	if !answered {
		reason += " (TorchRemote does not answer)"
	} else if stuck {
		reason += fmt.Sprintf(" (TorchRemote still answers, but its uptime has been stuck at %s)", v.Uptime)
		answered = false // a frozen process cannot save; do not wait for a graceful stop
	} else {
		reason += fmt.Sprintf(" (status %d, simulation speed %.2f)", v.Status, v.SimSpeed)
	}
	wdRecover(c, reason, answered)
}

// wdUptimeStuck: the uptime TorchRemote reports has not changed for wdUptimeFreeze. It counts in seconds, so a
// healthy server never repeats a value that long, whether or not anybody is online or the game is paused when empty.
const wdUptimeFreeze = 30 * time.Second

func wdUptimeStuck(up string, started time.Time) bool {
	if up == "" { // an older TorchRemote without the field: nothing to compare
		return false
	}
	wd.mu.Lock()
	defer wd.mu.Unlock()
	if !wd.uptimeFor.Equal(started) || up != wd.uptime {
		wd.uptimeFor, wd.uptime, wd.uptimeAt = started, up, time.Now()
		return false
	}
	return time.Since(wd.uptimeAt) >= wdUptimeFreeze
}

func wdGiveUp(why string) {
	wd.mu.Lock()
	wd.gaveUp = true
	wd.mu.Unlock()
	wdEvent("giving up: %s. The server stays stopped until you press Start.", why)
}

// wdRecover stops the server if it is still running and starts it again, counting the attempt.
func wdRecover(c wdConf, reason string, gracefulPossible bool) {
	wd.mu.Lock()
	wd.attempts++
	n := wd.attempts
	wd.badSince, wd.healthySince = time.Time{}, time.Time{}
	wd.mu.Unlock()
	if c.MaxAttempts > 0 && n > c.MaxAttempts {
		wdGiveUp(fmt.Sprintf("%s, and %d restarts in a row did not lead to a healthy server", reason, c.MaxAttempts))
		return
	}
	pause := wdPause(n)
	try := fmt.Sprintf("attempt %d", n)
	if c.MaxAttempts > 0 {
		try += fmt.Sprintf(" of %d", c.MaxAttempts)
	}
	wdEvent("%s; restarting in %d s (%s)", reason, int(pause.Seconds()), try)
	sup.mu.Lock()
	up := sup.up
	sup.mu.Unlock()
	if up {
		if gracefulPossible {
			_ = sup.stop()
		} else {
			sup.kill()
		}
	}
	for end := time.Now().Add(pause); time.Now().Before(end); time.Sleep(time.Second) {
		if !wdIdle() {
			return
		}
	}
	if !wdIdle() {
		return
	}
	if err := sup.start(); err != nil {
		wdEvent("start failed: %v", err)
	}
}

// GET /api/watchdog -> config + status;  PUT with {Enabled,TimeoutSec,GraceSec,MaxAttempts} stores the config
func handleWatchdog(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		c := loadWd()
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&c); err != nil {
			http.Error(w, "bad JSON: "+err.Error(), 400)
			return
		}
		c = clampWd(c)
		if err := writeJSON(wdPath(), c); err != nil {
			fail(w, 500, err)
			return
		}
		if c.Enabled { // switching it on again is a fresh start for the failure counter
			wd.mu.Lock()
			wd.gaveUp, wd.attempts = false, 0
			wd.mu.Unlock()
		}
	default:
		http.Error(w, "GET or PUT", 405)
		return
	}
	jsonOut(w, map[string]any{"config": loadWd(), "status": wdStatus()})
}
