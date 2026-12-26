package main

// Minimal reader for .NET assembly metadata (ECMA-335 II.22-24): enough to describe the classes that plugins
// serialize to their config files. Nothing from the assembly is executed. See schema.go for the use.

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"strings"
)

type clrAttr struct {
	Name  string            // attribute class name without namespace
	Args  []string          // leading string constructor arguments
	Named map[string]string // named arguments as text
}

type clrMember struct {
	Name     string
	Sig      []byte // type signature
	Settable bool
	Attrs    []clrAttr
}

type clrType struct {
	asm       *clrAsm
	Full      string // namespace.name, nested types as Outer+Inner
	Name      string
	Base      uint32 // TypeDefOrRef token, 0 = none
	Members   []clrMember
	EnumNames []string // names of the constants, for enums
	Attrs     []clrAttr
}

type clrAsm struct {
	str, blob []byte
	rows      [64]int
	cols      [64][]int // column offsets, last = row size
	data      [64][]byte
	types     []*clrType // index = TypeDef row - 1
	refs      []string   // full names of TypeRefs, index = row - 1
}

const hS, hG, hB = -1, -2, -3

// Column kinds: 2, 4 = plain integers; hS, hG, hB = string, GUID and blob heap indexes; 100+n = index into table n; 200+n = coded index n
var clrTables = map[int][]int{
	0x00: {2, hS, hG, hG, hG}, 0x01: {211, hS, hS}, 0x02: {4, hS, hS, 200, 104, 106}, 0x03: {104}, 0x04: {2, hS, hB},
	0x05: {106}, 0x06: {4, 2, 2, hS, hB, 108}, 0x07: {108}, 0x08: {2, 2, hS}, 0x09: {102, 200}, 0x0A: {205, hS, hB},
	0x0B: {2, 201, hB}, 0x0C: {202, 210, hB}, 0x0D: {203, hB}, 0x0E: {2, 204, hB}, 0x0F: {2, 4, 102}, 0x10: {4, 104}, 0x11: {hB},
	0x12: {102, 120}, 0x13: {120}, 0x14: {2, hS, 200}, 0x15: {102, 123}, 0x16: {123}, 0x17: {2, hS, hB}, 0x18: {2, 106, 206},
	0x19: {102, 207, 207}, 0x1A: {hS}, 0x1B: {hB}, 0x1C: {2, 208, hS, 126}, 0x1D: {4, 104}, 0x1E: {4, 4}, 0x1F: {4},
	0x20: {4, 2, 2, 2, 2, 4, hB, hS, hS}, 0x21: {4}, 0x22: {4, 4, 4}, 0x23: {2, 2, 2, 2, 4, hB, hS, hS, hB}, 0x24: {4, 135},
	0x25: {4, 4, 4, 135}, 0x26: {4, hS, hB}, 0x27: {4, 4, hS, hS, 209}, 0x28: {4, 4, hS, 209}, 0x29: {102, 102},
	0x2A: {2, 2, 212, hS}, 0x2B: {207, hB}, 0x2C: {142, 200},
}

var clrCoded = []struct {
	bits   int
	tables []int
}{
	{2, []int{0x02, 0x01, 0x1B}}, // 200 TypeDefOrRef
	{2, []int{0x04, 0x08, 0x17}}, // 201 HasConstant
	{5, []int{0x06, 0x04, 0x01, 0x02, 0x08, 0x09, 0x0A, 0x00, 0x0E, 0x17, 0x14, 0x11, 0x1A, 0x1B, 0x20, 0x23, 0x26, 0x27, 0x28, 0x2A, 0x2C, 0x2B}}, // 202 HasCustomAttribute
	{1, []int{0x04, 0x08}},                   // 203 HasFieldMarshal
	{2, []int{0x02, 0x06, 0x20}},             // 204 HasDeclSecurity
	{3, []int{0x02, 0x01, 0x1A, 0x06, 0x1B}}, // 205 MemberRefParent
	{1, []int{0x14, 0x17}},                   // 206 HasSemantics
	{1, []int{0x06, 0x0A}},                   // 207 MethodDefOrRef
	{1, []int{0x04, 0x06}},                   // 208 MemberForwarded
	{2, []int{0x26, 0x23, 0x27}},             // 209 Implementation
	{3, []int{0x3F, 0x3F, 0x06, 0x0A}},       // 210 CustomAttributeType
	{2, []int{0x00, 0x1A, 0x23, 0x01}},       // 211 ResolutionScope
	{1, []int{0x02, 0x06}},                   // 212 TypeOrMethodDef
}

func le(b []byte) int {
	if len(b) == 2 {
		return int(binary.LittleEndian.Uint16(b))
	}
	return int(binary.LittleEndian.Uint32(b))
}

func (a *clrAsm) get(table, row, col int) int { // row counts from 1
	c := a.cols[table]
	o := (row - 1) * c[len(c)-1]
	return le(a.data[table][o+c[col] : o+c[col+1]])
}

func (a *clrAsm) coded(kind, v int) (table, row int) {
	c := clrCoded[kind-200]
	return c.tables[v&(1<<c.bits-1)], v >> c.bits
}

