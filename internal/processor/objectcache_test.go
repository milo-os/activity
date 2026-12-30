package processor

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
)

// predecessorA returns spec.a of the cached version named by requestRV for
// the object ev writes, or "" when none is found.
func predecessorA(c *ObjectCache, ev *auditv1.Event, requestRV string) string {
	_, meta, _ := NewAuditBodies(ev).Response()
	before, result := c.predecessor(ev, meta, requestRV)
	if result != predecessorFound {
		return ""
	}
	spec, _ := before["spec"].(map[string]any)
	return fmt.Sprint(spec["a"])
}

func objectJSON(name, uid, rv string, a int) string {
	return fmt.Sprintf(`{"metadata":{"name":%q,"uid":%q,"resourceVersion":%q},"spec":{"a":%d}}`, name, uid, rv, a)
}

func writeFor(id, verb, name string, at time.Time, response string) *auditv1.Event {
	ev := auditFixture(id, verb, at, "", response)
	ev.ObjectRef.Name = name
	return ev
}

func TestObjectCache(t *testing.T) {
	listFields(t, workloadRef, "spec.a")
	t0 := time.Unix(1700000000, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }

	t.Run("nil cache is a no-op", func(t *testing.T) {
		var c *ObjectCache
		c.Observe(writeFor("c", "create", "w", at(0), objectJSON("w", "u1", "1", 1)))
		if c.Len() != 0 || c.Bytes() != 0 || NewObjectCache(0) != nil {
			t.Fatal("nil cache remembered something")
		}
		if got := predecessorA(c, writeFor("p", "patch", "w", at(1), objectJSON("w", "u1", "2", 2)), "1"); got != "" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("evicts least recently used objects past the entry limit", func(t *testing.T) {
		c := NewObjectCache(2)
		c.Observe(writeFor("1", "create", "a", at(0), objectJSON("a", "ua", "1", 1)))
		c.Observe(writeFor("2", "create", "b", at(0), objectJSON("b", "ub", "2", 1)))
		// Touch a so b is the least recently used.
		predecessorA(c, writeFor("x", "patch", "a", at(1), objectJSON("a", "ua", "9", 9)), "1")
		c.Observe(writeFor("3", "create", "c", at(0), objectJSON("c", "uc", "3", 1)))
		if c.Len() != 2 {
			t.Fatalf("Len = %d, want 2", c.Len())
		}
		if got := predecessorA(c, writeFor("p", "patch", "b", at(2), objectJSON("b", "ub", "4", 2)), "2"); got != "" {
			t.Errorf("b should have been evicted, got %q", got)
		}
		if got := predecessorA(c, writeFor("p", "patch", "a", at(2), objectJSON("a", "ua", "5", 2)), "1"); got != "1" {
			t.Errorf("a = %q, want 1", got)
		}
	})

	t.Run("evicts to stay within the byte budget", func(t *testing.T) {
		c := NewObjectCacheWithOptions(ObjectCacheOptions{MaxEntries: 1000, MaxBytes: 2000, MaxObjectBytes: 1000})
		big := strings.Repeat("x", 500)
		for i := 0; i < 10; i++ {
			name := fmt.Sprintf("o%d", i)
			c.Observe(writeFor(name, "create", name, at(i), fmt.Sprintf(`{"metadata":{"name":%q,"uid":"u","resourceVersion":"%d"},"spec":{"v":%q}}`, name, i, big)))
		}
		if c.Bytes() > 2000 {
			t.Errorf("Bytes = %d, over the 2000 budget", c.Bytes())
		}
		if c.Len() == 0 || c.Len() >= 10 {
			t.Errorf("Len = %d, want some but not all objects", c.Len())
		}
		// The most recent object survives.
		if _, ok := c.items[objectKey(writeFor("x", "patch", "o9", at(0), ""), objectMeta{})]; !ok {
			t.Error("most recent object was evicted")
		}
	})

	t.Run("skips objects over the per-object limit", func(t *testing.T) {
		c := NewObjectCacheWithOptions(ObjectCacheOptions{MaxEntries: 10, MaxObjectBytes: 200})
		c.Observe(writeFor("1", "create", "w", at(0), objectJSON("w", "u1", "1", 1)))
		c.Observe(writeFor("2", "update", "w", at(1),
			fmt.Sprintf(`{"metadata":{"name":"w","uid":"u1","resourceVersion":"2"},"spec":{"v":%q}}`, strings.Repeat("x", 300))))
		if got := predecessorA(c, writeFor("3", "update", "w", at(2), objectJSON("w", "u1", "3", 3)), "2"); got != "" {
			t.Errorf("oversized version was cached: %q", got)
		}
		if got := predecessorA(c, writeFor("3", "update", "w", at(2), objectJSON("w", "u1", "3", 3)), "1"); got != "1" {
			t.Errorf("earlier version lost: %q", got)
		}
	})

	t.Run("skips responses whose raw size is over the limit before decoding", func(t *testing.T) {
		c := NewObjectCacheWithOptions(ObjectCacheOptions{MaxEntries: 10, MaxObjectBytes: 200})
		// Small compared content, but a large raw response (status, managed fields).
		ev := writeFor("1", "create", "w", at(0), fmt.Sprintf(
			`{"metadata":{"name":"w","uid":"u1","resourceVersion":"1"},"spec":{"a":1},"status":{"log":%q}}`, strings.Repeat("x", 300)))
		c.Observe(ev)
		if c.Len() != 0 {
			t.Errorf("oversized response was cached")
		}
		// Nor is it decoded.
		b := NewAuditBodies(ev)
		c.ObserveBodies(b)
		if b.respDone {
			t.Errorf("oversized response was decoded")
		}
	})

	t.Run("byte accounting returns to zero", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(writeFor("1", "create", "w", at(0), objectJSON("w", "u1", "1", 1)))
		c.Observe(writeFor("2", "update", "w", at(1), objectJSON("w", "u1", "2", 2)))
		c.Observe(writeFor("3", "update", "w", at(2), objectJSON("w", "u1", "3", 3)))
		if c.Bytes() <= 0 {
			t.Fatalf("Bytes = %d", c.Bytes())
		}
		c.Observe(writeFor("4", "delete", "w", at(3), `{"kind":"Status","status":"Success"}`))
		if c.Len() != 0 || c.Bytes() != 0 {
			t.Errorf("after delete: Len = %d, Bytes = %d", c.Len(), c.Bytes())
		}
	})

	t.Run("recreated object is not compared with its predecessor", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(writeFor("1", "create", "w", at(0), objectJSON("w", "u1", "1", 1)))
		// The delete was handled by another replica; only the recreate is seen.
		c.Observe(writeFor("2", "create", "w", at(5), objectJSON("w", "u2", "7", 7)))
		if got := predecessorA(c, writeFor("3", "patch", "w", at(6), objectJSON("w", "u2", "8", 8)), "7"); got != "7" {
			t.Errorf("new incarnation: got %q, want 7", got)
		}
		// A late write from the old incarnation does not replace the new one.
		c.Observe(writeFor("old", "update", "w", at(2), objectJSON("w", "u1", "3", 3)))
		if got := predecessorA(c, writeFor("4", "patch", "w", at(6), objectJSON("w", "u2", "8", 8)), "7"); got != "7" {
			t.Errorf("after stale write: got %q, want 7", got)
		}
		// A write for the old uid never sees the new incarnation.
		if got := predecessorA(c, writeFor("5", "patch", "w", at(3), objectJSON("w", "u1", "4", 4)), "7"); got != "" {
			t.Errorf("old incarnation: got %q, want none", got)
		}
	})

	t.Run("keeps the two most recent versions", func(t *testing.T) {
		c := NewObjectCache(10)
		for i := 1; i <= 3; i++ {
			c.Observe(writeFor(fmt.Sprint(i), "update", "w", at(i), objectJSON("w", "u1", fmt.Sprint(i), i)))
		}
		ev := writeFor("4", "update", "w", at(4), objectJSON("w", "u1", "4", 4))
		if got := predecessorA(c, ev, "1"); got != "" {
			t.Errorf("oldest version should be gone, got %q", got)
		}
		if got := predecessorA(c, ev, "2"); got != "2" {
			t.Errorf("rv 2: got %q", got)
		}
		if got := predecessorA(c, ev, "3"); got != "3" {
			t.Errorf("rv 3: got %q", got)
		}
	})

	t.Run("ignores failures, dry runs, reads and other subresources", func(t *testing.T) {
		c := NewObjectCache(10)
		failed := writeFor("1", "update", "w", at(0), objectJSON("w", "u1", "1", 1))
		failed.ResponseStatus = &metav1.Status{Code: 409}
		dry := writeFor("2", "update", "w", at(0), objectJSON("w", "u1", "1", 1))
		dry.RequestURI += "?dryRun=All"
		get := writeFor("3", "get", "w", at(0), objectJSON("w", "u1", "1", 1))
		scale := writeFor("4", "update", "w", at(0), `{"kind":"Scale","metadata":{"name":"w","uid":"u1"},"spec":{"replicas":3}}`)
		scale.ObjectRef.Subresource = "scale"
		started := writeFor("5", "update", "w", at(0), objectJSON("w", "u1", "1", 1))
		started.Stage = auditv1.StageRequestReceived
		for _, ev := range []*auditv1.Event{failed, dry, get, scale, started} {
			c.Observe(ev)
		}
		if c.Len() != 0 {
			t.Errorf("Len = %d, want 0", c.Len())
		}
	})

	t.Run("status subresource writes are versions of the object", func(t *testing.T) {
		c := NewObjectCache(10)
		st := writeFor("1", "update", "w", at(0), objectJSON("w", "u1", "4", 4))
		st.ObjectRef.Subresource = "status"
		c.Observe(st)
		if got := predecessorA(c, writeFor("2", "patch", "w", at(1), objectJSON("w", "u1", "5", 5)), "4"); got != "4" {
			t.Errorf("got %q, want 4", got)
		}
	})

	t.Run("objects are scoped by tenant", func(t *testing.T) {
		c := NewObjectCache(10)
		ev := writeFor("1", "create", "w", at(0), objectJSON("w", "u1", "1", 1))
		ev.User.Extra = map[string]authnv1.ExtraValue{"iam.miloapis.com/parent-type": {"Project"}, "iam.miloapis.com/parent-name": {"p1"}}
		c.Observe(ev)
		other := writeFor("2", "patch", "w", at(1), objectJSON("w", "u1", "2", 2))
		other.User.Extra = map[string]authnv1.ExtraValue{"iam.miloapis.com/parent-type": {"Project"}, "iam.miloapis.com/parent-name": {"p2"}}
		if got := predecessorA(c, other, "1"); got != "" {
			t.Errorf("other tenant: got %q, want none", got)
		}
	})

	t.Run("generateName create is keyed by the assigned name", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(writeFor("1", "create", "", at(0), objectJSON("web-x7k2p", "u1", "1", 1)))
		if got := predecessorA(c, writeFor("2", "patch", "web-x7k2p", at(1), objectJSON("web-x7k2p", "u1", "2", 2)), "1"); got != "1" {
			t.Errorf("got %q, want 1", got)
		}
	})

	t.Run("credentials are cached as digests", func(t *testing.T) {
		c := NewObjectCache(10)
		sec := secretEvent(writeFor("1", "create", "s", at(0), `{"metadata":{"name":"s","uid":"u1","resourceVersion":"1"},"data":{"password":"aHVudGVyMg=="}}`))
		c.Observe(sec)
		other := writeFor("2", "create", "w", at(0), `{"metadata":{"name":"w","uid":"u2","resourceVersion":"2"},
			"spec":{"apiKey":"hunter2","env":[{"name":"DB_PASSWORD","value":"hunter2"}],"url":"https://u:hunter2@h"}}`)
		c.Observe(other)
		for _, el := range c.items {
			for _, v := range el.Value.(*cachedObject).versions {
				if strings.Contains(string(v.content), "hunter2") || strings.Contains(string(v.content), "aHVudGVyMg") {
					t.Errorf("credential cached in the clear: %s", v.content)
				}
			}
		}
	})

	t.Run("reports its size as metrics", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(writeFor("1", "create", "w", at(0), objectJSON("w", "u1", "1", 1)))
		reg := prometheus.NewPedanticRegistry()
		reg.MustRegister(c)
		want := fmt.Sprintf(`# HELP activity_processor_change_cache_bytes Approximate bytes held by the object cache used for activity field changes
# TYPE activity_processor_change_cache_bytes gauge
activity_processor_change_cache_bytes %d
# HELP activity_processor_change_cache_objects Objects held by the object cache used for activity field changes
# TYPE activity_processor_change_cache_objects gauge
activity_processor_change_cache_objects 1
`, c.Bytes())
		if err := testutil.GatherAndCompare(reg, strings.NewReader(want)); err != nil {
			t.Error(err)
		}
	})
}

