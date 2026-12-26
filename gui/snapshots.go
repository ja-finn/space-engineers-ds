package main

// Full-file snapshots and the raw XML editor.
//
// Every time the supervisor changes a config file before a start (field edits, list edits, mod edits or a raw
// edit) the resulting complete file is stored as a snapshot. Restoring a snapshot stages the whole file again, so
// a rollback is exact no matter which kind of edit broke things. A snapshot is marked "good" once the server has
// started with it and TorchRemote answered.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type snapMeta struct {
	Ts     string
	Label  string `json:",omitempty"`
	Source string // baseline | fields | lists | mods | raw | restore | external
	Time   time.Time
	Good   *time.Time `json:",omitempty"`
	Size   int
}

func snapDir(id string) string { return filepath.Join(stateDir(), "snapshots", safeID(id)) }

func listSnaps(id string) []snapMeta {
	var out []snapMeta
	ents, _ := os.ReadDir(snapDir(id))
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if b, err := os.ReadFile(filepath.Join(snapDir(id), e.Name())); err == nil {
			var m snapMeta
			if json.Unmarshal(b, &m) == nil {
				out = append(out, m)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ts > out[j].Ts }) // newest first
	return out
}

func saveSnap(id string, content []byte, label, source string) (string, error) {
	if err := os.MkdirAll(snapDir(id), 0o755); err != nil {
		return "", err
	}
	now := time.Now()
	ts := now.Format("20060102-150405")
	if s := slugify(label); s != "" {
		ts += "-" + s
	}
	base := ts
	for n := 2; ; n++ {
		if _, err := os.Stat(filepath.Join(snapDir(id), ts+".xml")); err != nil {
			break
		}
		ts = fmt.Sprintf("%s-%d", base, n)
	}
	if err := os.WriteFile(filepath.Join(snapDir(id), ts+".xml"), content, 0o644); err != nil {
		return "", err
	}
	err := writeJSON(filepath.Join(snapDir(id), ts+".json"), snapMeta{Ts: ts, Label: label, Source: source, Time: now, Size: len(content)})
	pruneSnaps(id, ts)
	return ts, err
}

// pruneSnaps keeps the newest N snapshots, never the one just saved and never the newest known-good one.
func pruneSnaps(id, current string) {
	ms := listSnaps(id) // newest first
	keep := keepIterations()
	good := ""
	for _, m := range ms {
		if m.Good != nil {
			good = m.Ts
			break
		}
	}
	for i, m := range ms {
		if i >= keep && m.Ts != current && m.Ts != good {
			_ = os.Remove(filepath.Join(snapDir(id), m.Ts+".xml"))
			_ = os.Remove(filepath.Join(snapDir(id), m.Ts+".json"))
		}
	}
}

// pending-good: snapshots written for the coming start; marked good once the server answers.
var pendMu sync.Mutex

func pendPath() string { return filepath.Join(stateDir(), "pending-good.json") }

func addPending(id, ts string) {
	pendMu.Lock()
	defer pendMu.Unlock()
	m := map[string]string{}
	if b, err := os.ReadFile(pendPath()); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	m[id] = ts
	_ = writeJSON(pendPath(), m)
}

func markGood() {
	pendMu.Lock()
	defer pendMu.Unlock()
	m := map[string]string{}
	b, err := os.ReadFile(pendPath())
	if err != nil || json.Unmarshal(b, &m) != nil {
		return
	}
	now := time.Now()
	for id, ts := range m {
		p := filepath.Join(snapDir(id), ts+".json")
		var sm snapMeta
		if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &sm) == nil {
			sm.Good = &now
			_ = writeJSON(p, sm)
		}
	}
	_ = os.Remove(pendPath())
	procLog.add("[gui] server is up: the config files applied for this start are marked as known good")
}

// watchHealthy marks the snapshots good once the world is loaded (TorchRemote reports status 2), as long as this process is the running one.
func watchHealthy(exited chan struct{}) {
	deadline := time.Now().Add(15 * time.Minute)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return
		case <-time.After(5 * time.Second):
		}
		// status 1 = still loading, 2 = running (the world is loaded)
		if b, err := remoteDo("GET", "/server/status", nil, 3*time.Second); err == nil {
			var v struct{ Status int }
			if json.Unmarshal(b, &v) == nil && v.Status == 2 {
				markGood()
				return
			}
		}
	}
}

// ---------- staged raw edit ----------

type stagedRaw struct {
	Label   string
	From    string `json:",omitempty"` // snapshot this was restored from
	SavedAt time.Time
	Content string
}

func stagedRawPath(id string) string { return filepath.Join(stateDir(), "staged", safeID(id)+".raw.json") }

func readStagedRaw(id string) *stagedRaw {
	b, err := os.ReadFile(stagedRawPath(id))
	if err != nil {
		return nil
	}
	var s stagedRaw
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	return &s
}

var errRawStaged = fmt.Errorf("a raw XML edit is staged for this file; discard it first (field and list edits would apply to a different file)")

func clearStagedFieldsLists(id string) {
	_ = os.Remove(stagedPath(id))
	_ = os.Remove(stagedListsPath(id))
	_ = os.Remove(stagedModsPath(id))
	if id == "dedicated" { // a raw edit replaces the file, so a staged password change would be lost: drop it
		if st := readStagedServer(); st != nil {
			st.Password, st.Salt, st.Hash = "", "", ""
			finishServerStage(st)
		}
	}
}

