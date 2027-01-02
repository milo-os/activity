package processor

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
)

// Tests of the key denylist, value shapes, paths and caching use made-up
// fields. They list those fields as safe first, so what they see hidden is
// hidden by the layer under test and not for want of being listed.

// workloadRef is the kind auditFixture writes.
var workloadRef = &auditv1.ObjectReference{APIGroup: "compute.datumapis.com", Resource: "workloads"}

// listFields makes patterns the safe fields of ref's kind for the test.
func listFields(t *testing.T, ref *auditv1.ObjectReference, patterns ...string) {
	t.Helper()
	key := resourceKey{ref.APIGroup, ref.Resource}
	trees, err := compileSafeFields(map[resourceKey][]string{key: patterns})
	if err != nil {
		t.Fatal(err)
	}
	setFields(t, ref, trees[key])
}

// listEverything makes every field of the given objects safe for ref's kind
// for the test.
func listEverything(t *testing.T, ref *auditv1.ObjectReference, objs ...any) {
	t.Helper()
	root := &fieldNode{}
	for _, obj := range objs {
		root.addAll(obj)
	}
	setFields(t, ref, root)
}

// listBodies is listEverything for the objects in audit events' bodies.
func listBodies(t *testing.T, events ...*auditv1.Event) {
	t.Helper()
	var objs []any
	for _, ev := range events {
		b := NewAuditBodies(ev)
		resp, _, _ := b.Response()
		objs = append(objs, b.Request(), resp)
	}
	listEverything(t, events[0].ObjectRef, objs...)
}

func setFields(t *testing.T, ref *auditv1.ObjectReference, root *fieldNode) {
	t.Helper()
	before := safeFieldTrees
	safeFieldTrees = maps.Clone(before)
	safeFieldTrees[resourceKey{ref.APIGroup, ref.Resource}] = root
	t.Cleanup(func() { safeFieldTrees = before })
}

func (n *fieldNode) addAll(v any) {
	n.listed = true
	switch v := v.(type) {
	case map[string]any:
		if n.keys == nil {
			n.keys = map[string]*fieldNode{}
		}
		for k, item := range v {
			if n.keys[k] == nil {
				n.keys[k] = &fieldNode{}
			}
			n.keys[k].addAll(item)
		}
	case []any:
		if n.items == nil {
			n.items = &fieldNode{}
		}
		for _, item := range v {
			n.items.addAll(item)
		}
	}
}

// TestSafeFieldsTable checks every entry of the table is well formed and can
// take effect: a field the denylist always hides must not be listed.
func TestSafeFieldsTable(t *testing.T) {
	trees, err := compileSafeFields(safeFields)
	if err != nil {
		t.Fatal(err)
	}
	for key, patterns := range safeFields {
		if len(patterns) == 0 || key.resource == "" || key.group == "core" {
			t.Errorf("%v: empty or unreachable entry", key)
		}
		for _, p := range patterns {
			if !strings.HasPrefix(p, "spec.") {
				t.Errorf("%v: %s is outside spec", key, p)
			}
			st := newWalk(&auditv1.ObjectReference{APIGroup: key.group, Resource: key.resource}).root()
			for _, part := range strings.Split(p, ".") {
				st = st.child(keySeg(strings.TrimRight(part, "[]")))
				for range strings.Count(part, "[]") {
					st = st.child(nameSeg("x"))
				}
			}
			if !st.shows("x") {
				t.Errorf("%v: %s is listed but always hidden", key, p)
			}
		}
		if trees[key].listed {
			t.Errorf("%v: the whole object is listed", key)
		}
	}
}

