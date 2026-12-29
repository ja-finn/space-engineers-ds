package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIsSteamID(t *testing.T) {
	for id, want := range map[uint64]bool{
		76561198137168615:  true, // an ordinary account
		steamIDMin:         true,
		steamIDMax - 1:     true,
		steamIDMax:         false,
		steamIDMin - 1:     false,
		903007123456789012: false, // a bot
		0:                  false,
	} {
		if isSteamID(id) != want {
			t.Errorf("isSteamID(%d) = %v, want %v", id, !want, want)
		}
	}
}

func TestRealPlayers(t *testing.T) {
	in := []map[string]any{{"clientId": "76561198137168615", "name": "a"}, {"clientId": "90300712345678901", "name": "Wolf"}, {"clientId": "x", "name": "bad"}}
	out := realPlayers(in)
	if len(out) != 1 || out[0]["name"] != "a" {
		t.Fatalf("got %v", out)
	}
}

func TestOnlySteamPlayers(t *testing.T) {
	reached := 0
	h := onlySteamPlayers(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached++ }))
	do := func(method, path string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w.Code
	}
	if c := do("POST", "/remote/players/90300712345678901/kick"); c != 403 {
		t.Errorf("kick of a bot: %d", c)
	}
	if c := do("POST", "/remote/players/90300712345678901/promote"); c != 403 {
		t.Errorf("promote of a bot: %d", c)
	}
	if c := do("POST", "/remote/players/76561198137168615/kick"); c != 200 {
		t.Errorf("kick of a player: %d", c)
	}
	if c := do("GET", "/remote/players"); c != 200 {
		t.Errorf("list: %d", c)
	}
	if reached != 2 {
		t.Errorf("reached the proxy %d times, want 2", reached)
	}
}
