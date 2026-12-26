package main

// Torch command list. The web API has no command listing, so names come from the Torch log ("Registering command
// 'a.b.c'") and plugin, arguments and description from the "longhelp" command.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var regCmdRe = regexp.MustCompile(`CommandManager: Registering command '([^']+)'`)

type cmdArg struct {
	Name, Type string
	Optional   bool
}

type cmdInfo struct {
	Plugin, Name, Desc string
	Args               []cmdArg
}

var (
	helpGroupRe = regexp.MustCompile(`^-{3,}\s*(.+?)\s*-{3,}$`)
	helpArgRe   = regexp.MustCompile(`([<\[])(\S+) ([^>\]]+)[>\]]`)
)

// parseHelp reads longhelp output: "----- Plugin -----", then "!name <Type arg> [Type optional]" and indented description lines.
func parseHelp(text string) []cmdInfo {
	out := []cmdInfo{}
	plugin := ""
	open := false // description lines belong to the last command
	for _, line := range strings.Split(text, "\n") {
		l := strings.TrimSpace(line)
		if m := helpGroupRe.FindStringSubmatch(l); m != nil {
			plugin, open = m[1], false
		} else if strings.HasPrefix(line, "!") {
			c := cmdInfo{Plugin: plugin, Name: strings.TrimSpace(l[1:]), Args: []cmdArg{}}
			if i := strings.IndexAny(c.Name, "<["); i >= 0 {
				for _, a := range helpArgRe.FindAllStringSubmatch(c.Name[i:], -1) {
					c.Args = append(c.Args, cmdArg{Name: a[3], Type: a[2], Optional: a[1] == "["})
				}
				c.Name = strings.TrimSpace(c.Name[:i])
			}
			out, open = append(out, c), true
		} else if open && l != "" {
			d := &out[len(out)-1].Desc
			*d = strings.TrimSpace(*d + " " + l)
		}
	}
	return out
}

var helpCache struct {
	mu  sync.Mutex
	at  time.Time // start time of the Torch process the list belongs to
	inf []cmdInfo
}

// commandHelp asks Torch once per server start; nil while the server is not ready.
func commandHelp() []cmdInfo {
	sup.mu.Lock()
	up, started := sup.up, sup.started
	sup.mu.Unlock()
	if !up {
		return nil
	}
	helpCache.mu.Lock()
	defer helpCache.mu.Unlock()
	if helpCache.inf != nil && helpCache.at.Equal(started) {
		return helpCache.inf
	}
	b, code, err := torchCommand(context.Background(), "longhelp")
	var msgs []struct{ Message string }
	if err != nil || code != 200 || json.Unmarshal(b, &msgs) != nil {
		return nil
	}
	var inf []cmdInfo
	for _, m := range msgs {
		inf = append(inf, parseHelp(m.Message)...)
	}
	if len(inf) == 0 {
		return nil
	}
	helpCache.at, helpCache.inf = started, inf
	return inf
}

// GET /api/commands -> {"commands":["help","whitelist on",...], "help":[cmdInfo...], "ready":bool}
func handleCommands(w http.ResponseWriter, r *http.Request) {
	f := newest(filepath.Join(dsDir, "[lL]ogs", "Torch-*.log"))
	out := map[string]any{"commands": []string{}, "ready": false}
	if f == "" {
		jsonOut(w, out)
		return
	}
	fh, err := os.Open(f)
	if err != nil {
		jsonOut(w, out)
		return
	}
	defer fh.Close()
	if fi, err := fh.Stat(); err == nil && fi.Size() > 6<<20 {
		_, _ = fh.Seek(fi.Size()-6<<20, io.SeekStart)
	}
	b, _ := io.ReadAll(fh)
	text := string(b)
	// only the current session: everything after the last "Starting server."
	if i := strings.LastIndex(text, "Torch: Starting server."); i >= 0 {
		text = text[i:]
	}
	seen := map[string]bool{}
	cmds := []string{}
	for _, m := range regCmdRe.FindAllStringSubmatch(text, -1) {
		c := strings.ReplaceAll(m[1], ".", " ")
		if !seen[c] {
			seen[c] = true
			cmds = append(cmds, c)
		}
	}
	sort.Strings(cmds)
	out["commands"], out["ready"] = cmds, false
	if len(cmds) > 0 {
		if inf := commandHelp(); inf != nil {
			out["help"], out["ready"] = inf, true
		}
	}
	jsonOut(w, out)
}
