package main

// Describes config files from the plugin itself. A Torch plugin serializes a class to its .cfg with XmlSerializer; the
// class, its nested types and the [Display] texts that Torch's own window shows are in the plugin's DLL. This works for
// any plugin, so there is nothing plugin-specific here. Without a usable DLL the UI derives the form from the entries.

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type shape struct {
	Kind     string      // text, time, bool, int, num, enum, object, list, raw (raw: only editable as XML)
	Options  []string    `json:",omitempty"` // enum
	Fields   []shapeProp `json:",omitempty"` // object
	Item     *shape      `json:",omitempty"` // list
	ItemName string      `json:",omitempty"` // list: element name of an entry
}

type shapeProp struct {
	Name   string
	Label  string `json:",omitempty"`
	Desc   string `json:",omitempty"`
	Attr   bool   `json:",omitempty"` // stored as an XML attribute
	Hidden bool   `json:",omitempty"`
	Shape  *shape
	order  int
}

type asmSet []*clrAsm

func (s asmSet) find(full string) *clrType {
	for _, a := range s {
		for _, t := range a.types {
			if t.Full == full {
				return t
			}
		}
	}
	return nil
}

func (a *clrAsm) tokenName(coded int) (string, *clrType) {
	switch t, r := a.coded(200, coded); {
	case r == 0:
	case t == 2:
		return a.types[r-1].Full, a.types[r-1]
	case t == 1:
		return a.refs[r-1], nil
	}
	return "", nil
}

var timeHintRe = regexp.MustCompile(`(?i)\bhh:mm(:ss)?\b`)

// element name and shape XmlSerializer uses for built-in types, by signature byte
var clrPrims = map[byte][2]string{
	0x02: {"boolean", "bool"}, 0x03: {"char", "int"}, 0x04: {"byte", "int"}, 0x05: {"unsignedByte", "int"}, 0x06: {"short", "int"},
	0x07: {"unsignedShort", "int"}, 0x08: {"int", "int"}, 0x09: {"unsignedInt", "int"}, 0x0A: {"long", "int"}, 0x0B: {"unsignedLong", "int"},
	0x0C: {"float", "num"}, 0x0D: {"double", "num"}, 0x0E: {"string", "text"},
}

// typeShape reads one type signature; name is the element name of this type inside a list.
func (s asmSet) typeShape(a *clrAsm, sig []byte, depth int) (sh *shape, name string, rest []byte) {
	raw := &shape{Kind: "raw"}
	if p, ok := clrPrims[sig[0]]; ok {
		return &shape{Kind: p[1]}, p[0], sig[1:]
	}
	switch sig[0] {
	case 0x1F, 0x20: // custom modifiers
		_, r := clrUint(sig[1:])
		return s.typeShape(a, r, depth)
	case 0x1D: // T[]
		it, n, r := s.typeShape(a, sig[1:], depth+1)
		return listOf(it, n), "ArrayOf" + n, r
	case 0x11, 0x12: // value type, class
		tok, r := clrUint(sig[1:])
		full, t := a.tokenName(tok)
		switch full {
		case "System.DateTime":
			return &shape{Kind: "text"}, "dateTime", r
		case "System.Decimal":
			return &shape{Kind: "num"}, "decimal", r
		case "System.Guid":
			return &shape{Kind: "text"}, "guid", r
		}
		if t == nil {
			t = s.find(full)
		}
		if t == nil || depth > 6 {
			return raw, shortName(full), r
		}
		n := t.Name
		for _, at := range t.Attrs {
			if at.Name == "XmlType" {
				n = attrName(at, "TypeName", n)
			}
		}
		return s.classShape(t, depth+1), n, r
	case 0x15: // generic instance
		tok, r := clrUint(sig[2:])
		full, _ := a.tokenName(tok)
		cnt, r := clrUint(r)
		var args []*shape
		var names []string
		for ; cnt > 0; cnt-- {
			var x *shape
			var n string
			x, n, r = s.typeShape(a, r, depth+1)
			args, names = append(args, x), append(names, n)
		}
		base := shortName(full)
		if len(args) == 1 && base == "Nullable`1" {
			return args[0], names[0], r
		}
		if len(args) == 1 && (strings.Contains(base, "List") || strings.Contains(base, "Collection") || strings.Contains(base, "Set")) {
			return listOf(args[0], names[0]), "ArrayOf" + names[0], r
		}
		return raw, base, r
	}
	panic("type not supported") // generic parameters, pointers: the member is left out
}

