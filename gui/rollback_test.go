package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorldRestore(t *testing.T) {
	instanceDir = t.TempDir()
	d := filepath.Join(savesDir(), "W")
	b := filepath.Join(d, "Backup", "2026-01-01 000000")
	for p, s := range map[string]string{
		filepath.Join(d, "Sandbox.sbc"):        "new",
		filepath.Join(d, "extra.vx2"):          "only now",
		filepath.Join(d, "Storage", "mod.xml"): "mod",
		filepath.Join(b, "Sandbox.sbc"):        "old",
		filepath.Join(b, "old.vx2"):            "only then",
	} {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	handleWorldSaves(rec, httptest.NewRequest("GET", "/api/world/saves?name=W", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "2026-01-01 000000") {
		t.Fatalf("saves: %d %s", rec.Code, rec.Body)
	}
	for _, bad := range []string{"../W", "nope", ""} {
		rec = httptest.NewRecorder()
		handleWorldRestore(rec, httptest.NewRequest("POST", "/api/world/restore?name=W&save="+bad, nil))
		if rec.Code == 200 {
			t.Fatalf("restore of %q was accepted", bad)
		}
	}
	rec = httptest.NewRecorder()
	handleWorldRestore(rec, httptest.NewRequest("POST", "/api/world/restore?name=W&save=2026-01-01+000000", nil))
	if rec.Code != 200 {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
	want := map[string]string{"Sandbox.sbc": "old", "old.vx2": "only then"}
	for n, s := range want {
		if got, _ := os.ReadFile(filepath.Join(d, n)); string(got) != s {
			t.Errorf("%s = %q, want %q", n, got, s)
		}
	}
	if _, err := os.Stat(filepath.Join(d, "extra.vx2")); err == nil {
		t.Error("extra.vx2 should be gone")
	}
	if _, err := os.Stat(filepath.Join(d, "Storage", "mod.xml")); err != nil {
		t.Error("Storage must be untouched")
	}
	if _, err := os.Stat(filepath.Join(d, rollbackTmpDir)); err == nil {
		t.Error("temp folder left behind")
	}
	ents, _ := os.ReadDir(rollbackDir("W"))
	if len(ents) != 1 {
		t.Fatalf("kept sets: %d", len(ents))
	}
	if got, _ := os.ReadFile(filepath.Join(rollbackDir("W"), ents[0].Name(), "Sandbox.sbc")); string(got) != "new" {
		t.Errorf("kept Sandbox.sbc = %q", got)
	}
}
