package processor

import (
	"reflect"
	"sort"
	"strings"
)

// requestOnlyChanges lists the fields a patch set, from its body alone: one
// entry per add, replace or remove operation of a JSON patch, one per leaf of
// a merge or strategic merge patch (items of name-keyed lists as [name]).
// These are the fields the patch set, not necessarily fields that changed: a
// server-side apply restates every field its manager owns, unchanged or not.
// Old values are unknown, so they are left empty.
//
// doc, when non-nil, is the object after the patch. An entry is kept only if
// the object ended up that way (the value set, the field removed), so values
// the server overrode or ignored are left out. Where
// the object cannot confirm a change (no object, or a JSON patch index into
// an array the patch restructured), the field is kept with its value hidden.
// It returns the changes, how many more were counted but not rendered, and
// whether the body was a patch at all. All work is charged to w.
func requestOnlyChanges(w *walk, body any, doc map[string]any) ([]change, int, bool) {
	var docAny any
	if doc != nil {
		docAny = doc
	}
	switch body := body.(type) {
	case []any:
		return jsonPatchChanges(w, body, docAny)
	case map[string]any:
		sink := &changeSink{walk: w}
		flattenMergePatch(sink, make(fieldPath, 0, maxWalkDepth+1), body, docAny, docAny != nil)
		return sink.out, sink.overflow, true
	}
	return nil, 0, false
}

// jsonPatchChanges describes a JSON patch. Once MaxActivityChanges changes
// are held, remaining operations are only counted.
func jsonPatchChanges(w *walk, ops []any, doc any) ([]change, int, bool) {
	for _, item := range ops {
		if _, ok := item.(map[string]any); !ok {
			return nil, 0, false
		}
	}
	shape := newPatchShape(w, ops)
	var out []change
	overflow := 0
	for _, item := range ops {
		if !w.spend(1) {
			break
		}
		op := item.(map[string]any)
		kind, _ := op["op"].(string)
		pointer, _ := op["path"].(string)
		value := op["value"]
		switch kind {
		case "add", "replace":
		case "remove":
			value = nil
		default:
			continue // test, move, copy
		}
		parts, ok := pointerSegments(pointer)
		if !ok || !w.spend(len(parts)) {
			continue
		}
		if len(parts) == 0 {
			// The whole object: describe it like a merge patch.
			if m, ok := value.(map[string]any); ok {
				sink := &changeSink{walk: w}
				flattenMergePatch(sink, make(fieldPath, 0, maxWalkDepth+1), m, doc, doc != nil)
				out = append(out, sink.out...)
				overflow += sink.overflow
			}
			continue
		}
		if len(out) >= MaxActivityChanges {
			if countablePointer(parts) {
				overflow++
			}
			continue
		}
		path, target, ok := resolvePointer(parts, doc, value, shape)
		if !ok {
			continue
		}
		value, ok = filterContentValue(path, value)
		if !ok {
			continue
		}
		switch {
		case kind == "remove":
			if target.resolved && target.found {
				continue // still there: overridden
			}
			out = append(out, change{path: path})
		case !target.resolved:
			out = append(out, change{path: path, new: hiddenValue})
		case target.found && reflect.DeepEqual(value, target.value):
			out = append(out, change{path: path, new: renderValue(w, path, value)})
		}
	}
	return out, overflow, true
}

// countablePointer applies filterContentValue's rules to raw pointer
// segments, for operations that are only counted.
func countablePointer(parts []string) bool {
	if len(parts) == 0 || len(parts) > maxWalkDepth {
		return false
	}
	switch parts[0] {
	case "apiVersion", "kind", "status":
		return false
	case "metadata":
		if len(parts) < 2 || (parts[1] != "labels" && parts[1] != "annotations") {
			return false
		}
		return len(parts) == 2 || !isNoisyMetadataKey(parts[2])
	}
	return true
}

// filterContentValue applies the projection rules to a request path: it drops
// apiVersion, kind, status and metadata other than labels and annotations, and
// bookkeeping labels and annotations. A whole labels or annotations map is
// returned without its bookkeeping keys.
func filterContentValue(path fieldPath, value any) (any, bool) {
	if len(path) == 0 || path[0].kind != segKey {
		return nil, false
	}
	switch path[0].key {
	case "apiVersion", "kind", "status":
		return nil, false
	case "metadata":
		if len(path) < 2 || path[1].kind != segKey || (path[1].key != "labels" && path[1].key != "annotations") {
			return nil, false
		}
		if len(path) == 2 {
			if m, ok := value.(map[string]any); ok {
				return withoutNoisyKeys(m), true
			}
			return value, true
		}
		if path[2].kind == segKey && isNoisyMetadataKey(path[2].key) {
			return nil, false
		}
	}
	return value, true
}

// docNode is the part of the patched object that matches the patch position
// being flattened. found is false when the object has nothing there; checked
// is false when there is no object to check against at all.
type docNode struct {
	value   any
	found   bool
	checked bool
}

func (n docNode) field(k string) docNode {
	if !n.checked {
		return n
	}
	m, ok := n.value.(map[string]any)
	if !ok {
		return docNode{checked: true}
	}
	v, found := m[k]
	return docNode{value: v, found: found, checked: true}
}