func listOf(it *shape, name string) *shape {
	return &shape{Kind: "list", Item: it, ItemName: name}
}

func attrName(at clrAttr, named, def string) string {
	if len(at.Args) > 0 && at.Args[0] != "" {
		return at.Args[0]
	}
	if v := at.Named[named]; v != "" {
		return v
	}
	return def
}

func (s asmSet) classShape(t *clrType, depth int) *shape {
	if base, _ := t.asm.tokenName(int(t.Base)); base == "System.Enum" {
		for _, at := range t.Attrs {
			if at.Name == "Flags" {
				return &shape{Kind: "text"}
			}
		}
		return &shape{Kind: "enum", Options: t.EnumNames}
	}
	sh := &shape{Kind: "object"}
	for c := t; c != nil; {
		for _, m := range c.Members {
			if p, ok := s.prop(c.asm, m, depth); ok {
				sh.Fields = append(sh.Fields, p)
			}
		}
		full, b := c.asm.tokenName(int(c.Base))
		if b == nil {
			b = s.find(full)
		}
		c = b
	}
	if len(sh.Fields) == 0 { // e.g. IXmlSerializable
		return &shape{Kind: "raw"}
	}
	sort.SliceStable(sh.Fields, func(i, j int) bool { return sh.Fields[i].order < sh.Fields[j].order })
	return sh
}

func (s asmSet) prop(a *clrAsm, m clrMember, depth int) (p shapeProp, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	p = shapeProp{Name: m.Name, order: 1000}
	sh, _, _ := s.typeShape(a, m.Sig, depth)
	if !m.Settable && sh.Kind != "list" {
		return p, false
	}
	shown := false
	for _, at := range m.Attrs {
		switch at.Name {
		case "XmlIgnore":
			return p, false
		case "XmlText":
			sh = &shape{Kind: "raw"}
		case "XmlAttribute":
			p.Name, p.Attr = attrName(at, "AttributeName", p.Name), true
		case "XmlArray":
			p.Name = attrName(at, "ElementName", p.Name)
		case "XmlElement":
			if sh.Kind == "list" { // entries without a surrounding element
				sh = &shape{Kind: "raw"}
			}
			p.Name = attrName(at, "ElementName", p.Name)
		case "XmlArrayItem":
			if sh.Kind == "list" {
				sh.ItemName = attrName(at, "ElementName", sh.ItemName)
			}
		case "Display":
			shown = true
			p.Label, p.Desc = strings.TrimSpace(at.Named["Name"]), strings.TrimSpace(at.Named["Description"])
			p.Hidden = at.Named["Visible"] == "0"
			if n, err := strconv.Atoi(at.Named["Order"]); err == nil {
				p.order = n
			}
		case "DisplayName":
			p.Label = attrName(at, "", p.Label)
		case "Description":
			p.Desc = attrName(at, "", p.Desc)
		}
	}
	// A public backing field ("_enableRanks") is written next to its property and overridden by it on load.
	if strings.HasPrefix(m.Name, "_") && !shown {
		p.Hidden = true
	}
	if sh.Kind == "text" && timeHintRe.MatchString(p.Desc) {
		sh.Kind = "time"
	}
	p.Shape = sh
	return p, true
}

// at follows a config path (without the root element); nil when the schema does not know it.
func (sh *shape) at(path []string) (p *shapeProp, hidden bool) {
	cur := sh
	for _, name := range path {
		if cur == nil || cur.Kind != "object" {
			return nil, hidden
		}
		p = nil
		for i := range cur.Fields {
			if cur.Fields[i].Name == name && !cur.Fields[i].Attr {
				p = &cur.Fields[i]
			}
		}
		if p == nil {
			return nil, hidden
		}
		hidden = hidden || p.Hidden
		cur = p.Shape
	}
	return p, hidden
}

