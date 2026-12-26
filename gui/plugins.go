package main

// Torch plugin management. Torch runs with -localplugins, which loads every plugin found in <ds>/Plugins
// (zip files or folders), so "installed" means "present there" and "disabled" means renamed to *.zip.disabled.
// Changes take effect at the next (re)start.

import (
	"archive/zip"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const torchRemoteGUID = "284017F3-9682-4841-A544-EB04DB8CB9BA"

type manifest struct {
	Name    string `xml:"Name"`
	Guid    string `xml:"Guid"`
	Version string `xml:"Version"`
}

func pluginsDir() string { return filepath.Join(dsDir, "Plugins") }

func zipManifest(path string) (manifest, error) {
	var m manifest
	zr, err := zip.OpenReader(path)
	if err != nil {
		return m, err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if strings.EqualFold(f.Name, "manifest.xml") {
			rc, err := f.Open()
			if err != nil {
				return m, err
			}
			defer rc.Close()
			err = xml.NewDecoder(io.LimitReader(rc, 1<<20)).Decode(&m)
			return m, err
		}
	}
	return m, fmt.Errorf("no manifest.xml in the zip (not a Torch plugin?)")
}

func dirManifest(dir string) (manifest, error) {
	var m manifest
	b, err := os.ReadFile(filepath.Join(dir, "manifest.xml"))
	if err != nil {
		return m, err
	}
	return m, xml.Unmarshal(b, &m)
}

type pluginInfo struct {
	File      string
	Name      string
	Guid      string
	Version   string
	Enabled   bool
	Protected bool   // the web UI depends on it
	Config    string // id of the plugin's settings file (see cfgFiles), if one was found
	SizeKB    int64
}

func listPlugins() []pluginInfo {
	ents, _ := os.ReadDir(pluginsDir())
	out := []pluginInfo{}
	owners := configOwners()
	for _, e := range ents {
		n := e.Name()
		p := filepath.Join(pluginsDir(), n)
		pi := pluginInfo{File: n, Enabled: true}
		var m manifest
		var err error
		switch {
		case e.IsDir():
			m, err = dirManifest(p)
		case strings.HasSuffix(n, ".zip.disabled"):
			pi.Enabled = false
			m, err = zipManifest(p)
		case strings.HasSuffix(n, ".zip"):
			m, err = zipManifest(p)
		default:
			continue
		}
		if err != nil {
			pi.Name = strings.TrimSuffix(strings.TrimSuffix(n, ".disabled"), ".zip") + " (no readable manifest)"
		} else {
			pi.Name, pi.Guid, pi.Version = m.Name, m.Guid, m.Version
		}
		if fi, err := e.Info(); err == nil && !e.IsDir() {
			pi.SizeKB = fi.Size() >> 10
		}
		pi.Protected = strings.EqualFold(pi.Guid, torchRemoteGUID)
		if pi.Config = owners[n]; pi.Config == "" {
			pi.Config = pluginConfigID(pi, n) // no readable DLL: go by the name
		}
		out = append(out, pi)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

func safePluginFile(name string) (string, bool) {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return "", false
	}
	return filepath.Join(pluginsDir(), name), true
}

var pluginNameRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// installPluginZip validates a downloaded/uploaded zip and moves it into the plugins folder.
// An existing plugin with the same GUID is replaced (upgrade); a disabled one stays disabled.
func installPluginZip(tmp string) (pluginInfo, error) {
	m, err := zipManifest(tmp)
	if err != nil {
		return pluginInfo{}, err
	}
	if strings.TrimSpace(m.Guid) == "" || strings.TrimSpace(m.Name) == "" {
		return pluginInfo{}, fmt.Errorf("manifest.xml has no Name/Guid")
	}
	disabled := false
	for _, p := range listPlugins() {
		if strings.EqualFold(p.Guid, m.Guid) {
			if p.Protected {
				return pluginInfo{}, fmt.Errorf("TorchRemote is managed by the image and cannot be replaced from the UI")
			}
			disabled = !p.Enabled
			_ = os.Remove(filepath.Join(pluginsDir(), p.File))
		}
	}
	name := strings.Trim(pluginNameRe.ReplaceAllString(m.Name, "_"), "._") + ".zip"
	if disabled {
		name += ".disabled"
	}
	if err := os.MkdirAll(pluginsDir(), 0o755); err != nil {
		return pluginInfo{}, err
	}
	dst := filepath.Join(pluginsDir(), name)
	if err := copyFile(tmp, dst); err != nil {
		return pluginInfo{}, err
	}
	return pluginInfo{File: name, Name: m.Name, Guid: m.Guid, Version: m.Version, Enabled: !disabled}, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(dst+".tmp", dst)
}

// GET    /api/plugins                  -> installed plugins
// PUT    /api/plugins (body = zip)     -> install/upgrade an uploaded plugin zip
// DELETE /api/plugins?file=            -> remove
func handlePlugins(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		jsonOut(w, listPlugins())
	case http.MethodPut:
		tmp, err := os.CreateTemp("", "plugin-*.zip")
		if err != nil {
			fail(w, 500, err)
			return
		}
		defer os.Remove(tmp.Name())
		_, err = io.Copy(tmp, http.MaxBytesReader(w, r.Body, 200<<20))
		tmp.Close()
		if err != nil {
			fail(w, 400, err)
			return
		}
		pi, err := installPluginZip(tmp.Name())
		if err != nil {
			fail(w, 400, err)
			return
		}
		procLog.add("[gui] plugin installed: " + pi.Name + " " + pi.Version)
		jsonOut(w, pi)
	case http.MethodDelete:
		p, ok := safePluginFile(r.URL.Query().Get("file"))
		if !ok {
			http.Error(w, "bad file", 400)
			return
		}
		for _, pi := range listPlugins() {
			if pi.File == filepath.Base(p) && pi.Protected {
				http.Error(w, "TorchRemote is required by this web UI", 409)
				return
			}
		}
		if err := os.RemoveAll(p); err != nil {
			fail(w, 500, err)
			return
		}
		jsonOut(w, map[string]string{"ok": "true"})
	default:
		http.Error(w, "GET, PUT or DELETE", 405)
	}
}

var guidRe = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// POST /api/plugins/install?q=<plugin GUID or torchapi.com plugin url>  -> download from the Torch plugin repository
func handlePluginInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	guid := guidRe.FindString(r.URL.Query().Get("q"))
	if guid == "" {
		http.Error(w, "need a plugin GUID or a torchapi.com plugin URL", 400)
		return
	}
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Get("https://torchapi.com/plugin/download/" + guid)
	if err != nil {
		fail(w, 502, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		http.Error(w, fmt.Sprintf("torchapi.com answered %d for this GUID", resp.StatusCode), 404)
		return
	}
	tmp, err := os.CreateTemp("", "plugin-*.zip")
	if err != nil {
		fail(w, 500, err)
		return
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, io.LimitReader(resp.Body, 200<<20))
	tmp.Close()
	if err != nil {
		fail(w, 502, err)
		return
	}
	pi, err := installPluginZip(tmp.Name())
	if err != nil {
		fail(w, 400, err)
		return
	}
	procLog.add("[gui] plugin installed from torchapi.com: " + pi.Name + " " + pi.Version)
	jsonOut(w, pi)
}

// POST /api/plugins/toggle?file=X.zip&enable=0|1
func handlePluginToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	file := r.URL.Query().Get("file")
	p, ok := safePluginFile(file)
	if !ok {
		http.Error(w, "bad file", 400)
		return
	}
	enable := r.URL.Query().Get("enable") == "1"
	for _, pi := range listPlugins() {
		if pi.File == file && pi.Protected && !enable {
			http.Error(w, "TorchRemote is required by this web UI", 409)
			return
		}
	}
	var dst string
	switch {
	case enable && strings.HasSuffix(file, ".zip.disabled"):
		dst = strings.TrimSuffix(p, ".disabled")
	case !enable && strings.HasSuffix(file, ".zip"):
		dst = p + ".disabled"
	default:
		jsonOut(w, map[string]string{"ok": "true"})
		return
	}
	if err := os.Rename(p, dst); err != nil {
		fail(w, 500, err)
		return
	}
	jsonOut(w, map[string]string{"ok": "true"})
}

func alnum(s string) string {
	return strings.ToLower(regexp.MustCompile(`[^A-Za-z0-9]+`).ReplaceAllString(s, ""))
}

// pluginConfigID finds <instance>/<X>.cfg belonging to a plugin: X equals the manifest name or the file name, ignoring case and punctuation.
func pluginConfigID(pi pluginInfo, file string) string {
	keys := map[string]bool{alnum(pi.Name): true, alnum(strings.TrimSuffix(strings.TrimSuffix(file, ".disabled"), ".zip")): true}
	for _, f := range cfgFiles() {
		if strings.HasPrefix(f.ID, "plugin:") && keys[alnum(strings.TrimPrefix(f.ID, "plugin:"))] {
			if _, err := os.Stat(f.Path); err == nil {
				return f.ID
			}
		}
	}
	return ""
}
