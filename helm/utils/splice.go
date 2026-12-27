package utils

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
	sigsyaml "sigs.k8s.io/yaml"
)

// This file edits the metadata of one YAML document IN PLACE in its original bytes.
//
// The document is parsed with yaml.v3 only to learn WHERE things are (node line/column
// positions) and WHAT is there (which keys exist). The document is never re-serialised: the
// result is the original bytes with a handful of text edits (replace the line of a label
// that is already present, append the lines of the labels that are not), so every scalar
// outside metadata.labels / metadata.annotations, folded and block scalars included, keeps
// the exact bytes the chart rendered. The one exception is a node written in YAML flow
// style ({a: b}); a flow node cannot contain a block or folded scalar, so such a node alone
// is re-encoded.
//
// Every result is checked before it is returned: the edited document is parsed again and
// must equal the original tree with exactly the intended labels and annotations applied.
// A document the splice cannot edit exactly (an alias where a mapping must be, an exotic
// layout) yields an error, never a manifest that differs from the intent.

// keyValue is one label or annotation to set.
type keyValue struct{ k, v string }

// isDocumentSeparator reports whether line is a "---" document separator. Content on the
// separator line itself ("--- text") is refused; a trailing comment is fine.
func isDocumentSeparator(line []byte) (bool, error) {
	if !bytes.HasPrefix(line, []byte("---")) {
		return false, nil
	}
	rest := line[3:]
	if len(rest) > 0 && rest[0] != ' ' && rest[0] != '\t' && rest[0] != '\n' && rest[0] != '\r' {
		return false, nil
	}
	if t := bytes.TrimSpace(rest); len(t) > 0 && t[0] != '#' {
		return false, fmt.Errorf("content on a document separator line is not supported: %q", line)
	}
	return true, nil
}

// spliceMetadata returns doc with labels (and the annotations annotationsFor returns for the
// document's apiVersion) set under metadata. A document with no content is returned as is.
func spliceMetadata(doc []byte, labels []keyValue, annotationsFor func(apiVersion string) []keyValue) ([]byte, error) {
	if !hasContent(doc) {
		return doc, nil
	}
	var n yaml.Node
	if err := yaml.Unmarshal(doc, &n); err != nil {
		return nil, err
	}
	if n.Kind != yaml.DocumentNode || len(n.Content) == 0 {
		return doc, nil
	}
	root := n.Content[0]
	if isNull(root) {
		return doc, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("wrong node kind: expected a mapping but got %s", kindName(root))
	}
	annotations := annotationsFor(scalarField(root, "apiVersion"))

	want := cloneNode(root)
	if err := applyMetadata(want, labels, annotations); err != nil {
		return nil, err
	}

	c := newSpliceDoc(doc, root)
	if err := c.edit(root, labels, annotations); err != nil {
		return nil, err
	}
	out := c.apply()

	// The check: what was written must be the original plus exactly the intended entries.
	var back yaml.Node
	if err := yaml.Unmarshal(out, &back); err != nil {
		return nil, fmt.Errorf("the edited document does not parse: %w", err)
	}
	if back.Kind != yaml.DocumentNode || len(back.Content) == 0 || !equalNodes(want, back.Content[0]) {
		return nil, fmt.Errorf("the edit of %s changed more than the metadata it set; refusing to emit it", describe(root))
	}
	if err := checkAsKubernetesReads(doc, out, labels, annotations); err != nil {
		return nil, fmt.Errorf("the edit of %s: %w", describe(root), err)
	}
	return out, nil
}