// applyRaw writes a staged raw edit over the file. Returns the label and whether it changed the file.
func applyRaw(f cfgFile) (label string, changed bool) {
	st := readStagedRaw(f.ID)
	if st == nil {
		return "", false
	}
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		procLog.add(fmt.Sprintf("[gui] raw edit for %s NOT applied: %v", f.ID, err))
		return "", false
	}
	bom, _ := splitBOM(raw)
	out := append(append([]byte(nil), bom...), []byte(st.Content)...)
	if _, err := parseTree([]byte(st.Content)); err != nil {
		procLog.add(fmt.Sprintf("[gui] raw edit for %s NOT applied: not well-formed (%v)", f.ID, err))
		return "", false
	}
	bdir := filepath.Join(stateDir(), "backups", safeID(f.ID))
	_ = os.MkdirAll(bdir, 0o755)
	_ = os.WriteFile(filepath.Join(bdir, time.Now().Format("20060102-150405")+"-raw.orig"), raw, 0o644)
	tmp := f.Path + ".gui-tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		procLog.add(fmt.Sprintf("[gui] raw edit for %s NOT applied: %v", f.ID, err))
		return "", false
	}
	if err := os.Rename(tmp, f.Path); err != nil {
		procLog.add(fmt.Sprintf("[gui] raw edit for %s NOT applied: %v", f.ID, err))
		return "", false
	}
	_ = os.Remove(stagedRawPath(f.ID))
	procLog.add(fmt.Sprintf("[gui] applied raw XML edit to %s (original backed up)", f.Path))
	return st.Label, true
}

// ---------- HTTP ----------

// GET /api/raw?id=      -> {Active, Staged, Snapshots, Keep}
// PUT /api/raw?id=      body {Content, Label, Keep} -> stage a full replacement of the file
// DELETE /api/raw?id=   -> discard the staged raw edit
func handleRaw(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	f, ok := findCfg(id)
	if !ok {
		http.Error(w, "unknown file", 404)
		return
	}
	switch r.Method {
	case http.MethodGet:
		b, err := os.ReadFile(f.Path)
		if err != nil {
			fail(w, 404, err)
			return
		}
		_, body := splitBOM(b)
		jsonOut(w, map[string]any{"Active": string(body), "Staged": readStagedRaw(id), "Snapshots": listSnaps(id), "Keep": keepIterations()})
	case http.MethodDelete:
		_ = os.Remove(stagedRawPath(id))
		jsonOut(w, map[string]bool{"staged": false})
	case http.MethodPut:
		var in struct {
			Content, Label string
			Keep           int
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&in); err != nil {
			http.Error(w, "bad JSON: "+err.Error(), 400)
			return
		}
		if _, err := parseTree([]byte(in.Content)); err != nil {
			http.Error(w, "not well-formed XML, nothing staged: "+err.Error(), 400)
			return
		}
		cur, err := os.ReadFile(f.Path)
		if err != nil {
			fail(w, 500, err)
			return
		}
		_, body := splitBOM(cur)
		if in.Content == string(body) {
			_ = os.Remove(stagedRawPath(id))
			jsonOut(w, map[string]bool{"staged": false})
			return
		}
		label := strings.TrimSpace(in.Label)
		if len(label) > 80 {
			label = label[:80]
		}
		clearStagedFieldsLists(id)
		if err := writeJSON(stagedRawPath(id), stagedRaw{Label: label, SavedAt: time.Now(), Content: in.Content}); err != nil {
			fail(w, 500, err)
			return
		}
		if in.Keep > 0 {
			setKeepIterations(in.Keep)
		}
		jsonOut(w, map[string]bool{"staged": true})
	default:
		http.Error(w, "GET, PUT or DELETE", 405)
	}
}

// GET /api/snapshot?id=&ts=            -> the full file of that snapshot (text)
// POST /api/snapshot/restore?id=&ts=   -> stage the snapshot as a raw edit (applied at the next start)
func handleSnapshot(w http.ResponseWriter, r *http.Request) {
	id, ts := r.URL.Query().Get("id"), r.URL.Query().Get("ts")
	if _, ok := findCfg(id); !ok || ts == "" || strings.ContainsAny(ts, "/\\") || strings.Contains(ts, "..") {
		http.Error(w, "bad request", 400)
		return
	}
	b, err := os.ReadFile(filepath.Join(snapDir(id), ts+".xml"))
	if err != nil {
		fail(w, 404, err)
		return
	}
	_, body := splitBOM(b)
	if strings.HasSuffix(r.URL.Path, "/restore") {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", 405)
			return
		}
		label := "restore " + ts
		for _, m := range listSnaps(id) {
			if m.Ts == ts && m.Label != "" {
				label = "restore: " + m.Label
			}
		}
		if len(label) > 80 {
			label = label[:80]
		}
		clearStagedFieldsLists(id)
		if err := writeJSON(stagedRawPath(id), stagedRaw{Label: label, From: ts, SavedAt: time.Now(), Content: string(body)}); err != nil {
			fail(w, 500, err)
			return
		}
		jsonOut(w, map[string]bool{"staged": true})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(body)
}
