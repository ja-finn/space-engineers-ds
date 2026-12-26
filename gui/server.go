package main

// Server-level settings that are not plain leaves in the XML files, so the generic field form cannot offer them:
//
//   - the server password. The dedicated config never holds the password, only ServerPasswordSalt and
//     ServerPasswordHash (PBKDF2-HMAC-SHA1, 10000 rounds, 20 bytes, base64; checked against the game's own
//     MyConfigDedicated.SetPassword). The element is absent while no password is set, so it is inserted or removed.
//   - the world description, the first <Description> in the world's Sandbox.sbc (shown in the server browser).
//
// Both are staged and applied right before Torch starts, like every other edit. A staged password stores only the
// salt and the hash, never the plain text.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

func pbkdf2SHA1(password, salt []byte, iter, keyLen int) []byte {
	var out []byte
	for block := uint32(1); len(out) < keyLen; block++ {
		mac := hmac.New(sha1.New, password)
		mac.Write(salt)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], block)
		mac.Write(b[:])
		u := mac.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			mac = hmac.New(sha1.New, password)
			mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

func passwordHash(password, saltB64 string) (string, error) {
	salt, err := base64.StdEncoding.DecodeString(saltB64)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(pbkdf2SHA1([]byte(password), salt, 10000, 20)), nil
}

type stagedServer struct {
	SavedAt  time.Time
	Password string `json:",omitempty"` // "set" | "clear" | "" (untouched)
	Salt     string `json:",omitempty"`
	Hash     string `json:",omitempty"`
	World    string `json:",omitempty"`
	DescSet  bool   // Description is staged
	Desc     string
}

func stagedServerPath() string { return filepath.Join(stateDir(), "staged", "server.json") }

func readStagedServer() *stagedServer {
	b, err := os.ReadFile(stagedServerPath())
	if err != nil {
		return nil
	}
	var s stagedServer
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	return &s
}

// cfgLoadedWorld is the folder name of the world the next start will load (a staged world switch counts).
func cfgLoadedWorld() string {
	active, staged := loadedWorld()
	if staged != "" {
		return staged
	}
	return active
}

func sandboxPath(world string) string {
	return filepath.Join(instanceDir, "Saves", world, "Sandbox.sbc")
}

var descRe = regexp.MustCompile(`<Description\s*/>|<Description>[^<]*</Description>`)

// worldDescription returns the description and the byte range of its element (within the first 64 KB).
func worldDescription(raw []byte) (string, [2]int, bool) {
	head := raw
	if len(head) > 64<<10 {
		head = head[:64<<10]
	}
	loc := descRe.FindIndex(head)
	if loc == nil {
		return "", [2]int{}, false
	}
	el := string(head[loc[0]:loc[1]])
	if strings.HasSuffix(el, "/>") {
		return "", [2]int{loc[0], loc[1]}, true
	}
	txt := strings.TrimSuffix(strings.TrimPrefix(el, "<Description>"), "</Description>")
	return html.UnescapeString(txt), [2]int{loc[0], loc[1]}, true
}

// editRootChild sets, inserts or removes a direct child of the root element, leaving everything else untouched.
func editRootChild(body []byte, name, val string, remove bool) ([]byte, error) {
	root, err := parseTree(body)
	if err != nil {
		return nil, err
	}
	var kid *xnode
	for _, k := range root.Kids {
		if k.Name == name {
			kid = k
		}
	}
	s := string(body)
	switch {
	case kid != nil && remove:
		a, b := kid.Start, kid.End
		for a > 0 && (s[a-1] == ' ' || s[a-1] == '\t') {
			a--
		}
		if b < len(s) && s[b] == '\r' {
			b++
		}
		if b < len(s) && s[b] == '\n' {
			b++
		}
		return []byte(s[:a] + s[b:]), nil
	case kid != nil:
		return []byte(s[:kid.Start] + "<" + name + ">" + val + "</" + name + ">" + s[kid.End:]), nil
	case remove:
		return body, nil
	}
	if root.Self {
		return nil, fmt.Errorf("root element is empty")
	}
	at := root.IEnd // start of </Root>
	ls := at
	for ls > 0 && (s[ls-1] == ' ' || s[ls-1] == '\t') {
		ls--
	}
	ins := "  <" + name + ">" + val + "</" + name + ">\n"
	if ls > 0 && s[ls-1] != '\n' {
		return []byte(s[:at] + "\n" + ins + s[at:]), nil
	}
	return []byte(s[:ls] + ins + s[ls:]), nil
}

