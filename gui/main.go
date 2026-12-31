// sedsgui: thin supervisor + web UI for Space Engineers Torch (under Wine) with the TorchRemote plugin.
// One process: starts/stops Torch as a child, proxies TorchRemote's REST API, tails logs (SSE), edits config files.
package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed ui.html
var uiHTML []byte

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

var (
	listen      = env("LISTEN", ":8080")
	dsDir       = env("DS_DIR", "/ds")
	instanceDir = env("INSTANCE_DIR", "/instance")
	torchCmd    = env("TORCH_CMD", "/usr/local/bin/run-torch.sh")
	remoteURL   = env("REMOTE_URL", "http://127.0.0.1:8081")
	autostart   = env("AUTOSTART", "true") == "true"
	password    = os.Getenv("GUI_PASSWORD") // optional basic auth (any user name)
	publicAddr  = strings.TrimSpace(os.Getenv("PUBLIC_ADDRESS")) // optional: shown in the UI as the address players join at
)

// ---------- ring buffer for supervisor/child output ----------

type ring struct {
	mu    sync.Mutex
	lines []string
	subs  map[chan string]struct{}
	file  *dayFile // also written here when set
}

func newRing() *ring { return &ring{subs: map[chan string]struct{}{}} }

func (r *ring) add(l string) {
	r.mu.Lock()
	if r.file != nil {
		r.file.write(l)
	}
	r.lines = append(r.lines, l)
	if len(r.lines) > 1000 {
		r.lines = r.lines[len(r.lines)-1000:]
	}
	for c := range r.subs {
		select {
		case c <- l:
		default:
		}
	}
	r.mu.Unlock()
}
func (r *ring) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}
func (r *ring) sub() chan string {
	c := make(chan string, 256)
	r.mu.Lock()
	r.subs[c] = struct{}{}
	r.mu.Unlock()
	return c
}
func (r *ring) unsub(c chan string) { r.mu.Lock(); delete(r.subs, c); r.mu.Unlock() }

type lineWriter struct {
	r   *ring
	buf []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.r.add(strings.TrimRight(string(w.buf[:i]), "\r"))
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

var procLog = newRing()

// ---------- supervisor ----------

type Sup struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	up       bool
	stopping bool
	started  time.Time
	exited   chan struct{}
	exitCode int
	exitAt   time.Time
	want     bool // the user (or autostart) wants the server running; the watchdog restarts it when it is not
}

var sup = &Sup{exitCode: -1}

// Start, Stop and Kill are the user's actions and set the intent the watchdog follows; the lower-case
// variants are used by the watchdog itself and leave the intent alone.
func (s *Sup) Start() error { wdUserStart(); return s.start() }
func (s *Sup) Stop() error {
	s.mu.Lock()
	s.want = false
	s.mu.Unlock()
	return s.stop()
}
func (s *Sup) Kill() {
	s.mu.Lock()
	s.want = false
	s.mu.Unlock()
	s.kill()
}

func (s *Sup) start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.up {
		return errors.New("already running")
	}
	s.want = true
	if hasStrays() { // an orphan from an earlier run would hold the ports
		procLog.add("[gui] found a leftover Torch process from an earlier run; removing it")
		killStrays()
		time.Sleep(2 * time.Second)
	}
	applyAllStaged()
	pluginsChanged.Store(false)
	cmd := exec.Command(torchCmd)
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	lw := &lineWriter{r: procLog}
	cmd.Stdout, cmd.Stderr = lw, lw
	if err := cmd.Start(); err != nil {
		return err
	}
	s.cmd, s.up, s.stopping, s.started = cmd, true, false, time.Now()
	s.exited = make(chan struct{})
	exited := s.exited
	procLog.add(fmt.Sprintf("[gui] started %s (pid %d)", torchCmd, cmd.Process.Pid))
	go watchHealthy(exited)
	go func() {
		err := cmd.Wait()
		code := 0
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else {
				code = -2
			}
		}
		s.mu.Lock()
		s.up, s.stopping, s.exitCode, s.exitAt = false, false, code, time.Now()
		s.mu.Unlock()
		procLog.add(fmt.Sprintf("[gui] process exited with code %d", code))
		close(exited)
	}()
	return nil
}

func (s *Sup) signalGroup(sig syscall.Signal) {
	s.mu.Lock()
	cmd := s.cmd
	up := s.up
	s.mu.Unlock()
	if up && cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, sig)
	}
}

// killStrays removes every Torch and Wine process, wherever it is. Torch relaunches itself after an
// update, and that copy is detached from the supervised process group, so signalling the group is not
// enough; this also catches orphans left behind by a runaway process.
func killStrays() {
	_ = exec.Command("pkill", "-KILL", "-f", `Torch\.Server\.exe`).Run()
	_ = exec.Command("wineserver", "-k").Run()
}

func hasStrays() bool { return exec.Command("pgrep", "-f", `Torch\.Server\.exe`).Run() == nil }

func (s *Sup) kill() {
	defer killStrays()
	s.signalGroup(syscall.SIGTERM)
	s.mu.Lock()
	ex := s.exited
	s.mu.Unlock()
	if ex == nil {
		return
	}
	select {
	case <-ex:
	case <-time.After(5 * time.Second):
		s.signalGroup(syscall.SIGKILL)
		killStrays()
		select {
		case <-ex:
		case <-time.After(5 * time.Second):
		}
	}
}