// checkAsKubernetesReads is the check that decides: it decodes the original and the edited
// document the way Helm and the apiserver do (sigs.k8s.io/yaml, YAML 1.1 rules) and requires
// the result to be the original with exactly the intended labels and annotations set, each a
// Go string equal to the intended value. yaml.v3 resolves scalars by YAML 1.2 and cannot see
// a value such as `on` or `0755` turn into a bool or a number.
func checkAsKubernetesReads(orig, out []byte, labels, annotations []keyValue) error {
	var want, got map[string]any
	if err := sigsyaml.Unmarshal(orig, &want); err != nil {
		return fmt.Errorf("the original does not decode as Kubernetes reads it: %w", err)
	}
	if err := sigsyaml.Unmarshal(out, &got); err != nil {
		return fmt.Errorf("the edited document does not decode as Kubernetes reads it: %w", err)
	}
	if want == nil {
		want = map[string]any{}
	}
	md, _ := want["metadata"].(map[string]any)
	if md == nil {
		md = map[string]any{}
		want["metadata"] = md
	}
	for _, t := range []struct {
		key   string
		pairs []keyValue
	}{{"labels", labels}, {"annotations", annotations}} {
		if len(t.pairs) == 0 {
			// With no annotation to stamp, an empty top-level annotations is dropped (see
			// dropEmptyEntry), so the original is expected without it.
			if a, present := md[t.key]; t.key == "annotations" && present {
				if m, isMap := a.(map[string]any); a == nil || (isMap && len(m) == 0) {
					delete(md, t.key)
				}
			}
			continue
		}
		m, _ := md[t.key].(map[string]any)
		if m == nil {
			m = map[string]any{}
			md[t.key] = m
		}
		for _, p := range t.pairs {
			m[p.k] = p.v // a Go string
		}
	}
	if !reflect.DeepEqual(want, got) {
		return fmt.Errorf("decoded as Kubernetes reads it, the result is not the original plus exactly the intended entries; refusing to emit it")
	}
	return nil
}

func hasContent(doc []byte) bool {
	for len(doc) > 0 {
		var line []byte
		if i := bytes.IndexByte(doc, '\n'); i >= 0 {
			line, doc = doc[:i], doc[i+1:]
		} else {
			line, doc = doc, nil
		}
		if t := bytes.TrimSpace(line); len(t) > 0 && t[0] != '#' {
			return true
		}
	}
	return false
}

// ---- node-tree helpers -------------------------------------------------------------------

func isNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null"
}

func isFlow(n *yaml.Node) bool { return n.Style&yaml.FlowStyle != 0 }

func kindName(n *yaml.Node) string {
	switch n.Kind {
	case yaml.ScalarNode:
		return "a scalar"
	case yaml.SequenceNode:
		return "a sequence"
	case yaml.MappingNode:
		return "a mapping"
	case yaml.AliasNode:
		return "an alias"
	}
	return "a node"
}

// mapIndex returns the index of the key node named key in mapping m, or -1.
func mapIndex(m *yaml.Node, key string) int {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if k := m.Content[i]; k.Kind == yaml.ScalarNode && k.Value == key {
			return i
		}
	}
	return -1
}

func scalarField(m *yaml.Node, key string) string {
	if i := mapIndex(m, key); i >= 0 && m.Content[i+1].Kind == yaml.ScalarNode {
		return m.Content[i+1].Value
	}
	return ""
}

func describe(root *yaml.Node) string {
	name := ""
	if i := mapIndex(root, "metadata"); i >= 0 && root.Content[i+1].Kind == yaml.MappingNode {
		name = scalarField(root.Content[i+1], "name")
	}
	return fmt.Sprintf("%s %q", scalarField(root, "kind"), name)
}

func cloneNode(n *yaml.Node) *yaml.Node {
	c := *n
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, ch := range n.Content {
		c.Content[i] = cloneNode(ch)
	}
	return &c
}

func stripComments(n *yaml.Node) {
	n.HeadComment, n.LineComment, n.FootComment = "", "", ""
	for _, ch := range n.Content {
		stripComments(ch)
	}
}

// valueNode is a label or annotation value: always double-quoted, see scalarText.
func valueNode(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v, Style: yaml.DoubleQuotedStyle}
}

func strNode(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}

