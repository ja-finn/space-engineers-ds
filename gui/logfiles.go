package main

// History of everything that is logged, for the Logs page: Torch and game logs (one file per day), chat, Steam's own
// logs, and the supervisor's process output, which is kept on disk here so that it survives a container restart.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type logFile struct {
	Name string
	Kind string // torch, keen, chat, proc, other
	Day  string `json:",omitempty"` // 2026-12-24
	Size int64
	Mod  time.Time
	path string
}

var dayRe = regexp.MustCompile(`\d{4}-\d\d-\d\d`)

func procLogDir() string { return filepath.Join(stateDir(), "logs") }

func logFiles() []logFile {
	out := []logFile{}
	add := func(pattern string, kind func(string) string) {
		m, _ := filepath.Glob(pattern)
		for _, p := range m {
			fi, err := os.Stat(p)
			if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
				continue
			}
			n := filepath.Base(p)
			out = append(out, logFile{Name: n, Kind: kind(n), Day: dayRe.FindString(n), Size: fi.Size(), Mod: fi.ModTime(), path: p})
		}
	}
	add(filepath.Join(dsDir, "[lL]ogs", "*"), func(n string) string {
		switch {
		case strings.HasPrefix(n, "Torch-"):
			return "torch"
		case strings.HasPrefix(n, "Keen-"):
			return "keen"
		case strings.HasPrefix(n, "Chat"):
			return "chat"
		}
		return "other"
	})
	add(filepath.Join(instanceDir, "SpaceEngineersDedicated_*.log"), func(string) string { return "other" })
	add(filepath.Join(procLogDir(), "process-*.log"), func(string) string { return "proc" })
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Day != out[j].Day {
			return out[i].Day > out[j].Day
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func findLog(name string) (logFile, bool) {
	for _, f := range logFiles() {
		if f.Name == name {
			return f, true
		}
	}
	return logFile{}, false
}

// ---------- reading ----------

type logLine struct {
	O int64  // offset of the line in the file
	L string `json:",omitempty"` // "w" warning, "e" error; lines without a time inherit it (stack traces)
	T string
	H bool `json:",omitempty"` // first line of an entry
}

var (
	logHeadRe  = regexp.MustCompile(`^\[?(\d{4}-\d\d-\d\d[ T])?\d\d:\d\d:\d\d`)
	logLevelRe = regexp.MustCompile(`\[(TRACE|DEBUG|INFO|WARN|ERROR|FATAL)\s*\]`)
)

// scanLog calls fn for every line that starts in [from, to); fn returns false to stop.
func scanLog(f *os.File, from, to int64, heads bool, fn func(l logLine, next int64) bool) error {
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReaderSize(f, 256<<10)
	level := ""
	for o := from; o < to; {
		b, err := r.ReadBytes('\n')
		if len(b) == 0 {
			return nil
		}
		next := o + int64(len(b))
		b = bytes.TrimRight(b, "\r\n")
		if o == 0 {
			b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
		}
		l := logLine{O: o, H: !heads || logHeadRe.Match(b)}
		if m := logLevelRe.FindSubmatch(b[:min(len(b), 80)]); m != nil {
			switch string(m[1]) {
			case "WARN":
				level = "w"
			case "ERROR", "FATAL":
				level = "e"
			default:
				level = ""
			}
		} else if l.H {
			level = ""
		}
		if len(b) > 16<<10 {
			b = append(b[:16<<10:16<<10], " …"...)
		}
		l.L, l.T = level, strings.ToValidUTF8(string(b), "\uFFFD")
		if !fn(l, next) || err != nil {
			return nil
		}
		o = next
	}
	return nil
}

// hasHeads: entries start with a time, so lines without one belong to the entry above
func hasHeads(f *os.File) bool {
	b := make([]byte, 64<<10)
	n, _ := f.ReadAt(b, 0)
	for _, l := range bytes.Split(b[:n], []byte("\n")) {
		if logHeadRe.Match(l) {
			return true
		}
	}
	return false
}

type logPage struct {
	Lines   []logLine
	Start   int64 // offset of the first line
	End     int64 // offset after the last line
	Older   bool
	Newer   bool
	Matches int              // entries that match, when filtering
	Starts  []map[string]any `json:",omitempty"` // server starts in this file
}

// readLog returns up to limit lines before (or, with after set, from) offset at.
func readLog(f *os.File, size, at int64, after bool, limit int) logPage {
	p := logPage{Lines: []logLine{}, Start: at, End: at}
	heads := hasHeads(f)
	if after {
		_ = scanLog(f, at, size, heads, func(l logLine, next int64) bool {
			p.Lines, p.End = append(p.Lines, l), next
			return len(p.Lines) < limit
		})
	} else {
		for win := int64(512 << 10); at > 0; win *= 4 {
			from := max(0, at-win)
			p.Lines = p.Lines[:0]
			first := from > 0 // starts inside a line
			_ = scanLog(f, from, at, heads, func(l logLine, next int64) bool {
				if !first {
					p.Lines, p.End = append(p.Lines, l), next
				}
				first = false
				return true
			})
			if len(p.Lines) > 0 || from == 0 {
				break
			}
		}
		if n := len(p.Lines); n > limit {
			p.Lines = p.Lines[n-limit:]
		}
	}
	if len(p.Lines) > 0 {
		p.Start = p.Lines[0].O
	}
	p.Older, p.Newer = p.Start > 0, p.End < size
	return p
}

type logFilter struct {
	q    []byte
	warn bool
}

const maxEntryLines = 200

// eachMatch calls fn for every entry (a line with a time plus the lines below it) that matches.
func (lf logFilter) eachMatch(f *os.File, size int64, stop func() bool, fn func(e []logLine, end int64)) {
	var e []logLine
	var end int64
	n, hit, lines := 0, false, 0
	done := func() {
		if len(e) > 0 && hit && (!lf.warn || e[0].L != "") {
			if n > maxEntryLines {
				e = append(e, logLine{O: end, L: e[0].L, T: fmt.Sprintf("… %d more lines", n-maxEntryLines)})
			}
			fn(e, end)
		}
	}
	_ = scanLog(f, 0, size, hasHeads(f), func(l logLine, next int64) bool {
		if l.H {
			done()
			e, n, hit = nil, 0, len(lf.q) == 0
		}
		if n++; n <= maxEntryLines {
			e = append(e, l)
		}
		hit = hit || bytes.Contains(bytes.ToLower([]byte(l.T)), lf.q)
		end = next
		lines++
		return lines%5000 != 0 || !stop()
	})
	done()
}

func (lf logFilter) read(f *os.File, size, at int64, after bool, limit int, stop func() bool) logPage {
	p := logPage{Lines: []logLine{}, Start: at, End: at}
	var ents [][]logLine
	var ends []int64
	count, full := 0, false
	lf.eachMatch(f, size, stop, func(e []logLine, end int64) {
		p.Matches++
		switch {
		case after && e[0].O < at:
			p.Older = true
		case after && full:
			p.Newer = true
		case !after && e[0].O >= at:
			p.Newer = true
		default:
			ents, ends = append(ents, e), append(ends, end)
			count += len(e)
			if after {
				full = count >= limit
			} else {
				for len(ents) > 1 && count-len(ents[0]) >= limit {
					count -= len(ents[0])
					ents, ends = ents[1:], ends[1:]
					p.Older = true
				}
			}
		}
	})
	if len(ents) > 0 {
		p.Start, p.End = ents[0][0].O, ends[len(ends)-1]
		for _, e := range ents {
			p.Lines = append(p.Lines, e...)
		}
	}
	return p
}

func filterOf(r *http.Request) (logFilter, bool) {
	q := r.URL.Query()
	lf := logFilter{q: bytes.ToLower([]byte(strings.TrimSpace(q.Get("q")))), warn: q.Get("lvl") == "w"}
	return lf, len(lf.q) > 0 || lf.warn
}

func handleLogFiles(w http.ResponseWriter, r *http.Request) {
	jsonOut(w, map[string]any{"files": logFiles(), "today": time.Now().Format("2006-01-02"), "keepDays": logKeepDays()})
}

// GET /api/logs/read?file=&before=|after=&limit=&q=&lvl=w&starts=1; without an offset: the end of the file
func handleLogRead(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	lf, ok := findLog(q.Get("file"))
	if !ok {
		http.Error(w, "This log file no longer exists.", 404)
		return
	}
	f, err := os.Open(lf.path)
	if err != nil {
		fail(w, 500, err)
		return
	}
	defer f.Close()
	at, after := lf.Size, false
	if v, err := strconv.ParseInt(q.Get("after"), 10, 64); err == nil {
		at, after = max(0, min(v, lf.Size)), true
	} else if v, err := strconv.ParseInt(q.Get("before"), 10, 64); err == nil {
		at = max(0, min(v, lf.Size))
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	var p logPage
	if flt, on := filterOf(r); on {
		p = flt.read(f, lf.Size, at, after, limit, func() bool { return r.Context().Err() != nil })
	} else {
		p = readLog(f, lf.Size, at, after, limit)
	}
	if q.Get("starts") != "" && lf.Kind == "torch" {
		_ = scanLog(f, 0, lf.Size, true, func(l logLine, _ int64) bool {
			if strings.HasSuffix(l.T, "Torch: Initializing server") {
				p.Starts = append(p.Starts, map[string]any{"O": l.O, "T": l.T[:min(8, len(l.T))]})
			}
			return true
		})
	}
	jsonOut(w, p)
}

// GET /api/logs/count?kind=&q=&lvl= -> {file: number of matching entries}
func handleLogCount(w http.ResponseWriter, r *http.Request) {
	flt, on := filterOf(r)
	out := map[string]int{}
	for _, lf := range logFiles() {
		if !on || lf.Kind != r.URL.Query().Get("kind") {
			continue
		}
		if f, err := os.Open(lf.path); err == nil {
			n := 0
			flt.eachMatch(f, lf.Size, func() bool { return r.Context().Err() != nil }, func([]logLine, int64) { n++ })
			f.Close()
			out[lf.Name] = n
		}
		if r.Context().Err() != nil {
			return
		}
	}
	jsonOut(w, out)
}

func handleLogDownload(w http.ResponseWriter, r *http.Request) {
	lf, ok := findLog(r.URL.Query().Get("file"))
	if !ok {
		http.Error(w, "This log file no longer exists.", 404)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", lf.Name))
	http.ServeFile(w, r, lf.path)
}

// ---------- clean-up ----------

func logKeepDays() int { // 0 = keep everything
	var v struct{ KeepDays int }
	if b, err := os.ReadFile(filepath.Join(stateDir(), "logs.json")); err == nil {
		_ = json.Unmarshal(b, &v)
	}
	return max(0, v.KeepDays)
}

// oldLogs lists dated log files whose last write is more than the given number of days ago.
func oldLogs(days int) []logFile {
	var out []logFile
	for _, f := range logFiles() {
		dated := f.Day != "" || strings.HasPrefix(f.Name, "SpaceEngineersDedicated_")
		if dated && time.Since(f.Mod) > time.Duration(days)*24*time.Hour {
			out = append(out, f)
		}
	}
	return out
}

// PUT /api/logs/keep {"KeepDays":30,"Check":true}: with Check only reports what would be deleted
func handleLogKeep(w http.ResponseWriter, r *http.Request) {
	var in struct {
		KeepDays int
		Check    bool
	}
	if r.Method != http.MethodPut {
		http.Error(w, "PUT", 405)
		return
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil || in.KeepDays < 0 || in.KeepDays > 3650 {
		http.Error(w, "bad number of days", 400)
		return
	}
	n, size := 0, int64(0)
	if in.KeepDays > 0 {
		for _, f := range oldLogs(in.KeepDays) {
			n++
			size += f.Size
		}
	}
	if !in.Check {
		if err := writeJSON(filepath.Join(stateDir(), "logs.json"), map[string]int{"KeepDays": in.KeepDays}); err != nil {
			fail(w, 500, err)
			return
		}
		cleanLogs()
	}
	jsonOut(w, map[string]any{"files": n, "size": size})
}

func cleanLogs() {
	d := logKeepDays()
	if d == 0 {
		return
	}
	n := 0
	for _, f := range oldLogs(d) {
		if os.Remove(f.path) == nil {
			n++
		}
	}
	if n > 0 {
		procLog.add(fmt.Sprintf("[gui] deleted %d log files older than %d days", n, d))
	}
}

// ---------- process output on disk ----------

type dayFile struct {
	day string
	f   *os.File
}

func (d *dayFile) write(l string) {
	now := time.Now()
	if day := now.Format("2006-01-02"); day != d.day {
		if d.f != nil {
			d.f.Close()
		}
		_ = os.MkdirAll(procLogDir(), 0o755)
		d.f, _ = os.OpenFile(filepath.Join(procLogDir(), "process-"+day+".log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		d.day = day
	}
	if d.f == nil {
		return
	}
	if !logHeadRe.MatchString(l) && strings.TrimLeft(l, " \t") == l { // indented lines belong to the one above
		l = now.Format("15:04:05.0000 ") + l
	}
	_, _ = d.f.WriteString(l + "\n")
}

// startLogs gives the console the end of the previous process output and starts the daily clean-up.
func startLogs() {
	if n := newest(filepath.Join(procLogDir(), "process-*.log")); n != "" {
		if f, err := os.Open(n); err == nil {
			if fi, err := f.Stat(); err == nil {
				for _, l := range readLog(f, fi.Size(), fi.Size(), false, 300).Lines {
					procLog.lines = append(procLog.lines, l.T)
				}
			}
			f.Close()
		}
	}
	procLog.file = &dayFile{}
	procLog.add("[gui] container started")
	go func() {
		for ; ; time.Sleep(6 * time.Hour) {
			cleanLogs()
		}
	}()
}
