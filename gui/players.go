package main

// TorchRemote's /players lists every identity the game counts as online, including bots and wildlife agents
// (a wolf shows up with an ID like 903007...). Torch's own Players tab lists only clients that logged in through Steam.
// Kicking such a bot makes the game crash when it tries to spawn the agent again, so the UI shows only Steam
// accounts and the proxy refuses player actions for anything else.

import (
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// Steam individual accounts: 76561197960265728 (account 0) up to, not including, 76561197960265728 + 2^32.
const (
	steamIDMin uint64 = 76561197960265728
	steamIDMax uint64 = 76561202255233024
)

func isSteamID(id uint64) bool { return id >= steamIDMin && id < steamIDMax }

// realPlayers keeps the entries of TorchRemote's player list whose clientId (a string of digits) is a Steam ID.
func realPlayers(p []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(p))
	for _, m := range p {
		s, _ := m["clientId"].(string)
		if id, err := strconv.ParseUint(s, 10, 64); err == nil && isSteamID(id) {
			out = append(out, m)
		}
	}
	return out
}

// A join shows up in TorchRemote's member count a moment before the player appears in its list, so a mismatch
// is only logged once it has lasted this long.
const memberMismatchAfter = 30 * time.Second

var (
	countMu     sync.Mutex
	countPair   [2]int
	countSince  time.Time
	countLogged bool
)

// noteMemberCount logs when the filtered list and TorchRemote's own member count have disagreed for
// memberMismatchAfter, once per pair of numbers.
func noteMemberCount(shown int, status any) {
	m, _ := status.(map[string]any)
	f, ok := m["memberCount"].(float64)
	countMu.Lock()
	defer countMu.Unlock()
	if !ok || int(f) == shown {
		countSince, countLogged = time.Time{}, false
		return
	}
	if now := [2]int{shown, int(f)}; now != countPair || countSince.IsZero() {
		countPair, countSince, countLogged = now, time.Now(), false
	}
	if !countLogged && time.Since(countSince) >= memberMismatchAfter {
		countLogged = true
		procLog.add("[gui] player list shows " + strconv.Itoa(shown) + " but TorchRemote counts " + strconv.Itoa(int(f)) + " members")
	}
}

var playerActionRe = regexp.MustCompile(`^/remote/players/([0-9]+)/(kick|ban|unban|promote|demote|disconnect)$`)

// onlySteamPlayers refuses player actions for IDs that are not Steam accounts (bots, wildlife agents).
func onlySteamPlayers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := playerActionRe.FindStringSubmatch(r.URL.Path); m != nil {
			if id, err := strconv.ParseUint(m[1], 10, 64); err != nil || !isSteamID(id) {
				http.Error(w, "that is not a player (bots and wildlife are not managed here)", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
