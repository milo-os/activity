package processor

import (
	"bytes"
	"container/list"
	"fmt"
	"hash/fnv"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
	"k8s.io/klog/v2"
)

const (
	// DefaultObjectCacheSize is the default number of objects ObjectCache keeps.
	DefaultObjectCacheSize = 10000
	// DefaultObjectCacheMaxBytes is the default memory budget of ObjectCache.
	DefaultObjectCacheMaxBytes int64 = 64 << 20
	// DefaultObjectCacheMaxObjectBytes is the default size above which an
	// object version is not cached.
	DefaultObjectCacheMaxObjectBytes = 64 << 10
)

// versionsPerObject is how many recent versions ObjectCache keeps per object.
// More than one lets a write that is processed late, after a newer write to
// the same object, still find the version it replaced.
const versionsPerObject = 2

// versionOverheadBytes approximates the bookkeeping cost of one cached
// version beyond its content.
const versionOverheadBytes = 128

// projectedSizeFactor is how much larger than MaxObjectBytes a version's
// compared content may be: short hidden values grow when digested.
const projectedSizeFactor = 2

// ObjectCacheOptions bounds an ObjectCache.
type ObjectCacheOptions struct {
	// MaxEntries is the number of objects kept. Zero or less disables the
	// cache.
	MaxEntries int
	// MaxBytes is the approximate memory budget; least recently used
	// objects are evicted to stay under it. Zero or less means
	// DefaultObjectCacheMaxBytes.
	MaxBytes int64
	// MaxObjectBytes is the largest audit response body an object version is
	// kept from; larger ones are not decoded or cached, and not diffed. The
	// content kept may be up to projectedSizeFactor times as large. Zero or
	// less means DefaultObjectCacheMaxObjectBytes.
	MaxObjectBytes int
}

// ObjectCache remembers the latest versions of recently written objects, as
// seen in audit events' response objects, so an update can be compared with
// the version it replaced.
//
// A cached version is only used as the "before" state when it is provably the
// version a write replaced: the request named it in a resourceVersion
// precondition. Replicas share the audit stream, so each sees only some
// writes, and workers process writes out of order; without that proof, the
// newest cached version may be several writes old, and diffing against it
// would attribute other actors' changes to this one. Strict ordering would
// need audit events routed per object (subjects partitioned by object key).
//
// Only the compared content is stored (see projectObject), with every value
// that may not be shown replaced by its digest. The cache is bounded by
// entries and bytes and local to one replica. Safe for concurrent use; a nil
// *ObjectCache is a valid cache that remembers nothing. It is a
// prometheus.Collector reporting its size.
type ObjectCache struct {
	mu             sync.Mutex
	ll             *list.List // of *cachedObject, most recently used first
	items          map[string]*list.Element
	bytes          int64
	maxEntries     int
	maxBytes       int64
	maxObjectBytes int
}

type cachedObject struct {
	key      string
	uid      string
	versions []objectVersion // oldest first
	size     int64
}

// objectVersion is one compared content of an object, with the
// resourceVersions that carried it. Writes that leave the compared content
// alone (a controller's status updates) add resourceVersions to the same
// version instead of pushing older contents out of the window.
type objectVersion struct {
	apiVersion string
	content    []byte // projectObject output, as JSON
	revisions  []revision
	latest     time.Time
}

// revision is one resourceVersion of an object.
type revision struct {
	resourceVersion string
	// producer and at identify the write believed to have produced this
	// resourceVersion: one that provably changed the object (proven), else
	// the earliest seen returning it. Other writes returning it were no-ops.
	// producer is a hash of the Audit-ID, which clients can choose and make
	// arbitrarily long.
	producer uint64
	proven   bool
	at       time.Time
}

// revisionsPerVersion bounds the resourceVersions remembered per content.
const revisionsPerVersion = 16

// revisionOverheadBytes approximates the cost of one revision beyond its
// resourceVersion.
const revisionOverheadBytes = 48

func (o *cachedObject) recomputeSize() {
	o.size = int64(len(o.key) + len(o.uid))
	for _, v := range o.versions {
		o.size += int64(len(v.content)+len(v.apiVersion)) + versionOverheadBytes
		for _, r := range v.revisions {
			o.size += int64(len(r.resourceVersion)) + revisionOverheadBytes
		}
	}
}