// applyServerPassword writes a staged password change into the dedicated config (called before Torch starts).
func applyServerPassword(f cfgFile) {
	st := readStagedServer()
	if st == nil || st.Password == "" {
		return
	}
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		return
	}
	bom, body := splitBOM(raw)
	var out []byte
	if st.Password == "clear" {
		out, err = editRootChild(body, "ServerPasswordHash", "", true)
	} else {
		out, err = editRootChild(body, "ServerPasswordHash", st.Hash, false)
		if err == nil {
			out, err = editRootChild(out, "ServerPasswordSalt", st.Salt, false)
		}
	}
	if err == nil {
		_, err = parseTree(out)
	}
	if err != nil {
		procLog.add(fmt.Sprintf("[gui] password change NOT applied: %v", err))
		return
	}
	bdir := filepath.Join(stateDir(), "backups", safeID(f.ID))
	_ = os.MkdirAll(bdir, 0o755)
	_ = os.WriteFile(filepath.Join(bdir, time.Now().Format("20060102-150405")+"-password.orig"), raw, 0o644)
	tmp := f.Path + ".gui-tmp"
	if err := os.WriteFile(tmp, append(append([]byte(nil), bom...), out...), 0o644); err != nil {
		procLog.add(fmt.Sprintf("[gui] password change NOT applied: %v", err))
		return
	}
	if err := os.Rename(tmp, f.Path); err != nil {
		procLog.add(fmt.Sprintf("[gui] password change NOT applied: %v", err))
		return
	}
	st.Password, st.Salt, st.Hash = "", "", ""
	finishServerStage(st)
	procLog.add("[gui] applied the server password change to " + f.Path)
}

// applyWorldDescription writes a staged description into the world's Sandbox.sbc.
func applyWorldDescription() {
	st := readStagedServer()
	if st == nil || !st.DescSet {
		return
	}
	defer func() { st.DescSet, st.Desc = false, ""; finishServerStage(st) }()
	p := sandboxPath(st.World)
	raw, err := os.ReadFile(p)
	if err != nil {
		procLog.add(fmt.Sprintf("[gui] world description NOT applied: %v", err))
		return
	}
	_, rng, ok := worldDescription(raw)
	if !ok {
		procLog.add("[gui] world description NOT applied: no <Description> near the top of " + p)
		return
	}
	el := "<Description />"
	if st.Desc != "" {
		el = "<Description>" + html.EscapeString(st.Desc) + "</Description>"
	}
	out := append(append(append([]byte(nil), raw[:rng[0]]...), el...), raw[rng[1]:]...)
	bdir := filepath.Join(stateDir(), "backups", "world_"+safeID(st.World))
	_ = os.MkdirAll(bdir, 0o755)
	_ = os.WriteFile(filepath.Join(bdir, time.Now().Format("20060102-150405")+"-description.orig"), raw, 0o644)
	tmp := p + ".gui-tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		procLog.add(fmt.Sprintf("[gui] world description NOT applied: %v", err))
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		procLog.add(fmt.Sprintf("[gui] world description NOT applied: %v", err))
		return
	}
	procLog.add("[gui] applied the world description to " + p)
}

// finishServerStage rewrites the staged file, or removes it when nothing is left in it.
func finishServerStage(st *stagedServer) {
	if st.Password == "" && !st.DescSet {
		_ = os.Remove(stagedServerPath())
		return
	}
	_ = writeJSON(stagedServerPath(), st)
}

