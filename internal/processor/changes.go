package processor

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
	"k8s.io/klog/v2"

	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

// Field changes for audit-origin activities.
//
// For update and patch requests the processor records which fields of the
// object changed. The object's state after the write is the audit event's
// responseObject. Its state before the write is used only when it is provably
// the version the write replaced: the request carried a resourceVersion
// precondition naming a version ObjectCache holds (preconditions are assumed
// to be enforced by the API server). Otherwise a patch is described from its
// request body (new values only) and a full update records nothing.
//
// Only an object's content is compared: every top-level field except
// apiVersion, kind, metadata and status (so spec, and data for ConfigMaps),
// plus metadata.labels and metadata.annotations without bookkeeping keys.
// A value is shown only when its field is listed as safe for the object's kind
// (see safeFields); every other value is shown as changed without its
// content, and is never cached in the clear, except list item names that paths
// show (see projectObject). Listed fields are still hidden under keys that name
// credentials (see pathState) and when the value is not a simple,
// safe-looking scalar (see safeScalar). Work is bounded: nesting deeper
// than maxWalkDepth and lists longer than maxWalkListItems are compared as a
// whole, and a write costing more than maxWalkNodes gets no changes.
//
// The code is split across changes*.go: this file holds the entry points and
// projection, changes_path.go field paths, changes_diff.go the differ and
// rendering, changes_request.go request-only changes, changes_fields.go the
// safe fields of each kind, changes_state.go what may be shown at a position
// and changes_redact.go the value shapes and key denylist.

// ChangeSource says where an activity's changes came from.
type ChangeSource string

const (
	// ChangeSourceIneligible means the audit event is not a successful,
	// persisted update or patch of an object, so no changes are recorded.
	ChangeSourceIneligible ChangeSource = ""
	// ChangeSourceCache means the version the write replaced was known, so
	// the changes carry old and new values.
	ChangeSourceCache ChangeSource = "cache"
	// ChangeSourceUnchanged means the write provably changed nothing.
	ChangeSourceUnchanged ChangeSource = "unchanged"
	// ChangeSourceRequest means only the patch body was available, so the
	// changes carry new values only.
	ChangeSourceRequest ChangeSource = "request"
	// ChangeSourceNone means the request was eligible but nothing describes
	// what it changed (a full update with no known previous version).
	ChangeSourceNone ChangeSource = "none"
	// ChangeSourceSkipped means computing the changes was abandoned (too
	// much work, or the result could not be published), so the activity has
	// none.
	ChangeSourceSkipped ChangeSource = "skipped"
)

const (
	// MaxActivityChanges caps the changes recorded on one activity. Past the
	// cap, the last entry says how many more there were.
	MaxActivityChanges = 50
	// maxWalkDepth bounds how deep objects are walked; deeper subtrees are
	// compared as a whole.
	maxWalkDepth = 64
	// maxWalkListItems bounds how long a list is walked item by item; longer
	// lists are compared as a whole.
	maxWalkListItems = 1000
	// maxWalkNodes bounds the work spent on one write (object nodes, patch
	// operations and path segments visited); past it, changes are abandoned.
	maxWalkNodes = 200000
)

// walk carries what every traversal needs: whether the object is a Secret,
// the safe fields of its kind, and the remaining work budget.
type walk struct {
	secret bool
	fields *fieldNode
	left   int
}

// newWalk starts a walk over an audited object. A nil ref shows no values.
func newWalk(ref *auditv1.ObjectReference) *walk {
	return &walk{secret: isSecretResource(ref), fields: safeFieldsFor(ref), left: maxWalkNodes}
}

// root returns the state of the object itself, before any path segment.
func (w *walk) root() pathState {
	return pathState{secret: w.secret, fields: w.fields, envAt: -1}
}

// spend uses n units of the budget and reports whether any is left.
func (w *walk) spend(n int) bool {
	w.left -= n
	return w.left >= 0
}

// exhausted reports whether the budget ran out.
func (w *walk) exhausted() bool { return w.left < 0 }

// AuditBodies holds an audit event with its request and response bodies
// decoded on first use, so the cache and the differ decode them once.
// Not safe for concurrent use.
type AuditBodies struct {
	Event *auditv1.Event

	reqDone bool
	req     any

	respDone bool
	resp     map[string]any
	respMeta objectMeta
	respOK   bool

	projDone bool
	proj     map[string]any
	projJSON []byte
}

// NewAuditBodies wraps an audit event.
func NewAuditBodies(audit *auditv1.Event) *AuditBodies {
	return &AuditBodies{Event: audit}
}