func (a *clrAsm) s(i int) string {
	b := a.str[i:]
	return string(b[:bytes.IndexByte(b, 0)])
}

// compressed unsigned integer (II.23.2)
func clrUint(b []byte) (int, []byte) {
	switch {
	case b[0]&0x80 == 0:
		return int(b[0]), b[1:]
	case b[0]&0x40 == 0:
		return int(b[0]&0x3F)<<8 | int(b[1]), b[2:]
	}
	return int(b[0]&0x1F)<<24 | int(b[1])<<16 | int(b[2])<<8 | int(b[3]), b[4:]
}

func (a *clrAsm) b(i int) []byte {
	n, rest := clrUint(a.blob[i:])
	return rest[:n]
}

// rng returns the rows of a child table owned by a row, for "list" columns such as TypeDef.FieldList
func (a *clrAsm) rng(table, row, col, child int) (int, int) {
	from, to := a.get(table, row, col), a.rows[child]+1
	if row < a.rows[table] {
		to = a.get(table, row+1, col)
	}
	return from, to
}

func parseCLR(file []byte) (a *clrAsm, err error) {
	defer func() { // damaged or obfuscated assemblies end up as slice errors
		if r := recover(); r != nil {
			a, err = nil, fmt.Errorf("unreadable assembly: %v", r)
		}
	}()
	pf, err := pe.NewFile(bytes.NewReader(file))
	if err != nil {
		return nil, err
	}
	var dir pe.DataDirectory
	switch h := pf.OptionalHeader.(type) {
	case *pe.OptionalHeader32:
		dir = h.DataDirectory[14]
	case *pe.OptionalHeader64:
		dir = h.DataDirectory[14]
	}
	if dir.VirtualAddress == 0 {
		return nil, fmt.Errorf("not a .NET assembly")
	}
	at := func(rva uint32) []byte {
		for _, s := range pf.Sections {
			if rva >= s.VirtualAddress && rva < s.VirtualAddress+s.Size {
				return file[s.Offset+rva-s.VirtualAddress:]
			}
		}
		panic("bad address")
	}
	md := at(uint32(le(at(dir.VirtualAddress)[8:12])))
	a = &clrAsm{}
	p := 16 + le(md[12:16])
	n := le(md[p+2 : p+4])
	p += 4
	var tb []byte
	for ; n > 0; n-- {
		off, size := le(md[p:p+4]), le(md[p+4:p+8])
		name := string(md[p+8 : p+8+bytes.IndexByte(md[p+8:], 0)])
		p += 8 + (len(name)+4)&^3
		switch h := md[off : off+size]; name {
		case "#Strings":
			a.str = h
		case "#Blob":
			a.blob = h
		case "#~", "#-":
			tb = h
		}
	}
	a.loadTables(tb)
	a.loadTypes()
	return a, nil
}

func (a *clrAsm) loadTables(tb []byte) {
	wide := func(bit byte) int {
		if tb[6]&bit != 0 {
			return 4
		}
		return 2
	}
	heap := map[int]int{hS: wide(1), hG: wide(2), hB: wide(4)}
	valid := binary.LittleEndian.Uint64(tb[8:16])
	p := 24
	for t := 0; t < 64; t++ {
		if valid>>t&1 == 1 {
			a.rows[t] = le(tb[p : p+4])
			p += 4
		}
	}
	for t := 0; t <= 0x2C; t++ {
		off := 0
		for _, k := range clrTables[t] {
			a.cols[t] = append(a.cols[t], off)
			switch {
			case k >= 200:
				c, w := clrCoded[k-200], 2
				for _, x := range c.tables {
					if a.rows[x] >= 1<<(16-c.bits) {
						w = 4
					}
				}
				off += w
			case k < 0:
				off += heap[k]
			case k >= 100:
				if a.rows[k-100] >= 1<<16 {
					off += 4
				} else {
					off += 2
				}
			default:
				off += k
			}
		}
		a.cols[t] = append(a.cols[t], off)
		a.data[t] = tb[p : p+a.rows[t]*off]
		p += a.rows[t] * off
	}
}

func joinNS(ns, n string) string {
	if ns == "" {
		return n
	}
	return ns + "." + n
}

