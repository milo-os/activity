package processor

import (
	"fmt"
	"reflect"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"

	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

type ch = v1alpha1.ActivityChange

// diffObjects projects and diffs two JSON objects the way the processor does,
// with every field they have listed as safe.
func diffObjects(t *testing.T, before, after string, secret bool) []ch {
	t.Helper()
	b, ok := decodeJSON([]byte(before)).(map[string]any)
	if !ok {
		t.Fatalf("before is not an object: %s", before)
	}
	a, ok := decodeJSON([]byte(after)).(map[string]any)
	if !ok {
		t.Fatalf("after is not an object: %s", after)
	}
	ref := &auditv1.ObjectReference{APIGroup: "test.example.com", Resource: "things"}
	if secret {
		ref.Resource = "secrets"
	}
	listEverything(t, ref, b, a)
	d := newDiffer(ref)
	d.diff(nil, projectObject(b, ref), projectObject(a, ref), 0)
	return finishChanges(d.out, d.overflow)
}

func assertChanges(t *testing.T, got, want []ch) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("changes mismatch\n got: %s\nwant: %s", formatChanges(got), formatChanges(want))
	}
}

func formatChanges(cs []ch) string {
	var parts []string
	for _, c := range cs {
		parts = append(parts, fmt.Sprintf("{%s: %q -> %q}", c.Field, c.Old, c.New))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func TestDiffObjects(t *testing.T) {
	tests := []struct {
		name          string
		before, after string
		secret        bool
		want          []ch
	}{
		{
			name:   "scalar change",
			before: `{"spec":{"rules":[{"backends":[{"endpoint":"https://example.com"}]}]}}`,
			after:  `{"spec":{"rules":[{"backends":[{"endpoint":"https://example.org"}]}]}}`,
			want:   []ch{{Field: "spec.rules[0].backends[0].endpoint", Old: "https://example.com", New: "https://example.org"}},
		},
		{
			name:   "numbers and booleans render as JSON",
			before: `{"spec":{"replicas":1,"paused":false,"ratio":0.5}}`,
			after:  `{"spec":{"replicas":2,"paused":true,"ratio":0.75}}`,
			want: []ch{
				{Field: "spec.paused", Old: "false", New: "true"},
				{Field: "spec.ratio", Old: "0.5", New: "0.75"},
				{Field: "spec.replicas", Old: "1", New: "2"},
			},
		},
		{
			name:   "nested added and removed scalars",
			before: `{"spec":{"a":{"b":"x","gone":"y"}}}`,
			after:  `{"spec":{"a":{"b":"x","new":"z"}}}`,
			want: []ch{
				{Field: "spec.a.gone", Old: "y"},
				{Field: "spec.a.new", New: "z"},
			},
		},
		{
			name: "named list items match by name, not position",
			before: `{"spec":{"template":{"spec":{"runtime":{"sandbox":{"containers":[
				{"name":"web","image":"a","env":[{"name":"GREETING","value":"hi"}]}
			]}}}}}}`,
			after: `{"spec":{"template":{"spec":{"runtime":{"sandbox":{"containers":[
				{"name":"sidecar","image":"s"},
				{"name":"web","image":"a","env":[{"name":"A","value":"1"},{"name":"GREETING","value":"hello"}]}
			]}}}}}}`,
			want: []ch{
				{Field: "spec.template.spec.runtime.sandbox.containers[sidecar]", New: "{image, name}"},
				{Field: "spec.template.spec.runtime.sandbox.containers[web].env[A]", New: "{name, value}"},
				{Field: "spec.template.spec.runtime.sandbox.containers[web].env[GREETING].value", Old: "[hidden]", New: "[hidden]"},
			},
		},
		{
			name:   "lists without unique names compare by index",
			before: `{"spec":{"ports":[80,443],"items":[{"name":"a"},{"name":"a"}]}}`,
			after:  `{"spec":{"ports":[80,8443,9000],"items":[{"name":"a"},{"name":"b"}]}}`,
			want: []ch{
				{Field: "spec.items[1].name", Old: "a", New: "b"},
				{Field: "spec.ports[1]", Old: "443", New: "8443"},
				{Field: "spec.ports[2]", New: "9000"},
			},
		},
		{
			name:   "added and removed objects show only their keys or item names",
			before: `{"spec":{"old":{"x":1,"y":[1,2]},"gone":[{"name":"web"},{"name":"https://u:p@h"}]}}`,
			after:  `{"spec":{"new":{"b":"2","a":"1"},"list":["x","y"],"one":["x"],"empty":[]}}`,
			want: []ch{
				{Field: "spec.empty", New: "[]"},
				{Field: "spec.gone", Old: "[web, [redacted]]"},
				{Field: "spec.list", New: "[2 items]"},
				{Field: "spec.new", New: "{a, b}"},
				{Field: "spec.old", Old: "{x, y}"},
				{Field: "spec.one", New: "[1 item]"},
			},
		},
		{
			name:   "long values are hidden, added objects summarised",
			before: `{"spec":{"s":"a"}}`,
			after:  `{"spec":{"s":"` + strings.Repeat("x", 65) + `","blob":{"v":"` + strings.Repeat("x", 400) + `"}}}`,
			want:   []ch{{Field: "spec.blob", New: "{v}"}, {Field: "spec.s", Old: "a", New: "[hidden]"}},
		},
		{
			name: "status and other metadata are ignored",
			before: `{"apiVersion":"v1","kind":"X","metadata":{"name":"a","resourceVersion":"1","generation":1,
				"managedFields":[{"manager":"a"}],"finalizers":["f"],"uid":"u1"},"spec":{"a":1},"status":{"ready":false}}`,
			after: `{"apiVersion":"v2","kind":"X","metadata":{"name":"a","resourceVersion":"2","generation":2,
				"managedFields":[{"manager":"b"}],"finalizers":[],"uid":"u1","creationTimestamp":"now"},"spec":{"a":1},"status":{"ready":true}}`,
			want: nil,
		},
		{
			name: "labels and annotations, without bookkeeping keys",
			before: `{"metadata":{"labels":{"app":"web"},"annotations":{
				"kubectl.kubernetes.io/last-applied-configuration":"{}",
				"networking.datumapis.com/activity-change":"1",
				"networking.datumapis.com/display-name":"Old"}}}`,
			after: `{"metadata":{"labels":{"app":"api","tier":"front"},"annotations":{
				"kubectl.kubernetes.io/last-applied-configuration":"{\"spec\":{}}",
				"networking.datumapis.com/activity-change":"2",
				"networking.datumapis.com/display-name":"New"}}}`,
			want: []ch{
				{Field: `metadata.annotations["networking.datumapis.com/display-name"]`, Old: "[hidden]", New: "[hidden]"},
				{Field: "metadata.labels.app", Old: "web", New: "api"},
				{Field: "metadata.labels.tier", New: "front"},
			},
		},
		{
			name:   "other top-level content such as ConfigMap data is compared, values hidden",
			before: `{"data":{"app.properties":"a=1","plain":"x"}}`,
			after:  `{"data":{"app.properties":"a=2","plain":"x"}}`,
			want:   []ch{{Field: `data["app.properties"]`, Old: "[hidden]", New: "[hidden]"}},
		},
		{
			name:   "ordering is by path with numeric indices",
			before: `{"spec":{"z":1,"a":[0,0,0,0,0,0,0,0,0,0,0,0]}}`,
			after:  `{"spec":{"z":2,"a":[0,0,1,0,0,0,0,0,0,0,1,0]}}`,
			want: []ch{
				{Field: "spec.a[2]", Old: "0", New: "1"},
				{Field: "spec.a[10]", Old: "0", New: "1"},
				{Field: "spec.z", Old: "1", New: "2"},
			},
		},
		{
			name:   "type change renders both sides",
			before: `{"spec":{"v":"1"}}`,
			after:  `{"spec":{"v":{"x":1}}}`,
			want:   []ch{{Field: "spec.v", Old: "1", New: "{x}"}},
		},
		{
			name:   "names that read as indices or have dots are quoted",
			before: `{"spec":{"hosts":[{"name":"example.com","port":1},{"name":"8080","port":1}]}}`,
			after:  `{"spec":{"hosts":[{"name":"example.com","port":2},{"name":"8080","port":2}]}}`,
			want: []ch{
				{Field: `spec.hosts["8080"].port`, Old: "1", New: "2"},
				{Field: `spec.hosts["example.com"].port`, Old: "1", New: "2"},
			},
		},
		{
			name:   "no-op update",
			before: `{"spec":{"a":{"b":[1,{"c":"d"}]}}}`,
			after:  `{"spec":{"a":{"b":[1,{"c":"d"}]}}}`,
			want:   nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertChanges(t, diffObjects(t, tt.before, tt.after, tt.secret), tt.want)
		})
	}
}

func TestWalkLimits(t *testing.T) {
	nested := func(depth int, leaf string) string {
		return strings.Repeat("[", depth) + leaf + strings.Repeat("]", depth)
	}

	t.Run("deep nesting is compared as a whole with bounded memory", func(t *testing.T) {
		var m0, m1 goruntime.MemStats
		goruntime.GC()
		goruntime.ReadMemStats(&m0)
		got := diffObjects(t, `{"spec":{"x":`+nested(6000, `"a"`)+`}}`, `{"spec":{"x":`+nested(6000, `"b"`)+`}}`, false)
		goruntime.ReadMemStats(&m1)
		if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 64<<20 {
			t.Errorf("allocated %d MB for a 12 KB object", alloc>>20)
		}
		if len(got) != 1 || got[0].Old != hiddenValue || got[0].New != hiddenValue || strings.Count(got[0].Field, "[0]") > maxWalkDepth {
			t.Errorf("got %s", formatChanges(got))
		}
	})

	t.Run("deep added value renders bounded and redacted", func(t *testing.T) {
		got := diffObjects(t, `{"spec":{}}`, `{"spec":{"x":`+nested(200, `{"password":"hunter2"}`)+`}}`, false)
		if len(got) != 1 || strings.Contains(got[0].New, "hunter2") || len(got[0].New) > maxStructuredValueBytes+len(ellipsis) {
			t.Errorf("got %s", formatChanges(got))
		}
	})

	t.Run("deep merge patch is bounded", func(t *testing.T) {
		ev := auditFixture("p", "patch", time.Unix(1700000000, 0), `{"spec":{"x":`+nested(6000, `{"token":"t"}`)+`}}`, "")
		got, _ := ComputeAuditChanges(ev, nil)
		if len(got) != 1 || strings.Contains(got[0].New, `"t"`) {
			t.Errorf("got %s", formatChanges(got))
		}
	})

	t.Run("wide lists are compared as a whole", func(t *testing.T) {
		var a, b []string
		for i := 0; i < maxWalkListItems+1; i++ {
			a = append(a, fmt.Sprintf(`{"name":"n%d","v":1}`, i))
			b = append(b, fmt.Sprintf(`{"name":"n%d","v":2}`, i))
		}
		got := diffObjects(t, `{"spec":{"l":[`+strings.Join(a, ",")+`]}}`, `{"spec":{"l":[`+strings.Join(b, ",")+`]}}`, false)
		assertChanges(t, got, []ch{{Field: "spec.l", Old: hiddenValue, New: hiddenValue}})
	})

	t.Run("JSON patch paths deeper than the limit are skipped", func(t *testing.T) {
		ev := auditFixture("p", "patch", time.Unix(1700000000, 0),
			`[{"op":"add","path":"/spec`+strings.Repeat("/a", maxWalkDepth+1)+`","value":"x"}]`, "")
		if got, _ := ComputeAuditChanges(ev, nil); len(got) != 0 {
			t.Errorf("got %s", formatChanges(got))
		}
	})
}

func TestDiffObjectsCap(t *testing.T) {
	var before, after []string
	for i := 0; i < 60; i++ {
		before = append(before, fmt.Sprintf(`"k%02d":%d`, i, i))
		after = append(after, fmt.Sprintf(`"k%02d":%d`, i, i+1))
	}
	got := diffObjects(t, `{"spec":{`+strings.Join(before, ",")+`}}`, `{"spec":{`+strings.Join(after, ",")+`}}`, false)
	if len(got) != MaxActivityChanges {
		t.Fatalf("len = %d, want %d", len(got), MaxActivityChanges)
	}
	if got[0].Field != "spec.k00" || got[MaxActivityChanges-2].Field != "spec.k48" {
		t.Errorf("kept the wrong changes: first %q, last kept %q", got[0].Field, got[MaxActivityChanges-2].Field)
	}
	last := got[MaxActivityChanges-1]
	if last.Field != "…" || last.Old != "" || last.New != "11 more changes not shown" {
		t.Errorf("last = %+v", last)
	}

	// Exactly at the cap nothing is folded.
	before, after = before[:50], after[:50]
	got = diffObjects(t, `{"spec":{`+strings.Join(before, ",")+`}}`, `{"spec":{`+strings.Join(after, ",")+`}}`, false)
	if len(got) != 50 || got[49].Field != "spec.k49" {
		t.Errorf("at the cap: len = %d, last = %+v", len(got), got[len(got)-1])
	}
}

func TestRedaction(t *testing.T) {
	tests := []struct {
		name          string
		before, after string
		secret        bool
		want          []ch
	}{
		{
			name:   "Secret data and stringData are always redacted",
			before: `{"type":"Opaque","data":{"user":"YQ==","gone":"Yg=="}}`,
			after:  `{"type":"kubernetes.io/tls","data":{"user":"Yw==","new":"ZA=="},"stringData":{"x":"plain"}}`,
			secret: true,
			want: []ch{
				{Field: "data.gone", Old: "[hidden]"},
				{Field: "data.new", New: "[hidden]"},
				{Field: "data.user", Old: "[hidden]", New: "[hidden]"},
				{Field: "stringData", New: "{x}"},
				{Field: "type", Old: "Opaque", New: "kubernetes.io/tls"},
			},
		},
		{
			name:   "Secret data change to empty keeps the empty side",
			before: `{"data":{"k":""}}`,
			after:  `{"data":{"k":"YQ=="}}`,
			secret: true,
			want:   []ch{{Field: "data.k", New: "[hidden]"}},
		},
		{
			name: "sensitive keys in any kind",
			before: `{"spec":{"password":"a","apiKey":"a","api_key":"a","clientSecret":"a","token":"a",
				"tls":{"key":"a","crt":"a"},"privateKey":"a","credentials":{"user":"a"},"secretName":"s1","tokenRef":{"name":"r1"}}}`,
			after: `{"spec":{"password":"b","apiKey":"b","api_key":"b","clientSecret":"b","token":"b",
				"tls":{"key":"b","crt":"b"},"privateKey":"b","credentials":{"user":"b"},"secretName":"s2","tokenRef":{"name":"r2"}}}`,
			want: []ch{
				{Field: "spec.apiKey", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.api_key", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.clientSecret", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.credentials.user", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.password", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.privateKey", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.secretName", Old: "s1", New: "s2"},
				{Field: "spec.tls.crt", Old: "a", New: "b"},
				{Field: "spec.tls.key", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.token", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.tokenRef.name", Old: "r1", New: "r2"},
			},
		},
		{
			name:   "env value named like a credential",
			before: `{"spec":{"env":[{"name":"DB_PASSWORD","value":"a"},{"name":"MODE","value":"a"}]}}`,
			after:  `{"spec":{"env":[{"name":"DB_PASSWORD","value":"b"},{"name":"MODE","value":"b"}]}}`,
			want: []ch{
				{Field: "spec.env[DB_PASSWORD].value", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.env[MODE].value", Old: "[hidden]", New: "[hidden]"},
			},
		},
		{
			name:   "added object shows only its keys",
			before: `{"spec":{}}`,
			after:  `{"spec":{"config":{"username":"u","password":"p","env":[{"name":"API_TOKEN","value":"t"}]}}}`,
			want: []ch{
				{Field: "spec.config", New: "{env, password, username}"},
			},
		},
		{
			name:   "everything under an auth block is redacted",
			before: `{"spec":{"basicAuth":{"user":"a","pw":"a"},"oauth":{"clientId":"a"}}}`,
			after:  `{"spec":{"basicAuth":{"user":"b","pw":"b"},"oauth":{"clientId":"b"}}}`,
			want: []ch{
				{Field: "spec.basicAuth.pw", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.basicAuth.user", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.oauth.clientId", Old: "[hidden]", New: "[hidden]"},
			},
		},
		{
			name:   "removed sensitive value keeps the added side empty",
			before: `{"spec":{"token":"abc"}}`,
			after:  `{"spec":{}}`,
			want:   []ch{{Field: "spec.token", Old: "[hidden]"}},
		},
		{
			name:   "toleration and selector keys are not key material",
			before: `{"spec":{"tolerations":[{"key":"a"}],"secretKeyRef":{"key":"a"}}}`,
			after:  `{"spec":{"tolerations":[{"key":"b"}],"secretKeyRef":{"key":"b"}}}`,
			want: []ch{
				{Field: "spec.secretKeyRef.key", Old: "a", New: "b"},
				{Field: "spec.tolerations[0].key", Old: "a", New: "b"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertChanges(t, diffObjects(t, tt.before, tt.after, tt.secret), tt.want)
		})
	}
}

func TestRedactionIndexAndValueBased(t *testing.T) {
	tests := []struct {
		name          string
		before, after string
		secret        bool
		want          []ch
	}{
		{
			name: "duplicate env names fall back to index compare but keep item names",
			before: `{"spec":{"containers":[{"name":"web","env":[{"name":"A","value":"1"},{"name":"A","value":"2"},
				{"name":"DB_PASSWORD","value":"old"}]}]}}`,
			after: `{"spec":{"containers":[{"name":"web","env":[{"name":"A","value":"1"},{"name":"A","value":"2"},
				{"name":"DB_PASSWORD","value":"hunter2"}]}]}}`,
			want: []ch{{Field: "spec.containers[web].env[2].value", Old: "[hidden]", New: "[hidden]"}},
		},
		{
			name:   "value with a credential-named sibling key",
			before: `{"spec":{"params":{"key":"api_key","value":"a"},"plain":{"key":"region","value":"a"}}}`,
			after:  `{"spec":{"params":{"key":"api_key","value":"b"},"plain":{"key":"region","value":"b"}}}`,
			want: []ch{
				{Field: "spec.params.value", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.plain.value", Old: "a", New: "b"},
			},
		},
		{
			name:   "header items named like auth",
			before: `{"spec":{"headers":[{"name":"X-Auth","value":"a"},{"name":"Accept","value":"a"}]}}`,
			after:  `{"spec":{"headers":[{"name":"X-Auth","value":"b"},{"name":"Accept","value":"b"}]}}`,
			want: []ch{
				{Field: "spec.headers[Accept].value", Old: "a", New: "b"},
				{Field: "spec.headers[X-Auth].value", Old: "[hidden]", New: "[hidden]"},
			},
		},
		{
			name: "credential-looking values whatever the key",
			before: `{"data":{"DATABASE_URL":"postgres://db/x","config.yaml":"level: info","cert":"x","jwt":"x","hook":"x"},
				"spec":{"auth":{"basic":{"pass":"a"}},"webhookURL":"https://a","dsn":"a","pwd":"a"}}`,
			after: `{"data":{"DATABASE_URL":"postgres://u:hunter2@db/x","config.yaml":"password: hunter2",
				"cert":"-----BEGIN PRIVATE KEY-----\nabc","jwt":"eyJhbGciOi.eyJzdWIiOi.sig","hook":"plain value"},
				"spec":{"auth":{"basic":{"pass":"b"}},"webhookURL":"https://hooks.slack.com/services/T/B/S","dsn":"b","pwd":"b"}}`,
			want: []ch{
				{Field: "data.DATABASE_URL", Old: "[hidden]", New: "[hidden]"},
				{Field: "data.cert", Old: "[hidden]", New: "[hidden]"},
				{Field: `data["config.yaml"]`, Old: "[hidden]", New: "[hidden]"},
				{Field: "data.hook", Old: "[hidden]", New: "[hidden]"},
				{Field: "data.jwt", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.auth.basic.pass", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.dsn", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.pwd", Old: "[hidden]", New: "[hidden]"},
				{Field: "spec.webhookURL", Old: "[hidden]", New: "[hidden]"},
			},
		},
		{
			name:   "Secret: everything but type, immutable, labels and annotations",
			before: `{"type":"Opaque","immutable":false,"metadata":{"labels":{"a":"1"}},"data":{"k":"YQ=="},"extra":{"x":"1"}}`,
			after:  `{"type":"kubernetes.io/tls","immutable":true,"metadata":{"labels":{"a":"2"}},"data":{"k":"Yg=="},"extra":{"x":"2"}}`,
			secret: true,
			want: []ch{
				{Field: "data.k", Old: "[hidden]", New: "[hidden]"},
				{Field: "extra.x", Old: "[hidden]", New: "[hidden]"},
				{Field: "immutable", Old: "false", New: "true"},
				{Field: "metadata.labels.a", Old: "1", New: "2"},
				{Field: "type", Old: "Opaque", New: "kubernetes.io/tls"},
			},
		},
		{
			name:   "renamed env item named like a credential",
			before: `{"spec":{"env":[{"name":"DB_PASSWORD","value":"hunter2"}]}}`,
			after:  `{"spec":{"env":[{"name":"DB_PASS_OLD","value":"hunter2"}]}}`,
			want: []ch{
				{Field: "spec.env[DB_PASSWORD]", Old: "{name, value}"},
				{Field: "spec.env[DB_PASS_OLD]", New: "{name, value}"},
			},
		},
		{
			name:   "customer activity labels are not bookkeeping",
			before: `{"metadata":{"labels":{"user-activity-level":"low","example.com/activity-x":"1"}}}`,
			after:  `{"metadata":{"labels":{"user-activity-level":"high","example.com/activity-x":"2"}}}`,
			want: []ch{
				{Field: `metadata.labels["example.com/activity-x"]`, Old: "1", New: "2"},
				{Field: "metadata.labels.user-activity-level", Old: "low", New: "high"},
			},
		},
		{
			name:   "bare secret volume source is not a credential",
			before: `{"spec":{"volumes":[{"name":"certs","secret":{"secretName":"a"}}]}}`,
			after:  `{"spec":{"volumes":[{"name":"certs","secret":{"secretName":"b"}}]}}`,
			want:   []ch{{Field: "spec.volumes[certs].secret.secretName", Old: "a", New: "b"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertChanges(t, diffObjects(t, tt.before, tt.after, tt.secret), tt.want)
		})
	}
}

func TestProjectionKeepsNoCredentials(t *testing.T) {
	obj := decodeJSON([]byte(`{"spec":{"password":"hunter2","env":[{"name":"API_TOKEN","value":"tok123"}],
		"url":"https://u:hunter2@h/x","replicas":2}}`)).(map[string]any)
	listEverything(t, workloadRef, obj)
	out := compactJSON(projectObject(obj, workloadRef))
	for _, leak := range []string{"hunter2", "tok123"} {
		if strings.Contains(out, leak) {
			t.Errorf("projection holds %q: %s", leak, out)
		}
	}
	if !strings.Contains(out, `"replicas":2`) {
		t.Errorf("projection lost a plain value: %s", out)
	}
	// The input is not modified.
	if obj["spec"].(map[string]any)["password"] != "hunter2" {
		t.Error("projectObject modified its input")
	}
}

func TestJSONPointerPath(t *testing.T) {
	doc := decodeJSON([]byte(`{"data":{"1":"b"},"spec":{"containers":[{"name":"web","env":[{"name":"A"},{"name":"DB_PASSWORD"}]}]}}`))
	tests := []struct {
		pointer string
		doc     any
		value   any
		want    string
		ok      bool
	}{
		{"/spec/placements/0/scaleSettings/minReplicas", nil, nil, "spec.placements[0].scaleSettings.minReplicas", true},
		{"/metadata/annotations/networking.datumapis.com~1display-name", nil, nil, `metadata.annotations["networking.datumapis.com/display-name"]`, true},
		{"/metadata/labels/a~0b", nil, nil, "metadata.labels[redacted]", true},
		{"/spec/containers/-", nil, map[string]any{"name": "web"}, "spec.containers[web]", true},
		{"/spec/containers/-", doc, map[string]any{"name": "web", "key": "k"}, "spec.containers[web]", true},
		{"/spec/containers/-", nil, map[string]any{"name": "bob:web"}, "spec.containers[redacted]", true},
		{"/spec/tolerations/-", nil, map[string]any{"key": "web"}, "spec.tolerations[-]", true},
		{"/spec/headers/-", nil, map[string]any{"name": "", "header": "web"}, "spec.headers[-]", true},
		{"/spec/args/-", nil, "x", "spec.args[-]", true},
		{"/0", nil, nil, `["0"]`, true},
		{"/data/1", doc, "b", `data["1"]`, true},
		{"/data/1", nil, "b", "data[1]", true},
		{"/spec/containers/0/env/1/value", doc, "x", "spec.containers[0].env[1].value", true},
		{"spec", nil, nil, "", false},
		{"", nil, nil, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.pointer, func(t *testing.T) {
			parts, ok := pointerSegments(tt.pointer)
			var path fieldPath
			if ok {
				path, ok = jsonPointerPath(newWalk(nil), parts, tt.doc, tt.value, nil)
			}
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v", ok, tt.ok)
			}
			if ok && path.String() != tt.want {
				t.Errorf("path = %q, want %q", path.String(), tt.want)
			}
		})
	}
}

// auditFixture builds an audit event for an object write.
func auditFixture(id, verb string, at time.Time, request, response string) *auditv1.Event {
	ev := &auditv1.Event{
		AuditID:                  types.UID(id),
		Stage:                    auditv1.StageResponseComplete,
		Verb:                     verb,
		RequestURI:               "/apis/compute.datumapis.com/v1alpha/namespaces/default/workloads/flurry-web",
		User:                     authnv1.UserInfo{Username: "alice@example.com"},
		ObjectRef:                &auditv1.ObjectReference{APIGroup: "compute.datumapis.com", Resource: "workloads", Namespace: "default", Name: "flurry-web"},
		ResponseStatus:           &metav1.Status{Code: 200},
		RequestReceivedTimestamp: metav1.NewMicroTime(at),
		StageTimestamp:           metav1.NewMicroTime(at),
	}
	if request != "" {
		ev.RequestObject = &runtime.Unknown{Raw: []byte(request)}
	}
	if response != "" {
		ev.ResponseObject = &runtime.Unknown{Raw: []byte(response)}
	}
	return ev
}

func secretEvent(ev *auditv1.Event) *auditv1.Event {
	ev.ObjectRef.APIGroup = ""
	ev.ObjectRef.Resource = "secrets"
	return ev
}

func TestRequestOnlyChanges(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	tests := []struct {
		name       string
		verb       string
		request    string
		response   string
		secret     bool
		want       []ch
		wantSource ChangeSource
	}{
		{
			name:       "JSON patch replace confirmed by the response",
			verb:       "patch",
			request:    `[{"op":"replace","path":"/spec/placements/0/scaleSettings/minReplicas","value":2}]`,
			response:   `{"metadata":{"name":"flurry-web","uid":"u1"},"spec":{"placements":[{"name":"default","scaleSettings":{"minReplicas":2}}]}}`,
			want:       []ch{{Field: "spec.placements[0].scaleSettings.minReplicas", New: "2"}},
			wantSource: ChangeSourceRequest,
		},
		{
			name:       "JSON patch without a response keeps the field, hides the value",
			verb:       "patch",
			request:    `[{"op":"replace","path":"/spec/placements/0/scaleSettings/minReplicas","value":2}]`,
			want:       []ch{{Field: "spec.placements[0].scaleSettings.minReplicas", New: "[hidden]"}},
			wantSource: ChangeSourceRequest,
		},
		{
			name: "JSON patch values the server overrode are dropped",
			verb: "patch",
			request: `[{"op":"replace","path":"/spec/replicas","value":50},{"op":"replace","path":"/spec/image","value":"evil:latest"},
				{"op":"remove","path":"/spec/paused"},{"op":"replace","path":"/spec/tier","value":"gold"}]`,
			response:   `{"metadata":{"name":"flurry-web","uid":"u1"},"spec":{"replicas":3,"image":"nginx:1.27","paused":true,"tier":"gold"}}`,
			want:       []ch{{Field: "spec.tier", New: "gold"}},
			wantSource: ChangeSourceRequest,
		},
		{
			name: "JSON patch add, remove, test and filtered paths",
			verb: "patch",
			request: `[
				{"op":"test","path":"/spec/x","value":1},
				{"op":"add","path":"/spec/template/spec/runtime/sandbox/containers/0/env","value":[{"name":"GREETING","value":"hi"}]},
				{"op":"remove","path":"/spec/old"},
				{"op":"replace","path":"/status/ready","value":true},
				{"op":"replace","path":"/metadata/resourceVersion","value":"9"},
				{"op":"add","path":"/metadata/annotations/networking.datumapis.com~1activity-change","value":"x"},
				{"op":"add","path":"/metadata/labels/app","value":"web"},
				{"op":"add","path":"/spec/password","value":"hunter2"}
			]`,
			response: `{"metadata":{"name":"flurry-web","uid":"u1","labels":{"app":"web"}},"spec":{"password":"hunter2",
				"template":{"spec":{"runtime":{"sandbox":{"containers":[{"name":"web","env":[{"name":"GREETING","value":"hi"}]}]}}}}}}`,
			want: []ch{
				{Field: "metadata.labels.app", New: "web"},
				{Field: "spec.old"},
				{Field: "spec.password", New: "[hidden]"},
				{Field: "spec.template.spec.runtime.sandbox.containers[0].env", New: "[GREETING]"},
			},
			wantSource: ChangeSourceRequest,
		},
		{
			name:       "index-addressed env value with no response is redacted",
			verb:       "patch",
			request:    `[{"op":"replace","path":"/spec/template/spec/containers/0/env/1/value","value":"hunter2"}]`,
			want:       []ch{{Field: "spec.template.spec.containers[0].env[1].value", New: "[hidden]"}},
			wantSource: ChangeSourceRequest,
		},
		{
			name:     "index-addressed env value resolved from the response",
			verb:     "patch",
			request:  `[{"op":"replace","path":"/spec/containers/0/env/1/value","value":"hunter2"},{"op":"replace","path":"/spec/containers/0/env/0/value","value":"info"}]`,
			response: `{"metadata":{"name":"flurry-web","uid":"u1"},"spec":{"containers":[{"name":"web","env":[{"name":"LOG_LEVEL","value":"info"},{"name":"DB_PASSWORD","value":"hunter2"}]}]}}`,
			want: []ch{
				{Field: "spec.containers[0].env[0].value", New: "[hidden]"},
				{Field: "spec.containers[0].env[1].value", New: "[hidden]"},
			},
			wantSource: ChangeSourceRequest,
		},
		{
			name:    "added or replaced env item has its credential redacted inside the JSON",
			verb:    "patch",
			request: `[{"op":"add","path":"/spec/containers/0/env/0","value":{"name":"DB_PASSWORD","value":"hunter2"}},{"op":"replace","path":"/spec/containers/0/env/1","value":{"name":"API_TOKEN","value":"tok"}}]`,
			want: []ch{
				{Field: "spec.containers[0].env[0]", New: "[hidden]"},
				{Field: "spec.containers[0].env[1]", New: "[hidden]"},
			},
			wantSource: ChangeSourceRequest,
		},
		{
			name:       "numeric map key resolved from the response",
			verb:       "patch",
			request:    `[{"op":"replace","path":"/data/1","value":"b"}]`,
			response:   `{"metadata":{"name":"flurry-web","uid":"u1"},"data":{"1":"b"}}`,
			want:       []ch{{Field: `data["1"]`, New: "[hidden]"}},
			wantSource: ChangeSourceRequest,
		},
		{
			name: "merge patch flattens leaves",
			verb: "patch",
			request: `{"apiVersion":"v1","kind":"Workload","metadata":{"name":"flurry-web","labels":{"tier":"front","gone":null},
				"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{}"}},
				"spec":{"replicas":3,"template":{"image":"nginx"},"args":["a","b"],"$setElementOrder/args":["a"]},"status":{"x":1}}`,
			response: `{"metadata":{"name":"flurry-web","uid":"u1","labels":{"tier":"front"}},"spec":{"replicas":3,"template":{"image":"nginx"},"args":["a","b"]}}`,
			want: []ch{
				{Field: "metadata.labels.gone"},
				{Field: "metadata.labels.tier", New: "front"},
				{Field: "spec.args", New: "[2 items]"},
				{Field: "spec.replicas", New: "3"},
				{Field: "spec.template.image", New: "nginx"},
			},
			wantSource: ChangeSourceRequest,
		},
		{
			name:    "merge patch with credential-looking values",
			verb:    "patch",
			request: `{"data":{"DATABASE_URL":"postgres://u:hunter2@db/x"},"spec":{"headers":[{"name":"X-Auth","value":"hunter2"}],"privateKeyPEM":"-----BEGIN"}}`,
			want: []ch{
				{Field: "data.DATABASE_URL", New: "[hidden]"},
				{Field: "spec.headers[X-Auth].value", New: "[hidden]"},
				{Field: "spec.privateKeyPEM", New: "[hidden]"},
			},
			wantSource: ChangeSourceRequest,
		},
		{
			name:       "Secret merge patch",
			verb:       "patch",
			request:    `{"metadata":{"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{\"data\":{}}"}},"stringData":{"pw":"hunter2"},"data":{"k":"aGk="},"type":"Opaque"}`,
			response:   `{"metadata":{"name":"flurry-web","uid":"u1"},"type":"Opaque","data":{"k":"aGk=","pw":"aHVudGVyMg=="}}`,
			secret:     true,
			want:       []ch{{Field: "data.k", New: "[hidden]"}, {Field: "stringData.pw", New: "[hidden]"}, {Field: "type", New: "Opaque"}},
			wantSource: ChangeSourceRequest,
		},
		{
			name:       "Secret JSON patch to the whole object and to stringData",
			verb:       "patch",
			request:    `[{"op":"add","path":"/stringData","value":{"pw":"hunter2"}},{"op":"add","path":"/","value":{"data":{"x":"hunter2"}}},{"op":"replace","path":"","value":{"data":{"y":"hunter2"}}}]`,
			secret:     true,
			want:       []ch{{Field: "data.x", New: "[hidden]"}, {Field: "data.y", New: "[hidden]"}, {Field: "stringData", New: "[hidden]"}},
			wantSource: ChangeSourceRequest,
		},
		{
			name: "index shifted by a later remove is not resolved against the final object",
			verb: "patch",
			request: `[{"op":"replace","path":"/spec/containers/0/env/1/value","value":"hunter2"},
				{"op":"remove","path":"/spec/containers/0/env/0"}]`,
			response: `{"metadata":{"name":"flurry-web","uid":"u1"},"spec":{"containers":[{"name":"web","env":[
				{"name":"DB_PASSWORD","value":"hunter2"},{"name":"LOG_LEVEL","value":"info"}]}]}}`,
			want: []ch{
				{Field: "spec.containers[0].env[0]"},
				{Field: "spec.containers[0].env[1].value", New: "[hidden]"},
			},
			wantSource: ChangeSourceRequest,
		},
		{
			name:       "index past the end of an unchanged array did not take effect",
			verb:       "patch",
			request:    `[{"op":"replace","path":"/spec/env/3/value","value":"hunter2"}]`,
			response:   `{"metadata":{"name":"flurry-web","uid":"u1"},"spec":{"env":[{"name":"LOG_LEVEL","value":"info"}]}}`,
			want:       nil,
			wantSource: ChangeSourceRequest,
		},
		{
			name:       "index to an item with no name or key is unresolved",
			verb:       "patch",
			request:    `[{"op":"replace","path":"/spec/env/0/value","value":"hunter2"}]`,
			response:   `{"metadata":{"name":"flurry-web","uid":"u1"},"spec":{"env":[{"value":"hunter2"}]}}`,
			want:       []ch{{Field: "spec.env[0].value", New: "[hidden]"}},
			wantSource: ChangeSourceRequest,
		},
		{
			name:       "index to an item keyed by a credential-like key",
			verb:       "patch",
			request:    `[{"op":"replace","path":"/spec/items/0/value","value":"hunter2"}]`,
			response:   `{"metadata":{"name":"flurry-web","uid":"u1"},"spec":{"items":[{"key":"api_token","value":"hunter2"}]}}`,
			want:       []ch{{Field: "spec.items[0].value", New: "[hidden]"}},
			wantSource: ChangeSourceRequest,
		},
		{
			name:       "replaced item without a name has its value redacted",
			verb:       "patch",
			request:    `[{"op":"replace","path":"/spec/env/0","value":{"value":"hunter2"}}]`,
			want:       []ch{{Field: "spec.env[0]", New: "[hidden]"}},
			wantSource: ChangeSourceRequest,
		},
		{
			name: "credential blobs in ConfigMap-style data",
			verb: "patch",
			request: `{"data":{"env":"AWS_SECRET_ACCESS_KEY=abc123xyz\n","hdr":"Authorization: Bearer abcdefghijkl",
				"yaml":"db:\n  pass: hunter2\n","stripe":"sk_live_abcdefghijklmnop","gh":"ghp_abcdefghijklmnopqrstuvwxyz0123456789",
				"aws":"AKIAABCDEFGHIJKLMNOP","plain":"log level is info"}}`,
			want: []ch{
				{Field: "data.aws", New: "[hidden]"},
				{Field: "data.env", New: "[hidden]"},
				{Field: "data.gh", New: "[hidden]"},
				{Field: "data.hdr", New: "[hidden]"},
				{Field: "data.plain", New: "[hidden]"},
				{Field: "data.stripe", New: "[hidden]"},
				{Field: "data.yaml", New: "[hidden]"},
			},
			wantSource: ChangeSourceRequest,
		},
		{
			name: "credential key names",
			verb: "patch",
			request: `{"spec":{"basicAuth":{"user":"u","pw":"p"},"stripe":{"key":"k"},"auth":{"username":"x"},
				"DB_PASS_OLD":"x","region":"eu"}}`,
			response: `{"metadata":{"name":"flurry-web","uid":"u1"},"spec":{"basicAuth":{"user":"u","pw":"p"},"stripe":{"key":"k"},
				"auth":{"username":"x"},"DB_PASS_OLD":"x","region":"eu"}}`,
			want: []ch{
				{Field: "spec.DB_PASS_OLD", New: "[hidden]"},
				{Field: "spec.auth.username", New: "[hidden]"},
				{Field: "spec.basicAuth.pw", New: "[hidden]"},
				{Field: "spec.basicAuth.user", New: "[hidden]"},
				{Field: "spec.region", New: "eu"},
				{Field: "spec.stripe.key", New: "[hidden]"},
			},
			wantSource: ChangeSourceRequest,
		},
		{
			name: "apply patch keeps only values the object ended up with, by item name",
			verb: "patch",
			request: `{"apiVersion":"v1","kind":"Workload","metadata":{"name":"flurry-web","labels":{"app":"web","gone":null}},
				"spec":{"replicas":3,"paused":false,"containers":[{"name":"web","image":"nginx:2","ports":[80]},
				{"name":"old","$patch":"delete"},{"name":"bare"}]}}`,
			response: `{"metadata":{"name":"flurry-web","uid":"u1","labels":{"app":"web"}},
				"spec":{"replicas":5,"paused":false,"containers":[{"name":"web","image":"nginx:2","ports":[80,443]},{"name":"bare"}]}}`,
			want: []ch{
				{Field: "metadata.labels.app", New: "web"},
				{Field: "metadata.labels.gone"},
				{Field: "spec.containers[old]"},
				{Field: "spec.containers[web].image", New: "nginx:2"},
				{Field: "spec.paused", New: "false"},
			},
			wantSource: ChangeSourceRequest,
		},
		{
			name:       "full update without a previous version records nothing",
			verb:       "update",
			request:    `{"metadata":{"name":"flurry-web"},"spec":{"replicas":3}}`,
			want:       nil,
			wantSource: ChangeSourceNone,
		},
		{
			name:       "create is not eligible",
			verb:       "create",
			request:    `{"spec":{"replicas":3}}`,
			wantSource: ChangeSourceIneligible,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev := auditFixture("a1", tt.verb, t0, tt.request, tt.response)
			if tt.secret {
				secretEvent(ev)
			}
			listBodies(t, ev)
			got, source := ComputeAuditChanges(ev, nil)
			if source != tt.wantSource {
				t.Errorf("source = %q, want %q", source, tt.wantSource)
			}
			assertChanges(t, got, tt.want)
		})
	}
}

func TestComputeAuditChangesIneligible(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	failed := auditFixture("a1", "patch", t0, `{"spec":{"a":1}}`, `{"kind":"Status"}`)
	failed.ResponseStatus = &metav1.Status{Code: 422}
	status := auditFixture("a2", "patch", t0, `{"status":{"a":1}}`, `{}`)
	status.ObjectRef.Subresource = "status"
	dry := auditFixture("a3", "patch", t0, `{"spec":{"a":1}}`, `{"spec":{"a":1}}`)
	dry.RequestURI += "?dryRun=All"
	for name, ev := range map[string]*auditv1.Event{"failed": failed, "status subresource": status, "dry run": dry, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			if got, source := ComputeAuditChanges(ev, NewObjectCache(10)); source != ChangeSourceIneligible || got != nil {
				t.Errorf("got %v, %q; want nothing", got, source)
			}
		})
	}
}

func TestComputeAuditChangesWithCache(t *testing.T) {
	listFields(t, workloadRef, "spec.a", "spec.endpoint", "spec.maxReplicas", "metadata.labels.a", "metadata.labels.tier")
	t0 := time.Unix(1700000000, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	check := func(t *testing.T, ev *auditv1.Event, c *ObjectCache, wantSource ChangeSource, want []ch) {
		t.Helper()
		got, source := ComputeAuditChanges(ev, c)
		if source != wantSource {
			t.Errorf("source = %q, want %q", source, wantSource)
		}
		assertChanges(t, got, want)
	}

	t.Run("update with a precondition diffs against that version", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c", "create", at(0), "",
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1"},"spec":{"endpoint":"https://example.com"}}`))
		ev := auditFixture("u", "update", at(1),
			`{"metadata":{"name":"flurry-web","resourceVersion":"1"},"spec":{"endpoint":"https://example.org"}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"2"},"spec":{"endpoint":"https://example.org"}}`)
		check(t, ev, c, ChangeSourceCache, []ch{{Field: "spec.endpoint", Old: "https://example.com", New: "https://example.org"}})
	})

	t.Run("controller status writes are versions too", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c", "create", at(0), "",
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1","labels":{"a":"1"}},"spec":{"x":1}}`))
		st := auditFixture("s", "update", at(1), "",
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"2","labels":{"a":"2"}},"spec":{"x":1},"status":{"ok":true}}`)
		st.ObjectRef.Subresource = "status"
		st.User.Username = "system:serviceaccount:x:controller"
		c.Observe(st)
		ev := auditFixture("p", "patch", at(2), `{"metadata":{"resourceVersion":"2","labels":{"a":"3"}}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"3","labels":{"a":"3"}},"spec":{"x":1}}`)
		check(t, ev, c, ChangeSourceCache, []ch{{Field: "metadata.labels.a", Old: "2", New: "3"}})
	})

	t.Run("precondition can name an older cached version", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("1", "create", at(0), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1"},"spec":{"a":1}}`))
		// A later write processed first by this worker.
		c.Observe(auditFixture("3", "update", at(5), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"3"},"spec":{"a":3}}`))
		ev := auditFixture("2", "update", at(2), `{"metadata":{"resourceVersion":"1"},"spec":{"a":2}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"2"},"spec":{"a":2}}`)
		check(t, ev, c, ChangeSourceCache, []ch{{Field: "spec.a", Old: "1", New: "2"}})
	})

	t.Run("redelivered write still finds its predecessor", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("1", "create", at(0), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1"},"spec":{"a":1}}`))
		ev := auditFixture("2", "update", at(1), `{"metadata":{"resourceVersion":"1"},"spec":{"a":2}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"2"},"spec":{"a":2}}`)
		c.Observe(ev) // its own version is cached before the retry
		check(t, ev, c, ChangeSourceCache, []ch{{Field: "spec.a", Old: "1", New: "2"}})
	})

	t.Run("patch without a precondition after a missed write gets new values only", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("e0", "update", at(0), "",
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"5","generation":1,"labels":{"tier":"gold"}},"spec":{}}`))
		// Alice's gold -> silver went to another replica; Bob sets silver.
		ev := auditFixture("e2", "patch", at(2), `{"metadata":{"labels":{"tier":"silver"}}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"6","generation":1,"labels":{"tier":"silver"}},"spec":{}}`)
		check(t, ev, c, ChangeSourceRequest, []ch{{Field: "metadata.labels.tier", New: "silver"}})
	})

	t.Run("unconditional update records nothing", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("f0", "update", at(0), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"5"},"data":{"x":"1"}}`))
		ev := auditFixture("f2", "update", at(2), `{"metadata":{"name":"flurry-web"},"data":{"x":"2"}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"7"},"data":{"x":"2"}}`)
		check(t, ev, c, ChangeSourceNone, nil)
		// Nor does one whose request body was not logged.
		ev = auditFixture("f3", "update", at(3), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"8"},"data":{"x":"3"}}`)
		check(t, ev, c, ChangeSourceNone, nil)
	})

	t.Run("precondition naming an uncached version falls back", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c", "create", at(0), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1"},"spec":{"a":1}}`))
		ev := auditFixture("u", "update", at(1), `{"metadata":{"resourceVersion":"7"},"spec":{"a":2}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"8"},"spec":{"a":2}}`)
		check(t, ev, c, ChangeSourceNone, nil)
	})

	t.Run("precondition equal to the response version means nothing changed", func(t *testing.T) {
		ev := auditFixture("u", "update", at(1), `{"metadata":{"resourceVersion":"4"},"spec":{"a":1}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"4"},"spec":{"a":1}}`)
		check(t, ev, nil, ChangeSourceUnchanged, nil)
	})

	t.Run("a no-op processed first does not hide the real write", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c0", "create", at(0), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1"},"spec":{"a":"1"}}`))
		// U2 (no-op on rv2) is processed before U1 (rv1 -> rv2).
		u2 := auditFixture("u2", "update", at(3), `{"metadata":{"resourceVersion":"2"},"spec":{"a":"2"}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"2"},"spec":{"a":"2"}}`)
		check(t, u2, c, ChangeSourceUnchanged, nil)
		c.Observe(u2)
		u1 := auditFixture("u1", "update", at(2), `{"metadata":{"resourceVersion":"1"},"spec":{"a":"2"}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"2"},"spec":{"a":"2"}}`)
		check(t, u1, c, ChangeSourceCache, []ch{{Field: "spec.a", Old: "1", New: "2"}})
		c.Observe(u1)
		// A later no-op patch returning rv2 is recognised against U1.
		p := auditFixture("p", "patch", at(4), `{"spec":{"a":"2"}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"2"},"spec":{"a":"2"}}`)
		check(t, p, c, ChangeSourceUnchanged, nil)
	})

	t.Run("versions served as another API version are not compared", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("v0", "update", at(0), "",
			`{"apiVersion":"autoscaling/v1","metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1"},"spec":{"targetCPUUtilizationPercentage":80}}`))
		ev := auditFixture("v1", "patch", at(1), `{"metadata":{"resourceVersion":"1"},"spec":{"maxReplicas":3}}`,
			`{"apiVersion":"autoscaling/v2","metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"2"},"spec":{"maxReplicas":3,"metrics":[]}}`)
		check(t, ev, c, ChangeSourceRequest, []ch{{Field: "spec.maxReplicas", New: "3"}})
	})

	t.Run("empty and zero resourceVersions name nothing", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c", "create", at(0), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"0"},"spec":{"a":1}}`))
		if c.Len() != 0 {
			t.Fatalf("cached a version with resourceVersion 0")
		}
		ev := auditFixture("u", "update", at(1), `{"metadata":{"resourceVersion":"0"},"spec":{"a":2}}`,
			`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"0"},"spec":{"a":2}}`)
		check(t, ev, c, ChangeSourceNone, nil)
	})

	t.Run("write that returns an already cached version changed nothing", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c", "create", at(0), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"4"},"spec":{"a":1}}`))
		ev := auditFixture("p", "patch", at(1), `{"spec":{"a":1}}`, `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"4"},"spec":{"a":1}}`)
		check(t, ev, c, ChangeSourceUnchanged, nil)
	})

	t.Run("recreated object does not diff against its predecessor", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c1", "create", at(0), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1"},"spec":{"a":1}}`))
		ev := auditFixture("p", "patch", at(5), `{"metadata":{"resourceVersion":"1"},"spec":{"a":3}}`,
			`{"metadata":{"name":"flurry-web","uid":"u2","resourceVersion":"9"},"spec":{"a":3}}`)
		check(t, ev, c, ChangeSourceRequest, []ch{{Field: "spec.a", New: "3"}})
	})

	t.Run("Secret values are redacted on both sides", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(secretEvent(auditFixture("c2", "create", at(0), "", `{"metadata":{"name":"flurry-web","uid":"u2","resourceVersion":"1"},"type":"Opaque","data":{"pw":"YQ=="}}`)))
		ev := secretEvent(auditFixture("u2", "update", at(1), `{"metadata":{"resourceVersion":"1"}}`,
			`{"metadata":{"name":"flurry-web","uid":"u2","resourceVersion":"2"},"type":"Opaque","data":{"pw":"Yg==","new":""}}`))
		check(t, ev, c, ChangeSourceCache, []ch{{Field: "data.pw", Old: "[hidden]", New: "[hidden]"}})
	})
}