// flattenMergePatch turns a merge patch into one change per leaf, in path
// order, walking the patched object (doc) alongside. Lists whose items all
// have a unique name are expanded item by item as [name] (a strategic merge
// patch merges them by name); other lists are one change with their JSON.
// Strategic merge directives ($patch, $setElementOrder/…, …) are not changes
// themselves; an item with "$patch": "delete" is a removal. Once the sink is
// full, leaves are only counted.
func flattenMergePatch(sink *changeSink, path fieldPath, m map[string]any, doc any, hasDoc bool) {
	flattenMerge(sink, path, newPathState(sink.walk.secret), m, docNode{value: doc, found: hasDoc, checked: hasDoc}, 0)
}

func flattenMerge(sink *changeSink, path fieldPath, st pathState, m map[string]any, doc docNode, depth int) {
	if !sink.walk.spend(len(m) + 1) {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		if !strings.HasPrefix(k, "$") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !sink.walk.spend(len(k) / 32) {
			return
		}
		seg := keyChild(k, m)
		child := append(path, seg)
		childSt := st.child(seg)
		childDoc := doc.field(k)
		v, ok := filterContentValue(child, m[k])
		if !ok {
			// A metadata object holds labels and annotations further down.
			if len(child) == 1 && k == "metadata" {
				if sub, ok := m[k].(map[string]any); ok {
					flattenMerge(sink, child, childSt, sub, childDoc, depth+1)
				}
			}
			continue
		}
		if depth+1 < maxWalkDepth && childSt.keyBytes <= maxPathKeyBytes {
			switch sub := v.(type) {
			case map[string]any:
				if len(sub) > 0 {
					flattenMerge(sink, child, childSt, sub, childDoc, depth+1)
					continue
				}
				if orig, _ := m[k].(map[string]any); len(orig) > 0 {
					continue // only bookkeeping keys
				}
			case []any:
				if len(sub) <= maxWalkListItems {
					if named, ok := patchListByName(sub, childSt); ok {
						flattenNamedList(sink, child, childSt, named, childDoc, depth+1)
						continue
					}
				}
			}
		}
		addRequestChange(sink, child, v, childDoc)
	}
}

// patchListByName indexes a patch list by its items' names when every item
// is an object with a unique, non-empty string name that may be shown at its
// position (st is the list's state). The cache digests the other names, so
// it compares such lists by index; refusing them here keeps both paths the
// same.
func patchListByName(list []any, st pathState) (map[string]map[string]any, bool) {
	if len(list) == 0 {
		return nil, false
	}
	out := make(map[string]map[string]any, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		name, ok := m["name"].(string)
		if !ok || name == "" || isMarker(name) {
			return nil, false
		}
		if !shownInClear(st.child(nameSeg(name)).child(keySeg("name")).self, name) {
			return nil, false
		}
		if _, dup := out[name]; dup {
			return nil, false
		}
		out[name] = m
	}
	return out, true
}

func flattenNamedList(sink *changeSink, path fieldPath, st pathState, items map[string]map[string]any, doc docNode, depth int) {
	if !sink.walk.spend(len(items) + 1) {
		return
	}
	// Index the object's list by name once.
	var docItems map[string]any
	if doc.checked && !sink.full() {
		docItems = map[string]any{}
		if list, ok := doc.value.([]any); ok {
			for _, item := range list {
				if m, ok := item.(map[string]any); ok {
					if name, ok := m["name"].(string); ok {
						docItems[name] = m
					}
				}
			}
		}
	}
	names := make([]string, 0, len(items))
	for name := range items {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		item := items[name]
		child := append(path, nameSeg(name))
		childSt := st.child(nameSeg(name))
		childDoc := docNode{checked: false}
		if docItems != nil {
			v, found := docItems[name]
			childDoc = docNode{value: v, found: found, checked: true}
		}
		if directive, _ := item["$patch"].(string); directive == "delete" {
			addRequestChange(sink, child, nil, childDoc)
			continue
		}
		rest := make(map[string]any, len(item))
		for k, v := range item {
			if k != "name" && !strings.HasPrefix(k, "$") {
				rest[k] = v
			}
		}
		if len(rest) > 0 {
			flattenMerge(sink, child, childSt, rest, childDoc, depth)
		}
	}
}

// addRequestChange records a new-value-only change (a removal when value is
// nil), unless the patched object shows the patch did not leave it that way.
// Once the sink is full the change is only counted, without that check.
func addRequestChange(sink *changeSink, path fieldPath, value any, doc docNode) {
	if sink.full() {
		sink.overflow++
		return
	}
	// A Secret's stringData is folded into data, so the object never shows it.
	stringData := sink.walk.secret && len(path) > 0 && path[0].key == "stringData"
	checked := doc.checked && !stringData
	if checked {
		if value == nil {
			if doc.found && doc.value != nil {
				return
			}
		} else if !doc.found || !reflect.DeepEqual(value, doc.value) {
			return
		}
	}
	switch {
	case value == nil:
		sink.out = append(sink.out, change{path: path.clone()})
	case !checked:
		sink.out = append(sink.out, change{path: path.clone(), new: hiddenValue})
	default:
		sink.add(path, nil, value)
	}
}