func (a *clrAsm) loadTypes() {
	for r := 1; r <= a.rows[1]; r++ {
		full := joinNS(a.s(a.get(1, r, 2)), a.s(a.get(1, r, 1)))
		if t, o := a.coded(211, a.get(1, r, 0)); t == 1 && o > 0 && o < r { // nested in another reference
			full = a.refs[o-1] + "+" + full
		}
		a.refs = append(a.refs, full)
	}
	attrs := map[[2]int][]clrAttr{}
	for r := 1; r <= a.rows[0x0C]; r++ {
		t, o := a.coded(202, a.get(0x0C, r, 0))
		if t == 0x02 || t == 0x04 || t == 0x17 {
			if at, ok := a.attr(r); ok {
				attrs[[2]int{t, o}] = append(attrs[[2]int{t, o}], at)
			}
		}
	}
	access := map[int][2]bool{} // property row -> public getter, public setter
	for r := 1; r <= a.rows[0x18]; r++ {
		if t, prop := a.coded(206, a.get(0x18, r, 2)); t == 0x17 {
			fl := a.get(0x06, a.get(0x18, r, 1), 2)
			public := fl&7 == 6 && fl&0x10 == 0 // public, not static
			v := access[prop]
			switch a.get(0x18, r, 0) {
			case 2:
				v[0] = public
			case 1:
				v[1] = public
			}
			access[prop] = v
		}
	}
	for r := 1; r <= a.rows[2]; r++ {
		t := &clrType{asm: a, Name: a.s(a.get(2, r, 1)), Base: uint32(a.get(2, r, 3)), Attrs: attrs[[2]int{2, r}]}
		t.Full = joinNS(a.s(a.get(2, r, 2)), t.Name)
		from, to := a.rng(2, r, 4, 4)
		for f := from; f < to; f++ {
			fl, name := a.get(4, f, 0), a.s(a.get(4, f, 1))
			if fl&0x40 != 0 { // constant
				t.EnumNames = append(t.EnumNames, name)
			} else if fl&7 == 6 && fl&0x30 == 0 { // public, neither static nor readonly
				t.Members = append(t.Members, clrMember{name, a.b(a.get(4, f, 2))[1:], true, attrs[[2]int{4, f}]})
			}
		}
		a.types = append(a.types, t)
	}
	for r := 1; r <= a.rows[0x15]; r++ {
		t := a.types[a.get(0x15, r, 0)-1]
		from, to := a.rng(0x15, r, 1, 0x17)
		for p := from; p < to; p++ {
			sig := a.b(a.get(0x17, p, 2))
			n, rest := clrUint(sig[1:])
			if v := access[p]; v[0] && n == 0 { // readable and no indexer
				t.Members = append(t.Members, clrMember{a.s(a.get(0x17, p, 1)), rest, v[1], attrs[[2]int{0x17, p}]})
			}
		}
	}
	for r := 1; r <= a.rows[0x29]; r++ { // rows are sorted by the nested type; outer types come first
		in, out := a.types[a.get(0x29, r, 0)-1], a.types[a.get(0x29, r, 1)-1]
		in.Full = out.Full + "+" + in.Name
	}
}

func shortName(full string) string { return full[strings.LastIndexAny(full, ".+")+1:] }

func (a *clrAsm) attr(row int) (at clrAttr, ok bool) {
	defer func() { _ = recover() }() // an attribute we cannot decode is skipped
	t, m := a.coded(210, a.get(0x0C, row, 1))
	var sig []byte
	if t == 0x0A {
		pt, pr := a.coded(205, a.get(0x0A, m, 0))
		sig = a.b(a.get(0x0A, m, 2))
		switch pt {
		case 1:
			at.Name = shortName(a.refs[pr-1])
		case 2:
			at.Name = a.s(a.get(2, pr, 1))
		}
	} else {
		sig = a.b(a.get(6, m, 4))
		for r := 1; r <= a.rows[2]; r++ {
			if from, to := a.rng(2, r, 5, 6); m >= from && m < to {
				at.Name = a.s(a.get(2, r, 1))
			}
		}
	}
	at.Name = strings.TrimSuffix(at.Name, "Attribute")
	switch at.Name {
	case "Display", "DisplayName", "Description", "XmlIgnore", "XmlElement", "XmlAttribute", "XmlArray", "XmlArrayItem", "XmlType", "XmlRoot", "XmlText", "Flags":
	default:
		return at, false
	}
	at.Named = map[string]string{}
	v := a.b(a.get(0x0C, row, 2))[2:]
	str := func() string {
		if v[0] == 0xFF {
			v = v[1:]
			return ""
		}
		n, rest := clrUint(v)
		v = rest[n:]
		return string(rest[:n])
	}
	n, params := clrUint(sig[1:])
	params = params[1:] // return type
	for ; n > 0; n-- {
		if params[0] != 0x0E { // only strings are of interest; the rest cannot be skipped safely
			return at, true
		}
		params = params[1:]
		at.Args = append(at.Args, str())
	}
	cnt := le(v[:2])
	v = v[2:]
	size := map[byte]int{0x02: 1, 0x04: 1, 0x05: 1, 0x03: 2, 0x06: 2, 0x07: 2, 0x08: 4, 0x09: 4, 0x0C: 4, 0x0A: 8, 0x0B: 8, 0x0D: 8, 0x55: 4}
	for ; cnt > 0; cnt-- {
		k := v[1]
		v = v[2:]
		if k == 0x55 {
			str() // enum type
		}
		name := str()
		if k == 0x0E || k == 0x50 {
			at.Named[name] = str()
			continue
		}
		sz, known := size[k]
		if !known {
			return at, true
		}
		x := 0
		for i := sz - 1; i >= 0; i-- {
			x = x<<8 | int(v[i])
		}
		if k == 0x08 {
			x = int(int32(x))
		}
		at.Named[name] = fmt.Sprint(x)
		v = v[sz:]
	}
	return at, true
}