// addRevision records a resourceVersion of this content, keeping the most
// recent revisionsPerVersion.
func (v *objectVersion) addRevision(r revision) {
	v.revisions = append(v.revisions, r)
	sort.SliceStable(v.revisions, func(i, j int) bool { return v.revisions[i].at.Before(v.revisions[j].at) })
	if len(v.revisions) > revisionsPerVersion {
		v.revisions = v.revisions[len(v.revisions)-revisionsPerVersion:]
	}
	if r.at.After(v.latest) {
		v.latest = r.at
	}
}

// auditIDHash identifies an audit event in the cache.
func auditIDHash(id types.UID) uint64 {
	h := fnv.New64a()
	h.Write([]byte(id))
	return h.Sum64()
}

// provesChange reports whether a write's own precondition and response show
// it produced a new version: applied to one version, it returned another.
func provesChange(requestRV, afterRV string) bool {
	requestRV, afterRV = validResourceVersion(requestRV), validResourceVersion(afterRV)
	return requestRV != "" && afterRV != "" && requestRV != afterRV
}

// NewObjectCache returns a cache holding up to size objects within the
// default byte budgets, or nil (a cache that remembers nothing) when size is
// not positive.
func NewObjectCache(size int) *ObjectCache {
	return NewObjectCacheWithOptions(ObjectCacheOptions{MaxEntries: size})
}

// NewObjectCacheWithOptions returns a cache with the given bounds, or nil
// when MaxEntries is not positive.
func NewObjectCacheWithOptions(opts ObjectCacheOptions) *ObjectCache {
	if opts.MaxEntries <= 0 {
		return nil
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = DefaultObjectCacheMaxBytes
	}
	if opts.MaxObjectBytes <= 0 {
		opts.MaxObjectBytes = DefaultObjectCacheMaxObjectBytes
	}
	return &ObjectCache{
		ll:             list.New(),
		items:          map[string]*list.Element{},
		maxEntries:     opts.MaxEntries,
		maxBytes:       opts.MaxBytes,
		maxObjectBytes: opts.MaxObjectBytes,
	}
}

// Len returns the number of objects cached.
func (c *ObjectCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}

// Bytes returns the approximate memory the cached versions take.
func (c *ObjectCache) Bytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

// Observe is ObserveBodies for a bare audit event.
func (c *ObjectCache) Observe(audit *auditv1.Event) {
	c.ObserveBodies(NewAuditBodies(audit))
}

// ObserveBodies records the object version an audit event's response
// carries. It takes successful create, update and patch requests on the
// object or its status subresource; a successful delete forgets the object.
// Everything else (reads, failures, dry runs, other subresources) is ignored,
// as are versions larger than the per-object limit. It never panics.
func (c *ObjectCache) ObserveBodies(b *AuditBodies) {
	defer func() {
		if r := recover(); r != nil {
			klog.ErrorS(fmt.Errorf("%v", r), "Caching an object version for activity field changes failed")
		}
	}()
	audit := b.Event
	if c == nil || audit == nil || audit.ObjectRef == nil || !auditSucceeded(audit) || isDryRun(audit) {
		return
	}
	if audit.Stage != "" && audit.Stage != auditv1.StageResponseComplete {
		return
	}
	switch audit.ObjectRef.Subresource {
	case "", "status":
	default:
		return // scale and friends return a different kind
	}

	switch audit.Verb {
	case "delete":
		if audit.ObjectRef.Subresource != "" || audit.ObjectRef.Name == "" {
			return
		}
		c.mu.Lock()
		c.removeLocked(objectKey(audit, objectMeta{}))
		c.mu.Unlock()
		return
	case "create", "update", "patch":
	default:
		return
	}

	// Check the raw size first, so oversized (or pathologically nested)
	// objects are never decoded or projected for the cache.
	if b.responseSize() > c.maxObjectBytes {
		return
	}
	_, meta, ok := b.Response()
	if !ok || validResourceVersion(meta.ResourceVersion) == "" || meta.UID == "" {
		return // a version that can never be proven a predecessor
	}
	key := objectKey(audit, meta)
	_, content, ok := b.projection()
	if !ok || len(content) > projectedSizeFactor*c.maxObjectBytes {
		return
	}
	rev := revision{
		resourceVersion: meta.ResourceVersion,
		producer:        auditIDHash(audit.AuditID),
		at:              auditTime(audit),
	}
	// A create always produces its version; other writes prove it only by
	// a precondition naming another version.
	rev.proven = audit.Verb == "create" || provesChange(requestResourceVersion(b.Request()), meta.ResourceVersion)
	v := objectVersion{apiVersion: meta.APIVersion, content: content}
	v.addRevision(rev)

	c.mu.Lock()
	defer c.mu.Unlock()
	el, found := c.items[key]
	if !found {
		entry := &cachedObject{key: key, uid: meta.UID, versions: []objectVersion{v}}
		entry.recomputeSize()
		c.items[key] = c.ll.PushFront(entry)
		c.bytes += entry.size
		c.evictLocked()
		return
	}
	c.ll.MoveToFront(el)
	entry := el.Value.(*cachedObject)
	oldSize := entry.size
	switch {
	case entry.uid != meta.UID:
		// A different incarnation of the object. Replace it only if this
		// version is newer than everything cached.
		if newest := entry.versions[len(entry.versions)-1]; !rev.at.After(newest.latest) {
			return
		}
		entry.uid = meta.UID
		entry.versions = []objectVersion{v}
	default:
		if c.mergeRevisionLocked(entry, v, rev) {
			break
		}
		entry.versions = append(entry.versions, v)
		sort.SliceStable(entry.versions, func(i, j int) bool { return entry.versions[i].latest.Before(entry.versions[j].latest) })
		if len(entry.versions) > versionsPerObject {
			entry.versions = entry.versions[len(entry.versions)-versionsPerObject:]
		}
	}
	entry.recomputeSize()
	c.bytes += entry.size - oldSize
	c.evictLocked()
}

