package processor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// measure runs f and returns the bytes it allocated and how long it took.
func measure(f func()) (uint64, time.Duration) {
	var m0, m1 goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&m0)
	start := time.Now()
	f()
	elapsed := time.Since(start)
	goruntime.ReadMemStats(&m1)
	return m1.TotalAlloc - m0.TotalAlloc, elapsed
}

func TestChangesSizeIsBounded(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	long := strings.Repeat("k", 200000)
	var leaves []string
	for i := 0; i < 60; i++ {
		leaves = append(leaves, fmt.Sprintf(`"a%d":%q`, i, strings.Repeat("v", 2000)))
	}
	inner := `{"` + long + `":{` + strings.Join(leaves, ",") + `}}`
	ev := auditFixture("p", "patch", t0, `{"spec":`+inner+`}`,
		`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"9"},"spec":`+inner+`}`)
	got, source := ComputeAuditChanges(ev, nil)
	if source != ChangeSourceRequest || len(got) == 0 {
		t.Fatalf("got %d changes from %q", len(got), source)
	}
	data, _ := json.Marshal(got)
	if len(data) > maxChangesBytes {
		t.Errorf("changes marshal to %d bytes, over %d", len(data), maxChangesBytes)
	}
	for _, c := range got {
		if len(c.Field) > maxFieldBytes+len(ellipsis) {
			t.Errorf("field of %d bytes", len(c.Field))
		}
	}

	// A long segment is redacted, the rest of the path kept.
	p := fieldPath{keySeg("spec"), keySeg(strings.Repeat("x", 1000)), keySeg("a")}
	if s := p.String(); s != "spec[redacted].a" {
		t.Errorf("path = %q", s)
	}
}

func TestCredentialsNeverInFields(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }

	t.Run("request path names and keys", func(t *testing.T) {
		ev := auditFixture("p", "patch", at(1),
			`{"spec":{"upstreams":[{"name":"https://admin:hunter2@backend.internal","weight":2}],"mirrors":{"https://bob:hunter2@reg.io":{"enabled":true}}}}`, "")
		got, _ := ComputeAuditChanges(ev, nil)
		assertChanges(t, got, []ch{
			{Field: "spec.mirrors[redacted].enabled", New: "[hidden]"},
			{Field: "spec.upstreams[redacted].weight", New: "[hidden]"},
		})
	})

	t.Run("JSON patch pointer key", func(t *testing.T) {
		ev := auditFixture("p", "patch", at(1),
			`[{"op":"add","path":"/spec/mirrors/https:~1~1bob:hunter2@reg.io","value":{"enabled":true}}]`, "")
		got, _ := ComputeAuditChanges(ev, nil)
		assertChanges(t, got, []ch{{Field: "spec.mirrors[redacted]", New: "[hidden]"}})
	})

	t.Run("cache path", func(t *testing.T) {
		c := NewObjectCache(10)
		mk := func(rv string, w int) string {
			return fmt.Sprintf(`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":%q},"spec":{"upstreams":[{"name":"https://admin:hunter2@backend.internal","weight":%d}]}}`, rv, w)
		}
		listFields(t, workloadRef, "spec.upstreams[].name", "spec.upstreams[].weight")
		c.Observe(auditFixture("c0", "create", at(0), "", mk("1", 1)))
		got, source := ComputeAuditChanges(auditFixture("u", "update", at(1), `{"metadata":{"resourceVersion":"1"}}`, mk("2", 2)), c)
		if source != ChangeSourceCache {
			t.Fatalf("source = %q", source)
		}
		assertChanges(t, got, []ch{{Field: "spec.upstreams[redacted].weight", Old: "1", New: "2"}})
	})
}

