package main

// Generic list editing for XML config files: elements that hold repeated children (<Banned><unsignedLong>..</unsignedLong>...),
// plus empty containers that look like lists (known server-config lists, or plural names such as <AutoCommands />).
// Scalar items travel as text, items with child elements as XML that the UI edits through a form. What an entry looks
// like comes from the plugin (schema.go) or, failing that, is derived by the UI from the existing entries. Edits are staged like field
// edits and written into the file right before the next start.

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type xnode struct {
	Name                   string
	Path                   string
	Start, End, IStart, IEnd int
	Self                   bool
	Kids                   []*xnode
	Text                   strings.Builder
}

func parseTree(body []byte) (*xnode, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	var root *xnode
	var stack []*xnode
	for {
		off0 := int(dec.InputOffset())
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		off1 := int(dec.InputOffset())
		switch t := tok.(type) {
		case xml.StartElement:
			n := &xnode{Name: t.Name.Local, Start: off0, IStart: off1, Self: off1 >= 2 && string(body[off1-2:off1]) == "/>"}
			if len(stack) > 0 {
				p := stack[len(stack)-1]
				n.Path = p.Path + "/" + n.Name
				p.Kids = append(p.Kids, n)
			} else {
				n.Path = n.Name
				root = n
			}
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, fmt.Errorf("unbalanced XML")
			}
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			n.End = off1
			if n.Self {
				n.IEnd = n.IStart
			} else {
				n.IEnd = off0
			}
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].Text.Write(t)
			}
		}
	}
	if root == nil {
		return nil, fmt.Errorf("no root element")
	}
	return root, nil
}

// Item element names for lists that are empty in the file but have a fixed type.
var knownListItems = map[string]string{
	"Banned": "unsignedLong", "Reserved": "unsignedLong", "Administrators": "string", "Whitelist": "unsignedLong", "Plugins": "guid",
}

type listInfo struct {
	Path     string
	Name     string
	Parent   string
	ItemName string   // "" = unknown (empty list): items are raw XML
	Scalar   bool     // items are plain text
	Items    []string // text for scalar items, raw XML otherwise
	Staged   []string `json:",omitempty"`
	HasStaged bool
	Label    string `json:",omitempty"`
	Desc     string `json:",omitempty"`
	Shape    *shape `json:",omitempty"` // of one entry
	node     *xnode
}

// Names that look like lists but are plain settings.
var notLists = map[string]bool{"NetworkParameters": true}

func isPluralish(name string) bool {
	if notLists[name] {
		return false
	}
	l := strings.ToLower(name)
	return knownListItems[name] != "" || strings.HasSuffix(l, "s") && !strings.HasSuffix(l, "ss")
}

func detectLists(root *xnode, body []byte, id string) []*listInfo {
	var out []*listInfo
	schema := schemaFor(id, root)
	var walk func(n *xnode)
	walk = func(n *xnode) {
		if n != root && n.Name != "Mods" && !(id == "dedicated" && strings.Contains("/"+n.Path+"/", "/SessionSettings/")) {
			prop, hidden := schema.atPath(n.Path)
			if hidden {
				return
			}
			if prop != nil && prop.Shape.Kind == "list" && ownTextEmpty(n, body) {
				it := prop.Shape
				li := &listInfo{Path: n.Path, Name: n.Name, Parent: parentPath(n.Path), ItemName: it.ItemName, Items: []string{}, Label: prop.Label, Desc: prop.Desc, node: n}
				li.Scalar = it.Item.Kind != "object" && it.Item.Kind != "list" && it.Item.Kind != "raw"
				for _, k := range n.Kids { // an entry of another kind makes the whole list XML, so nothing is lost
					li.Scalar = li.Scalar && k.Name == it.ItemName && len(k.Kids) == 0
				}
				if !li.Scalar {
					li.Shape = it.Item
				}
				li.fill(body)
				out = append(out, li)
				return
			}
			if len(n.Kids) == 1 && n.Kids[0].Name == "dictionary" { // the game's SerializableDictionary
				d := n.Kids[0]
				li := &listInfo{Path: d.Path, Name: n.Name, Parent: parentPath(n.Path), ItemName: "item", Items: []string{}, node: d}
				plain := true
				for _, it := range d.Kids {
					for _, kv := range it.Kids {
						plain = plain && len(kv.Kids) == 0
					}
				}
				if plain {
					li.Shape = &shape{Kind: "object", Fields: []shapeProp{{Name: "Key", Shape: &shape{Kind: "text"}}, {Name: "Value", Shape: &shape{Kind: "text"}}}}
				}
				li.fill(body)
				out = append(out, li)
				return
			}
			same := len(n.Kids) > 0
			for _, k := range n.Kids {
				if k.Name != n.Kids[0].Name {
					same = false
				}
			}
			empty := strings.TrimSpace(n.Text.String()) == ""
			// text may belong to kids; only the container's own text matters, approximated by "no kid has text and container has none"
			switch {
			case same && (len(n.Kids) >= 2 || isPluralish(n.Name)) && ownTextEmpty(n, body):
				li := &listInfo{Path: n.Path, Name: n.Name, Parent: parentPath(n.Path), ItemName: n.Kids[0].Name, node: n}
				li.Scalar = true
				for _, k := range n.Kids {
					if len(k.Kids) > 0 {
						li.Scalar = false
					}
				}
				li.fill(body)
				out = append(out, li)
				return
			case len(n.Kids) == 0 && empty && isPluralish(n.Name):
				it := knownListItems[n.Name]
				out = append(out, &listInfo{Path: n.Path, Name: n.Name, Parent: parentPath(n.Path), ItemName: it, Scalar: it != "", Items: []string{}, node: n})
				return
			}
		}
		for _, k := range n.Kids {
			walk(k)
		}
	}
	walk(root)
	return out
}