// mergeRevisionLocked folds a revision into the cached versions when its
// resourceVersion or its content is already there, and reports whether it
// did.
func (c *ObjectCache) mergeRevisionLocked(entry *cachedObject, v objectVersion, rev revision) bool {
	for i := range entry.versions {
		have := &entry.versions[i]
		if have.apiVersion != v.apiVersion {
			continue
		}
		for j := range have.revisions {
			r := &have.revisions[j]
			if r.resourceVersion != rev.resourceVersion {
				continue
			}
			// The same resourceVersion from another write (or redelivered).
			// Its producer is a write that provably changed the object,
			// else the earliest; the others were no-ops returning it.
			if r.producer != rev.producer && !r.proven && (rev.proven || rev.at.Before(r.at)) {
				r.at, r.producer, r.proven = rev.at, rev.producer, rev.proven
			}
			return true
		}
	}
	for i := range entry.versions {
		have := &entry.versions[i]
		if have.apiVersion == v.apiVersion && bytes.Equal(have.content, v.content) {
			have.addRevision(rev)
			return true
		}
	}
	return false
}

func (c *ObjectCache) removeLocked(key string) {
	if el, ok := c.items[key]; ok {
		c.bytes -= el.Value.(*cachedObject).size
		c.ll.Remove(el)
		delete(c.items, key)
	}
}

// evictLocked drops least recently used objects until the cache is within
// its entry and byte budgets.
func (c *ObjectCache) evictLocked() {
	for c.ll.Len() > 0 && (c.ll.Len() > c.maxEntries || c.bytes > c.maxBytes) {
		c.removeLocked(c.ll.Back().Value.(*cachedObject).key)
	}
}

type predecessorResult int

const (
	predecessorUnknown predecessorResult = iota
	// predecessorFound: the version the write replaced is known.
	predecessorFound
	// predecessorUnchanged: the write returned a version already cached
	// from another write, so it changed nothing.
	predecessorUnchanged
)

