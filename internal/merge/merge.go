// Package merge performs a semantic merge of two parsed .proto files.
//
// A is the base: it supplies the file header (edition/syntax, package) and the
// ordering skeleton. B is overlaid onto A: within same-named messages, services
// and enums, B's elements either replace the matching A element in place
// (B-wins) or are appended; top-level declarations unique to B are appended at
// the end.
//
// The engine reconstructs a (deliberately rough) merged source string by
// stitching together the exact source text of retained/added nodes — comments
// included. Final whitespace/indentation normalization is delegated to the
// formatter, so the assembled text only needs to be syntactically valid.
package merge

import (
	"fmt"
	"math"
	"strings"

	"github.com/bufbuild/protocompile/ast"

	"github.com/protobuf-orm/protobuf-merge/internal/format"
	"github.com/protobuf-orm/protobuf-merge/internal/protoast"
)

// Options configures a merge.
type Options struct {
	// Strict makes Merge return an error, instead of silently letting one side
	// win, when the overlay redefines a base element or when something it
	// declares is left out:
	//
	//   - a field, map fields included, renamed, renumbered or given another
	//     type ("field-renamed", "field-renumbered", "field-retyped");
	//   - an rpc given another request, response or `stream`
	//     ("rpc-signature");
	//   - an option value both set differently, on the file or on a message,
	//     enum, oneof or service ("option-value");
	//   - another edition or syntax ("edition");
	//   - a top-level message that the overlay declares as an enum, or the
	//     reverse, whose overlay declaration is left out ("declaration-kind");
	//   - a `reserved`, `extensions`, group or nested `extend` the overlay puts
	//     in something the base declares too, which is left out ("dropped"). One
	//     that says no more than the base does already loses nothing and is not
	//     reported.
	//
	// Names, types and values are compared by what they say, so `Foo` and
	// `.pkg.Foo`, or `"x"` and `'x'`, are no difference.
	//
	// A field or rpc overridden with the `_` placeholder is meant to differ and
	// is not reported. Nor are differences the merge is documented to settle
	// and that are none of the above: an enum value's number, a field's label
	// and options, an rpc's options, and `package`.
	Strict bool
	// Compact uses the formatter's dynamic layout (short bodies inline)
	// instead of the default buf-compatible layout.
	Compact bool
}

// Merge parses base a and overlay b, merges b onto a, and returns formatted
// merged source. a_name/b_name are used for diagnostics only. The overlay may
// be an incomplete fragment (no header, unresolved type references).
func Merge(a_name string, a []byte, b_name string, b []byte, opts Options) ([]byte, error) {
	af, err := protoast.Parse(a_name, string(a))
	if err != nil {
		return nil, err
	}
	bf, err := protoast.Parse(b_name, string(b))
	if err != nil {
		return nil, err
	}

	assembled, conflicts, collisions := build(af, bf, opts)
	if len(collisions) > 0 {
		// Not a matter of -strict: there is no side to let win. Whichever
		// claimant were dropped, a field somebody declared would be gone with
		// nothing said, and with both kept the output does not compile.
		return nil, fmt.Errorf("merge: %d name(s) or number(s) taken twice:\n  - %s", len(collisions), strings.Join(collisions, "\n  - "))
	}
	if opts.Strict && len(conflicts) > 0 {
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("merge: %d strict conflict(s):", len(conflicts)))
		for _, c := range conflicts {
			sb.WriteString("\n  - ")
			sb.WriteString(c.String())
		}
		return nil, fmt.Errorf("%s", sb.String())
	}

	style := format.Legacy
	if opts.Compact {
		style = format.Compact
	}
	// Use a neutral name: the assembled text spans both inputs, so a format
	// error must not be blamed on the base file specifically.
	out, err := format.Format("<merged>", assembled, style)
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

// Conflict describes an incompatible redefinition detected during the merge.
type Conflict struct {
	// Kind is one of "field-renamed", "field-renumbered", "field-retyped",
	// "rpc-signature", "option-value", "edition", "declaration-kind" and
	// "dropped"; Options.Strict says what each is.
	Kind   string
	Name   string // qualified element name
	Detail string // human-readable description of A-vs-B difference
	Pos    string // file:line:col of the A element
}

func (c Conflict) String() string {
	return fmt.Sprintf("%s: %s (%s) at %s", c.Kind, c.Name, c.Detail, c.Pos)
}

// build merges b onto a and returns assembled (unformatted) merged source plus
// any conflicts detected, and any collisions, with which the source does not
// compile. The result must be run through the formatter.
func build(a, b *protoast.File, opts Options) (string, []Conflict, []string) {
	m := &merger{a: a, b: b, opts: opts}
	return m.file(), m.conflicts, m.collisions
}

type merger struct {
	a, b      *protoast.File
	opts      Options
	conflicts []Conflict
	// collisions are the names and numbers two elements of the merged file both
	// claim. Unlike a conflict, which one side wins, they fail every merge.
	collisions []string
	// declared is what declaredTypes answers, once it has been asked.
	declared map[string]bool
}

func (m *merger) conflict(kind, name, detail string, f *protoast.File, n ast.Node) {
	m.conflicts = append(m.conflicts, Conflict{
		Kind:   kind,
		Name:   name,
		Detail: detail,
		Pos:    position(f, n),
	})
}

// position is where n starts, as file:line:col.
func position(f *protoast.File, n ast.Node) string {
	p := f.Node.NodeInfo(n).Start()
	return fmt.Sprintf("%s:%d:%d", p.Filename, p.Line, p.Col)
}

// file assembles the whole merged file.
func (m *merger) file() string {
	var head strings.Builder
	if f, n := firstNode(m, editionNode); n != nil {
		head.WriteString(f.LeadingAndText(n))
		head.WriteString("\n")
	}
	if m.b.Node.Edition != nil || m.b.Node.Syntax != nil {
		m.checkEdition()
	}
	if f, n := firstNode(m, packageNode); n != nil {
		head.WriteString(f.LeadingAndText(n))
		head.WriteString("\n")
	}
	for _, imp := range unionImports(m.a, m.b) {
		head.WriteString(imp)
		head.WriteString("\n")
	}
	for _, opt := range m.unionOptions() {
		head.WriteString(opt)
		head.WriteString("\n")
	}

	blocks := m.topLevel()

	var sb strings.Builder
	sb.WriteString(head.String())
	if head.Len() > 0 && len(blocks) > 0 {
		sb.WriteString("\n")
	}
	sb.WriteString(strings.Join(blocks, "\n\n"))
	sb.WriteString("\n")
	return sb.String()
}

// regEntry is a merged top-level message/enum with the names its fields
// reference (used to pull referenced messages in right after their referrer).
type regEntry struct {
	text string
	refs []string
}