func (sh *shape) atPath(path string) (*shapeProp, bool) {
	if sh == nil {
		return nil, false
	}
	return sh.at(strings.Split(path, "/")[1:])
}

// ---------- finding the class for a file ----------

type asmFile struct {
	key  string // path, size and time
	set  asmSet
	root map[string]*shape
}

var asmCache = struct {
	mu sync.Mutex
	m  map[string]*asmFile
}{m: map[string]*asmFile{}}

// loadAsms reads the assemblies of a plugin zip, a plugin folder or a single file; cached until the file changes.
func loadAsms(path string) *asmFile {
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	key := fmt.Sprint(fi.Size(), fi.ModTime().UnixNano())
	if c := asmCache.m[path]; c != nil && c.key == key {
		return c
	}
	c := &asmFile{key: key, root: map[string]*shape{}}
	const limit = 32 << 20
	add := func(r io.Reader) {
		if b, err := io.ReadAll(io.LimitReader(r, limit)); err == nil {
			if a, err := parseCLR(b); err == nil {
				c.set = append(c.set, a)
			}
		}
	}
	addFile := func(p string) {
		if f, err := os.Open(p); err == nil {
			add(f)
			f.Close()
		}
	}
	if fi.IsDir() {
		dl, _ := filepath.Glob(filepath.Join(path, "*.dll"))
		for _, p := range dl {
			addFile(p)
		}
	} else if zr, err := zip.OpenReader(path); err == nil {
		for _, f := range zr.File {
			if strings.EqualFold(filepath.Ext(f.Name), ".dll") {
				if rc, err := f.Open(); err == nil {
					add(rc)
					rc.Close()
				}
			}
		}
		zr.Close()
	} else {
		addFile(path)
	}
	asmCache.m[path] = c
	return c
}

func (f *asmFile) rootShape(name string) *shape {
	if sh, ok := f.root[name]; ok {
		return sh
	}
	var best *shape
	for _, a := range f.set {
		for _, t := range a.types {
			n := t.Name
			for _, at := range t.Attrs {
				if at.Name == "XmlRoot" {
					n = attrName(at, "ElementName", n)
				}
			}
			if n != name {
				continue
			}
			if sh := f.set.classShape(t, 0); sh.Kind == "object" && (best == nil || len(sh.Fields) > len(best.Fields)) {
				best = sh
			}
		}
	}
	f.root[name] = best
	return best
}

// schemaFor returns the class behind a plugin's (or Torch's) config file, or nil.
func schemaFor(id string, root *xnode) *shape {
	_, sh := configOwner(id, root)
	return sh
}

// configOwner finds the plugin a config file belongs to: it has a class named like the root element that knows the
// file's settings. Plugins share class names ("Settings"), so the contents decide, and a matching file name helps.
func configOwner(id string, root *xnode) (string, *shape) {
	var paths []string
	switch {
	case id == "torch":
		paths = []string{filepath.Join(dsDir, "Torch.Server.exe"), filepath.Join(dsDir, "Torch.dll")}
	case id == "torchremote" || strings.HasPrefix(id, "plugin:"):
		ents, _ := os.ReadDir(pluginsDir())
		for _, e := range ents {
			if n := e.Name(); e.IsDir() || strings.HasSuffix(n, ".zip") || strings.HasSuffix(n, ".zip.disabled") {
				paths = append(paths, filepath.Join(pluginsDir(), n))
			}
		}
	default:
		return "", nil
	}
	names := map[string]bool{}
	for _, k := range root.Kids {
		names[k.Name] = true
	}
	want := alnum(strings.TrimPrefix(id, "plugin:"))
	asmCache.mu.Lock()
	defer asmCache.mu.Unlock()
	var owner string
	var best *shape
	top := 0.0
	for _, p := range paths {
		f := loadAsms(p)
		if f == nil {
			continue
		}
		if api := loadAsms(filepath.Join(dsDir, "Torch.API.dll")); id == "torch" && api != nil && len(f.set) == 1 {
			f.set = append(f.set, api.set...) // enums used by Torch.cfg
		}
		sh := f.rootShape(root.Name)
		if sh == nil {
			continue
		}
		known := 0
		for _, x := range sh.Fields {
			if names[x.Name] {
				known++
			}
		}
		score := 1.0
		if len(names) > 0 {
			score = float64(known) / float64(len(names))
		}
		if score < 0.5 { // another plugin's class with the same name
			continue
		}
		if strings.Contains(alnum(filepath.Base(p)), want) {
			score += 0.5
		}
		if score > top {
			top, owner, best = score, p, sh
		}
	}
	return owner, best
}