func TestSafeFieldPatterns(t *testing.T) {
	for _, p := range []string{"", ".", "spec.", ".spec", "spec..a", "spec.a[", "spec.a]", "spec.a[0]", "spec.a[web]",
		"spec.[]", "[]", "spec.*", "spec.labels[*]", "spec.a b", "spec.a[].", `spec["a"]`} {
		if err := (&fieldNode{}).add(p); err == nil {
			t.Errorf("pattern %q accepted", p)
		}
	}
	if _, err := compileSafeFields(map[resourceKey][]string{{"", "x"}: {"spec.a", "spec.a"}}); err == nil {
		t.Error("duplicate pattern accepted")
	}

	tree := &fieldNode{}
	for _, p := range []string{"spec.a", "spec.list[].image", "spec.grid[][]"} {
		if err := tree.add(p); err != nil {
			t.Fatal(err)
		}
	}
	unresolved := pathSeg{kind: segIndex, index: 3, unresolved: true}
	for _, tc := range []struct {
		path fieldPath
		want bool
	}{
		{nil, false},
		{fieldPath{keySeg("spec")}, false},
		{fieldPath{keySeg("spec"), keySeg("a")}, true},
		{fieldPath{keySeg("spec"), keySeg("a"), keySeg("b")}, false},
		{fieldPath{keySeg("spec"), keySeg("a"), indexSeg(0)}, false},
		{fieldPath{keySeg("spec"), keySeg("A")}, false},
		{fieldPath{keySeg("spec.a")}, false},
		{fieldPath{keySeg("spec"), keySeg("list"), nameSeg("web"), keySeg("image")}, true},
		{fieldPath{keySeg("spec"), keySeg("list"), indexSeg(7), keySeg("image")}, true},
		{fieldPath{keySeg("spec"), keySeg("list"), unresolved, keySeg("image")}, true},
		{fieldPath{keySeg("spec"), keySeg("list"), keySeg("web"), keySeg("image")}, false},
		{fieldPath{keySeg("spec"), keySeg("list"), keySeg("[]"), keySeg("image")}, false},
		{fieldPath{keySeg("spec"), keySeg("list"), nameSeg("web")}, false},
		{fieldPath{keySeg("spec"), keySeg("grid"), indexSeg(0), indexSeg(1)}, true},
		{fieldPath{keySeg("spec"), keySeg("grid"), indexSeg(0)}, false},
	} {
		n := tree
		for _, seg := range tc.path {
			n = n.child(seg)
		}
		if got := n != nil && n.listed; got != tc.want {
			t.Errorf("%s listed = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// routeChanges computes the changes of one write from before to after (spec
// objects) every way there is: against the cached version, and from a merge
// patch and a JSON patch alone. The JSON patch replaces every scalar by index.
func routeChanges(t *testing.T, ref auditv1.ObjectReference, before, after string) map[string][]ch {
	t.Helper()
	t0 := time.Unix(1700000000, 0)
	object := func(rv, spec string) string {
		return fmt.Sprintf(`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":%q},"spec":%s}`, rv, spec)
	}
	event := func(id, verb, request, response string) *auditv1.Event {
		ev := auditFixture(id, verb, t0, request, response)
		ev.ObjectRef.APIGroup, ev.ObjectRef.Resource = ref.APIGroup, ref.Resource
		return ev
	}
	compute := func(ev *auditv1.Event, c *ObjectCache, want ChangeSource) []ch {
		got, source := ComputeAuditChanges(ev, c)
		if source != want {
			t.Fatalf("source = %q, want %q", source, want)
		}
		return got
	}

	c := NewObjectCache(10)
	c.Observe(event("c", "create", "", object("1", before)))
	var ops []any
	var walk func(pointer string, v any)
	walk = func(pointer string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, item := range v {
				walk(pointer+"/"+strings.ReplaceAll(k, "/", "~1"), item)
			}
		case []any:
			for i, item := range v {
				walk(fmt.Sprintf("%s/%d", pointer, i), item)
			}
		default:
			ops = append(ops, map[string]any{"op": "replace", "path": pointer, "value": v})
		}
	}
	walk("/spec", decodeJSON([]byte(after)))
	return map[string][]ch{
		"cache":       compute(event("u", "update", `{"metadata":{"resourceVersion":"1"}}`, object("2", after)), c, ChangeSourceCache),
		"merge patch": compute(event("m", "patch", `{"spec":`+after+`}`, object("2", after)), nil, ChangeSourceRequest),
		"JSON patch":  compute(event("j", "patch", compactJSON(ops), object("2", after)), nil, ChangeSourceRequest),
	}
}

// issueExamples are the word-like secrets reported in
// https://github.com/milo-os/activity/issues/398, whose shape is safe.
var issueExamples = []string{"hunter2", "letmein", "correcthorse", "swordfish", "mysecret", "ghp_abcdEFGH", "sk-live-9a8b", "dGVzdA"}

// issueKeys are the neutral keys reported there.
var issueKeys = []string{"key", "value", "cert", "certificate", "connection", "uri", "url", "hmac", "jwt", "sas",
	"kubeconfig", "config", "data", "content", "body", "payload", "code"}

// issueLists are the {name, value} lists reported there.
var issueLists = []string{"environment", "variables", "settings", "params", "options", "properties", "envVars", "extraEnv"}

func TestUnlistedFieldsAreHidden(t *testing.T) {
	// Every shape the old rules showed, including numbers and booleans.
	values := append([]string{"4821", "true", "false", "0.5", `"10.0.0.1"`, `"https://example.com"`, `"nginx:1.27"`}, quoted(issueExamples)...)
	// Two specs, so each stays under MaxActivityChanges.
	keys := func(v string) string {
		var fields []string
		for _, k := range issueKeys {
			fields = append(fields, fmt.Sprintf(`%q:%s`, k, v), fmt.Sprintf(`"nested_%s":{%q:%s}`, k, k, v))
		}
		return "{" + strings.Join(fields, ",") + "}"
	}
	lists := func(v string) string {
		var fields []string
		for _, k := range issueLists {
			fields = append(fields, fmt.Sprintf(`%q:[{"name":"REGION","value":%s}]`, k, v))
		}
		fields = append(fields, fmt.Sprintf(`"items":[%s],"unnamed":[{"key":"a","value":%s}],"ref":{"name":%s}`, v, v, v))
		return "{" + strings.Join(fields, ",") + "}"
	}
	for name, ref := range map[string]auditv1.ObjectReference{
		"known kind":   *workloadRef,
		"unknown kind": {APIGroup: "example.com", Resource: "widgets"},
	} {
		for _, v := range values {
			for _, spec := range []func(string) string{keys, lists} {
				for route, got := range routeChanges(t, ref, spec(`"before"`), spec(v)) {
					if len(got) == 0 {
						t.Errorf("%s, %s, %s: no changes", name, route, v)
					}
					for _, c := range got {
						if route == "cache" && c.Old != hiddenValue || c.New != hiddenValue && c.New != "[1 item]" {
							t.Errorf("%s, %s, %s: shown %+v", name, route, v, c)
						}
					}
				}
			}
		}
	}
}

func quoted(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = compactJSON(s)
	}
	return out
}

func TestWholeObjectAddsShowNoValues(t *testing.T) {
	for _, ref := range []auditv1.ObjectReference{*workloadRef, {APIGroup: "example.com", Resource: "widgets"}} {
		for _, secret := range issueExamples {
			added := fmt.Sprintf(`{"config":{"data":%q,"pin":4821},"extraEnv":[{"name":"REGION","value":%q}],"codes":[%q,4821]}`, secret, secret, secret)
			routes := routeChanges(t, ref, `{}`, added)
			t0 := time.Unix(1700000000, 0)
			whole := auditFixture("w", "patch", t0, `[{"op":"add","path":"/spec","value":`+added+`}]`,
				`{"metadata":{"name":"flurry-web","uid":"u1"},"spec":`+added+`}`)
			whole.ObjectRef.APIGroup, whole.ObjectRef.Resource = ref.APIGroup, ref.Resource
			routes["whole-object JSON patch"], _ = ComputeAuditChanges(whole, nil)
			for route, got := range routes {
				if out := formatChanges(got); len(got) == 0 || strings.Contains(out, secret) || strings.Contains(out, "4821") {
					t.Errorf("%s, %s: %s", ref.Resource, route, out)
				}
			}
		}
	}
}

func TestListedFieldsShowValues(t *testing.T) {
	spec := func(replicas int, image string, port int, escalate bool, greeting string) string {
		return fmt.Sprintf(`{"placements":[{"name":"default","scaleSettings":{"minReplicas":%d}}],
			"template":{"spec":{"runtime":{"sandbox":{"containers":[{"name":"web","image":%q,"ports":[{"name":"http","port":%d}],
			"securityContext":{"allowPrivilegeEscalation":%t},"env":[{"name":"GREETING","value":%q}]}]}}}}}`, replicas, image, port, escalate, greeting)
	}
	before := spec(1, "ghcr.io/acme/web:v1.2.0", 8080, true, "hi")
	after := spec(3, "ghcr.io/acme/web:v1.3.0", 8081, false, "hello")
	named := "spec.template.spec.runtime.sandbox.containers[web]"
	indexed := "spec.template.spec.runtime.sandbox.containers[0]"
	want := func(placement, container, port string, cached bool) []ch {
		cs := []ch{
			{Field: "spec.placements" + placement + ".scaleSettings.minReplicas", Old: "1", New: "3"},
			{Field: container + ".env[GREETING].value", Old: "[hidden]", New: "[hidden]"},
			{Field: container + ".image", Old: "ghcr.io/acme/web:v1.2.0", New: "ghcr.io/acme/web:v1.3.0"},
			{Field: container + ".ports" + port + ".port", Old: "8080", New: "8081"},
			{Field: container + ".securityContext.allowPrivilegeEscalation", Old: "true", New: "false"},
		}
		if !cached {
			for i := range cs {
				cs[i].Old = ""
			}
		}
		return cs
	}
	routes := routeChanges(t, *workloadRef, before, after)
	assertChanges(t, routes["cache"], want("[default]", named, "[http]", true))
	assertChanges(t, routes["merge patch"], want("[default]", named, "[http]", false))

	// The JSON patch also restates names and the env item, by index.
	byField := map[string]string{}
	for _, c := range routes["JSON patch"] {
		byField[c.Field] = c.New
	}
	for field, value := range map[string]string{
		"spec.placements[0].name":                             "default",
		"spec.placements[0].scaleSettings.minReplicas":        "3",
		indexed + ".name":                                     "web",
		indexed + ".image":                                    "ghcr.io/acme/web:v1.3.0",
		indexed + ".ports[0].name":                            "http",
		indexed + ".ports[0].port":                            "8081",
		indexed + ".securityContext.allowPrivilegeEscalation": "false",
		indexed + ".env[0].name":                              "[hidden]",
		indexed + ".env[0].value":                             "[hidden]",
	} {
		if byField[field] != value {
			t.Errorf("JSON patch: %s = %q, want %q", field, byField[field], value)
		}
	}

	// The same field of another kind, group or version of the name is hidden.
	for _, ref := range []auditv1.ObjectReference{
		{APIGroup: "example.com", Resource: "workloads"},
		{APIGroup: "", Resource: "workloads"},
		{APIGroup: "compute.datumapis.com", Resource: "instances"},
		{APIGroup: "compute.datumapis.com", Resource: "Workloads"},
		{},
	} {
		for route, got := range routeChanges(t, ref, before, after) {
			if out := formatChanges(got); len(got) == 0 || strings.Contains(out, "ghcr.io") || strings.Contains(out, "808") {
				t.Errorf("%v, %s: %s", ref, route, out)
			}
		}
	}
}

func TestCoreGroupSpellings(t *testing.T) {
	for _, group := range []string{"", "core"} {
		got := routeChanges(t, auditv1.ObjectReference{APIGroup: group, Resource: "services"},
			`{"type":"ClusterIP","externalName":"a"}`, `{"type":"LoadBalancer","externalName":"b"}`)["cache"]
		assertChanges(t, got, []ch{
			{Field: "spec.externalName", Old: "[hidden]", New: "[hidden]"},
			{Field: "spec.type", Old: "ClusterIP", New: "LoadBalancer"},
		})
	}
	if w := newWalk(nil); w.root().child(keySeg("spec")).child(keySeg("type")).shows("ClusterIP") {
		t.Error("a nil object reference shows values")
	}
}

// TestListingNeverOverridesTheOtherChecks lists fields by mistake and checks
// the denylist and the value shapes still hide them.
func TestListingNeverOverridesTheOtherChecks(t *testing.T) {
	listFields(t, workloadRef, "spec.password", "spec.apiKeys.ci", "spec.env[].value", "spec.command[]", "spec.vars[].value",
		"spec.pair.value", "spec.note", "spec.config", "data.x", "metadata.annotations.a")
	routes := routeChanges(t, *workloadRef,
		`{"password":"a","apiKeys":{"ci":"a"},"env":[{"name":"MODE","value":"a"}],"command":["a"],"vars":[{"name":"DB_PASSWORD","value":"a"}],
			"pair":{"key":"api_token","value":"a"},"note":"two words","config":{"x":"a"}}`,
		`{"password":"b","apiKeys":{"ci":"b"},"env":[{"name":"MODE","value":"b"}],"command":["b"],"vars":[{"name":"DB_PASSWORD","value":"b"}],
			"pair":{"key":"region","value":"b"},"note":"three more words","config":{"x":"b"}}`)
	for _, c := range routes["cache"] {
		if c.Old != hiddenValue || c.New != hiddenValue {
			t.Errorf("cache: shown %+v", c)
		}
	}
	if len(routes["cache"]) != 9 {
		t.Errorf("cache: %s", formatChanges(routes["cache"]))
	}
	for _, route := range []string{"merge patch", "JSON patch"} {
		for _, c := range routes[route] {
			// Nothing in the patch says the key used to be api_token.
			if c.New != hiddenValue && c.Field != "spec.pair.value" && c.Field != "spec.command" {
				t.Errorf("%s: shown %+v", route, c)
			}
		}
	}

	ref := &auditv1.ObjectReference{APIGroup: "", Resource: "secrets"}
	listFields(t, ref, "data.k", "stringData.k", "spec.k")
	st := newWalk(ref).root()
	for _, top := range []string{"data", "stringData", "spec"} {
		if st.child(keySeg(top)).child(keySeg("k")).shows("word") {
			t.Errorf("a listed field of a Secret is shown under %s", top)
		}
	}
}

// TestItemNames checks list items are still found and shown in paths by name,
// while a name that is itself the changed value is hidden unless listed.
func TestItemNames(t *testing.T) {
	widgets := auditv1.ObjectReference{APIGroup: "example.com", Resource: "widgets"}
	t.Run("unlisted names still identify items", func(t *testing.T) {
		routes := routeChanges(t, widgets,
			`{"containers":[{"name":"web","pin":1},{"name":"sidecar","pin":1}]}`,
			`{"containers":[{"name":"sidecar","pin":1},{"name":"web","pin":2},{"name":"extra"}]}`)
		assertChanges(t, routes["cache"], []ch{
			{Field: "spec.containers[extra]", New: "{name}"},
			{Field: "spec.containers[web].pin", Old: "[hidden]", New: "[hidden]"},
		})
		assertChanges(t, routes["merge patch"], []ch{
			{Field: "spec.containers[sidecar].pin", New: "[hidden]"},
			{Field: "spec.containers[web].pin", New: "[hidden]"},
		})
	})
	t.Run("a changed name is hidden", func(t *testing.T) {
		// Two items share a name, so the lists compare by index.
		before, after := `{"items":[{"name":"a"},{"name":"a"}]}`, `{"items":[{"name":"a"},{"name":"swordfish"}]}`
		assertChanges(t, routeChanges(t, widgets, before, after)["cache"], []ch{{Field: "spec.items[1].name", Old: "[hidden]", New: "[hidden]"}})

		listFields(t, &widgets, "spec.items[].name")
		assertChanges(t, routeChanges(t, widgets, before, after)["cache"], []ch{{Field: "spec.items[1].name", Old: "a", New: "swordfish"}})
	})
	t.Run("only a list item's own name is kept in the cache", func(t *testing.T) {
		out := compactJSON(projectObject(decodeJSON([]byte(`{"spec":{"name":"alpha","ref":{"name":"bravo"},"tokens":[{"name":"charlie"}],
			"list":[{"name":"kept","sub":{"name":"delta"},"key":"echo"},{"name":"user:foxtrot"},{"name":"h.io/x:golf"}]}}`)).(map[string]any), &widgets))
		for _, name := range []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf"} {
			if strings.Contains(out, name) {
				t.Errorf("projection holds %q: %s", name, out)
			}
		}
		if !strings.Contains(out, `"name":"kept"`) {
			t.Errorf("projection lost the item name: %s", out)
		}
	})
}

// TestListSummaries checks a list added whole shows its items' names only
// when those may be shown, the same from the cache and from a JSON patch.
func TestListSummaries(t *testing.T) {
	names := func(n int) string {
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprintf(`{"name":"item-%d"}`, i)
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	for _, tc := range []struct {
		name   string
		field  string // under spec
		list   string
		listed []string
		want   string
	}{
		{"unlisted name", "items", `[{"name":"hunter2"}]`, nil, "[1 item]"},
		{"unlisted names", "items", `[{"name":"hunter2"},{"name":"b"}]`, []string{"spec.items[].image", "spec.items[]", "spec.name"}, "[2 items]"},
		{"listed names", "items", `[{"name":"web"},{"name":"sidecar"}]`, []string{"spec.items[].name"}, "[web, sidecar]"},
		{"listed under args", "args", `[{"name":"hunter2"}]`, []string{"spec.args[].name"}, "[1 item]"},
		{"listed under a credential", "tokens", `[{"name":"hunter2"}]`, []string{"spec.tokens[].name"}, "[1 item]"},
		{"listed with unsafe shapes", "items", `[{"name":"web"},{"name":"bob:hunter2"},{"name":"7KQ2P-M9X4T-R8W3J"},{"name":"` + strings.Repeat("web-", 20) + `web"}]`,
			[]string{"spec.items[].name"}, "[web, [redacted], [redacted], [redacted]]"},
		{"listed but not all named", "items", `[{"name":"web"},{"image":"x"}]`, []string{"spec.items[].name"}, "[2 items]"},
		{"listed but no string", "items", `[{"name":true}]`, []string{"spec.items[].name"}, "[1 item]"},
		{"unlisted and no string", "items", `[{"name":true}]`, nil, "[1 item]"},
		{"past the walk limit", "items", names(maxWalkListItems + 1), []string{"spec.items[].name"}, "[hidden]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listFields(t, workloadRef, tc.listed...)
			t0 := time.Unix(1700000000, 0)
			before := `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1"},"spec":{}}`
			after := fmt.Sprintf(`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"2"},"spec":{%q:%s}}`, tc.field, tc.list)
			want := []ch{{Field: "spec." + tc.field, New: tc.want}}

			c := NewObjectCache(10)
			c.Observe(auditFixture("c", "create", t0, "", before))
			update := auditFixture("u", "update", t0, `{"metadata":{"resourceVersion":"1"}}`, after)
			got, source := ComputeAuditChanges(update, c)
			if source != ChangeSourceCache {
				t.Fatalf("source = %q", source)
			}
			assertChanges(t, got, want)

			patch := fmt.Sprintf(`[{"op":"add","path":"/spec/%s","value":%s}]`, tc.field, tc.list)
			got, _ = ComputeAuditChanges(auditFixture("p", "patch", t0, patch, after), nil)
			assertChanges(t, got, want)

			// Removed whole, the old side is a summary of the cached version.
			c = NewObjectCache(10)
			c.Observe(auditFixture("c", "create", t0, "", strings.Replace(after, `"2"`, `"1"`, 1)))
			got, _ = ComputeAuditChanges(auditFixture("u", "update", t0, `{"metadata":{"resourceVersion":"1"}}`, strings.Replace(before, `"1"`, `"2"`, 1)), c)
			assertChanges(t, got, []ch{{Field: "spec." + tc.field, Old: tc.want}})
		})
	}
}

// TestUnsafeItemNamesMatch checks items whose names may not appear in a path
// are still compared with themselves, wherever they are in the list.
func TestUnsafeItemNamesMatch(t *testing.T) {
	widgets := auditv1.ObjectReference{APIGroup: "example.com", Resource: "widgets"}
	list := func(items ...string) string { return `{"upstreams":[` + strings.Join(items, ",") + `]}` }
	item := func(name string, weight int) string { return fmt.Sprintf(`{"name":%q,"weight":%d}`, name, weight) }
	const a, b, c = "10.0.0.1:8080", "10.0.0.2:8080", "10.0.0.3:8080"
	hidden := func(field string) ch { return ch{Field: field, Old: "[hidden]", New: "[hidden]"} }

	for _, tc := range []struct {
		name          string
		before, after string
		want          []ch
	}{
		{"inserted at the head", list(item(a, 1), item(b, 2)), list(item(c, 3), item(a, 1), item(b, 2)),
			[]ch{{Field: "spec.upstreams[redacted]", New: "{name, weight}"}}},
		{"removed at the head", list(item(a, 1), item(b, 2)), list(item(b, 2)),
			[]ch{{Field: "spec.upstreams[redacted]", Old: "{name, weight}"}}},
		{"reordered", list(item(a, 1), item(b, 2)), list(item(b, 2), item(a, 1)), nil},
		{"one of two changed", list(item(a, 1), item(b, 1)), list(item(b, 2), item(a, 1)),
			[]ch{hidden("spec.upstreams[redacted].weight")}},
		{"values swapped", list(item(a, 1), item(b, 2)), list(item(a, 2), item(b, 1)),
			[]ch{hidden("spec.upstreams[redacted].weight"), hidden("spec.upstreams[redacted].weight")}},
		{"credential-like names", list(item("X-Auth: a", 1), item("X-Auth: b", 2)), list(item("X-Auth: c", 3), item("X-Auth: a", 1), item("X-Auth: b", 2)),
			[]ch{{Field: "spec.upstreams[redacted]", New: "{name, weight}"}}},
		{"mixed with a safe name", list(item("web", 1), item(a, 1)), list(item(a, 1), item("web", 2)),
			[]ch{hidden("spec.upstreams[web].weight")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertChanges(t, routeChanges(t, widgets, tc.before, tc.after)["cache"], tc.want)
		})
	}

	t.Run("a merge patch names them the same", func(t *testing.T) {
		listFields(t, &widgets, "spec.upstreams[].weight")
		routes := routeChanges(t, widgets, list(item(a, 1), item("web", 2)), list(item("web", 4), item(a, 3)))
		assertChanges(t, routes["cache"], []ch{
			{Field: "spec.upstreams[redacted].weight", Old: "1", New: "3"},
			{Field: "spec.upstreams[web].weight", Old: "2", New: "4"},
		})
		assertChanges(t, routes["merge patch"], []ch{
			{Field: "spec.upstreams[redacted].weight", New: "3"},
			{Field: "spec.upstreams[web].weight", New: "4"},
		})
	})
	t.Run("what the name says about its value is kept", func(t *testing.T) {
		vars := func(v string) string {
			return fmt.Sprintf(`{"vars":[{"name":"DB PASSWORD","value":%q},{"name":"my headers","X-Session":%q}]}`, v, v)
		}
		listEverything(t, &widgets, decodeJSON([]byte(`{"spec":`+vars("a")+`}`)))
		for route, got := range routeChanges(t, widgets, vars("before"), vars("hunter2")) {
			if out := formatChanges(got); len(got) == 0 || strings.Contains(out, "hunter2") {
				t.Errorf("%s: %s", route, out)
			}
		}
	})
	t.Run("a name that is no string is not a name", func(t *testing.T) {
		got := routeChanges(t, widgets, `{"l":[{"name":true,"a":1}]}`, `{"l":[{"name":true,"a":2}]}`)["cache"]
		assertChanges(t, got, []ch{hidden("spec.l[0].a")})
	})
}

// TestAppendedItems checks an item appended by a JSON patch is named in the
// path by its name only, under the same rule as any other list item name, and
// never by its key or header.
func TestAppendedItems(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	const secret = "correct-horse"
	long := strings.Repeat("correct-horse-", 5) + "web" // safe in a key, too long for a value
	for _, tc := range []struct {
		name  string
		list  string // pointer to the list
		item  string
		field string
	}{
		{"toleration key", "/spec/template/spec/tolerations", `{"key":"correct-horse","operator":"Exists"}`, "spec.template.spec.tolerations[-]"},
		{"header", "/spec/headers", `{"header":"correct-horse","value":"x"}`, "spec.headers[-]"},
		{"key and header", "/spec/rules", `{"key":"correct-horse","header":"correct-horse"}`, "spec.rules[-]"},
		{"empty name and a key", "/spec/rules", `{"name":"","key":"correct-horse"}`, "spec.rules[-]"},
		{"name that is no string and a key", "/spec/rules", `{"name":{"x":"correct-horse"},"key":"correct-horse"}`, "spec.rules[-]"},
		{"bare string", "/spec/hosts", `"correct-horse"`, "spec.hosts[-]"},
		{"safe name", "/spec/template/spec/containers", `{"name":"web","image":"correct-horse"}`, "spec.template.spec.containers[web]"},
		{"safe name and a key", "/spec/rules", `{"name":"web","key":"correct-horse","header":"correct-horse"}`, "spec.rules[web]"},
		{"unsafe name", "/spec/template/spec/containers", `{"name":"bob:correct-horse"}`, "spec.template.spec.containers[redacted]"},
		{"unsafe name and a key", "/spec/rules", `{"name":"bob:correct-horse","key":"correct-horse"}`, "spec.rules[redacted]"},
		{"name too long to show", "/spec/rules", `{"name":"` + long + `"}`, "spec.rules[redacted]"},
		{"name under args", "/spec/args", `{"name":"correct-horse"}`, "spec.args[redacted]"},
		{"name under a credential", "/spec/tokens", `{"name":"correct-horse"}`, "spec.tokens[redacted]"},
		{"env name", "/spec/env", `{"name":"GREETING","value":"correct-horse"}`, "spec.env[GREETING]"},
	} {
		// The object before and after, with the list at its pointer.
		object := func(rv, items string) string {
			parts := strings.Split(tc.list[1:], "/")
			for i := len(parts) - 1; i >= 0; i-- {
				items = fmt.Sprintf(`{%q:%s}`, parts[i], items)
			}
			return fmt.Sprintf(`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":%q},%s`, rv, items[1:])
		}
		for kind, ref := range map[string]auditv1.ObjectReference{
			"Deployment":   {APIGroup: "apps", Resource: "deployments"},
			"unknown kind": {APIGroup: "example.com", Resource: "widgets"},
		} {
			event := func(verb, request, response string) *auditv1.Event {
				ev := auditFixture(verb, verb, t0, request, response)
				ev.ObjectRef.APIGroup, ev.ObjectRef.Resource = ref.APIGroup, ref.Resource
				return ev
			}
			cache := NewObjectCache(10)
			cache.Observe(event("create", "", object("1", `[]`)))
			patch := fmt.Sprintf(`[{"op":"add","path":"%s/-","value":%s}]`, tc.list, tc.item)
			after := object("2", "["+tc.item+"]")
			for route, in := range map[string]struct {
				response string
				cache    *ObjectCache
			}{
				"no response":                     {"", nil},
				"response":                        {after, nil},
				"cached version, no precondition": {after, cache},
			} {
				t.Run(tc.name+"/"+kind+"/"+route, func(t *testing.T) {
					got, source := ComputeAuditChanges(event("patch", patch, in.response), in.cache)
					if source != ChangeSourceRequest {
						t.Fatalf("source = %q", source)
					}
					assertChanges(t, got, []ch{{Field: tc.field, New: "[hidden]"}})
					if out := compactJSON(got); strings.Contains(out, secret) {
						t.Errorf("leaked: %s", out)
					}
				})
			}
		}
	}
}

// TestAppendedItemValuesStayHidden checks leaving an appended item's key or
// header out of its path does not lose what it says about the value next to it.
func TestAppendedItemValuesStayHidden(t *testing.T) {
	w := newWalk(&auditv1.ObjectReference{APIGroup: "example.com", Resource: "widgets"})
	for _, item := range []string{`{"key":"api_token"}`, `{"header":"X-Auth"}`, `{"name":"DB_PASSWORD"}`, `{"name":"DB PASSWORD"}`, `{}`} {
		path, ok := jsonPointerPath(w, []string{"spec", "vars", "-"}, nil, decodeJSON([]byte(item)), nil)
		if !ok {
			t.Fatalf("%s: no path", item)
		}
		if !w.stateOf(append(path, keySeg("value"))).self {
			t.Errorf("%s: the value next to it is not hidden", item)
		}
	}
}

// TestItemKeysAreNotPaths checks no other way of describing a write puts an
// item's key or header, or a name that may not be shown, in the changes.
func TestItemKeysAreNotPaths(t *testing.T) {
	for _, ref := range []auditv1.ObjectReference{{APIGroup: "apps", Resource: "deployments"}, {APIGroup: "example.com", Resource: "widgets"}} {
		for _, item := range []string{`{"key":"correct-horse","n":%d}`, `{"header":"correct-horse","n":%d}`, `{"name":"bob:correct-horse","n":%d}`,
			`{"name":"web","key":"correct-horse","n":%d}`, `{"name":"","key":"correct-horse","n":%d}`} {
			one, two := fmt.Sprintf(item, 1), fmt.Sprintf(item, 2)
			for name, specs := range map[string][2]string{
				"item changed": {`{"l":[` + one + `]}`, `{"l":[` + two + `]}`},
				"item added":   {`{"l":[]}`, `{"l":[` + one + `]}`},
				"item removed": {`{"l":[` + one + `],"a":1}`, `{"l":[],"a":2}`},
				"list added":   {`{}`, `{"l":[` + one + `]}`},
			} {
				routes := routeChanges(t, ref, specs[0], specs[1])
				resp := `{"metadata":{"name":"flurry-web","uid":"u1"},"spec":` + specs[1] + `}`
				for op, patch := range map[string]string{
					"strategic merge delete": `{"spec":{"$setElementOrder/l":[` + one + `],"l":[` + strings.Replace(one, "{", `{"$patch":"delete",`, 1) + `]}}`,
					"whole-object":           `[{"op":"replace","path":"","value":{"spec":` + specs[1] + `}}]`,
					"insert by index":        `[{"op":"add","path":"/spec/l/0","value":` + one + `}]`,
					"test, move and copy": `[{"op":"test","path":"/spec/l/-","value":` + one + `},{"op":"move","from":"/spec/l/0","path":"/spec/l/-","value":` + one + `},
						{"op":"copy","from":"/spec/l/0","path":"/spec/l/-","value":` + one + `},{"op":"replace","path":"/spec/a","value":2}]`,
				} {
					for _, response := range []string{"", resp} {
						ev := auditFixture("p", "patch", time.Unix(1700000000, 0), patch, response)
						ev.ObjectRef.APIGroup, ev.ObjectRef.Resource = ref.APIGroup, ref.Resource
						routes[fmt.Sprintf("%s, response %t", op, response != "")], _ = ComputeAuditChanges(ev, nil)
					}
				}
				for route, got := range routes {
					if out := compactJSON(got); strings.Contains(out, "correct-horse") {
						t.Errorf("%s, %s, %s, %s: %s", ref.Resource, item, name, route, out)
					}
				}
			}
		}
	}
}

func TestCacheHoldsNoUnlistedValue(t *testing.T) {
	c := NewObjectCache(10)
	c.Observe(auditFixture("c", "create", time.Unix(1700000000, 0), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1",
		"labels":{"tier":"swordfish"}},"spec":{"data":"letmein","pin":4821,"on":true,"extraEnv":[{"name":"REGION","value":"hunter2"}],
		"placements":[{"name":"default","scaleSettings":{"minReplicas":7}}]}}`))
	content := string(c.items[objectKey(auditFixture("x", "get", time.Time{}, "", ""), objectMeta{})].Value.(*cachedObject).versions[0].content)
	for _, hidden := range []string{"swordfish", "letmein", "4821", "true", "hunter2"} {
		if strings.Contains(content, hidden) {
			t.Errorf("cache holds %q: %s", hidden, content)
		}
	}
	if !strings.Contains(content, `"minReplicas":7`) {
		t.Errorf("cache lost a listed value: %s", content)
	}
}