// GET /api/server    -> {PasswordSet, World, Description, Staged{...}}
// PUT /api/server    {"Password": "x" | "" (remove), "Description": "..."}   either key may be left out
// DELETE /api/server -> discard what is staged
func handleServer(w http.ResponseWriter, r *http.Request) {
	dedi, ok := findCfg("dedicated")
	if !ok {
		http.Error(w, "no dedicated config", 404)
		return
	}
	world := cfgLoadedWorld()
	if wn := r.URL.Query().Get("world"); wn != "" {
		if wn != filepath.Base(wn) || wn == ".." || wn == "." {
			http.Error(w, "bad world name", 400)
			return
		}
		world = wn
	}
	switch r.Method {
	case http.MethodGet:
		raw, err := os.ReadFile(dedi.Path)
		if err != nil {
			fail(w, 500, err)
			return
		}
		_, body := splitBOM(raw)
		root, err := parseTree(body)
		if err != nil {
			fail(w, 500, err)
			return
		}
		out := map[string]any{"PasswordSet": false, "World": world}
		for _, k := range root.Kids {
			if k.Name == "ServerPasswordHash" && strings.TrimSpace(k.Text.String()) != "" {
				out["PasswordSet"] = true
			}
		}
		if sb, err := os.ReadFile(sandboxPath(world)); err == nil {
			d, _, found := worldDescription(sb)
			out["Description"], out["DescriptionFound"] = d, found
		}
		if st := readStagedServer(); st != nil {
			s := map[string]any{"Password": st.Password, "World": st.World}
			if st.DescSet {
				s["Description"] = st.Desc
			}
			out["Staged"] = s
		}
		jsonOut(w, out)
	case http.MethodDelete:
		_ = os.Remove(stagedServerPath())
		jsonOut(w, map[string]bool{"staged": false})
	case http.MethodPut:
		if readStagedRaw("dedicated") != nil {
			http.Error(w, errRawStaged.Error(), 409)
			return
		}
		var in struct {
			Password    *string
			Description *string
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, "bad JSON: "+err.Error(), 400)
			return
		}
		st := readStagedServer()
		if st == nil {
			st = &stagedServer{}
		}
		st.SavedAt = time.Now()
		if in.Description != nil {
			st.World = world // one staged description at a time; staging another world's replaces it
		}
		if in.Password != nil {
			if *in.Password == "" {
				st.Password, st.Salt, st.Hash = "clear", "", ""
			} else {
				raw, err := os.ReadFile(dedi.Path)
				if err != nil {
					fail(w, 500, err)
					return
				}
				_, body := splitBOM(raw)
				root, err := parseTree(body)
				if err != nil {
					fail(w, 500, err)
					return
				}
				salt := ""
				for _, k := range root.Kids {
					if k.Name == "ServerPasswordSalt" {
						salt = strings.TrimSpace(k.Text.String())
					}
				}
				if _, err := base64.StdEncoding.DecodeString(salt); salt == "" || err != nil {
					b := make([]byte, 16)
					_, _ = rand.Read(b)
					salt = base64.StdEncoding.EncodeToString(b)
				}
				h, err := passwordHash(*in.Password, salt)
				if err != nil {
					fail(w, 500, err)
					return
				}
				st.Password, st.Salt, st.Hash = "set", salt, h
			}
		}
		if in.Description != nil {
			sb, err := os.ReadFile(sandboxPath(world))
			if err != nil {
				fail(w, 500, err)
				return
			}
			d, _, found := worldDescription(sb)
			if !found {
				http.Error(w, "no <Description> found in the world's Sandbox.sbc", 400)
				return
			}
			if *in.Description == d {
				st.DescSet, st.Desc = false, ""
			} else {
				st.DescSet, st.Desc = true, *in.Description
			}
		}
		finishServerStage(st)
		jsonOut(w, map[string]bool{"staged": readStagedServer() != nil})
	default:
		http.Error(w, "GET, PUT or DELETE", 405)
	}
}