// Request returns the decoded request body, or nil.
func (b *AuditBodies) Request() any {
	if !b.reqDone {
		b.reqDone = true
		if b.Event != nil {
			b.req = decodeJSON(rawBytes(b.Event.RequestObject))
		}
	}
	return b.req
}

// Response returns the decoded response body when it is a full object (not
// a Status), with its identifying metadata.
func (b *AuditBodies) Response() (map[string]any, objectMeta, bool) {
	if !b.respDone {
		b.respDone = true
		if b.Event != nil {
			b.resp, b.respMeta, b.respOK = decodeObject(decodeJSON(rawBytes(b.Event.ResponseObject)), b.Event.ObjectRef)
		}
	}
	return b.resp, b.respMeta, b.respOK
}

// projection returns the response object projected for comparison (see
// projectObject) and its JSON, computed once and shared by the cache and the
// differ. It reports false when there is no object or projecting it took too
// much work.
func (b *AuditBodies) projection() (map[string]any, []byte, bool) {
	if !b.projDone {
		b.projDone = true
		obj, _, ok := b.Response()
		if !ok {
			return nil, nil, false
		}
		w := newWalk(b.Event.ObjectRef)
		proj := projectWith(w, obj)
		if w.exhausted() {
			return nil, nil, false
		}
		data, err := json.Marshal(proj)
		if err != nil {
			return nil, nil, false
		}
		b.proj, b.projJSON = proj, data
	}
	return b.proj, b.projJSON, b.proj != nil
}

// responseSize is the size of the raw response body.
func (b *AuditBodies) responseSize() int {
	if b.Event == nil {
		return 0
	}
	return len(rawBytes(b.Event.ResponseObject))
}

// ComputeAuditChanges is ComputeChanges for a bare audit event.
func ComputeAuditChanges(audit *auditv1.Event, cache *ObjectCache) ([]v1alpha1.ActivityChange, ChangeSource) {
	return ComputeChanges(NewAuditBodies(audit), cache)
}

// ComputeChanges returns the field-level changes an update or patch audit
// event made, best effort, and where they came from. Events that are not a
// successful, persisted update or patch of an object itself (no subresource,
// no dry run) return ChangeSourceIneligible. cache may be nil. It never
// panics: a failure returns ChangeSourceSkipped.
func ComputeChanges(b *AuditBodies, cache *ObjectCache) (changes []v1alpha1.ActivityChange, source ChangeSource) {
	defer func() {
		if r := recover(); r != nil {
			klog.ErrorS(fmt.Errorf("%v", r), "Computing activity field changes failed")
			changes, source = nil, ChangeSourceSkipped
		}
	}()
	audit := b.Event
	if !changesEligible(audit) {
		return nil, ChangeSourceIneligible
	}
	w := newWalk(audit.ObjectRef)

	after, afterMeta, hasAfter := b.Response()
	requestRV := validResourceVersion(requestResourceVersion(b.Request()))
	if hasAfter && requestRV != "" && requestRV == validResourceVersion(afterMeta.ResourceVersion) {
		// Applied to version N and returned version N: nothing changed.
		return nil, ChangeSourceUnchanged
	}
	if hasAfter && cache != nil {
		before, result := cache.predecessor(audit, afterMeta, requestRV)
		switch result {
		case predecessorUnchanged:
			return nil, ChangeSourceUnchanged
		case predecessorFound:
			if b.responseSize() <= cache.maxObjectBytes {
				proj, _, ok := b.projection()
				if !ok {
					return nil, ChangeSourceSkipped
				}
				d := &differ{changeSink{walk: w}}
				d.diff(make(fieldPath, 0, maxWalkDepth+1), before, proj, 0)
				if w.exhausted() {
					return nil, ChangeSourceSkipped
				}
				return finishChanges(d.out, d.overflow), ChangeSourceCache
			}
		}
	}

	if audit.Verb == "patch" {
		var doc map[string]any
		if hasAfter {
			doc = after
		}
		if changes, overflow, ok := requestOnlyChanges(w, b.Request(), doc); ok {
			if w.exhausted() {
				return nil, ChangeSourceSkipped
			}
			return finishChanges(changes, overflow), ChangeSourceRequest
		}
	}
	return nil, ChangeSourceNone
}

// changesEligible reports whether an audit event is a successful, persisted
// update or patch of an object (not a subresource such as status or scale,
// not a dry run).
func changesEligible(audit *auditv1.Event) bool {
	if audit == nil || audit.ObjectRef == nil || audit.ObjectRef.Subresource != "" {
		return false
	}
	if audit.Verb != "update" && audit.Verb != "patch" {
		return false
	}
	return auditSucceeded(audit) && !isDryRun(audit)
}

