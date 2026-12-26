package main

// Mod list editing. The authoritative list lives in the world's Sandbox_config.sbc (<Mods>); Torch copies it
// into its dedicated config when it loads the world. Edits are staged (like field edits) and written into the
// file(s) right before the next start. Sandbox.sbc carries a legacy copy of the list, patched too when it can
// be done unambiguously.

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type modEntry struct {
	ID       string // Steam workshop id (or the Name for local mods)
	Friendly string
}

type stagedMods struct {
	SavedAt time.Time
	Mods    []modEntry
}

var (
	modsBlockRe = regexp.MustCompile(`(?s)<Mods\s*/>|<Mods>.*?</Mods>`)
	modItemRe   = regexp.MustCompile(`(?s)<ModItem\b[^>]*/>|<ModItem\b.*?</ModItem>`)
	modIDRe     = regexp.MustCompile(`<PublishedFileId>\s*(\d+)\s*</PublishedFileId>`)
	modNameRe   = regexp.MustCompile(`<Name>([^<]*)</Name>`)
	modFriendRe = regexp.MustCompile(`FriendlyName="([^"]*)"`)
	numRe       = regexp.MustCompile(`^\d{3,}$`)
)

func stagedModsPath(id string) string {
	return filepath.Join(stateDir(), "staged", safeID(id)+".mods.json")
}

type rawMod struct {
	modEntry
	Raw string
}

// parseMods returns the items of the single <Mods> block in a file, or ok=false when the block is missing or ambiguous.
func parseMods(body string) (items []rawMod, loc []int, ok bool) {
	locs := modsBlockRe.FindAllStringIndex(body, -1)
	if len(locs) != 1 {
		return nil, nil, false
	}
	loc = locs[0]
	for _, raw := range modItemRe.FindAllString(body[loc[0]:loc[1]], -1) {
		e := modEntry{}
		if m := modIDRe.FindStringSubmatch(raw); m != nil && m[1] != "0" {
			e.ID = m[1]
		} else if m := modNameRe.FindStringSubmatch(raw); m != nil {
			e.ID = html.UnescapeString(m[1])
		}
		if m := modFriendRe.FindStringSubmatch(raw); m != nil {
			e.Friendly = html.UnescapeString(m[1])
		}
		items = append(items, rawMod{e, raw})
	}
	return items, loc, true
}

func renderMods(entries []modEntry, old []rawMod, indent string) string {
	if len(entries) == 0 {
		return "<Mods />"
	}
	known := map[string]string{}
	for _, o := range old {
		known[o.ID] = o.Raw
	}
	var b strings.Builder
	b.WriteString("<Mods>")
	for _, e := range entries {
		b.WriteString("\n" + indent + "  ")
		if raw, ok := known[e.ID]; ok {
			b.WriteString(raw)
			continue
		}
		b.WriteString("<ModItem FriendlyName=\"" + html.EscapeString(e.Friendly) + "\">\n")
		b.WriteString(indent + "    <Name>" + e.ID + ".sbm</Name>\n")
		b.WriteString(indent + "    <PublishedFileId>" + e.ID + "</PublishedFileId>\n")
		b.WriteString(indent + "    <PublishedServiceName>Steam</PublishedServiceName>\n")
		b.WriteString(indent + "  </ModItem>")
	}
	b.WriteString("\n" + indent + "</Mods>")
	return b.String()
}

func lineIndent(body string, pos int) string {
	i := strings.LastIndex(body[:pos], "\n") + 1
	j := i
	for j < pos && (body[j] == ' ' || body[j] == '\t') {
		j++
	}
	return body[i:j]
}

// patchModsFile rewrites the <Mods> block of one file. Returns false (and writes nothing) when it cannot do so safely.
func patchModsFile(path string, entries []modEntry, backupID string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	bom, b := splitBOM(raw)
	body := string(b)
	old, loc, ok := parseMods(body)
	if !ok {
		return false, nil
	}
	out := body[:loc[0]] + renderMods(entries, old, lineIndent(body, loc[0])) + body[loc[1]:]
	if _, _, ok := parseMods(out); !ok {
		return false, fmt.Errorf("mod block unreadable after patching")
	}
	bdir := filepath.Join(stateDir(), "backups", safeID(backupID))
	if err := os.MkdirAll(bdir, 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(bdir, time.Now().Format("20060102-150405")+"-"+filepath.Base(path)+".orig"), raw, 0o644); err != nil {
		return false, err
	}
	tmp := path + ".gui-tmp"
	if err := os.WriteFile(tmp, append(append([]byte(nil), bom...), []byte(out)...), 0o644); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, path)
}