// configOwners maps plugin file names to the id of their settings file.
func configOwners() map[string]string {
	out := map[string]string{}
	for _, f := range cfgFiles() {
		if f.ID != "torchremote" && !strings.HasPrefix(f.ID, "plugin:") {
			continue
		}
		b, err := os.ReadFile(f.Path)
		if err != nil {
			continue
		}
		_, body := splitBOM(b)
		root, err := parseTree(body)
		if err != nil {
			continue
		}
		if p, _ := configOwner(f.ID, root); p != "" && out[filepath.Base(p)] == "" {
			out[filepath.Base(p)] = f.ID
		}
	}
	return out
}

// ---------- settings missing from the file ----------

// XmlSerializer leaves out members that are null, so a setting that was never filled in is not in the file at all.
type unsetField struct {
	Path, Parent string
	Next         string // path of the first following member that is in the file, "" = none
	Prop         *shapeProp
	parent       *xnode
}

func unsetFields(id string, body []byte) []unsetField {
	root, err := parseTree(body)
	if err != nil {
		return nil
	}
	var out []unsetField
	var walk func(n *xnode, sh *shape)
	walk = func(n *xnode, sh *shape) {
		if sh == nil || sh.Kind != "object" {
			return
		}
		have := map[string]*xnode{}
		for _, k := range n.Kids {
			have[k.Name] = k
		}
		for i := range sh.Fields {
			p := &sh.Fields[i]
			if p.Attr || p.Hidden {
				continue
			}
			if k := have[p.Name]; k != nil {
				walk(k, p.Shape)
				continue
			}
			switch p.Shape.Kind {
			case "object", "list", "raw":
				continue
			}
			u := unsetField{Path: n.Path + "/" + p.Name, Parent: n.Path, Prop: p, parent: n}
			for _, q := range sh.Fields[i+1:] {
				if !q.Hidden && have[q.Name] != nil && len(have[q.Name].Kids) == 0 {
					u.Next = n.Path + "/" + q.Name
					break
				}
			}
			out = append(out, u)
		}
	}
	walk(root, schemaFor(id, root))
	return out
}

// insertUnset adds the elements that vals has a value for, at the end of their parent element.
func insertUnset(id string, body []byte, vals map[string]string) []byte {
	un := unsetFields(id, body)
	byParent := map[*xnode]string{}
	var parents []*xnode
	for _, u := range un {
		v := vals[u.Path]
		if v == "" {
			continue
		}
		if _, ok := byParent[u.parent]; !ok {
			parents = append(parents, u.parent)
		}
		in := lineIndent(string(body), u.parent.Start)
		byParent[u.parent] += in + "  <" + u.Prop.Name + ">" + escText(v) + "</" + u.Prop.Name + ">\n"
	}
	sort.Slice(parents, func(i, j int) bool { return parents[i].IEnd > parents[j].IEnd })
	out := string(body)
	for _, n := range parents {
		in := lineIndent(string(body), n.Start)
		if n.Self {
			tag := strings.TrimRight(strings.TrimSuffix(out[n.Start:n.End], "/>"), " \t\r\n")
			out = out[:n.Start] + tag + ">\n" + byParent[n] + in + "</" + n.Name + ">" + out[n.End:]
			continue
		}
		out = out[:n.IStart] + strings.TrimRight(out[n.IStart:n.IEnd], " \t\r\n") + "\n" + byParent[n] + in + out[n.IEnd:]
	}
	return []byte(out)
}