// applyMetadata sets labels and annotations under root's metadata in the node tree,
// creating what is missing. It defines the document the splice must produce, and it is the
// editor for nodes in flow style.
func applyMetadata(root *yaml.Node, labels, annotations []keyValue) error {
	md, err := childMapping(root, "metadata")
	if err != nil {
		return err
	}
	if err := setEntries(md, "labels", labels); err != nil {
		return err
	}
	if len(annotations) > 0 {
		return setEntries(md, "annotations", annotations)
	}
	dropEmptyEntry(md, "annotations")
	return nil
}

// dropEmptyEntry removes parent[key] when its value is null or an empty mapping.
//
// Run stamps no annotations on most documents, and a top-level `metadata.annotations` that
// renders empty (a chart's `annotations:` followed by a `with .Values.x` that yields nothing)
// must not reach Helm as a null: a null annotations in the desired manifest makes the
// three-way patch delete the live annotations, so whatever a controller wrote back is
// removed, rewritten and removed again. The kyaml round trip Run used before the byte splice
// dropped an empty metadata map, and the cluster-side behaviour depends on that.
func dropEmptyEntry(parent *yaml.Node, key string) {
	i := mapIndex(parent, key)
	if i < 0 {
		return
	}
	if v := parent.Content[i+1]; isNull(v) || (v.Kind == yaml.MappingNode && len(v.Content) == 0) {
		parent.Content = append(parent.Content[:i], parent.Content[i+2:]...)
	}
}

// childMapping returns parent[key] as a mapping, creating it (or turning a null into it).
func childMapping(parent *yaml.Node, key string) (*yaml.Node, error) {
	i := mapIndex(parent, key)
	var m *yaml.Node
	switch {
	case i < 0:
		m = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		parent.Content = append(parent.Content, strNode(key), m)
	case isNull(parent.Content[i+1]):
		m = parent.Content[i+1]
		*m = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	case parent.Content[i+1].Kind == yaml.MappingNode:
		m = parent.Content[i+1]
	default:
		return nil, fmt.Errorf("%s is %s, not a mapping", key, kindName(parent.Content[i+1]))
	}
	if isFlow(parent) {
		m.Style |= yaml.FlowStyle
	}
	return m, nil
}

func setEntries(parent *yaml.Node, key string, pairs []keyValue) error {
	m, err := childMapping(parent, key)
	if err != nil {
		return err
	}
	for _, p := range pairs {
		if j := mapIndex(m, p.k); j >= 0 {
			m.Content[j+1] = valueNode(p.v)
		} else {
			m.Content = append(m.Content, strNode(p.k), valueNode(p.v))
		}
	}
	return nil
}

// equalNodes compares two trees by content: kind, resolved tag, value, children. Style,
// position and comments are not content.
func equalNodes(a, b *yaml.Node) bool {
	if a.Kind != b.Kind || len(a.Content) != len(b.Content) {
		return false
	}
	switch a.Kind {
	case yaml.ScalarNode:
		if a.ShortTag() != b.ShortTag() || a.Value != b.Value {
			return false
		}
	case yaml.AliasNode:
		return a.Value == b.Value
	}
	for i := range a.Content {
		if !equalNodes(a.Content[i], b.Content[i]) {
			return false
		}
	}
	return true
}

// ---- text edits --------------------------------------------------------------------------

type textEdit struct {
	start, end int // byte range of the original replaced (start == end: an insertion)
	text       string
	seq        int
}

type spliceDoc struct {
	text   []byte
	starts []int // byte offset of each line; line n (1-based) starts at starts[n-1]
	bound  map[*yaml.Node]int
	edits  []textEdit
}

func newSpliceDoc(text []byte, root *yaml.Node) *spliceDoc {
	c := &spliceDoc{text: text, starts: []int{0}, bound: map[*yaml.Node]int{}}
	for i, b := range text {
		if b == '\n' && i+1 < len(text) {
			c.starts = append(c.starts, i+1)
		}
	}
	c.assignBounds(root, len(c.starts)+1)
	return c
}