// auditSucceeded reports whether the request completed with a 2xx response.
// Events without a response status are treated as successful.
func auditSucceeded(audit *auditv1.Event) bool {
	if audit.ResponseStatus == nil || audit.ResponseStatus.Code == 0 {
		return true
	}
	return audit.ResponseStatus.Code >= 200 && audit.ResponseStatus.Code < 300
}

// isSecretResource reports whether the audited object is a Secret (any
// resource named "secrets", in any API group), whose content is always
// redacted.
func isSecretResource(ref *auditv1.ObjectReference) bool {
	return ref != nil && ref.Resource == "secrets"
}

// objectMeta is the part of an object that identifies a version.
type objectMeta struct {
	Name            string
	Namespace       string
	UID             string
	ResourceVersion string
	// APIVersion is the group/version the object was served as; versions
	// served as different API versions are not compared.
	APIVersion string
}

// decodeObject checks a decoded audit body is a full Kubernetes object (not a
// Status) and extracts its identifying metadata.
func decodeObject(v any, ref *auditv1.ObjectReference) (map[string]any, objectMeta, bool) {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, objectMeta{}, false
	}
	if kind, _ := obj["kind"].(string); kind == "Status" {
		return nil, objectMeta{}, false
	}
	var meta objectMeta
	if md, ok := obj["metadata"].(map[string]any); ok {
		meta.Name, _ = md["name"].(string)
		meta.Namespace, _ = md["namespace"].(string)
		meta.UID, _ = md["uid"].(string)
		meta.ResourceVersion, _ = md["resourceVersion"].(string)
	}
	meta.APIVersion, _ = obj["apiVersion"].(string)
	if meta.APIVersion == "" && ref != nil && ref.APIVersion != "" {
		meta.APIVersion = ref.APIVersion
		if ref.APIGroup != "" && ref.APIGroup != "core" {
			meta.APIVersion = ref.APIGroup + "/" + ref.APIVersion
		}
	}
	return obj, meta, true
}

// validResourceVersion returns rv, or "" for the empty and "0" versions,
// which name no particular version.
func validResourceVersion(rv string) string {
	if rv == "0" {
		return ""
	}
	return rv
}

// rawBytes returns an audit object's JSON, or nil when it is absent.
func rawBytes(raw *runtime.Unknown) []byte {
	if raw == nil {
		return nil
	}
	return raw.Raw
}

// decodeJSON decodes JSON with json.Number for numbers. It returns nil when
// the input is empty or not valid JSON.
func decodeJSON(data []byte) any {
	if len(data) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	return v
}

// requestResourceVersion returns the resourceVersion precondition of a
// request body, if it is an object that names one. A successful write with a
// precondition was applied to exactly that version.
func requestResourceVersion(body any) string {
	obj, _ := body.(map[string]any)
	md, _ := obj["metadata"].(map[string]any)
	rv, _ := md["resourceVersion"].(string)
	return rv
}

// projectObject returns the parts of an object that changes are computed
// over: every top-level field except apiVersion, kind, metadata and status,
// plus labels and annotations without bookkeeping keys. Only values that may
// be shown (see pathState.shows) are kept as they are; every other value, and
// every key that may not appear in a path (see safeKey), is replaced by a
// keyed digest, so the cache never holds them in clear and changes to them
// stay detectable. Subtrees past the walk limits are digested whole. The
// input is not modified.
//
// The exception is a list item's name: paths are built from it
// (containers[web]), so it stays in clear when it may appear in one (see
// pathState.pathName). It is still hidden as a value, on its own and in the
// summary of a whole list, unless the field is listed.
func projectObject(obj map[string]any, ref *auditv1.ObjectReference) map[string]any {
	return projectWith(newWalk(ref), obj)
}

// projectWith is projectObject within a walk's budget. When the budget runs
// out the result is incomplete and the walk reports exhausted.
func projectWith(w *walk, obj map[string]any) map[string]any {
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		switch k {
		case "apiVersion", "kind", "metadata", "status":
			continue
		}
		out[k] = v
	}
	// Labels and annotations are always present (possibly empty), so adding
	// the first one shows as that key rather than as a whole new map.
	md, _ := obj["metadata"].(map[string]any)
	meta := map[string]any{}
	for _, field := range []string{"labels", "annotations"} {
		m, _ := md[field].(map[string]any)
		meta[field] = withoutNoisyKeys(m)
	}
	out["metadata"] = meta
	projected, ok := digestUnsafe(w, w.root(), out).(map[string]any)
	if !ok {
		w.left = -1 // abandoned
		return map[string]any{}
	}
	return projected
}