func (l *listInfo) fill(body []byte) {
	for _, k := range l.node.Kids {
		if l.Scalar {
			l.Items = append(l.Items, k.Text.String())
		} else {
			l.Items = append(l.Items, string(body[k.Start:k.End]))
		}
	}
}

// ownTextEmpty: the container has no text of its own (only whitespace between its children).
func ownTextEmpty(n *xnode, body []byte) bool {
	pos := n.IStart
	for _, k := range n.Kids {
		if strings.TrimSpace(string(body[pos:k.Start])) != "" {
			return false
		}
		pos = k.End
	}
	return strings.TrimSpace(string(body[pos:n.IEnd])) == ""
}

func parentPath(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return ""
}

type stagedLists struct {
	SavedAt time.Time
	Lists   map[string][]string
	XML     map[string]bool // whether the items are XML; a plugin update could change how the list is read
}

func stagedListsPath(id string) string { return filepath.Join(stateDir(), "staged", safeID(id)+".lists.json") }

func readStagedLists(id string) *stagedLists {
	b, err := os.ReadFile(stagedListsPath(id))
	if err != nil {
		return nil
	}
	var s stagedLists
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	return &s
}

func loadLists(f cfgFile) ([]*listInfo, []byte, []byte, error) {
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		return nil, nil, nil, err
	}
	bom, body := splitBOM(raw)
	root, err := parseTree(body)
	if err != nil {
		return nil, nil, nil, err
	}
	return detectLists(root, body, f.ID), bom, body, nil
}

// listPaths is used by the field form to hide leaves that belong to a list.
func listPaths(f cfgFile) []string {
	ls, _, _, err := loadLists(f)
	if err != nil {
		return nil
	}
	var p []string
	for _, l := range ls {
		p = append(p, l.Path)
	}
	return p
}

func underAny(path string, lists []string) bool {
	for _, lp := range lists {
		if path == lp || strings.HasPrefix(path, lp+"/") || strings.HasPrefix(path, lp+"[") {
			return true
		}
	}
	return false
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// GET /api/lists?id=   PUT /api/lists?id= {"Lists":{path:[items]}}   DELETE /api/lists?id=
func handleLists(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	f, ok := findCfg(id)
	if !ok {
		http.Error(w, "unknown file", 404)
		return
	}
	ls, _, _, err := loadLists(f)
	if err != nil {
		fail(w, 500, err)
		return
	}
	switch r.Method {
	case http.MethodGet:
		st := readStagedLists(id)
		for _, l := range ls {
			if st != nil {
				if v, ok := st.Lists[l.Path]; ok {
					l.Staged, l.HasStaged = v, true
					if l.Staged == nil {
						l.Staged = []string{}
					}
				}
			}
		}
		jsonOut(w, ls)
	case http.MethodPut:
		if readStagedRaw(id) != nil {
			http.Error(w, errRawStaged.Error(), 409)
			return
		}
		var in struct{ Lists map[string][]string }
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&in); err != nil {
			http.Error(w, "bad JSON: "+err.Error(), 400)
			return
		}
		byPath := map[string]*listInfo{}
		for _, l := range ls {
			byPath[l.Path] = l
		}
		keep, isXML := map[string][]string{}, map[string]bool{}
		for p, items := range in.Lists {
			l, ok := byPath[p]
			if !ok {
				http.Error(w, "no such list: "+p, 400)
				return
			}
			var clean []string
			for _, it := range items {
				if l.Scalar {
					it = strings.TrimSpace(it)
					if it == "" {
						continue
					}
				} else if strings.TrimSpace(it) == "" {
					continue
				} else if slices.Contains(l.Items, it) { // already in the file
				} else if err := checkItemXML(it, l.ItemName); err != nil {
					http.Error(w, fmt.Sprintf("%s: %v", l.Name, err), 400)
					return
				}
				clean = append(clean, it)
			}
			if !sameStrings(clean, l.Items) {
				keep[p], isXML[p] = clean, !l.Scalar
			}
		}
		if len(keep) == 0 {
			_ = os.Remove(stagedListsPath(id))
			jsonOut(w, map[string]int{"count": 0})
			return
		}
		if err := writeJSON(stagedListsPath(id), stagedLists{time.Now(), keep, isXML}); err != nil {
			fail(w, 500, err)
			return
		}
		jsonOut(w, map[string]int{"count": len(keep)})
	case http.MethodDelete:
		_ = os.Remove(stagedListsPath(id))
		jsonOut(w, map[string]int{"count": 0})
	default:
		http.Error(w, "GET, PUT or DELETE", 405)
	}
}