// TestObjectCacheConcurrent exercises Observe, lookups and eviction from many
// goroutines; run with -race.
// TestObjectCacheHiddenValuesGrow checks an object under the size limit is
// still compared when digesting its short hidden values takes it over.
func TestObjectCacheHiddenValuesGrow(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	object := func(rv string, ttl int) string {
		records := make([]string, 800)
		for i := range records {
			records[i] = fmt.Sprintf(`{"name":"h%03d","ttl":300,"a":{"content":"10.0.%d.%d"}}`, i, i/256, i%256)
		}
		records[0] = fmt.Sprintf(`{"name":"h000","ttl":%d,"a":{"content":"10.0.0.0"}}`, ttl)
		return fmt.Sprintf(`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":%q},"spec":{"recordType":"A","records":[%s]}}`, rv, strings.Join(records, ","))
	}
	event := func(id, verb, request, response string) *auditv1.Event {
		ev := auditFixture(id, verb, t0, request, response)
		ev.ObjectRef.APIGroup, ev.ObjectRef.Resource = "dns.networking.miloapis.com", "dnsrecordsets"
		return ev
	}
	create := event("c", "create", "", object("1", 300))
	b := NewAuditBodies(create)
	if _, content, _ := b.projection(); b.responseSize() > DefaultObjectCacheMaxObjectBytes || len(content) <= DefaultObjectCacheMaxObjectBytes {
		t.Fatalf("fixture is %d bytes, %d projected: does not cross the limit", b.responseSize(), len(content))
	}
	c := NewObjectCache(10)
	c.Observe(create)
	got, source := ComputeAuditChanges(event("u", "update", `{"metadata":{"resourceVersion":"1"}}`, object("2", 600)), c)
	if source != ChangeSourceCache {
		t.Fatalf("source = %q", source)
	}
	assertChanges(t, got, []ch{{Field: "spec.records[h000].ttl", Old: "300", New: "600"}})
}