func TestMoreRedaction(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	tests := []struct {
		name    string
		request string
		secret  bool
		group   string
		want    []ch
	}{
		{
			name: "auth leaves",
			request: `{"spec":{"auths":{"reg.io":{"email":"a@b.c"}},"registry":{"auth":"dXNlcjpodW50ZXIy"},
				"basicAuth":"user:hunter2","proxyAuth":"alice:hunter2","authorizationPolicy":"strict"}}`,
			want: []ch{
				{Field: "spec.authorizationPolicy", New: "[hidden]"},
				{Field: "spec.auths[redacted].email", New: "[hidden]"},
				{Field: "spec.basicAuth", New: "[hidden]"},
				{Field: "spec.proxyAuth", New: "[hidden]"},
				{Field: "spec.registry.auth", New: "[hidden]"},
			},
		},
		{
			name:    "account keys",
			request: `{"spec":{"storage":{"accountKey":"abc","storage_account_key":"abc"}}}`,
			want: []ch{
				{Field: "spec.storage.accountKey", New: "[hidden]"},
				{Field: "spec.storage.storage_account_key", New: "[hidden]"},
			},
		},
		{
			name:    "flag values and signed URLs",
			request: `{"spec":{"args":["--password","hunter2","--token","abc123","--verbose","-v"],"url":"https://b.s3.amazonaws.com/o?X-Amz-Signature=deadbeef","sas":"https://a.blob.core.windows.net/c?sv=2020&sig=abcd"}}`,
			want: []ch{
				{Field: "spec.args", New: "[6 items]"},
				{Field: "spec.sas", New: "[hidden]"},
				{Field: "spec.url", New: "[hidden]"},
			},
		},
		{
			name:    "header and val items",
			request: `{"spec":{"headers":[{"header":"X-Api-Key","value":"k1"}],"params":{"name":"API_TOKEN","val":"t"},"plain":{"name":"region","val":"eu"}}}`,
			want: []ch{
				{Field: "spec.headers", New: "[1 item]"},
				{Field: "spec.params.name", New: "API_TOKEN"},
				{Field: "spec.params.val", New: "[hidden]"},
				{Field: "spec.plain.name", New: "region"},
				{Field: "spec.plain.val", New: "eu"},
			},
		},
		{
			name:    "secrets in any API group",
			request: `{"type":"Opaque","data":{"x":"hunter2"},"spec":{"value":"hunter2"}}`,
			group:   "secrets.example.com",
			want: []ch{
				{Field: "data.x", New: "[hidden]"},
				{Field: "spec.value", New: "[hidden]"},
				{Field: "type", New: "Opaque"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The response confirms every value the patch set.
			body := decodeJSON([]byte(tt.request)).(map[string]any)
			body["metadata"] = map[string]any{"name": "flurry-web", "uid": "u1"}
			ev := auditFixture("p", "patch", t0, tt.request, compactJSON(body))
			if tt.group != "" {
				ev.ObjectRef.APIGroup = tt.group
				ev.ObjectRef.Resource = "secrets"
			}
			listBodies(t, ev)
			got, _ := ComputeAuditChanges(ev, nil)
			assertChanges(t, got, tt.want)
		})
	}

	t.Run("flag value addressed by JSON patch index", func(t *testing.T) {
		ev := auditFixture("p", "patch", t0, `[{"op":"replace","path":"/spec/args/1","value":"hunter2"}]`,
			`{"metadata":{"name":"flurry-web","uid":"u1"},"spec":{"args":["--password","hunter2"]}}`)
		listBodies(t, ev)
		got, _ := ComputeAuditChanges(ev, nil)
		assertChanges(t, got, []ch{{Field: "spec.args[1]", New: "[hidden]"}})
	})

	t.Run("args are always hidden in a cache diff", func(t *testing.T) {
		got := diffObjects(t, `{"spec":{"args":["--api-key","a","--port","80"]}}`, `{"spec":{"args":["--api-key","b","--port","81"]}}`, false)
		assertChanges(t, got, []ch{
			{Field: "spec.args[1]", Old: "[hidden]", New: "[hidden]"},
			{Field: "spec.args[3]", Old: "[hidden]", New: "[hidden]"},
		})
	})

	t.Run("digests are keyed, not bare hashes", func(t *testing.T) {
		sum := sha256.Sum256([]byte(`"hunter2"`))
		if strings.Contains(digest("hunter2"), hex.EncodeToString(sum[:8])) {
			t.Error("digest is a bare SHA-256")
		}
		if digest("hunter2") != digest("hunter2") {
			t.Error("digest is not stable within the process")
		}
	})
}

func TestWorkIsBounded(t *testing.T) {
	t0 := time.Unix(1700000000, 0)

	t.Run("many JSON patch operations on a deep list path", func(t *testing.T) {
		depth := 62
		nested := strings.Repeat("[", depth) + "1" + strings.Repeat("]", depth)
		resp := `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"9"},"spec":{"x":` + nested + `}}`
		ptr := "/spec/x" + strings.Repeat("/0", depth)
		for _, nops := range []int{1000, 10000} {
			var b strings.Builder
			b.WriteString("[")
			for i := 0; i < nops; i++ {
				if i > 0 {
					b.WriteString(",")
				}
				fmt.Fprintf(&b, `{"op":"replace","path":"%s","value":1}`, ptr)
			}
			b.WriteString("]")
			ev := auditFixture("p", "patch", t0, b.String(), resp)
			var source ChangeSource
			alloc, took := measure(func() { _, source = ComputeAuditChanges(ev, nil) })
			if alloc > 64<<20 || took > 2*time.Second {
				t.Errorf("%d ops: %d MB, %v", nops, alloc>>20, took)
			}
			if source != ChangeSourceRequest && source != ChangeSourceSkipped {
				t.Errorf("%d ops: source %q", nops, source)
			}
		}
	})

	t.Run("deep named lists in a merge patch", func(t *testing.T) {
		var filler strings.Builder
		for i := 0; i < 999; i++ {
			fmt.Fprintf(&filler, `{"name":"f%d"},`, i)
		}
		var leaves []string
		for i := 0; i < 20000; i++ {
			leaves = append(leaves, fmt.Sprintf(`"k%d":1`, i))
		}
		inner := `{` + strings.Join(leaves, ",") + `}`
		for d := 0; d < 30; d++ {
			inner = `{"c":[` + filler.String() + `{"name":"z","x":` + inner + `}]}`
		}
		ev := auditFixture("p", "patch", t0, `{"spec":`+inner+`}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"9"},"spec":`+inner+`}`)
		var got []ch
		alloc, took := measure(func() { got, _ = ComputeAuditChanges(ev, nil) })
		if alloc > 256<<20 || took > 2*time.Second {
			t.Errorf("%d MB, %v", alloc>>20, took)
		}
		if len(got) != MaxActivityChanges {
			t.Errorf("got %d changes", len(got))
		}
	})

	t.Run("budget exhaustion abandons changes", func(t *testing.T) {
		var items []string
		for i := 0; i < 400; i++ {
			var sub []string
			for j := 0; j < 600; j++ {
				sub = append(sub, fmt.Sprintf(`"k%d":%d`, j, j))
			}
			items = append(items, fmt.Sprintf(`"g%d":{%s}`, i, strings.Join(sub, ",")))
		}
		ev := auditFixture("p", "patch", t0, `{"spec":{`+strings.Join(items, ",")+`}}`, "")
		if got, source := ComputeAuditChanges(ev, nil); source != ChangeSourceSkipped || got != nil {
			t.Errorf("got %d changes from %q, want skipped", len(got), source)
		}
	})
}

func TestObjectCacheProvenance(t *testing.T) {
	listFields(t, workloadRef, "spec.a")
	t0 := time.Unix(1700000000, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	obj := func(rv, a string) string {
		return fmt.Sprintf(`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":%q},"spec":{"a":%q}}`, rv, a)
	}

	t.Run("a proven change is never reported unchanged", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c0", "create", at(0), "", obj("1", "old")))
		// A controller's no-op returning rv2, stamped 5ms earlier by a skewed clock.
		c.Observe(auditFixture("w2", "update", at(100), `{"spec":{"a":"new"}}`, obj("2", "new")))
		w1 := auditFixture("w1", "update", at(105), `{"metadata":{"resourceVersion":"1"},"spec":{"a":"new"}}`, obj("2", "new"))
		got, source := ComputeAuditChanges(w1, c)
		if source != ChangeSourceCache {
			t.Fatalf("source = %q", source)
		}
		assertChanges(t, got, []ch{{Field: "spec.a", Old: "old", New: "new"}})
		// W1 becomes the producer of rv2, so a later no-op is recognised.
		c.Observe(w1)
		late := auditFixture("w3", "patch", at(200), `{"spec":{"a":"new"}}`, obj("2", "new"))
		if _, source := ComputeAuditChanges(late, c); source != ChangeSourceUnchanged {
			t.Errorf("later no-op: source = %q", source)
		}
	})

	t.Run("client-chosen Audit-IDs do not skew accounting", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("x", "update", at(10000), "", obj("2", "1")))
		early := auditFixture("x", "update", at(0), "", obj("2", "1"))
		early.AuditID = types.UID(strings.Repeat("A", 100000))
		c.Observe(early)
		c.mu.Lock()
		defer c.mu.Unlock()
		var actual int64
		for el := c.ll.Front(); el != nil; el = el.Next() {
			e := el.Value.(*cachedObject)
			size := e.size
			e.recomputeSize()
			if e.size != size {
				t.Errorf("entry size %d, recomputed %d", size, e.size)
			}
			actual += e.size
		}
		if actual != c.bytes || actual > 10000 {
			t.Errorf("accounted %d, actual %d", c.bytes, actual)
		}
	})

	t.Run("both sides need a uid", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c0", "create", at(0), "", `{"metadata":{"name":"flurry-web","resourceVersion":"1"},"spec":{"a":1}}`))
		if c.Len() != 0 {
			t.Error("cached a version without a uid")
		}
		c.Observe(auditFixture("c1", "create", at(0), "", obj("1", "x")))
		ev := auditFixture("u", "update", at(1), `{"metadata":{"resourceVersion":"1"}}`,
			`{"metadata":{"name":"flurry-web","resourceVersion":"2"},"spec":{"a":"y"}}`)
		if _, source := ComputeAuditChanges(ev, c); source != ChangeSourceNone {
			t.Errorf("source = %q, want none", source)
		}
	})
}