func checkItemXML(raw, want string) error {
	root, err := parseTree([]byte(raw))
	if err != nil {
		return fmt.Errorf("item is not well-formed XML: %v", err)
	}
	if len(strings.TrimSpace(raw)) != root.End-root.Start+countLead(raw) {
		return fmt.Errorf("an item must be exactly one XML element")
	}
	if want != "" && root.Name != want {
		return fmt.Errorf("items of this list must be <%s> elements", want)
	}
	return nil
}

func countLead(s string) int { return len(s) - len(strings.TrimLeft(s, " \t\r\n")) }

func renderList(l *listInfo, items []string, indent string) string {
	if len(items) == 0 {
		return "<" + l.node.Name + " />"
	}
	var b strings.Builder
	b.WriteString("<" + l.node.Name + ">")
	for _, it := range items {
		b.WriteString("\n" + indent + "  ")
		if l.Scalar {
			b.WriteString("<" + l.ItemName + ">" + html.EscapeString(it) + "</" + l.ItemName + ">")
		} else {
			b.WriteString(strings.TrimSpace(it))
		}
	}
	b.WriteString("\n" + indent + "</" + l.node.Name + ">")
	return b.String()
}

// applyLists writes the staged lists into the file. Called right before Torch starts (before field patches).
func applyLists(f cfgFile) {
	st := readStagedLists(f.ID)
	if st == nil || len(st.Lists) == 0 {
		return
	}
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		return
	}
	bom, body := splitBOM(raw)
	// patch from the end of the file towards the start so earlier offsets stay valid
	root, err := parseTree(body)
	if err != nil {
		procLog.add(fmt.Sprintf("[gui] lists for %s NOT applied: %v", f.ID, err))
		return
	}
	ls := detectLists(root, body, f.ID)
	var todo []*listInfo
	for _, l := range ls {
		if _, ok := st.Lists[l.Path]; ok {
			if x, ok := st.XML[l.Path]; ok {
				l.Scalar = !x
			}
			todo = append(todo, l)
		}
	}
	for i := 0; i < len(todo); i++ { // sort by Start descending
		for j := i + 1; j < len(todo); j++ {
			if todo[j].node.Start > todo[i].node.Start {
				todo[i], todo[j] = todo[j], todo[i]
			}
		}
	}
	out := string(body)
	for _, l := range todo {
		n := l.node
		if l.ItemName == "" && len(st.Lists[l.Path]) > 0 { // unknown item type: take it from the first item
			if r, err := parseTree([]byte(strings.TrimSpace(st.Lists[l.Path][0]))); err == nil {
				l.ItemName = r.Name
			}
		}
		out = out[:n.Start] + renderList(l, st.Lists[l.Path], lineIndent(out, n.Start)) + out[n.End:]
	}
	if _, err := parseTree([]byte(out)); err != nil {
		procLog.add(fmt.Sprintf("[gui] lists for %s NOT applied: result is not well-formed (%v)", f.ID, err))
		return
	}
	bdir := filepath.Join(stateDir(), "backups", safeID(f.ID))
	_ = os.MkdirAll(bdir, 0o755)
	_ = os.WriteFile(filepath.Join(bdir, time.Now().Format("20060102-150405")+"-lists.orig"), raw, 0o644)
	tmp := f.Path + ".gui-tmp"
	if err := os.WriteFile(tmp, append(append([]byte(nil), bom...), []byte(out)...), 0o644); err != nil {
		procLog.add(fmt.Sprintf("[gui] lists for %s NOT applied: %v", f.ID, err))
		return
	}
	if err := os.Rename(tmp, f.Path); err != nil {
		procLog.add(fmt.Sprintf("[gui] lists for %s NOT applied: %v", f.ID, err))
		return
	}
	_ = os.Remove(stagedListsPath(f.ID))
	procLog.add(fmt.Sprintf("[gui] applied %d staged list(s) to %s", len(todo), f.Path))
}