// topLevel merges and orders the top-level declarations. Services are emitted
// first (base order, then overlay-only). Messages and enums are then ordered:
//   - for each rpc, its request and response are emitted consecutively (unless
//     one was already emitted), each followed by the messages its fields
//     reference, transitively; then
//   - any remaining base messages/enums in source order, each followed by what
//     it references; then
//   - any remaining overlay-only messages/enums, likewise.
//
// Extend blocks are appended last: the base's, then the overlay's that the base
// does not have already. A block is had already when it says the same thing
// whole; two blocks that share only some of their fields are both kept.
func (m *merger) topLevel() []string {
	b_msg := map[string]*ast.MessageNode{}
	b_enum := map[string]*ast.EnumNode{}
	b_svc := map[string]*ast.ServiceNode{}
	for _, d := range m.b.Node.Decls {
		switch n := d.(type) {
		case *ast.MessageNode:
			b_msg[name(n.Name)] = n
		case *ast.EnumNode:
			b_enum[name(n.Name)] = n
		case *ast.ServiceNode:
			b_svc[name(n.Name)] = n
		}
	}

	reg := map[string]*regEntry{}
	var a_order, b_order []string
	addEntry := func(nm, text string, refs []string, fromB bool) {
		if nm == "" || reg[nm] != nil {
			return
		}
		reg[nm] = &regEntry{text: text, refs: refs}
		if fromB {
			b_order = append(b_order, nm)
		} else {
			a_order = append(a_order, nm)
		}
	}

	a_types := map[string]ast.Node{}
	checkKind := func(nm, kind string, n ast.Node) {
		// Only the kind can differ here: one of the same kind was merged.
		if an, ok := a_types[nm]; ok {
			m.conflict("declaration-kind", nm, fmt.Sprintf("the overlay's %s at %s is left out", kind, position(m.b, n)), m.a, an)
		}
	}

	consumed := map[ast.Node]bool{}
	var svc_blocks, extend_blocks []string
	a_extends := map[string]bool{}
	var rpc_pairs [][2]string

	for _, d := range m.a.Node.Decls {
		switch n := d.(type) {
		case *ast.MessageNode:
			nm := name(n.Name)
			a_types[nm] = n
			if bn, ok := b_msg[nm]; ok {
				consumed[bn] = true
				refs := append(referencedNames(m.a, n), referencedNames(m.b, bn)...)
				addEntry(nm, m.message(nm, n, bn), refs, false)
			} else {
				addEntry(nm, m.a.LeadingAndText(n), referencedNames(m.a, n), false)
			}
		case *ast.EnumNode:
			nm := name(n.Name)
			a_types[nm] = n
			if bn, ok := b_enum[nm]; ok {
				consumed[bn] = true
				addEntry(nm, m.enum(nm, n, bn), nil, false)
			} else {
				addEntry(nm, m.a.LeadingAndText(n), nil, false)
			}
		case *ast.ServiceNode:
			if bn, ok := b_svc[name(n.Name)]; ok {
				consumed[bn] = true
				svc_blocks = append(svc_blocks, m.service(n, bn))
				rpc_pairs = append(rpc_pairs, m.rpcPairs(n, bn)...)
			} else {
				svc_blocks = append(svc_blocks, m.a.LeadingAndText(n))
				rpc_pairs = append(rpc_pairs, m.rpcPairs(n, nil)...)
			}
		case *ast.ExtendNode:
			a_extends[tokens(m.a, n)] = true
			extend_blocks = append(extend_blocks, m.a.LeadingAndText(n))
		}
	}
	for _, d := range m.b.Node.Decls {
		if consumed[d] {
			continue
		}
		switch n := d.(type) {
		case *ast.MessageNode:
			checkKind(name(n.Name), "message", n)
			addEntry(name(n.Name), m.b.LeadingAndText(n), referencedNames(m.b, n), true)
		case *ast.EnumNode:
			checkKind(name(n.Name), "enum", n)
			addEntry(name(n.Name), m.b.LeadingAndText(n), nil, true)
		case *ast.ServiceNode:
			svc_blocks = append(svc_blocks, m.b.LeadingAndText(n))
			rpc_pairs = append(rpc_pairs, m.rpcPairs(nil, n)...)
		case *ast.ExtendNode:
			if a_extends[tokens(m.b, n)] {
				continue
			}
			extend_blocks = append(extend_blocks, m.b.LeadingAndText(n))
		}
	}

	emitted := map[string]bool{}
	var order []string
	var emitMsg func(nm string)
	emitMsg = func(nm string) {
		e := reg[nm]
		if e == nil || emitted[nm] {
			return
		}
		emitted[nm] = true
		order = append(order, nm)
		for _, ref := range e.refs {
			emitMsg(ref)
		}
	}
	for _, p := range rpc_pairs {
		req, res := p[0], p[1]
		req_new := reg[req] != nil && !emitted[req]
		if req_new {
			emitted[req] = true
			order = append(order, req)
		}
		// Asked only once the request is out: a message that is both sides of
		// the rpc is one declaration, and is written once.
		res_new := reg[res] != nil && !emitted[res]
		if res_new {
			emitted[res] = true
			order = append(order, res)
		}
		if req_new {
			for _, ref := range reg[req].refs {
				emitMsg(ref)
			}
		}
		if res_new {
			for _, ref := range reg[res].refs {
				emitMsg(ref)
			}
		}
	}
	for _, nm := range a_order {
		emitMsg(nm)
	}
	for _, nm := range b_order {
		emitMsg(nm)
	}

	blocks := svc_blocks
	for _, nm := range order {
		blocks = append(blocks, reg[nm].text)
	}
	return append(blocks, extend_blocks...)
}