// Stop asks TorchRemote for a save + stop, then waits for the process to exit; falls back to killing.
func (s *Sup) stop() error {
	s.mu.Lock()
	if !s.up {
		s.mu.Unlock()
		return nil
	}
	s.stopping = true
	ex := s.exited
	s.mu.Unlock()
	procLog.add("[gui] graceful stop requested (save + stop via TorchRemote)")
	wait := 90 * time.Second
	lines := procLog.sub()
	defer procLog.unsub(lines)
	refused := make(chan struct{}, 1)
	go func() {
		if _, err := remoteDo("POST", "/server/stop", strings.NewReader(`{"save":true}`), 120*time.Second); err != nil &&
			strings.Contains(err.Error(), "connection refused") {
			refused <- struct{}{}
		}
	}()
	// Under Wine the process can hang after the game has saved: SteamGameServer_Shutdown() throws an
	// AccessViolationException and Keen shows a modal error message nobody can click. Once the shutdown
	// line (or that exception) shows up in the process output, give it a short grace period, then kill.
	// The world is already saved at that point.
	deadline := time.After(wait)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var seenAt time.Time
	for {
		select {
		case <-ex:
			return nil
		case <-deadline:
			procLog.add("[gui] process did not exit in time, killing")
			s.kill()
			return nil
		case <-refused:
			procLog.add("[gui] TorchRemote not reachable (still loading?), stopping hard soon")
			deadline = time.After(3 * time.Second)
		case l := <-lines:
			if seenAt.IsZero() && (strings.Contains(l, "Shutting down server...") || strings.Contains(l, "AccessViolationException")) {
				seenAt = time.Now()
			}
		case <-tick.C:
			if !seenAt.IsZero() && time.Since(seenAt) > 15*time.Second {
				procLog.add("[gui] game finished saving and is stuck in shutdown (Steam shutdown crash under Wine); killing")
				s.kill()
				return nil
			}
		}
	}
}

// ---------- TorchRemote access ----------

var keyRe = regexp.MustCompile(`<SecurityKey>([^<]+)</SecurityKey>`)

func token() string {
	b, err := os.ReadFile(filepath.Join(instanceDir, "TorchRemote.cfg"))
	if err != nil {
		return ""
	}
	if m := keyRe.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

func remoteDo(method, path string, body io.Reader, timeout time.Duration) ([]byte, error) {
	req, err := http.NewRequest(method, remoteURL+"/api/v1"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token())
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return b, fmt.Errorf("remote %s %s: %d", method, path, resp.StatusCode)
	}
	return b, nil
}

// ---------- HTTP handlers ----------

func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, code int, err error) {
	http.Error(w, err.Error(), code)
}

func handleState(w http.ResponseWriter, r *http.Request) {
	sup.mu.Lock()
	st := map[string]any{
		"process":  map[bool]string{true: "up", false: "stopped"}[sup.up],
		"stopping": sup.stopping,
		"exitCode": sup.exitCode,
	}
	if sup.up {
		st["uptimeSec"] = int(time.Since(sup.started).Seconds())
	}
	up := sup.up
	sup.mu.Unlock()
	st["watchdog"] = wdStatus()
	st["world"], _ = loadedWorld()
	st["cores"] = runtime.NumCPU()
	st["address"] = publicAddr
	st["cpu"], st["mem"] = usageNow()
	staged, _ := filepath.Glob(filepath.Join(stateDir(), "staged", "*.json"))
	st["staged"] = len(staged)
	st["pluginsChanged"] = pluginsChanged.Load()
	if up {
		if b, err := remoteDo("GET", "/server/status", nil, 2*time.Second); err == nil {
			var v any
			if json.Unmarshal(b, &v) == nil {
				st["torch"] = v
			}
			if pb, err := remoteDo("GET", "/players", nil, 2*time.Second); err == nil {
				// Steam IDs are 64-bit: keep the digits exact (float64/JS numbers would round them, and kick the wrong id).
				var p []map[string]any
				dec := json.NewDecoder(bytes.NewReader(pb))
				dec.UseNumber()
				if dec.Decode(&p) == nil {
					for _, m := range p {
						for k, v := range m {
							if n, ok := v.(json.Number); ok && strings.EqualFold(k, "clientId") {
								m[k] = n.String()
							}
						}
					}
					p = realPlayers(p)
					noteMemberCount(len(p), st["torch"])
					st["players"] = p
				}
			}
		}
	}
	jsonOut(w, st)
}

func handleAction(fn func() error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", 405)
			return
		}
		if err := fn(); err != nil {
			fail(w, 409, err)
			return
		}
		jsonOut(w, map[string]string{"ok": "true"})
	}
}