// applyMods is called with the other staged edits, right before Torch starts.
func applyMods(f cfgFile) {
	b, err := os.ReadFile(stagedModsPath(f.ID))
	if err != nil {
		return
	}
	var st stagedMods
	if json.Unmarshal(b, &st) != nil {
		return
	}
	files := []string{f.Path, filepath.Join(filepath.Dir(f.Path), "Sandbox.sbc")}
	done := 0
	for _, p := range files {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		ok, err := patchModsFile(p, st.Mods, f.ID)
		switch {
		case err != nil:
			procLog.add(fmt.Sprintf("[gui] mods: %s: %v", p, err))
		case !ok:
			procLog.add(fmt.Sprintf("[gui] mods: no single <Mods> block in %s, left untouched", p))
		default:
			done++
		}
	}
	if done > 0 {
		_ = os.Remove(stagedModsPath(f.ID))
		procLog.add(fmt.Sprintf("[gui] applied staged mod list (%d mods) to %s", len(st.Mods), f.ID))
	}
}

// GET    /api/mods?id=world:X -> {active:[...], staged:[...]|null}
// PUT    /api/mods?id=world:X  body {"mods":[{"ID","Friendly"}]} -> stage a new list
// DELETE /api/mods?id=world:X -> discard the staged list
func handleMods(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	f, ok := findCfg(id)
	if !ok || !strings.HasPrefix(id, "world:") {
		http.Error(w, "need ?id=world:<name>", 400)
		return
	}
	switch r.Method {
	case http.MethodGet:
		raw, err := os.ReadFile(f.Path)
		if err != nil {
			fail(w, 500, err)
			return
		}
		_, b := splitBOM(raw)
		items, _, ok := parseMods(string(b))
		if !ok {
			http.Error(w, "cannot find a single <Mods> block in "+f.Path, 500)
			return
		}
		active := []modEntry{}
		for _, it := range items {
			active = append(active, it.modEntry)
		}
		out := map[string]any{"active": active}
		if sb, err := os.ReadFile(stagedModsPath(id)); err == nil {
			var st stagedMods
			if json.Unmarshal(sb, &st) == nil {
				out["staged"] = st.Mods
				out["savedAt"] = st.SavedAt
			}
		}
		jsonOut(w, out)
	case http.MethodPut:
		if readStagedRaw(id) != nil {
			http.Error(w, errRawStaged.Error(), 409)
			return
		}
		var in struct{ Mods []modEntry }
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, "bad JSON: "+err.Error(), 400)
			return
		}
		seen := map[string]bool{}
		var clean []modEntry
		for _, m := range in.Mods {
			m.ID = strings.TrimSpace(m.ID)
			if m.ID == "" || seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			m.Friendly = strings.TrimSpace(m.Friendly)
			clean = append(clean, m)
		}
		if err := writeJSON(stagedModsPath(id), stagedMods{time.Now(), clean}); err != nil {
			fail(w, 500, err)
			return
		}
		jsonOut(w, map[string]int{"count": len(clean)})
	case http.MethodDelete:
		_ = os.Remove(stagedModsPath(id))
		jsonOut(w, map[string]int{"count": 0})
	default:
		http.Error(w, "GET, PUT or DELETE", 405)
	}
}

// GET /api/mods/lookup?q=<ids or workshop urls, separated by space/comma/newline> -> titles from the Steam workshop
func handleModLookup(w http.ResponseWriter, r *http.Request) {
	var ids []string
	seen := map[string]bool{}
	for _, tok := range strings.FieldsFunc(r.URL.Query().Get("q"), func(c rune) bool { return c == ',' || c == ' ' || c == '\n' || c == '\t' || c == ';' }) {
		id := tok
		if u, err := url.Parse(tok); err == nil && u.Query().Get("id") != "" {
			id = u.Query().Get("id")
		}
		if numRe.MatchString(id) && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		http.Error(w, "no workshop ids found (use the number from the workshop URL)", 400)
		return
	}
	if len(ids) > 100 {
		ids = ids[:100]
	}
	form := url.Values{"itemcount": {fmt.Sprint(len(ids))}}
	for i, id := range ids {
		form.Set(fmt.Sprintf("publishedfileids[%d]", i), id)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).PostForm("https://api.steampowered.com/ISteamRemoteStorage/GetPublishedFileDetails/v1/", form)
	if err != nil {
		fail(w, 502, err)
		return
	}
	defer resp.Body.Close()
	var sr struct {
		Response struct {
			Details []struct {
				ID     string `json:"publishedfileid"`
				Result int    `json:"result"`
				Title  string `json:"title"`
				App    int    `json:"consumer_app_id"`
			} `json:"publishedfiledetails"`
		} `json:"response"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&sr); err != nil {
		fail(w, 502, err)
		return
	}
	type res struct {
		ID, Friendly, Warning string
	}
	found := map[string]res{}
	for _, d := range sr.Response.Details {
		x := res{ID: d.ID, Friendly: d.Title}
		switch {
		case d.Result != 1:
			x.Warning = "not found on the Steam workshop"
		case d.App != 244850:
			x.Warning = "not a Space Engineers item"
		}
		found[d.ID] = x
	}
	out := []res{}
	for _, id := range ids {
		if x, ok := found[id]; ok {
			out = append(out, x)
		} else {
			out = append(out, res{ID: id, Warning: "no answer from Steam"})
		}
	}
	jsonOut(w, out)
}
