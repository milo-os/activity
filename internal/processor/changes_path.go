package processor

import (
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
)

type segKind uint8

const (
	segKey   segKind = iota // object key
	segIndex                // array index
	segName                 // array item identified by its name field, or "-"
)

const (
	// maxFieldBytes caps a whole rendered path.
	maxFieldBytes = 512
	// redactedSegment replaces a path segment that is not safe to show.
	redactedSegment = "[redacted]"
)

// pathSeg is one step of a field path.
type pathSeg struct {
	kind  segKind
	key   string // segKey and segName
	index int    // segIndex

	// Redaction context, never rendered:
	// item is the identity (name, key or header) of the array item at this
	// index, when known, or the name a segName's digest stands for.
	item string
	// unresolved marks an index whose item could not be identified.
	unresolved bool
	// credentialSibling marks a value field whose sibling name, key or
	// header names a credential ({name: DB_PASSWORD, value: …}).
	credentialSibling bool
}

// fieldPath is a field path as segments; String renders it for the API.
//
// Walkers extend a path with append and pass it down, so siblings share one
// backing array; a path that outlives the call (a recorded change) must be
// copied with clone.
type fieldPath []pathSeg

func (p fieldPath) clone() fieldPath {
	out := make(fieldPath, len(p))
	copy(out, p)
	return out
}

func keySeg(k string) pathSeg  { return pathSeg{kind: segKey, key: k} }
func nameSeg(n string) pathSeg { return pathSeg{kind: segName, key: n} }
func indexSeg(i int) pathSeg   { return pathSeg{kind: segIndex, index: i} }

// valueKeys are the fields that hold an item's value next to its name.
var valueKeys = map[string]bool{"value": true, "val": true, "data": true, "stringdata": true}

// identityKeys are the fields that name an item.
var identityKeys = []string{"name", "key", "header"}

// keyChild returns the segment for key k of the given parent objects (the
// same object before and after, or a patch body; nil parents are skipped),
// noting a value field whose sibling names a credential.
func keyChild(k string, parents ...map[string]any) pathSeg {
	s := keySeg(k)
	if valueKeys[normalizeKey(k)] {
		for _, p := range parents {
			if siblingNamesCredential(p) {
				s.credentialSibling = true
			}
		}
	}
	return s
}

func siblingNamesCredential(m map[string]any) bool {
	for _, field := range identityKeys {
		if s, ok := m[field].(string); ok && sensitiveItemName(s) {
			return true
		}
	}
	return false
}