func handleCommand(w http.ResponseWriter, r *http.Request) {
	var in struct{ Command string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || strings.TrimSpace(in.Command) == "" {
		http.Error(w, "need {command}", 400)
		return
	}
	cmd := strings.TrimPrefix(strings.TrimSpace(in.Command), "!")
	// Torch's own restart/stop make the whole process exit (code 255) and nothing brings it back,
	// so route them through the supervisor (graceful save + stop, and start again for restart).
	if f := strings.Fields(cmd); len(f) > 0 && (strings.EqualFold(f[0], "restart") || strings.EqualFold(f[0], "stop")) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if strings.EqualFold(f[0], "restart") {
			go func() {
				if err := sup.Stop(); err == nil {
					_ = sup.Start()
				}
			}()
			_, _ = w.Write([]byte("restarting through the supervisor (save, stop, start)"))
		} else {
			go func() { _ = sup.Stop() }()
			_, _ = w.Write([]byte("stopping through the supervisor (save, stop)"))
		}
		return
	}
	b, code, err := torchCommand(r.Context(), cmd)
	if err != nil {
		fail(w, 502, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

// torchCommand runs a Torch command (no leading "!") and returns the replies of the next 3 s as a JSON list.
func torchCommand(ctx context.Context, cmd string) ([]byte, int, error) {
	body, _ := json.Marshal(map[string]any{"command": cmd, "streamed": true, "streamingDuration": "00:00:03"})
	req, _ := http.NewRequestWithContext(ctx, "POST", remoteURL+"/api/v1/chat/command", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token())
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	return b, resp.StatusCode, err
}

// ---------- world upload ----------

var worldNameRe = regexp.MustCompile(`[^A-Za-z0-9._ -]+`)

// PUT /api/world?name=<zip name without extension>[&overwrite=1]  body = the zip.
// The zip must contain a world folder (the one holding Sandbox.sbc), either at the top or inside one folder.
func handleWorldUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		handleWorldDelete(w, r)
		return
	}
	if r.Method != http.MethodPut {
		http.Error(w, "PUT the zip as the body", 405)
		return
	}
	name := strings.Trim(worldNameRe.ReplaceAllString(strings.TrimSuffix(r.URL.Query().Get("name"), ".zip"), "_"), ". ")
	if name == "" {
		http.Error(w, "need ?name=", 400)
		return
	}
	dest := filepath.Join(instanceDir, "Saves", name)
	// Only a real world is a conflict. A folder that is not a world (the mods' storage for a session name, or
	// a leftover) is merged into, and never deleted.
	_, isWorld := worldDir(name)
	var existing bool
	if st, err := os.Stat(dest); err == nil && st.IsDir() {
		existing = true
	}
	if isWorld && r.URL.Query().Get("overwrite") != "1" {
		// read the rest of the upload first, or a browser that is still sending sees a dropped connection
		// instead of this answer
		_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 4<<30))
		http.Error(w, "a world named "+name+" already exists", 409)
		return
	}
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		fail(w, 500, err)
		return
	}
	tmp, err := os.CreateTemp(stateDir(), "upload-*.zip")
	if err != nil {
		fail(w, 500, err)
		return
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, http.MaxBytesReader(w, r.Body, 4<<30))
	tmp.Close()
	if err != nil {
		fail(w, 400, err)
		return
	}
	zr, err := zip.OpenReader(tmp.Name())
	if err != nil {
		http.Error(w, "not a valid zip: "+err.Error(), 400)
		return
	}
	defer zr.Close()
	root, found := "", false
	for _, f := range zr.File {
		p := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		if path.Base(p) == "Sandbox.sbc" && !strings.Contains(p, "__MACOSX") {
			d := path.Dir(p)
			if d == "." {
				d = ""
			}
			if !found || len(d) < len(root) {
				root, found = d, true
			}
		}
	}
	if !found {
		http.Error(w, "no Sandbox.sbc found in the zip: zip the world folder itself (the one that contains Sandbox.sbc)", 400)
		return
	}
	stage := dest + ".uploading"
	_ = os.RemoveAll(stage)
	var total int64
	for _, f := range zr.File {
		p := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		if strings.Contains(p, "__MACOSX") || (root != "" && !strings.HasPrefix(p, root+"/")) {
			continue
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
		if rel == "" {
			continue
		}
		target := filepath.Join(stage, filepath.FromSlash(rel))
		if target != stage && !strings.HasPrefix(target, stage+string(filepath.Separator)) { // zip-slip
			_ = os.RemoveAll(stage)
			http.Error(w, "unsafe path in zip: "+f.Name, 400)
			return
		}
		if f.FileInfo().IsDir() {
			_ = os.MkdirAll(target, 0o755)
			continue
		}
		if !f.Mode().IsRegular() {
			continue // no symlinks etc.
		}
		total += int64(f.UncompressedSize64)
		if total > 8<<30 {
			_ = os.RemoveAll(stage)
			http.Error(w, "world too large (8 GB limit)", 400)
			return
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			fail(w, 500, err)
			return
		}
		rc, err := f.Open()
		if err != nil {
			fail(w, 500, err)
			return
		}
		out, err := os.Create(target)
		if err == nil {
			_, err = io.Copy(out, io.LimitReader(rc, int64(f.UncompressedSize64)+1))
			out.Close()
		}
		rc.Close()
		if err != nil {
			_ = os.RemoveAll(stage)
			fail(w, 500, err)
			return
		}
	}
	if existing && !isWorld {
		if err := mergeOver(stage, dest); err != nil {
			fail(w, 500, err)
			return
		}
	} else {
		if r.URL.Query().Get("overwrite") == "1" {
			_ = os.RemoveAll(dest)
		}
		if err := os.Rename(stage, dest); err != nil {
			fail(w, 500, err)
			return
		}
	}
	procLog.add(fmt.Sprintf("[gui] world %q uploaded (%d MB zip)", name, n>>20))
	jsonOut(w, map[string]any{"name": name, "loadWorld": `Z:\instance\Saves\` + name})
}

// mergeOver moves an unpacked world (stage) into a folder that exists but is not a world. Files in the
// existing Storage folder are the mods' current settings and are kept; everything else comes from the upload.
func mergeOver(stage, dest string) error {
	ents, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	for _, e := range ents {
		src, dst := filepath.Join(stage, e.Name()), filepath.Join(dest, e.Name())
		if e.IsDir() && e.Name() == "Storage" && isDir(dst) {
			err = filepath.WalkDir(src, func(p string, d fs.DirEntry, werr error) error {
				if werr != nil || d.IsDir() {
					return werr
				}
				rel, _ := filepath.Rel(src, p)
				t := filepath.Join(dst, rel)
				if _, serr := os.Stat(t); serr == nil {
					return nil // keep the mod's current file
				}
				if merr := os.MkdirAll(filepath.Dir(t), 0o755); merr != nil {
					return merr
				}
				return os.Rename(p, t)
			})
			if err != nil {
				return err
			}
			continue
		}
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
		if err := os.Rename(src, dst); err != nil {
			return err
		}
	}
	return os.RemoveAll(stage)
}

// ---------- log streaming (SSE) ----------

func newest(pattern string) string {
	m, _ := filepath.Glob(pattern)
	best, bt := "", time.Time{}
	for _, f := range m {
		if fi, err := os.Stat(f); err == nil && fi.ModTime().After(bt) {
			best, bt = f, fi.ModTime()
		}
	}
	return best
}

func sse(w http.ResponseWriter, line string) {
	b, _ := json.Marshal(line)
	fmt.Fprintf(w, "data: %s\n\n", b)
}

func handleLogs(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	src := r.URL.Query().Get("src")
	if src == "proc" {
		for _, l := range procLog.snapshot() {
			sse(w, l)
		}
		fl.Flush()
		c := procLog.sub()
		defer procLog.unsub(c)
		for {
			select {
			case l := <-c:
				sse(w, l)
				fl.Flush()
			case <-r.Context().Done():
				return
			}
		}
	}
	pattern := filepath.Join(dsDir, "[lL]ogs", "Torch-*.log")
	if src == "keen" {
		pattern = filepath.Join(instanceDir, "SpaceEngineersDedicated_*.log")
	}
	var cur string
	var off int64
	first := true
	tick := time.NewTicker(700 * time.Millisecond)
	defer tick.Stop()
	for {
		if f := newest(pattern); f != cur {
			cur, off = f, 0
			if first && f != "" {
				const tail = 256 << 10
				if fi, err := os.Stat(f); err == nil && fi.Size() > tail {
					off = fi.Size() - tail
				} else if m, _ := filepath.Glob(pattern); len(m) > 1 { // a new day has just begun: show the end of the previous file too
					sort.Strings(m)
					if i := slices.Index(m, f); i > 0 {
						if pf, err := os.Open(m[i-1]); err == nil {
							if pi, err := pf.Stat(); err == nil {
								for _, l := range readLog(pf, pi.Size(), pi.Size(), false, 1000).Lines {
									sse(w, l.T)
								}
							}
							pf.Close()
						}
					}
				}
			}
		}
		if cur != "" {
			if f, err := os.Open(cur); err == nil {
				if fi, _ := f.Stat(); fi != nil {
					if fi.Size() < off {
						off = 0
					}
					if fi.Size() > off {
						_, _ = f.Seek(off, io.SeekStart)
						data, _ := io.ReadAll(io.LimitReader(f, 1<<20))
						// only emit complete lines
						if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
							chunk := data[:i]
							off += int64(i + 1)
							sc := bufio.NewScanner(bytes.NewReader(chunk))
							sc.Buffer(make([]byte, 1<<20), 1<<20)
							skip := first && off > int64(len(chunk)+1) // started mid-file: drop partial first line
							for sc.Scan() {
								if skip {
									skip = false
									continue
								}
								sse(w, strings.TrimRight(sc.Text(), "\r"))
							}
							fl.Flush()
						}
					}
				}
				f.Close()
			}
		}
		first = false
		select {
		case <-tick.C:
		case <-r.Context().Done():
			return
		}
	}
}

// ---------- config files ----------

type cfgFile struct{ ID, Label, Path string }

func cfgFiles() []cfgFile {
	l := []cfgFile{
		{"dedicated", "SpaceEngineers-Dedicated.cfg (server settings)", filepath.Join(instanceDir, "SpaceEngineers-Dedicated.cfg")},
		{"torch", "Torch.cfg", filepath.Join(dsDir, "Torch.cfg")},
		{"torchremote", "TorchRemote.cfg", filepath.Join(instanceDir, "TorchRemote.cfg")},
	}
	// plugin settings: Torch plugins keep their config as <instance>/<Name>.cfg
	pc, _ := filepath.Glob(filepath.Join(instanceDir, "*.cfg"))
	sort.Strings(pc)
	for _, p := range pc {
		n := strings.TrimSuffix(filepath.Base(p), ".cfg")
		if n == "SpaceEngineers-Dedicated" || n == "TorchRemote" {
			continue
		}
		l = append(l, cfgFile{"plugin:" + n, "Plugin " + n + ": " + n + ".cfg", p})
	}
	m, _ := filepath.Glob(filepath.Join(instanceDir, "Saves", "*", "Sandbox_config.sbc"))
	sort.Strings(m)
	for _, p := range m {
		w := filepath.Base(filepath.Dir(p))
		l = append(l, cfgFile{"world:" + w, "World " + w + ": Sandbox_config.sbc", p})
	}
	return append(l, modStorageFiles()...)
}

// modStorageFiles lists the XML config files (.xml, .cfg) that mods keep in a world's Storage folder.
// The id is mod:<world>/<folder>/<file>, where <world> is the world's own folder. Other files there are the
// mods' own data and are left out.
func modStorageFiles() []cfgFile {
	var l []cfgFile
	cfgs, _ := filepath.Glob(filepath.Join(instanceDir, "Saves", "*", "Sandbox_config.sbc"))
	sort.Strings(cfgs)
	for _, c := range cfgs {
		world := filepath.Base(filepath.Dir(c))
		m, _ := filepath.Glob(filepath.Join(modStorageDir(world), "*", "*"))
		sort.Strings(m)
		for _, p := range m {
			if ext := strings.ToLower(filepath.Ext(p)); ext != ".xml" && ext != ".cfg" { // extensionless files are the mods' own data
				continue
			}
			if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() || st.Size() > 4<<20 || !looksXML(p) {
				continue
			}
			folder := filepath.Base(filepath.Dir(p))
			file := filepath.Base(p)
			l = append(l, cfgFile{"mod:" + world + "/" + folder + "/" + file, "Mod " + modFolderName(folder) + " (" + world + "): " + file, p})
		}
	}
	return l
}

var sessionNameRe = regexp.MustCompile(`<SessionName>([^<]*)</SessionName>`)
var badFolderChars = strings.NewReplacer("<", "-", ">", "-", ":", "-", "\"", "-", "/", "-", "\\", "-", "|", "-", "?", "-", "*", "-")

// sessionFolder is the name of the Saves folder the game uses for a world's mod storage: the world's session
// name (SessionName in Sandbox_config.sbc) with characters that are not allowed in a folder name replaced.
// Empty if it cannot be told.
func sessionFolder(world string) string {
	b, err := os.ReadFile(filepath.Join(instanceDir, "Saves", world, "Sandbox_config.sbc"))
	if err != nil {
		return ""
	}
	m := sessionNameRe.FindSubmatch(b)
	if m == nil {
		return ""
	}
	var name string
	if x := (struct {
		S string `xml:",chardata"`
	}{}); xml.Unmarshal([]byte("<S>"+string(m[1])+"</S>"), &x) == nil {
		name = x.S
	}
	name = strings.TrimSpace(badFolderChars.Replace(name))
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return name
}

// modStorageDir is the Storage folder that mods really use for a world. The game keeps it under a folder
// named after the world's session name, which is not necessarily the folder the world loads from. If that
// folder does not exist, the world's own Storage folder is used.
func modStorageDir(world string) string {
	if name := sessionFolder(world); name != "" {
		if d := filepath.Join(instanceDir, "Saves", name, "Storage"); isDir(d) {
			return d
		}
	}
	return filepath.Join(instanceDir, "Saves", world, "Storage")
}

func isDir(p string) bool { st, err := os.Stat(p); return err == nil && st.IsDir() }

var modFolderRe = regexp.MustCompile(`^\d+\.sbm_`)

func modFolderName(folder string) string { return modFolderRe.ReplaceAllString(folder, "") }

func looksXML(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, 64)
	n, _ := f.Read(b)
	return bytes.HasPrefix(bytes.TrimLeft(bytes.TrimPrefix(b[:n], []byte("\xef\xbb\xbf")), " \t\r\n"), []byte("<"))
}

func findCfg(id string) (cfgFile, bool) {
	for _, f := range cfgFiles() {
		if f.ID == id {
			return f, true
		}
	}
	return cfgFile{}, false
}

func handleFiles(w http.ResponseWriter, r *http.Request) {
	type item struct{ ID, Label, Note string }
	var out []item
	for _, f := range cfgFiles() {
		if _, err := os.Stat(f.Path); err == nil {
			note := ""
			if strings.HasPrefix(f.ID, "mod:") { // where the mod really keeps it
				if rel, err := filepath.Rel(filepath.Join(instanceDir, "Saves"), filepath.Dir(filepath.Dir(f.Path))); err == nil {
					note = "Saves/" + filepath.ToSlash(rel)
				}
			}
			out = append(out, item{f.ID, f.Label, note})
		}
	}
	jsonOut(w, out)
}

func handleFile(w http.ResponseWriter, r *http.Request) {
	f, ok := findCfg(r.URL.Query().Get("id"))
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
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")))
	default:
		http.Error(w, "GET only (edits go through /api/staged)", 405)
	}
}


// ---------- field-level parsing and staged edits ----------
// Leaf elements are located by byte offset and patched in place, so everything else in the file
// (namespaces, attributes, comments, BOM, formatting) stays byte-identical. Edits are staged as
// {path -> value} and applied onto whatever the file contains at the next start.

type node struct {
	name               string
	idx                int
	parent             *node
	children           []*node
	counts             map[string]int
	tagStart, tagEnd   int
	textStart, textEnd int
	hasText            bool
	text               strings.Builder
	selfClosing        bool
}

type leaf struct {
	Path, Parent, Name, Value string
	n                         *node
}

func splitBOM(b []byte) ([]byte, []byte) {
	if bytes.HasPrefix(b, []byte("\xef\xbb\xbf")) {
		return b[:3], b[3:]
	}
	return nil, b
}

func parseLeaves(body []byte) ([]leaf, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	// some mods declare utf-16 in files that are UTF-8 on disk
	dec.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	root := &node{counts: map[string]int{}}
	cur := root
	for {
		pre := int(dec.InputOffset())
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			cur.counts[t.Name.Local]++
			n := &node{name: t.Name.Local, idx: cur.counts[t.Name.Local], parent: cur, counts: map[string]int{}, tagStart: pre, tagEnd: int(dec.InputOffset())}
			n.selfClosing = bytes.HasSuffix(body[n.tagStart:n.tagEnd], []byte("/>"))
			n.textStart, n.textEnd = n.tagEnd, n.tagEnd
			cur.children = append(cur.children, n)
			cur = n
		case xml.CharData:
			if cur != root && len(cur.children) == 0 {
				if !cur.hasText {
					cur.textStart, cur.hasText = pre, true
				}
				cur.textEnd = int(dec.InputOffset())
				cur.text.Write(t)
			}
		case xml.EndElement:
			if cur.parent == nil {
				return nil, errors.New("unbalanced XML")
			}
			cur = cur.parent
		}
	}
	if cur != root {
		return nil, errors.New("unclosed element " + cur.name)
	}
	var out []leaf
	var walk func(n *node, path string)
	walk = func(n *node, path string) {
		for _, c := range n.children {
			seg := c.name
			if n.counts[c.name] > 1 {
				seg += fmt.Sprintf("[%d]", c.idx)
			}
			p := seg
			if path != "" {
				p = path + "/" + seg
			}
			if len(c.children) == 0 {
				out = append(out, leaf{Path: p, Parent: path, Name: seg, Value: strings.TrimSpace(c.text.String()), n: c})
			} else {
				walk(c, p)
			}
		}
	}
	walk(root, "")
	return out, nil
}

var escText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace

// patchLeaves returns body with the given leaf values replaced (leaves must come from parseLeaves(body)).
func patchLeaves(body []byte, leaves []leaf, vals map[string]string) []byte {
	type rep struct {
		s, e int
		txt  string
	}
	var reps []rep
	for _, l := range leaves {
		v, ok := vals[l.Path]
		if !ok || v == l.Value {
			continue
		}
		n := l.n
		if n.selfClosing {
			tag := body[n.tagStart:n.tagEnd]
			inner := bytes.TrimRight(tag[:len(tag)-2], " \t\r\n")
			name := inner[1:]
			if i := bytes.IndexAny(name, " \t\r\n"); i >= 0 {
				name = name[:i]
			}
			reps = append(reps, rep{n.tagStart, n.tagEnd, string(inner) + ">" + escText(v) + "</" + string(name) + ">"})
		} else {
			reps = append(reps, rep{n.textStart, n.textEnd, escText(v)})
		}
	}
	sort.Slice(reps, func(i, j int) bool { return reps[i].s > reps[j].s })
	out := append([]byte(nil), body...)
	for _, r := range reps {
		out = append(out[:r.s], append([]byte(r.txt), out[r.e:]...)...)
	}
	return out
}

type change struct{ Path, Value, Base string }
type stagedSet struct {
	Ts      string // iteration id (history file name): timestamp plus optional label slug
	Label   string `json:",omitempty"`
	SavedAt time.Time
	Changes []change
	Applied *time.Time `json:",omitempty"`
}

func stateDir() string { return filepath.Join(instanceDir, ".sedsgui") }
func safeID(id string) string {
	return strings.NewReplacer(":", "_", "/", "_", "\\", "_").Replace(id)
}
func stagedPath(id string) string {
	return filepath.Join(stateDir(), "staged", safeID(id)+".json")
}
func histDir(id string) string { return filepath.Join(stateDir(), "history", safeID(id)) }

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(v, "", " ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readStaged(id string) (*stagedSet, error) {
	b, err := os.ReadFile(stagedPath(id))
	if err != nil {
		return nil, err
	}
	var st stagedSet
	return &st, json.Unmarshal(b, &st)
}

func loadActive(f cfgFile) (bom, body []byte, leaves []leaf, err error) {
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		return nil, nil, nil, err
	}
	bom, body = splitBOM(raw)
	leaves, err = parseLeaves(body)
	return
}

// GET /api/fields?id=  -> active values + staged values + iteration history
func handleFields(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	f, ok := findCfg(id)
	if !ok {
		http.Error(w, "unknown file", 404)
		return
	}
	_, body, leaves, err := loadActive(f)
	if err != nil {
		fail(w, 500, err)
		return
	}
	type field struct {
		Path, Parent, Name, Value string
		Staged                    *string `json:",omitempty"`
		Label, Desc               string   `json:",omitempty"`
		Options                   []string `json:",omitempty"`
		Kind                      string   `json:",omitempty"`
		Unset                     bool     `json:",omitempty"` // not in the file; the plugin uses its default
	}
	st, _ := readStaged(id)
	sv := map[string]string{}
	if st != nil {
		for _, c := range st.Changes {
			sv[c.Path] = c.Value
		}
	}
	lp := listPaths(f)
	fields := make([]field, 0, len(leaves))
	var schema *shape
	if root, err := parseTree(body); err == nil {
		schema = schemaFor(id, root)
	}
	for _, l := range leaves {
		if underAny(l.Path, lp) { // shown in the list editor
			continue
		}
		// The session settings inside the server config are only used for new worlds; for a loaded world they come from the world files.
		if id == "dedicated" && strings.Contains("/"+l.Path+"/", "/SessionSettings/") {
			continue
		}
		if strings.Contains("/"+l.Path+"/", "/Mods/") { // edited with the dedicated mod list editor
			continue
		}
		prop, hidden := schema.atPath(l.Path)
		if hidden {
			continue
		}
		fd := field{Path: l.Path, Parent: l.Parent, Name: l.Name, Value: l.Value}
		if prop != nil {
			fd.Label, fd.Desc, fd.Kind, fd.Options = prop.Label, prop.Desc, prop.Shape.Kind, prop.Shape.Options
		}
		if v, ok := sv[l.Path]; ok {
			vv := v
			fd.Staged = &vv
		}
		fields = append(fields, fd)
	}
	for _, u := range unsetFields(id, body) {
		fd := field{Path: u.Path, Parent: u.Parent, Name: u.Prop.Name, Unset: true,
			Label: u.Prop.Label, Desc: u.Prop.Desc, Kind: u.Prop.Shape.Kind, Options: u.Prop.Shape.Options}
		if v, ok := sv[u.Path]; ok {
			fd.Staged = &v
		}
		at := slices.IndexFunc(fields, func(x field) bool { return x.Path == u.Next })
		if at < 0 {
			at = len(fields)
		}
		fields = slices.Insert(fields, at, fd)
	}
	type hist struct {
		Ts      string
		Label   string
		SavedAt time.Time
		Count   int
		Applied *time.Time `json:",omitempty"`
	}
	var hs []hist
	ents, _ := os.ReadDir(histDir(id))
	for _, e := range ents {
		if b, err := os.ReadFile(filepath.Join(histDir(id), e.Name())); err == nil {
			var s stagedSet
			if json.Unmarshal(b, &s) == nil {
				hs = append(hs, hist{s.Ts, s.Label, s.SavedAt, len(s.Changes), s.Applied})
			}
		}
	}
	sort.Slice(hs, func(i, j int) bool { return hs[i].Ts > hs[j].Ts })
	out := map[string]any{"fields": fields, "history": hs, "keep": keepIterations(), "rawStaged": readStagedRaw(id) != nil}
	if st != nil {
		out["staged"] = map[string]any{"ts": st.Ts, "savedAt": st.SavedAt, "count": len(st.Changes)}
	}
	jsonOut(w, out)
}

// PUT /api/staged?id=  body {"changes":[{"path":..,"value":..}]}  -> stores a new iteration (replaces the staged set)
// DELETE /api/staged?id=  -> discards the staged set
func handleStaged(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	f, ok := findCfg(id)
	if !ok {
		http.Error(w, "unknown file", 404)
		return
	}
	switch r.Method {
	case http.MethodDelete:
		_ = os.Remove(stagedPath(id))
		jsonOut(w, map[string]int{"count": 0})
	case http.MethodPut:
		if readStagedRaw(id) != nil {
			http.Error(w, errRawStaged.Error(), 409)
			return
		}
		var in struct {
			Changes []change
			Label   string
			Keep    int
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&in); err != nil {
			http.Error(w, "bad JSON: "+err.Error(), 400)
			return
		}
		_, body, leaves, err := loadActive(f)
		if err != nil {
			fail(w, 500, err)
			return
		}
		cur := map[string]string{}
		for _, l := range leaves {
			cur[l.Path] = l.Value
		}
		for _, u := range unsetFields(id, body) {
			cur[u.Path] = ""
		}
		var out []change
		for _, c := range in.Changes {
			base, ok := cur[c.Path]
			if !ok {
				http.Error(w, "no such field: "+c.Path, 400)
				return
			}
			if c.Value != base {
				out = append(out, change{c.Path, c.Value, base})
			}
		}
		if len(out) == 0 {
			_ = os.Remove(stagedPath(id))
			jsonOut(w, map[string]int{"count": 0})
			return
		}
		now := time.Now()
		label := strings.TrimSpace(in.Label)
		if len(label) > 80 {
			label = label[:80]
		}
		ts := now.Format("20060102-150405")
		if slug := slugify(label); slug != "" {
			ts += "-" + slug
		}
		st := stagedSet{Ts: ts, Label: label, SavedAt: now, Changes: out}
		if err := writeJSON(stagedPath(id), st); err != nil {
			fail(w, 500, err)
			return
		}
		_ = writeJSON(filepath.Join(histDir(id), st.Ts+".json"), st)
		if in.Keep > 0 {
			setKeepIterations(in.Keep)
		}
		pruneHistory(id, st.Ts)
		jsonOut(w, map[string]any{"count": len(out), "ts": st.Ts})
	default:
		http.Error(w, "PUT or DELETE", 405)
	}
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.Trim(slugRe.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = strings.Trim(s[:40], "-")
	}
	return s
}

// How many iterations per file to keep (oldest pruned when a new one is saved). Stored in .sedsgui/settings.json.
func keepIterations() int {
	var v struct{ Keep int }
	if b, err := os.ReadFile(filepath.Join(stateDir(), "settings.json")); err == nil && json.Unmarshal(b, &v) == nil && v.Keep > 0 {
		return v.Keep
	}
	return 10
}
func setKeepIterations(n int) {
	_ = writeJSON(filepath.Join(stateDir(), "settings.json"), map[string]int{"Keep": n})
}

// pruneHistory removes the oldest iterations beyond the keep limit; never the one just saved.
func pruneHistory(id, current string) {
	ents, err := os.ReadDir(histDir(id))
	if err != nil {
		return
	}
	var names []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names) // names start with a timestamp: oldest first
	for i := 0; i < len(names)-keepIterations(); i++ {
		if names[i] != current+".json" {
			_ = os.Remove(filepath.Join(histDir(id), names[i]))
		}
	}
}

// GET /api/iteration?id=&ts=  -> changes of an older iteration
func handleIteration(w http.ResponseWriter, r *http.Request) {
	id, ts := r.URL.Query().Get("id"), r.URL.Query().Get("ts")
	if _, ok := findCfg(id); !ok || strings.ContainsAny(ts, "/\\.") {
		http.Error(w, "bad request", 400)
		return
	}
	b, err := os.ReadFile(filepath.Join(histDir(id), ts+".json"))
	if err != nil {
		fail(w, 404, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// applyAllStaged patches every file that has a staged set. Called right before Torch is launched.
// Whenever a file ends up different, the complete result is stored as a snapshot (see snapshots.go).
func applyAllStaged() {
	for _, f := range cfgFiles() {
		before, rerr := os.ReadFile(f.Path)
		label, source := "", ""
		if lab, changed := applyRaw(f); changed {
			label, source = lab, "raw"
			if strings.HasPrefix(lab, "restore") {
				source = "restore"
			}
		} else {
			if f.ID == "dedicated" {
				if st := readStagedServer(); st != nil && st.Password != "" {
					source = "password"
				}
				applyServerPassword(f)
			}
			if strings.HasPrefix(f.ID, "world:") {
				if _, err := os.Stat(stagedModsPath(f.ID)); err == nil {
					source = "mods"
				}
				applyMods(f)
			}
			if _, err := os.Stat(stagedListsPath(f.ID)); err == nil {
				source = "lists"
			}
			applyLists(f)
			if st, err := readStaged(f.ID); err == nil && len(st.Changes) > 0 {
				label, source = st.Label, "fields"
				if err := applyStaged(f, st); err != nil {
					procLog.add(fmt.Sprintf("[gui] staged changes for %s NOT applied: %v", f.ID, err))
				}
			}
		}
		after, aerr := os.ReadFile(f.Path)
		if rerr != nil || aerr != nil || bytes.Equal(before, after) {
			continue
		}
		if len(listSnaps(f.ID)) == 0 {
			_, _ = saveSnap(f.ID, before, "before the first managed change", "baseline")
		}
		if ts, err := saveSnap(f.ID, after, label, source); err == nil {
			addPending(f.ID, ts)
		} else {
			procLog.add(fmt.Sprintf("[gui] snapshot of %s failed: %v", f.ID, err))
		}
	}
	applyWorldDescription()
}

func applyStaged(f cfgFile, st *stagedSet) error {
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		return err
	}
	bom, body := splitBOM(raw)
	leaves, err := parseLeaves(body)
	if err != nil {
		return err
	}
	cur := map[string]string{}
	for _, l := range leaves {
		cur[l.Path] = l.Value
	}
	for _, u := range unsetFields(f.ID, body) {
		cur[u.Path] = ""
	}
	vals := map[string]string{}
	for _, c := range st.Changes {
		v, ok := cur[c.Path]
		if !ok {
			procLog.add(fmt.Sprintf("[gui] %s: field %s no longer exists, skipped", f.ID, c.Path))
			continue
		}
		if v != c.Base && v != c.Value {
			procLog.add(fmt.Sprintf("[gui] %s: %s changed outside the GUI (%q -> now %q); staged value %q wins", f.ID, c.Path, c.Base, v, c.Value))
		}
		vals[c.Path] = c.Value
	}
	patched := insertUnset(f.ID, patchLeaves(body, leaves, vals), vals)
	if _, err := parseLeaves(patched); err != nil { // never write something that is not well-formed
		return fmt.Errorf("patched file is not well-formed: %w", err)
	}
	now := time.Now()
	bdir := filepath.Join(stateDir(), "backups", safeID(f.ID))
	if err := os.MkdirAll(bdir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(bdir, now.Format("20060102-150405")+".orig"), raw, 0o644); err != nil {
		return err
	}
	tmp := f.Path + ".gui-tmp"
	if err := os.WriteFile(tmp, append(append([]byte(nil), bom...), patched...), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, f.Path); err != nil {
		return err
	}
	st.Applied = &now
	_ = writeJSON(filepath.Join(histDir(f.ID), st.Ts+".json"), st)
	_ = os.Remove(stagedPath(f.ID))
	procLog.add(fmt.Sprintf("[gui] applied %d staged change(s) to %s (original backed up)", len(vals), f.Path))
	return nil
}

// ---------- main ----------

func auth(next http.Handler) http.Handler {
	if password == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, p, ok := r.BasicAuth(); !ok || p != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="sedsgui"`)
			http.Error(w, "unauthorized", 401)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	startLogs()
	target, _ := url.Parse(remoteURL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	d := proxy.Director
	proxy.Director = func(r *http.Request) {
		d(r)
		r.URL.Path = "/api/v1" + strings.TrimPrefix(r.URL.Path, "/remote")
		r.URL.RawPath = ""
		r.Host = target.Host
		r.Header.Set("Authorization", "Bearer "+token())
		r.Header.Del("Authorization-Gui")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(uiHTML)
	})
	mux.HandleFunc("/api/state", handleState)
	mux.HandleFunc("/api/start", handleAction(sup.Start))
	mux.HandleFunc("/api/stop", handleAction(sup.Stop))
	mux.HandleFunc("/api/restart", handleAction(func() error {
		if err := sup.Stop(); err != nil {
			return err
		}
		return sup.Start()
	}))
	mux.HandleFunc("/api/kill", handleAction(func() error { sup.Kill(); return nil }))
	mux.HandleFunc("/api/command", handleCommand)
	mux.HandleFunc("/api/world", handleWorldUpload)
	mux.HandleFunc("/api/worlds", handleWorlds)
	mux.HandleFunc("/api/leftovers", handleLeftovers)
	mux.HandleFunc("/api/world/use", handleWorldUse)
	mux.HandleFunc("/api/world/backup", handleWorldBackup)
	mux.HandleFunc("/api/world/saves", handleWorldSaves)
	mux.HandleFunc("/api/world/restore", handleWorldRestore)
	mux.HandleFunc("/api/world/thumb", handleWorldThumb)
	mux.HandleFunc("/api/pending", handlePending)
	mux.HandleFunc("/api/lists", handleLists)
	mux.HandleFunc("/api/commands", handleCommands)
	mux.HandleFunc("/api/mods", handleMods)
	mux.HandleFunc("/api/mods/lookup", handleModLookup)
	mux.HandleFunc("/api/plugins", pluginChange(handlePlugins))
	mux.HandleFunc("/api/plugins/install", pluginChange(handlePluginInstall))
	mux.HandleFunc("/api/plugins/toggle", pluginChange(handlePluginToggle))
	mux.HandleFunc("/api/logs", handleLogs)
	mux.HandleFunc("/api/logs/files", handleLogFiles)
	mux.HandleFunc("/api/logs/read", handleLogRead)
	mux.HandleFunc("/api/logs/count", handleLogCount)
	mux.HandleFunc("/api/logs/download", handleLogDownload)
	mux.HandleFunc("/api/logs/keep", handleLogKeep)
	mux.HandleFunc("/api/files", handleFiles)
	mux.HandleFunc("/api/file", handleFile)
	mux.HandleFunc("/api/fields", handleFields)
	mux.HandleFunc("/api/staged", handleStaged)
	mux.HandleFunc("/api/iteration", handleIteration)
	mux.HandleFunc("/api/watchdog", handleWatchdog)
	mux.HandleFunc("/api/server", handleServer)
	mux.HandleFunc("/api/raw", handleRaw)
	mux.HandleFunc("/api/snapshot", handleSnapshot)
	mux.HandleFunc("/api/snapshot/restore", handleSnapshot)
	mux.Handle("/remote/", onlySteamPlayers(proxy))

	srv := &http.Server{Addr: listen, Handler: auth(mux)}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	go watchdog()
	log.Printf("sedsgui listening on %s (torch cmd %s, remote %s)", listen, torchCmd, remoteURL)
	if autostart {
		if err := sup.Start(); err != nil {
			log.Printf("autostart failed: %v", err)
		}
	}
	// docker stop => graceful save + stop, then exit
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	log.Printf("signal received: stopping Torch gracefully")
	_ = sup.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