// predecessor looks up the version an audited write replaced, among cached
// versions of the same object incarnation (both sides must carry a uid)
// served as the same API version:
//
//   - found, when the request's resourceVersion precondition (requestRV)
//     names a cached version: a write that succeeded with that precondition
//     was applied to exactly that version;
//   - unchanged, when the write returned a version another write provably
//     produced (a create, or a write whose precondition named a different
//     version), so this write was a no-op. A write whose own precondition
//     and response prove it changed the object is never unchanged;
//
// Trusting Old values rests on one assumption: the API server enforces
// resourceVersion preconditions, so a write that succeeded with one really
// was applied to that version. That holds for etcd-backed resources and CRDs.
// Before adding ActivityPolicies for resources served by aggregated API
// servers or custom storage, check that they enforce preconditions;
// otherwise Old values for those resources may come from the wrong version.
//   - unknown otherwise.
//
// Empty and "0" resourceVersions name no version and never match.
func (c *ObjectCache) predecessor(audit *auditv1.Event, after objectMeta, requestRV string) (map[string]any, predecessorResult) {
	if c == nil {
		return nil, predecessorUnknown
	}
	requestRV = validResourceVersion(requestRV)
	afterRV := validResourceVersion(after.ResourceVersion)
	self := auditIDHash(audit.AuditID)
	changed := provesChange(requestRV, afterRV)

	c.mu.Lock()
	var content []byte
	result := predecessorUnknown
	if el, found := c.items[objectKey(audit, after)]; found && after.UID != "" {
		c.ll.MoveToFront(el)
		entry := el.Value.(*cachedObject)
		if entry.uid == after.UID {
		versions:
			for _, v := range entry.versions {
				if v.apiVersion != after.APIVersion && v.apiVersion != "" && after.APIVersion != "" {
					continue
				}
				for _, r := range v.revisions {
					// Unchanged only against a write that provably produced
					// this version; timestamps across API servers prove
					// nothing.
					if !changed && afterRV != "" && r.resourceVersion == afterRV && r.producer != self && r.proven {
						content, result = nil, predecessorUnchanged
						break versions
					}
					if requestRV != "" && r.resourceVersion == requestRV {
						content, result = v.content, predecessorFound
					}
				}
			}
		}
	}
	c.mu.Unlock()

	if result != predecessorFound {
		return nil, result
	}
	before, ok := decodeJSON(content).(map[string]any)
	if !ok {
		return nil, predecessorUnknown
	}
	return before, predecessorFound
}

var (
	objectCacheBytesDesc = prometheus.NewDesc(
		"activity_processor_change_cache_bytes",
		"Approximate bytes held by the object cache used for activity field changes",
		nil, nil,
	)
	objectCacheObjectsDesc = prometheus.NewDesc(
		"activity_processor_change_cache_objects",
		"Objects held by the object cache used for activity field changes",
		nil, nil,
	)
)

// Describe implements prometheus.Collector.
func (c *ObjectCache) Describe(ch chan<- *prometheus.Desc) {
	ch <- objectCacheBytesDesc
	ch <- objectCacheObjectsDesc
}

// Collect implements prometheus.Collector.
func (c *ObjectCache) Collect(ch chan<- prometheus.Metric) {
	if c == nil {
		return
	}
	c.mu.Lock()
	bytes, objects := c.bytes, c.ll.Len()
	c.mu.Unlock()
	ch <- prometheus.MustNewConstMetric(objectCacheBytesDesc, prometheus.GaugeValue, float64(bytes))
	ch <- prometheus.MustNewConstMetric(objectCacheObjectsDesc, prometheus.GaugeValue, float64(objects))
}

// objectKey identifies an object across writes: tenant, API group, resource,
// namespace and name. The uid is kept on the entry instead, so a delete can
// forget the object without knowing it and a recreated object never compares
// with its predecessor.
func objectKey(audit *auditv1.Event, meta objectMeta) string {
	ref := audit.ObjectRef
	tenant := ExtractTenant(audit.User)
	name := ref.Name
	if name == "" {
		name = meta.Name
	}
	namespace := ref.Namespace
	if namespace == "" {
		namespace = meta.Namespace
	}
	group := ref.APIGroup
	if group == "core" {
		group = ""
	}
	return strings.Join([]string{tenant.Type, tenant.Name, group, ref.Resource, namespace, name}, "\x00")
}

// auditTime is when the audited request completed.
func auditTime(audit *auditv1.Event) time.Time {
	if !audit.StageTimestamp.IsZero() {
		return audit.StageTimestamp.Time
	}
	return audit.RequestReceivedTimestamp.Time
}

// isDryRun reports whether the request was a dry run, which persists
// nothing: its dryRun query parameter is set. A request URI that cannot be
// parsed is treated as a dry run.
func isDryRun(audit *auditv1.Event) bool {
	u, err := url.ParseRequestURI(audit.RequestURI)
	if err != nil {
		return audit.RequestURI != ""
	}
	for _, v := range u.Query()["dryRun"] {
		if v != "" {
			return true
		}
	}
	return false
}