// assignBounds records, for every node, the line of the node that follows it in the
// document (or one past the last line): the node's text lies before that line.
func (c *spliceDoc) assignBounds(n *yaml.Node, bound int) {
	c.bound[n] = bound
	for i, ch := range n.Content {
		b := bound
		if i+1 < len(n.Content) && n.Content[i+1].Line > 0 {
			b = n.Content[i+1].Line
		}
		c.assignBounds(ch, b)
	}
}

func (c *spliceDoc) lineCount() int { return len(c.starts) }

// offset is the byte offset of the start of line (1-based); past the last line, the end.
func (c *spliceDoc) offset(line int) int {
	if line-1 >= len(c.starts) {
		return len(c.text)
	}
	return c.starts[line-1]
}

func (c *spliceDoc) lineText(line int) string {
	s := c.offset(line)
	e := c.offset(line + 1)
	return strings.TrimRight(string(c.text[s:e]), "\r\n")
}

// position converts a node's 1-based line and column (a count of characters) to a byte offset.
func (c *spliceDoc) position(n *yaml.Node) int {
	off := c.offset(n.Line)
	for col := 1; col < n.Column && off < len(c.text); col++ {
		_, w := utf8.DecodeRune(c.text[off:])
		off += w
	}
	return off
}

func (c *spliceDoc) add(start, end int, text string) {
	c.edits = append(c.edits, textEdit{start: start, end: end, text: text, seq: len(c.edits)})
}

// insertAt inserts text at the end of a line range, first ending the last line if the
// document does not.
func (c *spliceDoc) insertAt(offset int, text string) {
	if offset == len(c.text) && offset > 0 && c.text[offset-1] != '\n' {
		text = "\n" + text
	}
	c.add(offset, offset, text)
}

func (c *spliceDoc) apply() []byte {
	sort.SliceStable(c.edits, func(i, j int) bool {
		if c.edits[i].start != c.edits[j].start {
			return c.edits[i].start < c.edits[j].start
		}
		return c.edits[i].seq < c.edits[j].seq
	})
	var out bytes.Buffer
	out.Grow(len(c.text) + 1024)
	pos := 0
	for _, e := range c.edits {
		out.Write(c.text[pos:e.start])
		out.WriteString(e.text)
		pos = e.end
	}
	out.Write(c.text[pos:])
	return out.Bytes()
}

func isBlockScalar(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0
}

// trailingBlockScalar returns the last thing in n's text when that is a block or folded
// scalar, whose content is indented lines (and possibly trailing blank lines that belong to
// it); nil otherwise.
func trailingBlockScalar(n *yaml.Node) *yaml.Node {
	for n.Kind != yaml.ScalarNode && n.Kind != yaml.AliasNode && len(n.Content) > 0 {
		n = n.Content[len(n.Content)-1]
	}
	if isBlockScalar(n) {
		return n
	}
	return nil
}