// referencedNames returns the type names referenced by msg's fields (including
// fields inside oneofs, map value types, and nested messages), in first-seen
// order. Scalar type names are included but harmlessly ignored by the caller,
// which only follows names that resolve to a top-level message/enum.
func referencedNames(f *protoast.File, msg *ast.MessageNode) []string {
	var out []string
	seen := map[string]bool{}
	add := func(t string) {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	var walk func(decls []ast.MessageElement)
	walk = func(decls []ast.MessageElement) {
		for _, el := range decls {
			switch n := el.(type) {
			case *ast.FieldNode:
				if n.FldType != nil {
					add(f.Text(n.FldType))
				}
			case *ast.MapFieldNode:
				if n.MapType != nil && n.MapType.ValueType != nil {
					add(f.Text(n.MapType.ValueType))
				}
			case *ast.OneofNode:
				for _, oe := range n.Decls {
					if fld, ok := oe.(*ast.FieldNode); ok && fld.FldType != nil {
						add(f.Text(fld.FldType))
					}
				}
			case *ast.MessageNode:
				walk(n.Decls)
			}
		}
	}
	walk(msg.Decls)
	return out
}

// rpcPairs returns the (request, response) message-name pairs of the merged
// service in emission order: base rpcs (with overlay overrides resolved, incl.
// `_`), then overlay-only rpcs. Either service node may be nil.
func (m *merger) rpcPairs(a_svc, b_svc *ast.ServiceNode) [][2]string {
	b_rpc := map[string]*ast.RPCNode{}
	if b_svc != nil {
		for _, el := range b_svc.Decls {
			if r, ok := el.(*ast.RPCNode); ok {
				b_rpc[name(r.Name)] = r
			}
		}
	}
	done := map[string]bool{}
	var pairs [][2]string
	if a_svc != nil {
		for _, el := range a_svc.Decls {
			r, ok := el.(*ast.RPCNode)
			if !ok {
				continue
			}
			if br, ok := b_rpc[name(r.Name)]; ok {
				done[name(r.Name)] = true
				pairs = append(pairs, [2]string{m.rpcTypeName(r.Input, br.Input), m.rpcTypeName(r.Output, br.Output)})
			} else {
				pairs = append(pairs, [2]string{m.aTypeName(r.Input), m.aTypeName(r.Output)})
			}
		}
	}
	if b_svc != nil {
		for _, el := range b_svc.Decls {
			r, ok := el.(*ast.RPCNode)
			if !ok || done[name(r.Name)] {
				continue
			}
			pairs = append(pairs, [2]string{m.bTypeName(r.Input), m.bTypeName(r.Output)})
		}
	}
	return pairs
}

func (m *merger) aTypeName(t *ast.RPCTypeNode) string {
	if t != nil && t.MessageType != nil {
		return strings.TrimSpace(m.a.Text(t.MessageType))
	}
	return ""
}

func (m *merger) bTypeName(t *ast.RPCTypeNode) string {
	if t != nil && t.MessageType != nil {
		return strings.TrimSpace(m.b.Text(t.MessageType))
	}
	return ""
}

// rpcTypeName resolves the effective request/response name when base rpc type
// a_type is overridden by overlay b_type: `_` keeps the base, else the overlay.
func (m *merger) rpcTypeName(a_type, b_type *ast.RPCTypeNode) string {
	if b_type != nil && b_type.MessageType != nil {
		if t := strings.TrimSpace(m.b.Text(b_type.MessageType)); t != "_" {
			return t
		}
	}
	return m.aTypeName(a_type)
}

// message merges B's message body onto A's. path is the message's name with
// those of the messages it is nested in.
func (m *merger) message(path string, a, b *ast.MessageNode) string {
	b_field_num, b_field_name := map[uint64]ast.Node{}, map[string]ast.Node{}
	b_oneof := map[string]*ast.OneofNode{}
	b_msg := map[string]*ast.MessageNode{}
	b_enum := map[string]*ast.EnumNode{}
	for _, el := range b.Decls {
		switch n := el.(type) {
		case *ast.FieldNode:
			indexField(b_field_num, b_field_name, n.Tag, n.Name, n)
		case *ast.MapFieldNode:
			indexField(b_field_num, b_field_name, n.Tag, n.Name, n)
		case *ast.OneofNode:
			b_oneof[name(n.Name)] = n
		case *ast.MessageNode:
			b_msg[name(n.Name)] = n
		case *ast.EnumNode:
			b_enum[name(n.Name)] = n
		}
	}

	consumed := map[ast.Node]bool{}
	var body strings.Builder
	emit := func(s string) { body.WriteString("\n"); body.WriteString(s) }
	b_opts := optionsOf(m.b, b.Decls)
	fields := m.claims(path, "field")

	for _, el := range a.Decls {
		if s, ok := m.overlayOption(name(a.Name), el, b_opts, consumed); ok {
			emit(s)
			continue
		}
		switch n := el.(type) {
		case *ast.FieldNode:
			if bel, ok := matchField(b_field_num, b_field_name, consumed, n.Tag, n.Name); ok {
				consumed[bel] = true
				m.checkField(path, n, bel)
				fields.element(m.b, bel, name(n.Name))
				emit(m.overrideField(name(n.Name), bel))
			} else {
				fields.element(m.a, n, "")
				emit(m.a.LeadingAndText(n))
			}
		case *ast.MapFieldNode:
			if bel, ok := matchField(b_field_num, b_field_name, consumed, n.Tag, n.Name); ok {
				consumed[bel] = true
				m.checkField(path, n, bel)
				fields.element(m.b, bel, name(n.Name))
				emit(m.overrideField(name(n.Name), bel))
			} else {
				fields.element(m.a, n, "")
				emit(m.a.LeadingAndText(n))
			}
		case *ast.OneofNode:
			if bn, ok := b_oneof[name(n.Name)]; ok {
				consumed[bn] = true
				emit(m.oneof(n, bn, fields))
			} else {
				fields.element(m.a, n, "")
				emit(m.a.LeadingAndText(n))
			}
		case *ast.MessageNode:
			if bn, ok := b_msg[name(n.Name)]; ok {
				consumed[bn] = true
				emit(m.message(path+"."+name(n.Name), n, bn))
			} else {
				emit(m.a.LeadingAndText(n))
			}
		case *ast.EnumNode:
			if bn, ok := b_enum[name(n.Name)]; ok {
				consumed[bn] = true
				emit(m.enum(path+"."+name(n.Name), n, bn))
			} else {
				emit(m.a.LeadingAndText(n))
			}
		default:
			// reserved, options, extension ranges, groups, empty: keep A's.
			fields.element(m.a, el, "")
			emit(m.a.LeadingAndText(el))
		}
	}
	a_opts := optionKeysOf(m.a, a.Decls)
	for _, el := range b.Decls {
		if consumed[el] {
			continue
		}
		switch e := el.(type) {
		case *ast.OptionNode:
			if !a_opts[optionKey(m.b, e)] {
				emit(m.b.LeadingAndText(e))
			}
		case *ast.FieldNode, *ast.MapFieldNode, *ast.OneofNode, *ast.MessageNode, *ast.EnumNode:
			fields.element(m.b, el, "")
			emit(m.b.LeadingAndText(el))
		default:
			m.checkDropped(path, a, nodesOf(a.Decls), el)
		}
	}

	return m.a.Leading(a) + m.a.Between(a, a.OpenBrace) + body.String() + "\n}"
}

// oneof merges B's oneof entries onto A's matching oneof. A oneof's members are
// fields of its message, so they are claimed in the message's fields.
func (m *merger) oneof(a, b *ast.OneofNode, fields *claims) string {
	b_field_num, b_field_name := map[uint64]ast.Node{}, map[string]ast.Node{}
	for _, el := range b.Decls {
		if f, ok := el.(*ast.FieldNode); ok {
			indexField(b_field_num, b_field_name, f.Tag, f.Name, f)
		}
	}

	consumed := map[ast.Node]bool{}
	var body strings.Builder
	emit := func(s string) { body.WriteString("\n"); body.WriteString(s) }
	b_opts := optionsOf(m.b, b.Decls)

	for _, el := range a.Decls {
		if s, ok := m.overlayOption(name(a.Name), el, b_opts, consumed); ok {
			emit(s)
			continue
		}
		if f, ok := el.(*ast.FieldNode); ok {
			if bel, ok := matchField(b_field_num, b_field_name, consumed, f.Tag, f.Name); ok {
				consumed[bel] = true
				m.checkField(fields.path, f, bel)
				fields.element(m.b, bel, name(f.Name))
				emit(m.overrideField(name(f.Name), bel))
				continue
			}
		}
		fields.element(m.a, el, "")
		emit(m.a.LeadingAndText(el))
	}
	a_opts := optionKeysOf(m.a, a.Decls)
	for _, el := range b.Decls {
		if consumed[el] {
			continue
		}
		switch e := el.(type) {
		case *ast.OptionNode:
			if !a_opts[optionKey(m.b, e)] {
				emit(m.b.LeadingAndText(e))
			}
		case *ast.FieldNode:
			fields.element(m.b, el, "")
			emit(m.b.LeadingAndText(el))
		default:
			m.checkDropped(fields.path+"."+name(a.Name), a, nodesOf(a.Decls), el)
		}
	}

	return m.a.Leading(a) + m.a.Between(a, a.OpenBrace) + body.String() + "\n}"
}

// enum merges B's enum values onto A's, matching by name. path is as message's.
func (m *merger) enum(path string, a, b *ast.EnumNode) string {
	b_val := map[string]*ast.EnumValueNode{}
	for _, el := range b.Decls {
		if v, ok := el.(*ast.EnumValueNode); ok {
			b_val[name(v.Name)] = v
		}
	}

	consumed := map[ast.Node]bool{}
	var body strings.Builder
	emit := func(s string) { body.WriteString("\n"); body.WriteString(s) }
	b_opts := optionsOf(m.b, b.Decls)
	values := m.claims(path, "enum value")
	values.aliased = m.allowsAlias(a, b)

	for _, el := range a.Decls {
		if s, ok := m.overlayOption(name(a.Name), el, b_opts, consumed); ok {
			emit(s)
			continue
		}
		if v, ok := el.(*ast.EnumValueNode); ok {
			if bv, ok := b_val[name(v.Name)]; ok {
				consumed[bv] = true
				values.element(m.b, bv, "")
				emit(m.b.LeadingAndText(bv))
				continue
			}
		}
		values.element(m.a, el, "")
		emit(m.a.LeadingAndText(el))
	}
	a_opts := optionKeysOf(m.a, a.Decls)
	for _, el := range b.Decls {
		if consumed[el] {
			continue
		}
		switch e := el.(type) {
		case *ast.OptionNode:
			if !a_opts[optionKey(m.b, e)] {
				emit(m.b.LeadingAndText(e))
			}
		case *ast.EnumValueNode:
			values.element(m.b, el, "")
			emit(m.b.LeadingAndText(el))
		default:
			m.checkDropped(path, a, nodesOf(a.Decls), el)
		}
	}

	return m.a.Leading(a) + m.a.Between(a, a.OpenBrace) + body.String() + "\n}"
}

// service merges B's rpcs onto A's, matching by name.
func (m *merger) service(a, b *ast.ServiceNode) string {
	b_rpc := map[string]*ast.RPCNode{}
	for _, el := range b.Decls {
		if r, ok := el.(*ast.RPCNode); ok {
			b_rpc[name(r.Name)] = r
		}
	}

	consumed := map[ast.Node]bool{}
	var body strings.Builder
	emit := func(s string) { body.WriteString("\n"); body.WriteString(s) }
	b_opts := optionsOf(m.b, b.Decls)

	for _, el := range a.Decls {
		if s, ok := m.overlayOption(name(a.Name), el, b_opts, consumed); ok {
			emit(s)
			continue
		}
		if r, ok := el.(*ast.RPCNode); ok {
			if br, ok := b_rpc[name(r.Name)]; ok {
				consumed[br] = true
				m.checkRPC(name(a.Name), r, br)
				emit(m.mergeRPC(r, br))
				continue
			}
		}
		emit(m.a.LeadingAndText(el))
	}
	a_opts := optionKeysOf(m.a, a.Decls)
	for _, el := range b.Decls {
		if consumed[el] {
			continue
		}
		switch e := el.(type) {
		case *ast.OptionNode:
			if !a_opts[optionKey(m.b, e)] {
				emit(m.b.LeadingAndText(e))
			}
		case *ast.RPCNode:
			emit(m.b.LeadingAndText(el))
		}
	}

	return m.a.Leading(a) + m.a.Between(a, a.OpenBrace) + body.String() + "\n}"
}

// --- collisions (always refused) ---

// claims holds who took each name and number of one merged message or enum.
//
// It is filled as the elements are written, not read back from the merged
// text, so that a collision can say where in the two inputs the claimants are;
// the merged file is one nobody has.
type claims struct {
	m         *merger
	path      string // of the message or enum
	kind      string // what is claimed for: "field" or "enum value"
	aliased   bool   // two names may share a number
	by_name   map[string]claimant
	by_number map[string]claimant
}

type claimant struct {
	name string
	pos  string
}

func (c claimant) String() string { return fmt.Sprintf("%q (%s)", c.name, c.pos) }

func (m *merger) claims(path, kind string) *claims {
	return &claims{m: m, path: path, kind: kind, by_name: map[string]claimant{}, by_number: map[string]claimant{}}
}

// element claims what an element of the merged message or enum takes, and
// nothing for one that is neither a field nor a value. base_name is the name of
// the base field it overrides, or "" for none; see overrideField.
func (c *claims) element(f *protoast.File, el ast.Node, base_name string) {
	switch n := el.(type) {
	case *ast.FieldNode:
		c.claim(f, n, overriddenName(base_name, n.Name), tagText(n.Tag))
	case *ast.MapFieldNode:
		c.claim(f, n, overriddenName(base_name, n.Name), tagText(n.Tag))
	case *ast.GroupNode:
		// The field a group declares is named by the group's name in lower case.
		c.claim(f, n, strings.ToLower(name(n.Name)), tagText(n.Tag))
	case *ast.OneofNode:
		for _, member := range n.Decls {
			c.element(f, member, "")
		}
	case *ast.EnumValueNode:
		number := ""
		if n.Number != nil {
			// Formatted from the value: `1` and `0x1` are one number.
			number = fmt.Sprint(n.Number.Value())
		}
		c.claim(f, n, name(n.Name), number)
	}
}

func (c *claims) claim(f *protoast.File, n ast.Node, nm, number string) {
	me := claimant{name: nm, pos: position(f, n)}
	by_name, name_taken := c.by_name[nm]
	by_number, number_taken := c.by_number[number]
	if name_taken {
		c.m.collisions = append(c.m.collisions, fmt.Sprintf("%s: %s name %q is declared at both %s and %s; keep one of them, or rename one", c.path, c.kind, nm, by_name.pos, me.pos))
	} else {
		c.by_name[nm] = me
	}
	if number == "" {
		return
	}
	if !number_taken {
		c.by_number[number] = me
		return
	}
	if c.aliased || name_taken && by_number == by_name {
		// Allowed, or the same two said once already.
		return
	}
	c.m.collisions = append(c.m.collisions, fmt.Sprintf("%s: %s number %s is taken by both %s and %s; give one of them another number", c.path, c.kind, number, by_number, me))
}

// allowsAlias reports whether the enum merged of a and b sets `allow_alias`.
// The base's word is the one kept where both have one; see mergeOption.
func (m *merger) allowsAlias(a, b *ast.EnumNode) bool {
	o, f := optionsOf(m.a, a.Decls)["allow_alias"], m.a
	if o == nil {
		o, f = optionsOf(m.b, b.Decls)["allow_alias"], m.b
	}
	return o != nil && f.Text(o.Val) == "true"
}

// --- conflict checks (only recorded; enforced by the public API in strict mode) ---

// checkField reports a field, or a map field, that the overlay's bn overrides
// with another name, number or type. A map against a plain field is another type
// like any other. path is the message's; see message.
func (m *merger) checkField(path string, an, bn ast.Node) {
	a, a_ok := fieldOf(m.a, an)
	b, b_ok := fieldOf(m.b, bn)
	if !a_ok || !b_ok {
		return
	}
	if b.name == "_" {
		// Overlay explicitly keeps the base name; not a conflict.
		return
	}
	switch {
	case a.number == b.number && a.name != b.name:
		m.conflict("field-renamed", a.name, fmt.Sprintf("number %d renamed %q -> %q", a.number, a.name, b.name), m.a, an)
	case a.number != b.number && a.name == b.name:
		m.conflict("field-renumbered", a.name, fmt.Sprintf("%q renumbered %d -> %d", a.name, a.number, b.number), m.a, an)
	case a.number == b.number && a.name == b.name:
		if a.typ.key != b.typ.key || !m.sameType(path, a.typ.value, b.typ.value) {
			m.conflict("field-retyped", a.name, fmt.Sprintf("type %s -> %s", a.typ, b.typ), m.a, an)
		}
	}
}

// field is what checkField compares of a plain field or a map field.
type field struct {
	name   string
	number uint64
	typ    fieldType
}

// fieldType is a field's type; key is "" for one that is not a map.
type fieldType struct {
	key   string
	value string
}

func (t fieldType) String() string {
	if t.key == "" {
		return t.value
	}
	return "map<" + t.key + ", " + t.value + ">"
}

func fieldOf(f *protoast.File, n ast.Node) (field, bool) {
	switch n := n.(type) {
	case *ast.FieldNode:
		return field{name(n.Name), tagVal(n.Tag), fieldType{value: f.Text(n.FldType)}}, true
	case *ast.MapFieldNode:
		return field{name(n.Name), tagVal(n.Tag), fieldType{f.Text(n.MapType.KeyType), f.Text(n.MapType.ValueType)}}, true
	}
	return field{}, false
}

// checkRPC reports an rpc of service svc whose request, response or `stream`
// the overlay changes. One that says `_` on either side is written to change
// the other, as a field named `_` is, and is not reported.
func (m *merger) checkRPC(svc string, a, b *ast.RPCNode) {
	if m.bTypeName(b.Input) == "_" || m.bTypeName(b.Output) == "_" {
		return
	}
	for _, side := range []struct {
		what string
		a, b *ast.RPCTypeNode
	}{{"request", a.Input, b.Input}, {"response", a.Output, b.Output}} {
		if side.a == nil || side.b == nil {
			continue
		}
		at, bt := m.aTypeName(side.a), m.bTypeName(side.b)
		if m.sameType("", at, bt) && (side.a.Stream != nil) == (side.b.Stream != nil) {
			continue
		}
		m.conflict("rpc-signature", svc+"."+name(a.Name), fmt.Sprintf("%s %s -> %s", side.what, m.a.Text(side.a), m.b.Text(side.b)), m.a, a)
	}
}

// maxTag is the largest number a field can have.
const maxTag = 1<<29 - 1

// checkDropped reports el, which the overlay puts in base element a and which
// is left out of the output, unless a's own declarations say as much already.
func (m *merger) checkDropped(path string, a ast.Node, a_decls []ast.Node, el ast.Node) {
	// What `max` stands for in a range.
	top := int32(maxTag)
	if _, ok := a.(*ast.EnumNode); ok {
		top = math.MaxInt32
	}

	var what string
	switch n := el.(type) {
	case *ast.ReservedNode:
		if reservedHeld(a_decls, n, top) {
			return
		}
		what = oneLine(m.b.Text(n))
	case *ast.ExtensionRangeNode:
		if n.Options == nil && extensionsHeld(a_decls, n, top) {
			return
		}
		what = oneLine(m.b.Text(n))
	case *ast.GroupNode:
		what = fmt.Sprintf("group %s = %d", name(n.Name), tagVal(n.Tag))
	case *ast.ExtendNode:
		what = "extend " + string(n.Extendee.AsIdentifier())
	default:
		return
	}
	for _, d := range a_decls {
		if tokens(m.a, d) == tokens(m.b, el) {
			return
		}
	}
	m.conflict("dropped", path, fmt.Sprintf("the overlay's `%s` at %s is left out", what, position(m.b, el)), m.a, a)
}

// oneLine is a statement's text on one line, without its `;`.
func oneLine(text string) string {
	return strings.Join(strings.Fields(strings.TrimSuffix(text, ";")), " ")
}

// reservedHeld reports whether every name and number n reserves is reserved in
// decls already, by however many statements.
func reservedHeld(decls []ast.Node, n *ast.ReservedNode, top int32) bool {
	var ranges []*ast.RangeNode
	names := map[string]bool{}
	for _, d := range decls {
		if r, ok := d.(*ast.ReservedNode); ok {
			ranges = append(ranges, r.Ranges...)
			for _, nm := range reservedNames(r) {
				names[nm] = true
			}
		}
	}
	for _, nm := range reservedNames(n) {
		if !names[nm] {
			return false
		}
	}
	return rangesHeld(ranges, n.Ranges, top)
}

// reservedNames are the names n reserves, which editions write as identifiers
// and the syntaxes before them as strings.
func reservedNames(n *ast.ReservedNode) []string {
	var out []string
	for _, s := range n.Names {
		out = append(out, s.AsString())
	}
	for _, id := range n.Identifiers {
		out = append(out, id.Val)
	}
	return out
}

func extensionsHeld(decls []ast.Node, n *ast.ExtensionRangeNode, top int32) bool {
	var ranges []*ast.RangeNode
	for _, d := range decls {
		if r, ok := d.(*ast.ExtensionRangeNode); ok {
			ranges = append(ranges, r.Ranges...)
		}
	}
	return rangesHeld(ranges, n.Ranges, top)
}

// rangesHeld reports whether every number in want is in one of have.
func rangesHeld(have, want []*ast.RangeNode, top int32) bool {
	bounds := func(r *ast.RangeNode) (lo, hi int64, ok bool) {
		l, l_ok := r.StartValueAsInt32(math.MinInt32, top)
		h, h_ok := r.EndValueAsInt32(math.MinInt32, top)
		return int64(l), int64(h), l_ok && h_ok
	}
	for _, w := range want {
		lo, hi, ok := bounds(w)
		if !ok {
			return false
		}
		for lo <= hi {
			next := lo
			for _, h := range have {
				if h_lo, h_hi, ok := bounds(h); ok && h_lo <= lo && lo <= h_hi {
					next = max(next, h_hi+1)
				}
			}
			if next == lo {
				return false
			}
			lo = next
		}
	}
	return true
}

// overrideField renders the overlay element bn that replaces a base field named
// a_name. If the overlay used `_` for the field name, the base name is kept and
// only the rest of the overlay definition (type, number, options) is applied.
func (m *merger) overrideField(a_name string, bn ast.Node) string {
	var nm *ast.IdentNode
	switch n := bn.(type) {
	case *ast.FieldNode:
		nm = n.Name
	case *ast.MapFieldNode:
		nm = n.Name
	}
	if nm == nil || overriddenName(a_name, nm) == nm.Val {
		return m.b.LeadingAndText(bn)
	}
	s := m.b.Leading(bn) + m.b.TextReplacing(bn, nm, a_name)
	if t := m.b.Trailing(bn); t != "" {
		s += " " + t
	}
	return s
}

// overriddenName is the name an overlay's field nm goes by when it overrides
// the base's field a_name, or overrides none ("").
func overriddenName(a_name string, nm *ast.IdentNode) string {
	if a_name != "" && name(nm) == "_" {
		return a_name
	}
	return name(nm)
}

// mergeRPC renders the overlay rpc b overriding the base rpc a (same name). A
// `_` request/response message name in the overlay keeps the base type; any
// other name uses the overlay's type. The overlay's method body (or bare `;`)
// is used.
func (m *merger) mergeRPC(a, b *ast.RPCNode) string {
	in := m.rpcSide(a.Input, b.Input)
	out := m.rpcSide(a.Output, b.Output)
	tail := ";"
	if b.OpenBrace != nil && b.CloseBrace != nil {
		tail = " " + m.b.Between(b.OpenBrace, b.CloseBrace)
	}
	return m.b.Leading(b) + "rpc " + name(b.Name) + " " + in + " returns " + out + tail
}

// rpcSide returns the source text of the chosen request/response type node: the
// base side when the overlay used `_`, otherwise the overlay side. `_` stands
// for the base's message and keeps its `stream`; an overlay that writes
// `(stream _)` asks for one, and gets it where the base has none.
func (m *merger) rpcSide(a_type, b_type *ast.RPCTypeNode) string {
	if b_type != nil && b_type.MessageType != nil && m.b.Text(b_type.MessageType) == "_" {
		if a_type != nil {
			if b_type.Stream != nil && a_type.Stream == nil {
				return m.a.TextReplacing(a_type, a_type.MessageType, "stream "+m.a.Text(a_type.MessageType))
			}
			return m.a.Text(a_type)
		}
	}
	if b_type != nil {
		return m.b.Text(b_type)
	}
	if a_type != nil {
		return m.a.Text(a_type)
	}
	return "()"
}

func (m *merger) checkEdition() {
	as, bs := syntaxValue(m.a), syntaxValue(m.b)
	if as != "" && bs != "" && as != bs {
		m.conflict("edition", "<file>", fmt.Sprintf("%q vs %q", syntaxText(m.a), syntaxText(m.b)), m.a, editionNode(m.a))
	}
}

// sameType reports whether type references a and b, both written in the message
// at path ("" for the top of the file), may name one type.
//
// The inputs are parsed and not linked, so an imported name cannot be looked up
// and `Foo` may be of the file's package or of one it is in. A name that either
// file declares is known, and is found as a compiler finds it, from the inside
// out. For any other, two that some reading makes the same are taken to be:
// `Foo` and `.pkg.Foo` in package pkg are far likelier two spellings of one
// type than two types.
func (m *merger) sameType(path, a, b string) bool {
	if a == b {
		return true
	}
	bs := map[string]bool{}
	for _, r := range m.readings(path, b) {
		bs[r] = true
	}
	for _, r := range m.readings(path, a) {
		if bs[r] {
			return true
		}
	}
	return false
}

// readings are the full names type reference ref may stand for; see sameType.
func (m *merger) readings(path, ref string) []string {
	if full, ok := strings.CutPrefix(ref, "."); ok {
		return []string{full}
	}
	if scalars[ref] {
		// Not a name at all: `.string` is a message and `string` is not.
		return []string{"scalar " + ref}
	}

	pkg := m.packageName()
	head, _, _ := strings.Cut(ref, ".")
	for scope := joinName(pkg, path); ; scope = parentName(scope) {
		if m.declaredTypes()[joinName(scope, head)] {
			return []string{joinName(scope, ref)}
		}
		if scope == "" {
			break
		}
	}

	// Imported, so in no message of this file.
	var out []string
	for scope := pkg; ; scope = parentName(scope) {
		out = append(out, joinName(scope, ref))
		if scope == "" {
			return out
		}
	}
}

// declaredTypes are the full names of the messages, groups and enums either
// file declares.
func (m *merger) declaredTypes() map[string]bool {
	if m.declared != nil {
		return m.declared
	}
	m.declared = map[string]bool{}
	var walk func(scope string, n ast.Node)
	walk = func(scope string, n ast.Node) {
		switch n := n.(type) {
		case *ast.EnumNode:
			m.declared[joinName(scope, name(n.Name))] = true
		case *ast.OneofNode:
			for _, el := range n.Decls {
				walk(scope, el)
			}
		case *ast.GroupNode:
			full := joinName(scope, name(n.Name))
			m.declared[full] = true
			for _, el := range n.Decls {
				walk(full, el)
			}
		case *ast.MessageNode:
			full := joinName(scope, name(n.Name))
			m.declared[full] = true
			for _, el := range n.Decls {
				walk(full, el)
			}
		}
	}
	for _, f := range []*protoast.File{m.a, m.b} {
		for _, d := range f.Node.Decls {
			walk(m.packageName(), d)
		}
	}
	return m.declared
}

// packageName is the package of the merged file.
func (m *merger) packageName() string {
	for _, f := range []*protoast.File{m.a, m.b} {
		for _, d := range f.Node.Decls {
			if p, ok := d.(*ast.PackageNode); ok {
				return string(p.Name.AsIdentifier())
			}
		}
	}
	return ""
}

var scalars = map[string]bool{
	"double": true, "float": true, "bool": true, "string": true, "bytes": true,
	"int32": true, "int64": true, "uint32": true, "uint64": true, "sint32": true, "sint64": true,
	"fixed32": true, "fixed64": true, "sfixed32": true, "sfixed64": true,
}

// joinName is nm in scope, either of which may be "".
func joinName(scope, nm string) string {
	if scope == "" || nm == "" {
		return scope + nm
	}
	return scope + "." + nm
}

// parentName is the scope nm is in, "" for the outermost.
func parentName(nm string) string {
	return nm[:max(strings.LastIndexByte(nm, '.'), 0)]
}

// --- small helpers ---

func name(n *ast.IdentNode) string {
	if n == nil {
		return ""
	}
	return n.Val
}

func tagVal(t *ast.UintLiteralNode) uint64 {
	if t == nil {
		return 0
	}
	return t.Val
}

func tagText(t *ast.UintLiteralNode) string {
	if t == nil {
		return ""
	}
	return fmt.Sprint(t.Val)
}

func indexField(by_num map[uint64]ast.Node, by_name map[string]ast.Node, tag *ast.UintLiteralNode, nm *ast.IdentNode, node ast.Node) {
	if tag != nil {
		by_num[tag.Val] = node
	}
	if nm != nil && nm.Val != "" {
		by_name[nm.Val] = node
	}
}

// matchField finds the B element that overrides the A field identified by tag
// and name, preferring a number match over a name match. Already-consumed B
// elements are skipped so that a single B field is never adopted by more than
// one A field (which would otherwise duplicate it in the output).
func matchField(by_num map[uint64]ast.Node, by_name map[string]ast.Node, consumed map[ast.Node]bool, tag *ast.UintLiteralNode, nm *ast.IdentNode) (ast.Node, bool) {
	if tag != nil {
		if n, ok := by_num[tag.Val]; ok && !consumed[n] {
			return n, true
		}
	}
	if nm != nil {
		if n, ok := by_name[nm.Val]; ok && !consumed[n] {
			return n, true
		}
	}
	return nil, false
}

// firstNode is the node of finds in the base, or in the overlay when the base
// has none, with the file it is in; nil when neither has one.
func firstNode(m *merger, of func(*protoast.File) ast.Node) (*protoast.File, ast.Node) {
	for _, f := range []*protoast.File{m.a, m.b} {
		if n := of(f); n != nil {
			return f, n
		}
	}
	return nil, nil
}

func syntaxText(f *protoast.File) string {
	if n := editionNode(f); n != nil {
		return f.Text(n)
	}
	return ""
}

// syntaxValue is what syntaxText says, however it is spaced or quoted.
func syntaxValue(f *protoast.File) string {
	if f.Node.Edition != nil {
		return "edition " + f.Node.Edition.Edition.AsString()
	}
	if f.Node.Syntax != nil {
		return "syntax " + f.Node.Syntax.Syntax.AsString()
	}
	return ""
}

// editionNode is f's edition or syntax statement, or nil.
func editionNode(f *protoast.File) ast.Node {
	if f.Node.Edition != nil {
		return f.Node.Edition
	}
	if f.Node.Syntax != nil {
		return f.Node.Syntax
	}
	return nil
}

// packageNode is f's package statement, or nil.
func packageNode(f *protoast.File) ast.Node {
	for _, d := range f.Node.Decls {
		if p, ok := d.(*ast.PackageNode); ok {
			return p
		}
	}
	return nil
}

// optionKey identifies an option by its name (e.g. "go_package"), falling back
// to its full text for anonymous/compact forms.
func optionKey(f *protoast.File, o *ast.OptionNode) string {
	if o.Name != nil {
		return f.Text(o.Name)
	}
	return f.Text(o)
}

// optionKeysOf returns the set of option names declared directly in decls.
func optionKeysOf[T ast.Node](f *protoast.File, decls []T) map[string]bool {
	keys := map[string]bool{}
	for _, d := range decls {
		if o, ok := any(d).(*ast.OptionNode); ok {
			keys[optionKey(f, o)] = true
		}
	}
	return keys
}

// optionsOf returns the options declared directly in decls, by name.
func optionsOf[T ast.Node](f *protoast.File, decls []T) map[string]*ast.OptionNode {
	out := map[string]*ast.OptionNode{}
	for _, d := range decls {
		if o, ok := any(d).(*ast.OptionNode); ok {
			out[optionKey(f, o)] = o
		}
	}
	return out
}

// nodesOf is decls as plain nodes.
func nodesOf[T ast.Node](decls []T) []ast.Node {
	out := make([]ast.Node, 0, len(decls))
	for _, d := range decls {
		out = append(out, d)
	}
	return out
}

// overlayOption answers the text of el when it is an option of A's that B
// declares as well, and marks B's consumed; see mergeOption.
func (m *merger) overlayOption(scope string, el ast.Node, b_opts map[string]*ast.OptionNode, consumed map[ast.Node]bool) (string, bool) {
	o, ok := el.(*ast.OptionNode)
	if !ok {
		return "", false
	}
	bo, ok := b_opts[optionKey(m.a, o)]
	if !ok {
		return "", false
	}
	consumed[bo] = true
	return m.mergeOption(scope, o, bo), true
}

// mergeOption answers the text of an option on a message, enum, oneof or
// service that both A and B declare.
//
// When both values are message literals, B's is merged into A's (see
// mergeLiteral): an overlay can then add an index to an option the base
// declares, rather than having its whole option dropped. Any other value keeps
// A's, and one that differs is reported, so that -strict refuses to lose it.
func (m *merger) mergeOption(scope string, a, b *ast.OptionNode) string {
	key := optionKey(m.a, a)
	al, a_ok := a.Val.(*ast.MessageLiteralNode)
	bl, b_ok := b.Val.(*ast.MessageLiteralNode)
	if !a_ok || !b_ok {
		m.checkValue(scope+" option "+key, a.Val, b.Val)
		return m.a.LeadingAndText(a)
	}

	s := m.a.Leading(a) + "option " + key + " = " + m.mergeLiteral(scope+" option "+key, al, bl) + ";"
	if t := m.a.Trailing(a); t != "" {
		s += " " + t
	}
	return s
}

// mergeLiteral merges message literal b into a and answers the text.
//
// Fields are matched by name, in A's order, with B's new ones after. A field
// only one side sets is kept as written. A field both set is
//
//   - a list when either side writes it as `[...]` or more than once: A's
//     entries, then B's that A does not hold already;
//   - merged recursively when both values are message literals;
//   - otherwise A's value, with a differing one reported.
//
// Text alone cannot tell a repeated field from a singular one, so a repeated
// field written as a single `name: {...}` on each side is merged as if it were
// singular. Written as a list it is appended to.
func (m *merger) mergeLiteral(scope string, a, b *ast.MessageLiteralNode) string {
	a_order, a_fields := literalFields(m.a, a)
	b_order, b_fields := literalFields(m.b, b)

	var out []string
	for _, k := range a_order {
		as, bs := a_fields[k], b_fields[k]
		switch {
		case len(bs) == 0:
			for _, el := range as {
				out = append(out, m.a.LeadingAndText(el))
			}

		case isList(as) || isList(bs):
			out = append(out, m.mergeList(k, as, bs))

		default:
			al, a_ok := as[0].Val.(*ast.MessageLiteralNode)
			bl, b_ok := bs[0].Val.(*ast.MessageLiteralNode)
			if a_ok && b_ok {
				out = append(out, m.a.Leading(as[0])+k+": "+m.mergeLiteral(scope+"."+k, al, bl))
				continue
			}
			m.checkValue(scope+"."+k, as[0].Val, bs[0].Val)
			out = append(out, m.a.LeadingAndText(as[0]))
		}
	}
	for _, k := range b_order {
		if _, ok := a_fields[k]; ok {
			continue
		}
		for _, el := range b_fields[k] {
			out = append(out, m.b.LeadingAndText(el))
		}
	}

	return "{\n" + strings.Join(out, "\n") + "\n}"
}

// mergeList answers a repeated field as one list: A's entries, then B's that
// A does not hold already. Entries are compared by their structure, not their
// text, so the same entry spaced or separated differently is still the same.
func (m *merger) mergeList(field string, as, bs []*ast.MessageFieldNode) string {
	seen := map[string]bool{}
	var vals []string
	add := func(f *protoast.File, v ast.ValueNode) {
		k := canonical(f, v)
		if seen[k] {
			return
		}
		seen[k] = true
		vals = append(vals, f.LeadingAndText(v))
	}
	for _, src := range []struct {
		f   *protoast.File
		els []*ast.MessageFieldNode
	}{{m.a, as}, {m.b, bs}} {
		for _, el := range src.els {
			if arr, ok := el.Val.(*ast.ArrayLiteralNode); ok {
				for _, v := range arr.Elements {
					add(src.f, v)
				}
				continue
			}
			add(src.f, el.Val)
		}
	}

	return field + ": [\n" + strings.Join(vals, ",\n") + "\n]"
}

// checkValue reports an option value both sides set differently; A's is the
// one kept.
func (m *merger) checkValue(name string, a, b ast.ValueNode) {
	if !m.sameValue(a, b) {
		m.conflict("option-value", name, fmt.Sprintf("base %s, overlay %s; the base's is kept", m.a.Text(a), m.b.Text(b)), m.a, a)
	}
}

// sameValue reports whether a and b say the same thing. A string is what it
// spells, whichever quotes it is in; canonical, which decides what entries of a
// list are written, compares those as text.
func (m *merger) sameValue(a, b ast.ValueNode) bool {
	as, a_ok := a.(ast.StringValueNode)
	bs, b_ok := b.(ast.StringValueNode)
	if a_ok && b_ok {
		return as.AsString() == bs.AsString()
	}
	return canonical(m.a, a) == canonical(m.b, b)
}

// literalFields indexes a message literal's fields by name, keeping the order
// names first appear in.
func literalFields(f *protoast.File, l *ast.MessageLiteralNode) ([]string, map[string][]*ast.MessageFieldNode) {
	var order []string
	fields := map[string][]*ast.MessageFieldNode{}
	for _, el := range l.Elements {
		k := f.Text(el.Name)
		if _, ok := fields[k]; !ok {
			order = append(order, k)
		}
		fields[k] = append(fields[k], el)
	}
	return order, fields
}

// isList reports whether a field's entries are a list: written as `[...]`, or
// written more than once.
func isList(els []*ast.MessageFieldNode) bool {
	if len(els) > 1 {
		return true
	}
	if len(els) == 1 {
		_, ok := els[0].Val.(*ast.ArrayLiteralNode)
		return ok
	}
	return false
}

// canonical is a value written with its separators and spacing taken out, so
// that two values compare equal exactly when they say the same thing.
func canonical(f *protoast.File, v ast.ValueNode) string {
	switch n := v.(type) {
	case *ast.MessageLiteralNode:
		parts := make([]string, 0, len(n.Elements))
		for _, el := range n.Elements {
			parts = append(parts, f.Text(el.Name)+":"+canonical(f, el.Val))
		}
		return "{" + strings.Join(parts, ";") + "}"
	case *ast.ArrayLiteralNode:
		parts := make([]string, 0, len(n.Elements))
		for _, el := range n.Elements {
			parts = append(parts, canonical(f, el))
		}
		return "[" + strings.Join(parts, ",") + "]"
	default:
		return strings.Join(strings.Fields(f.Text(v)), " ")
	}
}

// unionOptions collects file-level options from a then b, de-duplicated by
// option name (not by exact text) so that a singular option set to different
// values — or merely spaced differently — in both files collapses to one. The
// overlay (b) wins on a name collision, and a value that differs is reported.
// Position is first-seen.
//
// A name one file declares several times is a repeated option, and every
// occurrence of the winning side's is kept. The other side's are not added to
// them: text alone cannot tell a repeated option from a singular one, and two
// of `go_package` do not compile.
func (m *merger) unionOptions() []string {
	m.checkFileOptions()

	a_order, a_opts := fileOptions(m.a)
	b_order, b_opts := fileOptions(m.b)
	var out []string
	emit := func(f *protoast.File, key string, opts []*ast.OptionNode) {
		if !strings.HasPrefix(key, "(") {
			// protobuf's own file options are all singular. One said twice is
			// an input that does not compile, and its last is what was kept.
			opts = opts[len(opts)-1:]
		}
		for _, o := range opts {
			out = append(out, f.LeadingAndText(o))
		}
	}
	for _, key := range a_order {
		if bs, ok := b_opts[key]; ok {
			emit(m.b, key, bs)
		} else {
			emit(m.a, key, a_opts[key])
		}
	}
	for _, key := range b_order {
		if _, ok := a_opts[key]; !ok {
			emit(m.b, key, b_opts[key])
		}
	}
	return out
}

// checkFileOptions reports the file-level options both sides set differently.
// The overlay's are the ones kept, unlike checkValue's. An option may be
// declared several times, so it is all the values of a name that are compared.
func (m *merger) checkFileOptions() {
	a_order, a_opts := fileOptions(m.a)
	_, b_opts := fileOptions(m.b)
	for _, key := range a_order {
		as, bs := a_opts[key], b_opts[key]
		if len(bs) == 0 {
			continue
		}
		same := len(as) == len(bs)
		for i := 0; same && i < len(as); i++ {
			same = m.sameValue(as[i].Val, bs[i].Val)
		}
		if !same {
			m.conflict("option-value", "<file> option "+key, fmt.Sprintf("base %s, overlay %s; the overlay's is kept", valuesText(m.a, as), valuesText(m.b, bs)), m.a, as[0])
		}
	}
}

// fileOptions indexes f's file-level options by name, keeping the order names
// first appear in.
func fileOptions(f *protoast.File) ([]string, map[string][]*ast.OptionNode) {
	var order []string
	opts := map[string][]*ast.OptionNode{}
	for _, d := range f.Node.Decls {
		if o, ok := d.(*ast.OptionNode); ok {
			key := optionKey(f, o)
			if _, seen := opts[key]; !seen {
				order = append(order, key)
			}
			opts[key] = append(opts[key], o)
		}
	}
	return order, opts
}

func valuesText(f *protoast.File, opts []*ast.OptionNode) string {
	vals := make([]string, 0, len(opts))
	for _, o := range opts {
		vals = append(vals, f.Text(o.Val))
	}
	return strings.Join(vals, ", ")
}

// unionImports collects the imports of a then b, one for each path, in
// first-seen order.
//
// A path is imported once however often it is said, since a compiler refuses
// the second. Where a path is imported in two ways the one that gives more is
// kept: `import public` gives its importers the path as well, and a plain
// import lets names be used that `weak` and `option` do not. The one kept brings
// its comments, or has those of the one it took the place of if it has none.
func unionImports(a, b *protoast.File) []string {
	gives := func(n *ast.ImportNode) int {
		switch {
		case n.Modifier == nil:
			return 1
		case n.Modifier.Val == "public":
			return 2
		default:
			return 0
		}
	}

	type entry struct {
		node              *ast.ImportNode
		leading, trailing string // comments
		text              string
	}
	at := map[string]int{}
	var kept []entry
	for _, f := range []*protoast.File{a, b} {
		for _, d := range f.Node.Decls {
			n, ok := d.(*ast.ImportNode)
			if !ok {
				continue
			}
			e := entry{n, f.Leading(n), f.Trailing(n), f.Text(n)}
			path := n.Name.AsString()
			i, seen := at[path]
			if !seen {
				at[path] = len(kept)
				kept = append(kept, e)
			} else if gives(n) > gives(kept[i].node) {
				if e.leading == "" && e.trailing == "" {
					e.leading, e.trailing = kept[i].leading, kept[i].trailing
				}
				kept[i] = e
			}
		}
	}

	out := make([]string, 0, len(kept))
	for _, e := range kept {
		s := e.leading + e.text
		if e.trailing != "" {
			s += " " + e.trailing
		}
		out = append(out, s)
	}
	return out
}

// tokens is a node written with its spacing and comments taken out, so that two
// nodes compare equal when they say the same thing in the same words.
func tokens(f *protoast.File, n ast.Node) string {
	c, ok := n.(ast.CompositeNode)
	if !ok {
		return f.Text(n)
	}
	parts := make([]string, 0, len(c.Children()))
	for _, child := range c.Children() {
		parts = append(parts, tokens(f, child))
	}
	return strings.Join(parts, " ")
}
