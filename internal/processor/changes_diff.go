package processor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"

	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

const (
	// maxStructuredValueBytes caps the summary of an added or removed object
	// or array.
	maxStructuredValueBytes = 256
	// maxChangesBytes caps the JSON size of an activity's changes, so an
	// activity always fits a NATS message.
	maxChangesBytes = 32 << 10
	// moreChangesField is the Field of the entry that stands in for the
	// changes past MaxActivityChanges.
	moreChangesField = "…"
	ellipsis         = "…"
)

type change struct {
	path     fieldPath
	old, new string
}

// changeSink collects changes, rendering the first MaxActivityChanges and
// only counting the rest. Producers that emit in path order (the differ, the
// merge patch flattener) thereby never render changes that will be dropped.
type changeSink struct {
	walk     *walk
	out      []change
	overflow int
}

// full reports whether further changes will only be counted.
func (s *changeSink) full() bool { return len(s.out) >= MaxActivityChanges }

// add records a change at path from old to new (nil for absent).
func (s *changeSink) add(path fieldPath, old, new any) {
	if s.full() {
		s.overflow++
		return
	}
	o, n := renderValue(s.walk, path, old), renderValue(s.walk, path, new)
	if o == "" && n == "" {
		return // invisible once rendered (null to empty string)
	}
	s.out = append(s.out, change{path: path.clone(), old: o, new: n})
}

// differ compares two projected objects in path order.
type differ struct {
	changeSink
}

func newDiffer(ref *auditv1.ObjectReference) *differ { return &differ{changeSink{walk: newWalk(ref)}} }

func (d *differ) diff(path fieldPath, a, b any, depth int) {
	if !d.walk.spend(1) {
		return
	}
	if depth < maxWalkDepth {
		switch av := a.(type) {
		case map[string]any:
			if bv, ok := b.(map[string]any); ok {
				d.diffMaps(path, av, bv, depth)
				return
			}
		case []any:
			if bv, ok := b.([]any); ok && len(av) <= maxWalkListItems && len(bv) <= maxWalkListItems {
				d.diffLists(path, av, bv, depth)
				return
			}
		}
	}
	if !reflect.DeepEqual(a, b) {
		d.add(path, a, b)
	}
}

func (d *differ) diffMaps(path fieldPath, a, b map[string]any, depth int) {
	for _, k := range unionKeys(a, b) {
		av, inA := a[k]
		bv, inB := b[k]
		child := append(path, keyChild(k, a, b))
		switch {
		case inA && inB:
			d.diff(child, av, bv, depth+1)
		case inA:
			d.add(child, av, nil)
		default:
			d.add(child, nil, bv)
		}
	}
}

func (d *differ) diffLists(path fieldPath, a, b []any, depth int) {
	if an, bn, ok := namedItems(a, b); ok {
		for _, name := range unionKeys(an, bn) {
			av, inA := an[name]
			bv, inB := bn[name]
			child := append(path, nameSeg(name))
			switch {
			case inA && inB:
				d.diff(child, av, bv, depth+1)
			case inA:
				d.add(child, av, nil)
			default:
				d.add(child, nil, bv)
			}
		}
		return
	}
	for i := 0; i < len(a) || i < len(b); i++ {
		var av, bv any
		if i < len(a) {
			av = a[i]
		}
		if i < len(b) {
			bv = b[i]
		}
		child := append(path, indexChild(i, bv, av))
		switch {
		case i < len(a) && i < len(b):
			d.diff(child, av, bv, depth+1)
		case i < len(a):
			d.add(child, av, nil)
		default:
			d.add(child, nil, bv)
		}
	}
}

// namedItems indexes two lists by their items' name field when every item of
// both is an object with a non-empty string name that is unique in its list.
// Names that may not appear in a path are matched by their digest.
func namedItems(a, b []any) (map[string]any, map[string]any, bool) {
	if len(a) == 0 && len(b) == 0 {
		return nil, nil, false
	}
	an, ok := indexByName(a)
	if !ok {
		return nil, nil, false
	}
	bn, ok := indexByName(b)
	if !ok {
		return nil, nil, false
	}
	return an, bn, true
}

func indexByName(list []any) (map[string]any, bool) {
	out := make(map[string]any, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		name, ok := m["name"].(string)
		if !ok || name == "" || (isMarker(name) && !isNameMarker(name)) {
			return nil, false // other digests stand for a name that is no string
		}
		if _, dup := out[name]; dup {
			return nil, false
		}
		out[name] = m
	}
	return out, true
}

func unionKeys(a, b map[string]any) []string {
	keys := make([]string, 0, len(a)+len(b))
	for k := range a {
		keys = append(keys, k)
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// renderValue renders a value for a change: absent values as empty, objects
// and arrays as a summary of their keys or item names, scalars as plain text
// (strings unquoted, numbers and booleans as JSON) when they may be shown
// (see pathState.shows), and every other value as hiddenValue.
func renderValue(w *walk, path fieldPath, v any) string {
	st := w.stateOf(path)
	switch v.(type) {
	case nil:
		return ""
	case map[string]any, []any:
		if digestedWhole(st, v) {
			return hiddenValue // the cache has no summary to show either
		}
		return summarize(v, st)
	}
	if !st.shows(v) {
		if v == "" {
			return ""
		}
		return hiddenValue
	}
	return renderScalar(v)
}

func renderScalar(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return compactJSON(v)
	}
}

func compactJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprintf("%v", v)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// truncate cuts s to at most max bytes on a rune boundary, marking the cut.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

// finishChanges sorts changes by path and applies MaxActivityChanges and
// maxChangesBytes; extra counts changes past the ones given that were not
// rendered. Changes that do not fit are folded into a final entry saying how
// many more there were.
func finishChanges(changes []change, extra int) []v1alpha1.ActivityChange {
	if len(changes) == 0 {
		return nil
	}
	sort.SliceStable(changes, func(i, j int) bool { return lessPath(changes[i].path, changes[j].path) })
	total := len(changes) + extra
	// Room for the closing entry and the array's own punctuation.
	const reserve = 128
	out := make([]v1alpha1.ActivityChange, 0, min(total, MaxActivityChanges))
	size := 2
	for i, c := range changes {
		entry := v1alpha1.ActivityChange{Field: c.path.String(), Old: c.old, New: c.new}
		entrySize := jsonSize(entry) + 1
		lastSlot := total > MaxActivityChanges && i == MaxActivityChanges-1
		if lastSlot || size+entrySize > maxChangesBytes-reserve {
			out = append(out, v1alpha1.ActivityChange{
				Field: moreChangesField,
				New:   fmt.Sprintf("%d more changes not shown", total-i),
			})
			break
		}
		out = append(out, entry)
		size += entrySize
	}
	return out
}

// jsonSize is the size of v marshalled as JSON.
func jsonSize(v any) int {
	data, err := json.Marshal(v)
	if err != nil {
		return maxChangesBytes
	}
	return len(data)
}