func indentOf(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

func blank(line string) bool { return strings.TrimSpace(line) == "" }

func commentOnly(line string) bool { return strings.HasPrefix(strings.TrimSpace(line), "#") }

// endLine returns the line (exclusive) where the text that starts on line from ends, before
// the next node at line bound. Blank and comment-only lines just before the next node are
// not part of the text, except after a trailing block scalar (block, when not nil), whose
// content runs on to the first line that is not indented deeper than its parent key.
func (c *spliceDoc) endLine(from, bound, keyIndent int, block *yaml.Node) int {
	if bound > c.lineCount()+1 {
		bound = c.lineCount() + 1
	}
	if bound <= from {
		return from + 1
	}
	if block != nil {
		for l := block.Line + 1; l < bound; l++ {
			if t := c.lineText(l); !blank(t) && indentOf(t) <= keyIndent {
				return l
			}
		}
		return bound
	}
	l := bound
	for l-1 > from && (blank(c.lineText(l-1)) || commentOnly(c.lineText(l-1))) {
		l--
	}
	return l
}

// ---- the edit ----------------------------------------------------------------------------

// scalarText writes s as a single-line, double-quoted YAML string. Values are ALWAYS
// quoted: whether a plain scalar is a string depends on the YAML version, and Helm and the
// apiserver read manifests with YAML 1.1 rules (sigs.k8s.io/yaml), where on, Yes, n, ~, 0755
// and 1e3 are not strings, while yaml.v3 (YAML 1.2) says they are. A JSON string is a valid
// YAML double-quoted scalar and means the same in every version.
func scalarText(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

func entryLines(indent int, pairs []keyValue) string {
	var b strings.Builder
	for _, p := range pairs {
		b.WriteString(strings.Repeat(" ", indent))
		b.WriteString(p.k)
		b.WriteString(": ")
		b.WriteString(scalarText(p.v))
		b.WriteString("\n")
	}
	return b.String()
}

// mappingBlock is `key:` followed by the entries one level deeper.
func mappingBlock(indent int, key string, pairs []keyValue) string {
	return strings.Repeat(" ", indent) + key + ":\n" + entryLines(indent+2, pairs)
}

// edit plans the edits for the document whose root mapping is root.
func (c *spliceDoc) edit(root *yaml.Node, labels, annotations []keyValue) error {
	if isFlow(root) {
		return c.editFlow(root, func(n *yaml.Node) error { return applyMetadata(n, labels, annotations) })
	}
	indent := root.Content[0].Column - 1
	if err := c.checkIndent(root.Content[0], indent); err != nil {
		return err
	}
	mi := mapIndex(root, "metadata")
	if mi < 0 {
		var b strings.Builder
		b.WriteString(strings.Repeat(" ", indent) + "metadata:\n")
		b.WriteString(mappingBlock(indent+2, "labels", labels))
		if len(annotations) > 0 {
			b.WriteString(mappingBlock(indent+2, "annotations", annotations))
		}
		end := c.endLine(root.Content[0].Line, c.bound[root], indent, trailingBlockScalar(root))
		c.insertAt(c.offset(end), b.String())
		return nil
	}

	key, md := root.Content[mi], root.Content[mi+1]
	switch {
	case isNull(md):
		var b strings.Builder
		b.WriteString(strings.Repeat(" ", indent) + "metadata:\n")
		b.WriteString(mappingBlock(indent+2, "labels", labels))
		if len(annotations) > 0 {
			b.WriteString(mappingBlock(indent+2, "annotations", annotations))
		}
		return c.replaceNullEntry(key, "metadata", md, b.String())
	case md.Kind != yaml.MappingNode:
		return fmt.Errorf("metadata is %s, not a mapping", kindName(md))
	case isFlow(md):
		return c.editFlow(md, func(n *yaml.Node) error {
			if err := setEntries(n, "labels", labels); err != nil {
				return err
			}
			if len(annotations) > 0 {
				return setEntries(n, "annotations", annotations)
			}
			dropEmptyEntry(n, "annotations")
			return nil
		})
	}

	// metadata is a block mapping: edit labels (and annotations) in it.
	mdIndent := md.Content[0].Column - 1
	if err := c.checkIndent(md.Content[0], mdIndent); err != nil {
		return err
	}
	tables := []struct {
		key   string
		pairs []keyValue
	}{{"labels", labels}, {"annotations", annotations}}
	var missing []int
	for ti, t := range tables {
		if len(t.pairs) == 0 {
			if t.key == "annotations" {
				if i := mapIndex(md, t.key); i >= 0 {
					if v := md.Content[i+1]; isNull(v) || (v.Kind == yaml.MappingNode && len(v.Content) == 0) {
						if err := c.dropEmptyEntryLines(md.Content[i], t.key, v); err != nil {
							return err
						}
					}
				}
			}
			continue
		}
		i := mapIndex(md, t.key)
		if i < 0 {
			missing = append(missing, ti)
			continue
		}
		k, v := md.Content[i], md.Content[i+1]
		switch {
		case isNull(v):
			if err := c.replaceNullEntry(k, t.key, v, mappingBlock(mdIndent, t.key, t.pairs)); err != nil {
				return err
			}
		case v.Kind != yaml.MappingNode:
			return fmt.Errorf("%s is %s, not a mapping", t.key, kindName(v))
		case isFlow(v):
			pairs := t.pairs
			if err := c.editFlow(v, func(n *yaml.Node) error {
				for _, p := range pairs {
					if j := mapIndex(n, p.k); j >= 0 {
						n.Content[j+1] = valueNode(p.v)
					} else {
						n.Content = append(n.Content, strNode(p.k), valueNode(p.v))
					}
				}
				return nil
			}); err != nil {
				return err
			}
		default:
			if err := c.editBlockMapping(v, t.pairs); err != nil {
				return err
			}
		}
	}
	if len(missing) > 0 {
		var b strings.Builder
		for _, ti := range missing {
			b.WriteString(mappingBlock(mdIndent, tables[ti].key, tables[ti].pairs))
		}
		end := c.endLine(md.Content[0].Line, c.bound[md], mdIndent, trailingBlockScalar(md))
		c.insertAt(c.offset(end), b.String())
	}
	return nil
}

// checkIndent refuses a first key that does not begin its line, where a whole-line edit
// would be wrong.
func (c *spliceDoc) checkIndent(first *yaml.Node, indent int) error {
	if t := c.lineText(first.Line); indentOf(t) != indent {
		return fmt.Errorf("line %d: a mapping that does not begin its line is not supported", first.Line)
	}
	return nil
}

// editBlockMapping sets pairs in the block mapping m: a key that is present has its entry
// replaced where it stands, a key that is not is appended after the last entry.
func (c *spliceDoc) editBlockMapping(m *yaml.Node, pairs []keyValue) error {
	indent := m.Content[0].Column - 1
	if err := c.checkIndent(m.Content[0], indent); err != nil {
		return err
	}
	var adds []keyValue
	for _, p := range pairs {
		i := mapIndex(m, p.k)
		if i < 0 {
			adds = append(adds, p)
			continue
		}
		k, v := m.Content[i], m.Content[i+1]
		if indentOf(c.lineText(k.Line)) != indent {
			return fmt.Errorf("line %d: entry %q does not begin its line", k.Line, p.k)
		}
		bound := c.bound[m]
		if i+2 < len(m.Content) {
			bound = m.Content[i+2].Line
		}
		end := c.endLine(k.Line, bound, indent, trailingBlockScalar(v))
		c.add(c.offset(k.Line), c.offset(end), entryLines(indent, []keyValue{p}))
	}
	if len(adds) > 0 {
		end := c.endLine(m.Content[0].Line, c.bound[m], indent, trailingBlockScalar(m))
		c.insertAt(c.offset(end), entryLines(indent, adds))
	}
	return nil
}

// emptyValueEnd returns the last line of the entry `key: value` whose value v is a null scalar or an empty
// flow mapping. That is the key's own line, unless the value is written behind it: a template that indents an
// empty map writes `key:` and `{}` on the next line (#373), and a flow mapping can be split over lines.
func (c *spliceDoc) emptyValueEnd(k *yaml.Node, name string, v *yaml.Node) (int, error) {
	last := v.Line
	if v.Kind == yaml.MappingNode {
		start := c.position(v)
		limit := c.offset(c.bound[v])
		br := -1
		if start < limit {
			br = bytes.IndexByte(c.text[start:limit], '{') // behind a tag or an anchor, if there is one
		}
		if br < 0 {
			return 0, fmt.Errorf("line %d: the empty value of %q cannot be located", k.Line, name)
		}
		end, err := scanFlow(c.text, start+br)
		if err != nil {
			return 0, fmt.Errorf("line %d: the empty value of %q: %w", k.Line, name, err)
		}
		if end > limit { // the brace found was not the value's, such as one in a comment
			return 0, fmt.Errorf("line %d: the empty value of %q cannot be located", k.Line, name)
		}
		last += bytes.Count(c.text[start:end], []byte("\n"))
	}
	for l := last + 1; l < c.bound[v]; l++ {
		t := c.lineText(l)
		if !blank(t) && !commentOnly(t) && indentOf(t) > k.Column-1 {
			return 0, fmt.Errorf("line %d: the empty value of %q is continued on line %d", k.Line, name, l)
		}
	}
	return last, nil
}

// replaceNullEntry replaces the entry `key:` (or `key: null`, `key: ~`, also with the null on a following
// line) with text.
func (c *spliceDoc) replaceNullEntry(k *yaml.Node, name string, v *yaml.Node, text string) error {
	line := c.lineText(k.Line)
	rest, ok := strings.CutPrefix(strings.TrimLeft(line, " "), name+":")
	if !ok {
		return fmt.Errorf("line %d: %q is not written as a plain key", k.Line, name)
	}
	if i := strings.Index(rest, " #"); i >= 0 {
		rest = rest[:i]
	}
	switch strings.TrimSpace(rest) {
	case "", "null", "~", "Null", "NULL":
	default:
		return fmt.Errorf("line %d: the empty value of %q is not on its own line", k.Line, name)
	}
	last, err := c.emptyValueEnd(k, name, v)
	if err != nil {
		return err
	}
	c.add(c.offset(k.Line), c.offset(last+1), text)
	return nil
}

// dropEmptyEntryLines removes the entry `key: value` whose value v is a null scalar or an empty flow mapping,
// however it is spelled (`key:`, `null`, `~`, `!!null`, `{}`, `!!map {}`) and whether it stands on the key's
// line or behind it: the parser has already resolved the value, so the decision is structural. The key must
// begin its line. A comment between the key and its value goes with them, one that follows the value stays.
func (c *spliceDoc) dropEmptyEntryLines(k *yaml.Node, name string, v *yaml.Node) error {
	if indentOf(c.lineText(k.Line)) != k.Column-1 {
		return fmt.Errorf("line %d: the empty value of %q is not on a line the key begins", k.Line, name)
	}
	last, err := c.emptyValueEnd(k, name, v)
	if err != nil {
		return err
	}
	c.add(c.offset(k.Line), c.offset(last+1), "")
	return nil
}

// editFlow re-encodes one flow-style node (a node written {a: b}), in its place. Flow
// style cannot hold a block or folded scalar, so re-encoding it cannot touch one.
func (c *spliceDoc) editFlow(n *yaml.Node, apply func(*yaml.Node) error) error {
	start := c.position(n)
	if start >= len(c.text) || c.text[start] != '{' {
		return fmt.Errorf("line %d: cannot locate the flow mapping", n.Line)
	}
	end, err := scanFlow(c.text, start)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	cl := cloneNode(n)
	stripComments(cl)
	if err := apply(cl); err != nil {
		return err
	}
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(cl); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	enc2 := strings.TrimSuffix(b.String(), "\n")
	if strings.Contains(enc2, "\n") {
		return fmt.Errorf("line %d: the re-encoded flow mapping spans several lines", n.Line)
	}
	c.add(start, end, enc2)
	return nil
}

// scanFlow returns the offset just after the bracket that closes the flow collection that
// opens at text[start].
func scanFlow(t []byte, start int) (int, error) {
	depth := 0
	prev := byte('{') // last significant byte before the current token
	for i := start; i < len(t); i++ {
		ch := t[i]
		switch {
		case ch == '{' || ch == '[':
			depth++
		case ch == '}' || ch == ']':
			depth--
			if depth == 0 {
				return i + 1, nil
			}
		case (ch == '"' || ch == '\'') && strings.IndexByte("{[,:", prev) >= 0:
			q := ch
			for i++; i < len(t); i++ {
				if q == '"' && t[i] == '\\' {
					i++
				} else if t[i] == q {
					if q == '\'' && i+1 < len(t) && t[i+1] == '\'' {
						i++
						continue
					}
					break
				}
			}
		case ch == '#' && (i == 0 || t[i-1] == ' ' || t[i-1] == '\t' || t[i-1] == '\n'):
			for i < len(t) && t[i] != '\n' {
				i++
			}
		}
		if ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' {
			prev = ch
		}
	}
	return 0, fmt.Errorf("unterminated flow collection")
}