// bookkeepingDomains are the API groups whose "activity-" labels and
// annotations are bookkeeping (e.g. networking.datumapis.com/activity-change).
var bookkeepingDomains = []string{".datumapis.com", ".miloapis.com"}

// isNoisyMetadataKey reports whether a label or annotation key is bookkeeping
// that would only clutter a change list: kubectl's last-applied
// configuration, and "activity-" keys of Datum and Milo API groups.
func isNoisyMetadataKey(key string) bool {
	if key == "kubectl.kubernetes.io/last-applied-configuration" {
		return true
	}
	domain, name, ok := strings.Cut(key, "/")
	if !ok || !strings.HasPrefix(name, "activity-") {
		return false
	}
	for _, d := range bookkeepingDomains {
		if strings.HasSuffix(domain, d) {
			return true
		}
	}
	return false
}

func withoutNoisyKeys(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if !isNoisyMetadataKey(k) {
			out[k] = v
		}
	}
	return out
}

// digestPrefix marks a value replaced by its digest. It cannot occur in
// strings from the API, and is never shown.
const digestPrefix = "\x00digest:"

// digestKey keys the digests of sensitive values. It is random per process,
// so digests cannot be matched against guesses outside it.
var digestKey = func() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("activity processor: cannot read random digest key: " + err.Error())
	}
	return key
}()

func hashOf(v any) string {
	mac := hmac.New(sha256.New, digestKey)
	mac.Write([]byte(compactJSON(v)))
	return hex.EncodeToString(mac.Sum(nil)[:12])
}

// digest returns a stable, keyed digest of a value.
func digest(v any) string { return digestPrefix + hashOf(v) }

// credentialDigest is digest for a name that says the value next to it is a
// credential ({key: api_token, value: …}). The marker itself reads as a
// credential name, so that value stays hidden after the name is digested.
func credentialDigest(v any) string { return digestPrefix + "credential:" + hashOf(v) }

// nameDigest is digest for a list item's name. It is told apart from other
// digests because items are matched by it: equal names have equal digests.
func nameDigest(name string) string {
	if sensitiveItemName(name) {
		return nameDigestPrefix + "credential:" + hashOf(name)
	}
	return nameDigestPrefix + hashOf(name)
}

const nameDigestPrefix = digestPrefix + "name:"

// isNameMarker reports whether s stands in for a list item's name.
func isNameMarker(s string) bool { return strings.HasPrefix(s, nameDigestPrefix) }

// isMarker reports whether s is a digest standing in for a value.
func isMarker(s string) bool { return strings.HasPrefix(s, digestPrefix) }

func isDigest(v any) bool {
	s, ok := v.(string)
	return ok && isMarker(s)
}

// digestedWhole reports whether an object or array is past the walk limits,
// so its content is not looked at. st is the state of its position.
func digestedWhole(st pathState, v any) bool {
	list, _ := v.([]any)
	return st.depth >= maxWalkDepth || st.keyBytes > maxPathKeyBytes || len(list) > maxWalkListItems
}

// digestUnsafe returns a copy of v in which every scalar that may not be
// shown, every key that may not appear in a path, and every subtree past the
// walk limits is replaced by its digest. st is the state of v's position.
// When the walk's budget runs out it returns a bare marker and the result
// must be discarded.
func digestUnsafe(w *walk, st pathState, v any) any {
	switch t := v.(type) {
	case map[string]any:
		if !w.spend(len(t) + 1) {
			return digestPrefix
		}
		if digestedWhole(st, t) {
			return digest(t)
		}
		out := make(map[string]any, len(t))
		for k, item := range t {
			if !w.spend(len(k) / 32) {
				return digestPrefix
			}
			key := k
			if !safeKey(k) || (st.credentialBelow && !fieldLikeKey(k)) {
				key = digest(k)
			}
			out[key] = digestUnsafe(w, st.child(keyChild(k, t)), item)
			if name, ok := item.(string); ok && slices.Contains(identityKeys, k) && sensitiveItemName(name) {
				if d, ok := out[key].(string); ok && isMarker(d) && !isNameMarker(d) {
					out[key] = credentialDigest(name)
				}
			}
		}
		return out
	case []any:
		if !w.spend(len(t) + 1) {
			return digestPrefix
		}
		if digestedWhole(st, t) {
			return digest(t)
		}
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = digestUnsafe(w, st.child(indexChild(i, item)), item)
		}
		return out
	case nil:
		return nil
	case string:
		switch {
		case t == "" || st.shows(t):
			return t
		case st.itemName:
			return st.pathName(t)
		}
		return digest(t)
	default:
		if st.shows(t) {
			return t
		}
		return digest(t)
	}
}