// itemIdentity returns an array item's name, key or header, in that order. It
// is for redaction only: a key or header is a value and must not be rendered.
func itemIdentity(item any) string {
	m, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	for _, field := range identityKeys {
		if s, ok := m[field].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// indexChild returns the segment for index i, noting the identity of the
// first candidate item that has one, for redaction.
func indexChild(i int, items ...any) pathSeg {
	s := indexSeg(i)
	for _, item := range items {
		if id := itemIdentity(item); id != "" {
			s.item = id
			break
		}
	}
	return s
}

// appendedItem returns the segment for an item appended ("-") to the list
// whose state is st: its name, as pathState.pathName allows it, or "-", marked
// unresolved, when it has none. A key or header is a value, not a name, so it
// is left out.
func appendedItem(st pathState, item any) pathSeg {
	m, _ := item.(map[string]any)
	name, _ := m["name"].(string)
	if name == "" {
		return pathSeg{kind: segName, key: "-", unresolved: true}
	}
	s := nameSeg(st.itemNameState().pathName(name))
	s.item = name
	return s
}

var (
	plainKeyRE  = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$-]*$`)
	plainNameRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	digitsRE    = regexp.MustCompile(`^[0-9]+$`)
)

// String renders the path with dots between object keys, [n] for array
// indices and [name] for items of named lists. Keys that are not plain
// identifiers (label and annotation keys, for instance) and names that would
// read as an index go in quoted brackets: annotations["example.com/x"].
// Keys and names that are not safe to show (see safeKey), and list item
// names and map keys that are not plain field names under a key naming
// credentials (apiKeys: {<key>: …}, tokens: [{name: <name>}]), render as
// [redacted]; long paths are truncated with "…".
func (p fieldPath) String() string {
	var b strings.Builder
	st := (&walk{}).root() // only for credentialBelow
	for i, s := range p {
		if b.Len() > maxFieldBytes {
			break
		}
		underCredential := st.credentialBelow && (s.kind != segKey || !fieldLikeKey(s.key))
		st = st.child(s)
		switch s.kind {
		case segIndex:
			b.WriteString("[" + strconv.Itoa(s.index) + "]")
		case segKey, segName:
			text := s.key
			if underCredential || (!safeKey(text) && !(s.kind == segName && text == "-")) {
				b.WriteString(redactedSegment)
				continue
			}
			switch {
			case s.kind == segKey && plainKeyRE.MatchString(text):
				if i > 0 {
					b.WriteByte('.')
				}
				b.WriteString(text)
			case s.kind == segName && ((plainNameRE.MatchString(text) && !digitsRE.MatchString(text)) || text == "-"):
				b.WriteString("[" + text + "]")
			default:
				b.WriteString("[" + strconv.Quote(text) + "]")
			}
		}
	}
	return truncate(b.String(), maxFieldBytes)
}

// lessPath orders paths segment by segment: indices numerically, keys and
// names by their text, a parent before its children.
func lessPath(a, b fieldPath) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		x, y := a[i], b[i]
		if x.kind == segIndex && y.kind == segIndex {
			if x.index != y.index {
				return x.index < y.index
			}
			continue
		}
		xs, ys := segText(x), segText(y)
		if xs != ys {
			return xs < ys
		}
	}
	return len(a) < len(b)
}

func segText(s pathSeg) string {
	if s.kind == segIndex {
		return strconv.Itoa(s.index)
	}
	return s.key
}

// pointerSegments splits a JSON pointer ("/spec/a~1b/0") into unescaped
// segments. The empty pointer and "/" name the whole document (no segments).
func pointerSegments(pointer string) ([]string, bool) {
	if pointer == "" || pointer == "/" {
		return nil, true
	}
	if pointer[0] != '/' {
		return nil, false
	}
	parts := strings.Split(pointer[1:], "/")
	for i, part := range parts {
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
	}
	return parts, true
}

// prefixHash is a running hash of JSON pointer segments, so each prefix of a
// path is identified in O(1) as the path is walked.
type prefixHash uint64

func rootHash() prefixHash { return prefixHash(fnv.New64a().Sum64()) }

func (h prefixHash) child(seg string) prefixHash {
	f := fnv.New64a()
	var buf [8]byte
	for i := range buf {
		buf[i] = byte(h >> (8 * i))
	}
	f.Write(buf[:])
	f.Write([]byte(seg))
	return prefixHash(f.Sum64())
}

// pointerTarget is what a JSON patch path names in the patched object.
type pointerTarget struct {
	// resolved is true when the object's structure along the path is known:
	// there is an object, and no array on the way was restructured by the
	// patch. Only then do value and found describe the target.
	resolved bool
	found    bool
	value    any
}

// jsonPointerPath converts JSON patch path segments to a field path.
//
// doc, when non-nil, is the object after the whole patch. It decides whether
// a numeric segment is an array index or a map key, identifies array items
// for redaction, and reports what the path names in it, but only for arrays
// the patch does not restructure (see patchShape), since those indexes may
// refer to a different item in doc. value is the operation's value: an item
// written at the final index is identified by it, and "-" (append) becomes
// its name when it has one (see appendedItem). Items that cannot be identified
// are marked unresolved, so value fields under them are hidden. A nil shape
// treats every array as stable. w supplies the state names are checked with.
func jsonPointerPath(w *walk, parts []string, doc any, value any, shape *patchShape) (fieldPath, bool) {
	path, _, ok := resolvePointer(w, parts, doc, value, shape)
	return path, ok
}

func resolvePointer(w *walk, parts []string, doc any, value any, shape *patchShape) (fieldPath, pointerTarget, bool) {
	if len(parts) == 0 || len(parts) > maxWalkDepth {
		return nil, pointerTarget{}, false
	}
	path := make(fieldPath, 0, len(parts))
	cur := doc
	resolved, found := doc != nil, doc != nil
	h := rootHash()
	rewrittenAbove := shape.rewrittenAt(h)
	for i, part := range parts {
		last := i == len(parts)-1
		var lastValue any
		if last {
			lastValue = value
		}
		arrayHash := h
		h = h.child(part)
		if node, ok := cur.(map[string]any); ok {
			path = append(path, keyChild(part, node))
			var present bool
			cur, present = node[part]
			found = found && present
			rewrittenAbove = rewrittenAbove || shape.rewrittenAt(h)
			continue
		}
		if cur == nil && found {
			found = false // the path leaves the object
		}
		node, isList := cur.([]any)
		n, err := strconv.Atoi(part)
		isIndex := err == nil && digitsRE.MatchString(part) && (isList || i > 0)
		switch {
		case isIndex:
			s := indexChild(n, lastValue)
			var item any
			stable := isList && !rewrittenAbove && !shape.restructured(arrayHash)
			switch {
			case stable && n < len(node):
				item = node[n]
				if s.item == "" {
					s.item = itemIdentity(item)
				}
			case stable:
				found = false // past the end of a known array
			default:
				resolved = false
			}
			s.unresolved = s.item == ""
			path = append(path, s)
			cur = item
		case part == "-" && last:
			path = append(path, appendedItem(w.stateOf(path), value))
			cur, resolved = nil, false
		default:
			s := keySeg(part)
			if m, ok := lastValue.(map[string]any); ok {
				s = keyChild(part, m)
			}
			path = append(path, s)
			cur, found = nil, false
		}
		rewrittenAbove = rewrittenAbove || shape.rewrittenAt(h)
	}
	return path, pointerTarget{resolved: resolved, found: resolved && found, value: cur}, true
}

// patchShape records what a JSON patch does to the document's structure, so
// array indexes are only resolved against the final object when they cannot
// have shifted. Paths are identified by prefixHash; a collision can only make
// an array look restructured, which redacts more, never less.
type patchShape struct {
	// elementOps holds arrays that have elements added, removed, moved or
	// copied in.
	elementOps map[prefixHash]bool
	// rewritten holds paths whose whole value an operation sets or removes.
	rewritten map[prefixHash]bool
}

func newPatchShape(w *walk, ops []any) *patchShape {
	shape := &patchShape{elementOps: map[prefixHash]bool{}, rewritten: map[prefixHash]bool{}}
	isElement := func(parts []string) bool {
		if len(parts) == 0 {
			return false
		}
		last := parts[len(parts)-1]
		return last == "-" || digitsRE.MatchString(last)
	}
	record := func(parts []string, element bool) {
		h := rootHash()
		for i, part := range parts {
			if element && i == len(parts)-1 {
				shape.elementOps[h] = true
			}
			h = h.child(part)
		}
		shape.rewritten[h] = true
	}
	for _, item := range ops {
		op, _ := item.(map[string]any)
		kind, _ := op["op"].(string)
		pointer, _ := op["path"].(string)
		parts, ok := pointerSegments(pointer)
		if !ok || !w.spend(len(parts)+1) {
			continue
		}
		switch kind {
		case "add", "remove", "move", "copy":
			record(parts, isElement(parts))
		case "replace":
			record(parts, false)
		}
		if kind == "move" {
			from, _ := op["from"].(string)
			if fromParts, ok := pointerSegments(from); ok && w.spend(len(fromParts)) {
				record(fromParts, isElement(fromParts))
			}
		}
	}
	return shape
}

// rewrittenAt reports whether an operation replaces the value at h.
func (s *patchShape) rewrittenAt(h prefixHash) bool {
	return s != nil && s.rewritten[h]
}

// restructured reports whether an operation adds, removes or moves elements
// of the array at h.
func (s *patchShape) restructured(h prefixHash) bool {
	return s != nil && s.elementOps[h]
}
