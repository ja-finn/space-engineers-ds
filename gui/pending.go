package main

// Everything that waits for the next start, across all files: field, list, mod and raw edits, plus plugin changes.
// Also the container's CPU and memory use, and world thumbnails, for the overview and worlds pages.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type pendItem struct {
	Name     string
	From, To string
}

type pendFile struct {
	ID    string
	Raw   bool // the whole file is replaced
	Fixed bool // cannot be discarded here (plugin files are already changed on disk)
	Items []pendItem
}

// set when plugin files change while the server runs; cleared at every start
var pluginsChanged atomic.Bool

func lastSeg(p string) string { return p[strings.LastIndex(p, "/")+1:] }

func entries(n int) string {
	if n == 1 {
		return "1 entry"
	}
	return fmt.Sprintf("%d entries", n)
}

func diffIDs(old, now []string) (added, removed []string) {
	in := func(l []string, s string) bool {
		for _, x := range l {
			if x == s {
				return true
			}
		}
		return false
	}
	for _, s := range now {
		if !in(old, s) {
			added = append(added, s)
		}
	}
	for _, s := range old {
		if !in(now, s) {
			removed = append(removed, s)
		}
	}
	return
}

func pendingMods(f cfgFile) []pendItem {
	b, err := os.ReadFile(stagedModsPath(f.ID))
	if err != nil {
		return nil
	}
	var st stagedMods
	if json.Unmarshal(b, &st) != nil {
		return nil
	}
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		return nil
	}
	live, _, _ := parseMods(string(raw))
	names := map[string]string{}
	var old, now []string
	for _, m := range live {
		old, names[m.ID] = append(old, m.ID), m.Friendly
	}
	for _, m := range st.Mods {
		now = append(now, m.ID)
		if m.Friendly != "" {
			names[m.ID] = m.Friendly
		}
	}
	title := func(id string) string {
		if names[id] != "" {
			return names[id]
		}
		return id
	}
	var out []pendItem
	added, removed := diffIDs(old, now)
	for _, id := range added {
		out = append(out, pendItem{"Mod added", "", title(id)})
	}
	for _, id := range removed {
		out = append(out, pendItem{"Mod removed", title(id), ""})
	}
	if len(out) == 0 && !sameStrings(old, now) {
		out = append(out, pendItem{"Mod load order", "", "changed"})
	}
	return out
}

func pendingAll() []pendFile {
	out := []pendFile{}
	for _, f := range cfgFiles() {
		p := pendFile{ID: f.ID}
		if r := readStagedRaw(f.ID); r != nil {
			p.Raw = true
			what := "edited as XML"
			if r.Label != "" {
				what = r.Label
			}
			p.Items = append(p.Items, pendItem{"Whole file", "", what})
		} else {
			if st, err := readStaged(f.ID); err == nil {
				for _, c := range st.Changes {
					p.Items = append(p.Items, pendItem{lastSeg(c.Path), c.Base, c.Value})
				}
			}
			if st := readStagedLists(f.ID); st != nil {
				live := map[string]int{}
				if ls, _, _, err := loadLists(f); err == nil {
					for _, l := range ls {
						live[l.Path] = len(l.Items)
					}
				}
				for path, items := range st.Lists {
					now := entries(len(items))
					if len(items) == live[path] {
						now += ", edited"
					}
					p.Items = append(p.Items, pendItem{lastSeg(strings.TrimSuffix(path, "/dictionary")), entries(live[path]), now})
				}
			}
			if strings.HasPrefix(f.ID, "world:") {
				p.Items = append(p.Items, pendingMods(f)...)
			}
		}
		if f.ID == "dedicated" { // staged by server.go (password hash, world description); not part of a raw edit
			if st := readStagedServer(); st != nil {
				switch st.Password {
				case "set":
					p.Items = append(p.Items, pendItem{"Server password", "", "changed"})
				case "clear":
					p.Items = append(p.Items, pendItem{"Server password", "", "removed"})
				}
			}
		}
		if st := readStagedServer(); st != nil && st.DescSet && f.ID == "world:"+st.World {
			p.Items = append(p.Items, pendItem{"Description", "", "changed"})
		}
		if len(p.Items) > 0 {
			out = append(out, p)
		}
	}
	if pluginsChanged.Load() {
		out = append(out, pendFile{ID: "plugins", Fixed: true, Items: []pendItem{{"Plugins", "", "changed since the last start"}}})
	}
	return out
}

// GET /api/pending; DELETE /api/pending[?id=] discards what is staged for one file, or for all of them
func handlePending(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if _, ok := findCfg(id); id != "" && !ok {
			http.Error(w, "unknown file", 404)
			return
		}
		for _, f := range cfgFiles() {
			if id == "" || f.ID == id {
				clearStagedFieldsLists(f.ID)
				_ = os.Remove(stagedRawPath(f.ID))
				if st := readStagedServer(); st != nil {
					if f.ID == "dedicated" {
						st.Password, st.Salt, st.Hash = "", "", ""
					}
					if f.ID == "world:"+st.World {
						st.DescSet, st.Desc = false, ""
					}
					finishServerStage(st)
				}
			}
		}
	default:
		http.Error(w, "GET or DELETE", 405)
		return
	}
	jsonOut(w, pendingAll())
}

// pluginChange wraps the plugin handlers: a successful write while the server runs needs a restart to take effect.
type codeWriter struct {
	http.ResponseWriter
	code int
}

func (c *codeWriter) WriteHeader(n int) { c.code = n; c.ResponseWriter.WriteHeader(n) }

func pluginChange(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cw := &codeWriter{w, 200}
		h(cw, r)
		if r.Method != http.MethodGet && cw.code < 300 && isRunning() {
			pluginsChanged.Store(true)
		}
	}
}

// GET /api/world/thumb?name=
func handleWorldThumb(w http.ResponseWriter, r *http.Request) {
	d, ok := worldDir(r.URL.Query().Get("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "max-age=60")
	http.ServeFile(w, r, filepath.Join(d, "thumb.jpg"))
}

// ---------- container CPU and memory (cgroup v2) ----------

var usage struct {
	mu  sync.Mutex
	at  time.Time
	cpu int64 // usec
	pct float64
	ok  bool
}

func cgField(file, key string) int64 {
	b, _ := os.ReadFile("/sys/fs/cgroup/" + file)
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == key {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			return n
		}
	}
	return 0
}

// usageNow returns CPU in % of one core since the previous sample, and memory without reclaimable file cache.
func usageNow() (cpu *float64, mem int64) {
	if b, err := os.ReadFile("/sys/fs/cgroup/memory.current"); err == nil {
		mem, _ = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		mem -= cgField("memory.stat", "inactive_file")
	}
	usage.mu.Lock()
	defer usage.mu.Unlock()
	if since := time.Since(usage.at); since >= 1500*time.Millisecond { // shared by all open browsers
		if now := cgField("cpu.stat", "usage_usec"); now > 0 {
			usage.ok = !usage.at.IsZero() && since < 30*time.Second
			usage.pct = float64(now-usage.cpu) / float64(since.Microseconds()) * 100
			usage.cpu, usage.at = now, time.Now()
		}
	}
	if usage.ok {
		p := usage.pct
		cpu = &p
	}
	return
}
