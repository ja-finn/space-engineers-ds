package main

// Roll a world back to one of the copies the game keeps in <world>/Backup/<yyyy-mm-dd hhmmss>/.
// The world's own files (everything directly in the world folder) are replaced; Backup/ and Storage/ are left alone.
// The files being replaced are first copied to <state>/rollbacks/<world>/<time>/, because the game prunes Backup/
// (MaxBackupSaves) and the newest state would otherwise be gone for good.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	backupTimeFmt  = "2006-01-02 150405"
	rollbacksKept  = 3
	rollbackTmpDir = ".restoring"
)

func rollbackDir(world string) string {
	return filepath.Join(stateDir(), "rollbacks", safeID(world))
}

// regularFiles lists the regular files directly in dir.
func regularFiles(dir string) []string {
	var l []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if e.Type().IsRegular() {
			l = append(l, e.Name())
		}
	}
	return l
}

func copyFiles(from, to string, names []string) error {
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	for _, n := range names {
		if err := copyFile(filepath.Join(from, n), filepath.Join(to, n)); err != nil {
			return err
		}
		if fi, err := os.Stat(filepath.Join(from, n)); err == nil {
			_ = os.Chtimes(filepath.Join(to, n), fi.ModTime(), fi.ModTime())
		}
	}
	return nil
}

// backupFolder returns the folder of the named game backup of a world, if it holds a world.
func backupFolder(d, save string) (string, bool) {
	if save == "" || save != filepath.Base(save) || strings.HasPrefix(save, ".") {
		return "", false
	}
	b := filepath.Join(d, "Backup", save)
	if _, err := os.Stat(filepath.Join(b, "Sandbox.sbc")); err != nil {
		return "", false
	}
	return b, true
}

// GET /api/world/saves?name=X -> the game's backups of the world, newest first
func handleWorldSaves(w http.ResponseWriter, r *http.Request) {
	d, ok := worldDir(r.URL.Query().Get("name"))
	if !ok {
		http.Error(w, "no such world", 404)
		return
	}
	type item struct {
		Name   string // folder name, what restore takes
		Time   time.Time
		SizeMB int64
	}
	out := []item{}
	ents, _ := os.ReadDir(filepath.Join(d, "Backup"))
	for _, e := range ents {
		b, ok := backupFolder(d, e.Name())
		if !e.IsDir() || !ok {
			continue
		}
		t, err := time.ParseInLocation(backupTimeFmt, e.Name(), time.Local)
		if err != nil {
			fi, _ := os.Stat(filepath.Join(b, "Sandbox.sbc"))
			t = fi.ModTime()
		}
		out = append(out, item{e.Name(), t, dirSize(b) >> 20})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	jsonOut(w, out)
}

// POST /api/world/restore?name=X&save=<backup folder> -> replaces the world's files with that backup
func handleWorldRestore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	name := r.URL.Query().Get("name")
	d, ok := worldDir(name)
	if !ok {
		http.Error(w, "no such world", 404)
		return
	}
	if active, _ := loadedWorld(); isRunning() && name == active {
		http.Error(w, "stop the server first: the running world is saved over the restored files", 409)
		return
	}
	save := r.URL.Query().Get("save")
	b, ok := backupFolder(d, save)
	if !ok {
		http.Error(w, "no such backup", 404)
		return
	}
	files := regularFiles(b)

	// 1. stage the backup next to the world, so a full disk or a bad file fails before anything is replaced
	tmp := filepath.Join(d, rollbackTmpDir)
	_ = os.RemoveAll(tmp)
	if err := copyFiles(b, tmp, files); err != nil {
		_ = os.RemoveAll(tmp)
		fail(w, 500, fmt.Errorf("copying the backup: %w", err))
		return
	}
	// 2. keep what is being replaced
	cur := regularFiles(d)
	keep := filepath.Join(rollbackDir(name), time.Now().Format(backupTimeFmt))
	if err := copyFiles(d, keep, cur); err != nil {
		_ = os.RemoveAll(tmp)
		_ = os.RemoveAll(keep)
		fail(w, 500, fmt.Errorf("keeping the current files: %w", err))
		return
	}
	pruneRollbacks(name)
	// 3. swap
	for _, n := range cur {
		_ = os.Remove(filepath.Join(d, n))
	}
	for _, n := range files {
		if err := os.Rename(filepath.Join(tmp, n), filepath.Join(d, n)); err != nil {
			fail(w, 500, fmt.Errorf("%w (the files before the restore are in %s)", err, keep))
			return
		}
	}
	_ = os.RemoveAll(tmp)
	procLog.add(fmt.Sprintf("[gui] world %q restored from backup %q; the files it had are kept in %s", name, save, keep))
	jsonOut(w, map[string]string{"restored": save, "kept": keep})
}

func pruneRollbacks(world string) {
	ents, _ := os.ReadDir(rollbackDir(world))
	var l []string
	for _, e := range ents {
		if e.IsDir() {
			l = append(l, e.Name())
		}
	}
	sort.Strings(l)
	for len(l) > rollbacksKept {
		_ = os.RemoveAll(filepath.Join(rollbackDir(world), l[0]))
		l = l[1:]
	}
}
