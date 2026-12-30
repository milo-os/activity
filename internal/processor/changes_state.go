package processor

import (
	"regexp"
	"strings"
)

// pathState is what is known about a position in an object from the path
// leading to it, computed one segment at a time so a walk decides each node
// in time proportional to its own key, however deep it is.
//
// Values are shown only when their field is listed in safeFields. Even then
// they are hidden (never shown, never cached in clear) when:
//   - they are in a Secret, except type, immutable, labels and annotations;
//   - they are under data, binaryData or stringData, annotations, command or
//     args, or under env (an env item's name stays visible);
//   - a key on the way names a credential, ends in "auth", or holds users
//     (basicAuth, credentials, users), or is a reference to a credential
//     (passwordRef) and the value is not one of its reference fields;
//   - the value's own key names a credential (password, pin, apiKey, …), or
//     a "key" field under something holding key material (tls.key), or a
//     header named like a credential (headers: {X-Auth-Key: …});
//   - it is a value field (value, val, data) whose parent key or list item
//     names a credential (env[DB_PASSWORD].value), whose sibling name, key
//     or header does ({name: X-Auth, value: …}), or whose list item could
//     not be identified (an index-addressed JSON patch whose target is
//     unknown or may have moved).
//
// Keys that only refer to a credential (secretName, tokenRef, …) are not
// sensitive themselves.
type pathState struct {
	secret bool
	depth  int

	// fields is this position in the kind's safe fields; nil when nothing at
	// or below it is listed.
	fields *fieldNode
	// listItem: this node is an item of a list. itemName: it is the name
	// field of one.
	listItem, itemName bool

	// self: a scalar here is hidden. below: everything under here is.
	self, below bool
	// credentialBelow: keys and item names under here are credentials
	// themselves (apiKeys: {<key>: …}), so paths show them as [redacted].
	credentialBelow bool
	// credentialRef: this node refers to a credential (passwordRef); only
	// its reference fields (name, key, namespace, …) are visible.
	credentialRef bool
	// envAt is the depth of the nearest env key above, or -1; envItem notes
	// that the segment after it was a list item.
	envAt   int
	envItem bool
	// metadataRoot: this node is the top-level metadata.
	metadataRoot bool
	// keyBytes is the total size of the keys on the path.
	keyBytes int

	last, prev namedStep
}

// namedStep is a path segment that names something: a key, or a list item
// identified by its name (or known to be unidentifiable).
type namedStep struct {
	key, parent string
	item        bool
	unresolved  bool
	set         bool
	// headers: the key names headers, so its keys are header names.
	headers bool
}

// shows reports whether a scalar here may be shown, and cached, as it is: its
// field is listed, its position is not hidden, and its shape is safe.
func (p pathState) shows(v any) bool {
	return p.fields != nil && p.fields.listed && !p.self && safeScalar(v)
}

// pathName returns what identifies a list item in paths, given the name its
// name field (at p) holds: the name itself when it may be shown or appear in
// a path ([web]), else its digest, which matches the item to itself but
// renders as [redacted]. The cache and the request agree on it. It says
// nothing about showing the name as a value: that takes a listed field, like
// any other.
func (p pathState) pathName(name string) string {
	if p.shows(name) || (!p.self && safeString(name) && safeKey(name)) {
		return name
	}
	return nameDigest(name)
}

// itemNameState returns the state of the name field of a list's items (p is
// the list's position). It is the same for every item.
func (p pathState) itemNameState() pathState {
	return p.child(indexSeg(0)).child(keySeg("name"))
}

// maxPathKeyBytes bounds the key bytes on a path walked node by node; deeper
// subtrees are digested whole.
const maxPathKeyBytes = 1024

// referenceFields are the fields of a reference that identify what it
// refers to rather than holding a value.
var referenceFields = map[string]bool{
	"name": true, "namespace": true, "key": true, "kind": true, "apigroup": true,
	"group": true, "apiversion": true, "optional": true, "uid": true, "fieldpath": true,
	"resource": true, "secretname": true, "configmapname": true,
}