func TestObjectCacheConcurrent(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	c := NewObjectCacheWithOptions(ObjectCacheOptions{MaxEntries: 20, MaxBytes: 8 << 10})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				name := fmt.Sprintf("o%d", i%30)
				rv := fmt.Sprint(g*1000 + i)
				ev := writeFor(fmt.Sprintf("%d-%d", g, i), "update", name, t0.Add(time.Duration(i)*time.Millisecond), objectJSON(name, fmt.Sprintf("u%d", (g+i)%2), rv, i))
				ev.RequestObject = nil
				switch i % 3 {
				case 0:
					c.Observe(ev)
				case 1:
					ComputeAuditChanges(ev, c)
				default:
					predecessorA(c, ev, fmt.Sprint(g*1000+i-1))
					if i%30 == 0 {
						c.Observe(writeFor("d", "delete", name, t0, ""))
					}
				}
				_ = c.Len()
				_ = c.Bytes()
			}
		}(g)
	}
	wg.Wait()
	if c.Len() > 20 || c.Bytes() > 8<<10 {
		t.Errorf("over budget: Len = %d, Bytes = %d", c.Len(), c.Bytes())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var sum int64
	for el := c.ll.Front(); el != nil; el = el.Next() {
		sum += el.Value.(*cachedObject).size
	}
	if sum != c.bytes || len(c.items) != c.ll.Len() {
		t.Errorf("accounting drifted: bytes = %d, sum = %d, items = %d, list = %d", c.bytes, sum, len(c.items), c.ll.Len())
	}
}
