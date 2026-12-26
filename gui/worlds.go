package main

// World management: list, choose which world the server loads, back up (zip download), delete (permanent).

import (
	"archive/zip"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const loadWorldPath = "MyConfigDedicated/LoadWorld"

func savesDir() string { return filepath.Join(instanceDir, "Saves") }

func worldDir(name string) (string, bool) {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".uploading") {
		return "", false
	}
	d := filepath.Join(savesDir(), name)
	if _, err := os.Stat(filepath.Join(d, "Sandbox.sbc")); err != nil {
		return "", false
	}
	return d, true
}

func baseName(winPath string) string {
	p := strings.TrimRight(strings.ReplaceAll(winPath, "\\", "/"), "/")
	return p[strings.LastIndex(p, "/")+1:]
}

// loadedWorld returns the world named by LoadWorld in the active dedicated config, and the staged one (if any).
func loadedWorld() (active, staged string) {
	f, ok := findCfg("dedicated")
	if !ok {
		return
	}
	if _, _, leaves, err := loadActive(f); err == nil {
		for _, l := range leaves {
			if l.Path == loadWorldPath {
				active = baseName(l.Value)
			}
		}
	}
	if st, err := readStaged("dedicated"); err == nil {
		for _, c := range st.Changes {
			if c.Path == loadWorldPath {
				staged = baseName(c.Value)
			}
		}
	}
	return
}

func isRunning() bool {
	sup.mu.Lock()
	defer sup.mu.Unlock()
	return sup.up
}

func dirSize(dir string) (n int64) {
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return
}

// GET /api/worlds
func handleWorlds(w http.ResponseWriter, r *http.Request) {
	active, staged := loadedWorld()
	type item struct {
		Name       string
		SizeMB     int64
		Modified   time.Time
		Loaded     bool // named by the active server config
		StagedLoad bool // will be loaded at the next start
	}
	out := []item{}
	ents, _ := os.ReadDir(savesDir())
	for _, e := range ents {
		d, ok := worldDir(e.Name())
		if !e.IsDir() || !ok {
			continue
		}
		fi, _ := os.Stat(filepath.Join(d, "Sandbox.sbc"))
		it := item{Name: e.Name(), SizeMB: dirSize(d) >> 20, Loaded: e.Name() == active, StagedLoad: staged != "" && e.Name() == staged}
		if fi != nil {
			it.Modified = fi.ModTime()
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	jsonOut(w, map[string]any{"worlds": out, "running": isRunning(), "active": active, "staged": staged})
}

// POST /api/world/use?name=X  -> stage LoadWorld in the server config (applied at the next start)
func handleWorldUse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	name := r.URL.Query().Get("name")
	if _, ok := worldDir(name); !ok {
		http.Error(w, "no such world", 404)
		return
	}
	f, _ := findCfg("dedicated")
	_, _, leaves, err := loadActive(f)
	if err != nil {
		fail(w, 500, err)
		return
	}
	var base string
	found := false
	for _, l := range leaves {
		if l.Path == loadWorldPath {
			base, found = l.Value, true
		}
	}
	if !found {
		http.Error(w, "LoadWorld not found in the server config", 500)
		return
	}
	value := `Z:\instance\Saves\` + name
	st, _ := readStaged("dedicated")
	var changes []change
	if st != nil {
		for _, c := range st.Changes {
			if c.Path != loadWorldPath {
				changes = append(changes, c)
			}
		}
	}
	if value != base {
		changes = append(changes, change{loadWorldPath, value, base})
	}
	if len(changes) == 0 {
		_ = os.Remove(stagedPath("dedicated"))
		jsonOut(w, map[string]int{"count": 0})
		return
	}
	now := time.Now()
	label := "use world " + name
	set := stagedSet{Ts: now.Format("20060102-150405") + "-" + slugify(label), Label: label, SavedAt: now, Changes: changes}
	if err := writeJSON(stagedPath("dedicated"), set); err != nil {
		fail(w, 500, err)
		return
	}
	_ = writeJSON(filepath.Join(histDir("dedicated"), set.Ts+".json"), set)
	pruneHistory("dedicated", set.Ts)
	jsonOut(w, map[string]int{"count": len(changes)})
}

// DELETE /api/world?name=X -> permanently deletes the world folder (never the loaded or staged one)
func handleWorldDelete(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	d, ok := worldDir(name)
	if !ok {
		http.Error(w, "no such world", 404)
		return
	}
	active, staged := loadedWorld()
	if name == active || name == staged {
		http.Error(w, "this world is the one the server loads (or will load); select another world first", 409)
		return
	}
	if err := os.RemoveAll(d); err != nil {
		fail(w, 500, err)
		return
	}
	procLog.add(fmt.Sprintf("[gui] world %q deleted permanently", name))
	jsonOut(w, map[string]string{"deleted": name})
}

// GET /api/world/backup?name=X[&full=1] -> zip of the world folder (without its autosave Backup/ folder unless full=1).
// Refused while the server is running the world, since the files are not consistent then.
func handleWorldBackup(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	d, ok := worldDir(name)
	if !ok {
		http.Error(w, "no such world", 404)
		return
	}
	if active, _ := loadedWorld(); isRunning() && name == active {
		http.Error(w, "stop the server first: the running world's files are not consistent while it is running", 409)
		return
	}
	full := r.URL.Query().Get("full") == "1"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s.zip"`, name, time.Now().Format("20060102-150405")))
	zw := zip.NewWriter(w)
	defer zw.Close()
	_ = filepath.WalkDir(d, func(p string, de fs.DirEntry, err error) error {
		if err != nil || p == d {
			return nil
		}
		rel, _ := filepath.Rel(d, p)
		if !full && (rel == "Backup" || strings.HasPrefix(rel, "Backup"+string(filepath.Separator))) {
			if de.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if de.IsDir() || !de.Type().IsRegular() {
			return nil
		}
		fi, err := de.Info()
		if err != nil {
			return nil
		}
		hdr, _ := zip.FileInfoHeader(fi)
		hdr.Name = name + "/" + filepath.ToSlash(rel)
		hdr.Method = zip.Deflate
		fw, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		in, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer in.Close()
		_, err = io.Copy(fw, in)
		return err
	})
}