// child returns the state of the position one segment further down.
func (p pathState) child(seg pathSeg) pathState {
	idx := p.depth
	c := p
	c.depth++
	c.credentialRef = false
	c.metadataRoot = false
	c.keyBytes += len(seg.key)
	c.fields = p.fields.child(seg)
	c.listItem = seg.kind != segKey
	c.itemName = p.listItem && seg.kind == segKey && seg.key == "name"

	var st namedStep
	switch {
	case seg.kind == segKey:
		st = namedStep{key: seg.key, parent: p.last.key, set: true}
	case seg.item != "" && !seg.unresolved:
		st = namedStep{key: seg.item, parent: p.last.key, item: true, set: true}
	case seg.unresolved:
		st = namedStep{parent: p.last.key, unresolved: true, set: true}
	case seg.kind == segName:
		st = namedStep{key: seg.key, parent: p.last.key, item: true, set: true}
	}
	if st.set {
		st.headers = st.key != "" && len(st.key) <= maxCheckedKeyBytes && strings.Contains(normalizeKey(st.key), "header")
		c.prev, c.last = p.last, st
	}
	isKey := seg.kind == segKey

	// Hidden here and below.
	hide := p.below || seg.credentialSibling
	if p.secret && idx == 0 && !(isKey && (seg.key == "type" || seg.key == "immutable" || seg.key == "metadata")) {
		hide = true
	}
	if isKey {
		switch {
		case idx == 0 && (seg.key == "data" || seg.key == "binaryData" || seg.key == "stringData"):
			hide = true
		case idx == 0 && seg.key == "metadata":
			c.metadataRoot = true
		case idx == 1 && p.metadataRoot && seg.key == "annotations":
			hide = true
		case seg.key == "command" || seg.key == "args":
			hide = true
		}
	}
	if p.credentialRef && (!isKey || !referenceFields[normalizeKey(seg.key)]) {
		hide = true
	}

	// env: hidden, except an item's name (env[GREETING]).
	selfOnly := false
	switch {
	case isKey && seg.key == "env":
		c.envAt, c.envItem, selfOnly = idx, false, true
	case p.envAt >= 0 && idx == p.envAt+1:
		c.envItem, selfOnly = !isKey, true
	case p.envAt >= 0 && idx == p.envAt+2:
		c.envAt = -1
		if !(p.envItem && isKey && seg.key == "name") {
			hide = true
		} else {
			c.below = true // the name itself is visible; anything under it is not
		}
	}

	// Key denylist.
	named := st.set && !st.item && !st.unresolved
	leaf := false
	if named {
		n := ""
		if len(st.key) <= maxCheckedKeyBytes {
			n = normalizeKey(st.key)
		}
		if sensitiveAncestorKey(st.key, st.parent) {
			c.credentialBelow = true
			c.below = true
		}
		if isReference(n) && namesCredential(st.key) {
			c.credentialRef = true
		}
		leaf = sensitiveLeafKey(st.key, st.parent) ||
			(p.last.headers && sensitiveItemName(st.key))
		if valueKeys[n] && c.prev.set {
			switch {
			case c.prev.unresolved:
				leaf = true
			case c.prev.item:
				leaf = leaf || sensitiveItemName(c.prev.key)
			default:
				leaf = leaf || sensitiveLeafKey(c.prev.key, c.prev.parent)
			}
		}
	}

	c.self = hide || selfOnly || leaf
	c.below = c.below || hide
	return c
}

var fieldLikeKeyRE = regexp.MustCompile(`^[a-z][A-Za-z]{0,31}$|^[a-z]+(?:_[a-z]+)*$`)

// fieldLikeKey reports whether a key reads as a schema field name (user,
// clientId, pass) rather than data such as a token or a host used as a key.
func fieldLikeKey(k string) bool { return len(k) <= 32 && fieldLikeKeyRE.MatchString(k) }

// stateOf folds a whole path into its state.
func (w *walk) stateOf(path fieldPath) pathState {
	st := w.root()
	for _, seg := range path {
		st = st.child(seg)
	}
	return st
}

// namesCredential reports whether a reference key refers to a credential:
// with its reference suffix removed, it names one (passwordRef,
// tokenSecretRef, masterKeyRef).
func namesCredential(key string) bool {
	lower := strings.ToLower(key)
	for _, suffix := range []string{"reference", "refs", "ref", "selector"} {
		if strings.HasSuffix(lower, suffix) {
			return sensitiveLeafKey(key[:len(key)-len(suffix)], "")
		}
	}
	return false
}
