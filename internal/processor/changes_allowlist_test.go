package processor

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
)

func TestSafeString(t *testing.T) {
	shown := []string{
		"", "nginx", "nginx:1.27", "ghcr.io/datum-cloud/app:v1.2.3", "registry.example.com:5000/team/app:2024-06-01", "app:v1.2.3", "redis:latest",
		"example.com", "*.example.com", "api.v2.example.co.uk", "10.0.0.1", "10.0.0.0/24", "2001:db8::1",
		"30s", "1h30m", "500m", "1Gi", "0.5", "LoadBalancer", "IfNotPresent", "RollingUpdate", "ClusterIP",
		"AzureWebJobsStorage", "us-east-1", "v1alpha1", "networking.datumapis.com/v1alpha1",
		"https://example.com", "https://example.org", "https://api.example.com/v1/health", "http://10.0.0.1:8080/",
		"/var/lib/data", "flurry-web", "DB_PASSWORD", "release-2024",
	}
	hidden := []string{
		"hunter4pw", "hcaik_01abcdefghij", "fnkey_ABCDEFGH12345", "0123456789abcdef0123456789abcdef",
		"user:pass", "admin:hunter2", "https://u:p@h.example.com", "https://x.example.com/y?key=abc",
		"https://example.com/#frag", "a\nb", strings.Repeat("a", 65), "base64:abc", "AccountKey=x;", "-phunter3pw",
		"--password=x", "sk_live_abcdefghijklmnop", "XXXXSLACKSECRETXXXX", "AKIAABCDEFGHIJKLMNOP",
		"https://hooks.slack.com/services/T0000/B0000/XXXXSLACKSECRETXXXX", "correct horse battery",
		"eyJhbGciOi.eyJzdWIiOi.sig", "postgres://db.example.com/x", "mongodb+srv://cluster0.example.net/",
		"c2VjcmV0c2VjcmV0", "LS0tQ0VSVA==", "1//0gREFRESHTOKENxyz", "$2y$x", "7d9f8c6b5", "nginx@sha256:abc",
		"aZkQpLmXyTqR", "\x00digest:abc",
	}
	for _, s := range shown {
		if !safeString(s) {
			t.Errorf("safeString(%q) = false, want shown", s)
		}
	}
	for _, s := range hidden {
		if safeString(s) {
			t.Errorf("safeString(%q) = true, want hidden", s)
		}
	}
	if safeScalar(json.Number("1234567890123456")) || !safeScalar(json.Number("42")) {
		t.Error("number length rule")
	}
}

// TestAllowListHidesRealisticCredentials sends realistic credentials as
// patches the response confirms, so only the allow-list (not a missing
// response) keeps them out.
func TestAllowListHidesRealisticCredentials(t *testing.T) {
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	keyB64 := base64.StdEncoding.EncodeToString([]byte("-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIBkgFAKEKEYMATERIALxyz\n-----END EC PRIVATE KEY-----\n"))
	kc := "apiVersion: v1\nkind: Config\nusers:\n- name: admin\n  user:\n    client-key-data: " + keyB64 + "\n"
	az := "DefaultEndpointsProtocol=https;AccountName=acct;AccountKey=Zm9vYmFyYmF6cXV4c2VjcmV0a2V5PT0=;EndpointSuffix=core.windows.net"
	sb := "Endpoint=sb://ns.servicebus.windows.net/;SharedAccessKeyName=Root;SharedAccessKey=c2VjcmV0c2VjcmV0c2VjcmV0"
	sa := `{"type":"service_account","private_key":"-----BEGIN PRIVATE KEY-----\nMIIEvFAKE\n-----END PRIVATE KEY-----\n"}`
	saB64 := base64.StdEncoding.EncodeToString([]byte(sa))
	cases := []struct {
		name    string
		patch   string
		secrets []string
	}{
		{"kubeconfig in data", `{"data":{"kubeconfig":` + q(kc) + `}}`, []string{keyB64[:20]}},
		{"kubeconfig in spec", `{"spec":{"kubeconfig":` + q(kc) + `}}`, []string{keyB64[:20]}},
		{"base64 kubeconfig", `{"spec":{"clusterAccess":{"config":` + q(base64.StdEncoding.EncodeToString([]byte(kc))) + `}}}`, []string{"YXBp"}},
		{"Azure connection string in env", `{"spec":{"template":{"containers":[{"name":"fn","env":[{"name":"AzureWebJobsStorage","value":` + q(az) + `}]}]}}}`, []string{"Zm9vYmFy"}},
		{"Azure connection string in spec", `{"spec":{"storage":` + q(az) + `}}`, []string{"Zm9vYmFy"}},
		{"Service Bus in ConfigMap", `{"data":{"appsettings.json":` + q(`{"ServiceBus":"`+sb+`"}`) + `}}`, []string{"c2VjcmV0"}},
		{"GCP key base64", `{"spec":{"gcp":{"serviceAccountKey":` + q(saB64) + `}}}`, []string{saB64[:20]}},
		{"GCP key in annotation", `{"metadata":{"annotations":{"backup.example.com/gcs-sa":` + q(saB64) + `}}}`, []string{saB64[:20]}},
		{"GCP key JSON", `{"spec":{"gcp":{"serviceAccountJSON":` + q(sa) + `}}}`, []string{"MIIEvFAKE"}},
		{"vendor API key headers", `{"spec":{"headers":[{"name":"Ocp-Apim-Subscription-Key","value":"0123456789abcdef0123456789abcdef"},
			{"name":"X-Honeycomb-Team","value":"hcaik_01abcdefghij"},{"name":"X-Functions-Key","value":"fnkey_ABCDEFGH12345"}]}}`,
			[]string{"0123456789abcdef", "hcaik_01", "fnkey_"}},
		{"OAuth config", `{"spec":{"oauth2":{"clientSecretValue":"oauthsecret123","refresh":"1//0gREFRESHTOKENxyz"}}}`, []string{"oauthsecret123", "REFRESHTOKEN"}},
		{"URLs with secrets", `{"spec":{"alerting":{"url":"https://hooks.slack.com/services/T0000/B0000/XXXXSLACKSECRETXXXX"},
			"upstream":"https://api.example.com/v1?key=abc123def456ghi","mongo":"mongodb+srv://cluster0.example.net/?authMechanismProperties=AWS_SESSION_TOKEN:FQoGZXIvYXdzEXAMPLE"}}`,
			[]string{"SLACKSECRET", "abc123def456", "FQoGZXIv"}},
		{"env var keys", `{"spec":{"template":{"containers":[{"name":"app","env":[{"name":"APP_KEY","value":"base64:LARAVELKEYxxxxxxxxxxxxxxxxxx="},
			{"name":"NEW_RELIC_LICENSE_KEY","value":"eu01xxNEWRELIC0000000000000NRAL"},{"name":"SENDGRID_KEY","value":"SG.abcdefghijkl.mnopqrstuvwx"},
			{"name":"JWT_KEY","value":"jwtsigningmaterial123"}]}]}}}`, []string{"LARAVELKEY", "NEWRELIC", "SG.abcdef", "jwtsigning"}},
		{"command line credentials", `{"spec":{"template":{"containers":[{"name":"job","command":["sh","-c","curl -u admin:hunter2pw https://x/api && mysql -uroot -phunter3pw db"],
			"args":["-u","admin:hunter2pw","-phunter3pw"]}]}}}`, []string{"hunter2pw", "hunter3pw"}},
		{"users map", `{"spec":{"users":{"alice":"hunter4pw","bob":"correcthorse"},"htpasswd":"alice:$apr1$abc$hashhash"}}`, []string{"hunter4pw", "correcthorse", "hashhash"}},
		{"stray tokens", `{"spec":{"license":"LIC-1234-5678","note":"sk_live_abcdefghijklmnop","id":"AKIAABCDEFGHIJKLMNOP"}}`, []string{"LIC-1234", "sk_live", "AKIA"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := decodeJSON([]byte(tc.patch)).(map[string]any)
			md, _ := body["metadata"].(map[string]any)
			if md == nil {
				md = map[string]any{}
			}
			md["name"], md["uid"] = "flurry-web", "u1"
			body["metadata"] = md
			ev := auditFixture("p", "patch", time.Unix(1700000000, 0), tc.patch, compactJSON(body))
			listBodies(t, ev)
			got, source := ComputeAuditChanges(ev, nil)
			if source != ChangeSourceRequest || len(got) == 0 {
				t.Fatalf("got %d changes from %q", len(got), source)
			}
			out := formatChanges(got)
			for _, secret := range tc.secrets {
				if strings.Contains(out, secret) {
					t.Errorf("leaked %q: %s", secret, out)
				}
			}
		})
	}
}

func TestTypicalChanges(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	workload := func(rv string, minReplicas int, env string) string {
		return fmt.Sprintf(`{"apiVersion":"compute.datumapis.com/v1alpha","kind":"Workload","metadata":{"name":"flurry-web","uid":"u1","resourceVersion":%q},
			"spec":{"placements":[{"name":"default","scaleSettings":{"minReplicas":%d}}],
			"template":{"spec":{"runtime":{"sandbox":{"containers":[{"name":"web","image":"ghcr.io/datum-cloud/flurry:v1.2.0"%s}]}}}}}}`, rv, minReplicas, env)
	}
	greeting := `,"env":[{"name":"GREETING","value":"hello there"}]`

	t.Run("workload minReplicas JSON patch (no precondition)", func(t *testing.T) {
		ev := auditFixture("p1", "patch", at(1), `[{"op":"replace","path":"/spec/placements/0/scaleSettings/minReplicas","value":2}]`, workload("2", 2, ""))
		got, _ := ComputeAuditChanges(ev, nil)
		assertChanges(t, got, []ch{{Field: "spec.placements[0].scaleSettings.minReplicas", New: "2"}})
	})

	t.Run("workload env added by JSON patch", func(t *testing.T) {
		ev := auditFixture("p2", "patch", at(2),
			`[{"op":"add","path":"/spec/template/spec/runtime/sandbox/containers/0/env","value":[{"name":"GREETING","value":"hello there"}]}]`,
			workload("3", 2, greeting))
		got, _ := ComputeAuditChanges(ev, nil)
		assertChanges(t, got, []ch{{Field: "spec.template.spec.runtime.sandbox.containers[0].env", New: "[1 item]"}})
	})

	t.Run("workload update with precondition", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c", "create", at(0), "", workload("1", 1, "")))
		ev := auditFixture("u", "update", at(1), `{"metadata":{"resourceVersion":"1"}}`, workload("2", 2, greeting))
		got, source := ComputeAuditChanges(ev, c)
		if source != ChangeSourceCache {
			t.Fatalf("source = %q", source)
		}
		assertChanges(t, got, []ch{
			{Field: "spec.placements[default].scaleSettings.minReplicas", Old: "1", New: "2"},
			{Field: "spec.template.spec.runtime.sandbox.containers[web].env", New: "[1 item]"},
		})
	})

	t.Run("HTTPProxy endpoint", func(t *testing.T) {
		c := NewObjectCache(10)
		proxy := func(rv, endpoint string) string {
			return fmt.Sprintf(`{"metadata":{"name":"flurry-web","uid":"u2","resourceVersion":%q},"spec":{"rules":[{"backends":[{"endpoint":%q}]}]}}`, rv, endpoint)
		}
		proxyRef := func(ev *auditv1.Event) *auditv1.Event {
			ev.ObjectRef.APIGroup, ev.ObjectRef.Resource = "networking.datumapis.com", "httpproxies"
			return ev
		}
		c.Observe(proxyRef(auditFixture("c", "create", at(0), "", proxy("1", "https://example.com"))))
		got, _ := ComputeAuditChanges(proxyRef(auditFixture("u", "update", at(1), `{"metadata":{"resourceVersion":"1"}}`, proxy("2", "https://example.org"))), c)
		assertChanges(t, got, []ch{{Field: "spec.rules[0].backends[0].endpoint", Old: "https://example.com", New: "https://example.org"}})
	})

	t.Run("DNS record TTL is shown, its content is not", func(t *testing.T) {
		c := NewObjectCache(10)
		rrset := func(rv, content string, ttl int) *auditv1.Event {
			ev := auditFixture("e"+rv, "update", at(0), `{"metadata":{"resourceVersion":"1"}}`,
				fmt.Sprintf(`{"metadata":{"name":"flurry-web","uid":"u3","resourceVersion":%q},"spec":{"recordType":"A","records":[{"name":"www","a":{"content":%q},"ttl":%d}]}}`, rv, content, ttl))
			ev.ObjectRef.APIGroup, ev.ObjectRef.Resource = "dns.networking.miloapis.com", "dnsrecordsets"
			return ev
		}
		c.Observe(rrset("1", "192.0.2.10", 300))
		got, _ := ComputeAuditChanges(rrset("2", "192.0.2.20", 600), c)
		assertChanges(t, got, []ch{
			{Field: "spec.records[www].a.content", Old: "[hidden]", New: "[hidden]"},
			{Field: "spec.records[www].ttl", Old: "300", New: "600"},
		})
	})
}

func TestCacheHoldsOnlyShownValues(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	c := NewObjectCache(10)
	mk := func(rv, conn string) string {
		return `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"` + rv + `"},
			"data":{"storage":"` + conn + `"},"spec":{"mirrors":[{"https://bob:hunter2@reg.io":{"insecure":true}}],"note":"correct horse battery","replicas":3}}`
	}
	create := auditFixture("c0", "create", t0, "", mk("1", "AccountName=a;AccountKey=OLDKEYOLDKEY=="))
	listBodies(t, create)
	c.Observe(create)
	c.mu.Lock()
	for _, el := range c.items {
		for _, v := range el.Value.(*cachedObject).versions {
			for _, plain := range []string{"OLDKEY", "hunter2", "correct horse"} {
				if strings.Contains(string(v.content), plain) {
					t.Errorf("cache holds %q: %s", plain, v.content)
				}
			}
			if !strings.Contains(string(v.content), `"replicas":3`) {
				t.Errorf("cache lost a shown value: %s", v.content)
			}
		}
	}
	c.mu.Unlock()
	got, _ := ComputeAuditChanges(auditFixture("u1", "update", t0.Add(time.Second), `{"metadata":{"resourceVersion":"1"}}`,
		mk("2", "AccountName=a;AccountKey=NEWKEYNEWKEY==")), c)
	assertChanges(t, got, []ch{{Field: "data.storage", Old: "[hidden]", New: "[hidden]"}})
}

func TestObjectCacheRevisionsAndDryRun(t *testing.T) {
	listFields(t, workloadRef, "spec.a")
	t0 := time.Unix(1700000000, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	obj := func(rv string, a int) string {
		return fmt.Sprintf(`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":%q},"spec":{"a":%d},"status":{"n":%q}}`, rv, a, rv)
	}

	t.Run("status writes do not push the predecessor out", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c", "create", at(0), "", obj("1", 1)))
		for i := 2; i <= 12; i++ {
			st := auditFixture(fmt.Sprintf("s%d", i), "update", at(i), "", obj(fmt.Sprint(i), 1))
			st.ObjectRef.Subresource = "status"
			c.Observe(st)
		}
		// A user's update based on the version they read before the status churn.
		got, source := ComputeAuditChanges(auditFixture("u", "update", at(20), `{"metadata":{"resourceVersion":"3"}}`, obj("13", 2)), c)
		if source != ChangeSourceCache {
			t.Fatalf("source = %q", source)
		}
		assertChanges(t, got, []ch{{Field: "spec.a", Old: "1", New: "2"}})
		if versions := len(c.items[objectKey(auditFixture("x", "get", at(0), "", ""), objectMeta{})].Value.(*cachedObject).versions); versions != 1 {
			t.Errorf("%d versions for one content", versions)
		}
	})

	t.Run("dry runs are recognised by the query parameter", func(t *testing.T) {
		for uri, want := range map[string]bool{
			"/apis/compute.datumapis.com/v1alpha/namespaces/default/workloads/flurry-web?dryRun=All":       true,
			"/apis/compute.datumapis.com/v1alpha/namespaces/default/workloads/flurry-web?fieldManager=x":   false,
			"/apis/compute.datumapis.com/v1alpha/namespaces/default/workloads/dryRun=All":                  false,
			"/apis/compute.datumapis.com/v1alpha/namespaces/default/workloads/flurry-web?x=1&dryRun=All&y": true,
		} {
			ev := auditFixture("p", "patch", at(1), `{"spec":{"a":1}}`, obj("2", 1))
			ev.RequestURI = uri
			if got := isDryRun(ev); got != want {
				t.Errorf("isDryRun(%q) = %v, want %v", uri, got, want)
			}
		}
	})

	t.Run("projection over budget does not panic", func(t *testing.T) {
		big := map[string]any{}
		for i := 0; i <= maxWalkNodes; i++ {
			big[fmt.Sprintf("k%d", i)] = 1
		}
		w := newWalk(workloadRef)
		if out := projectWith(w, big); out == nil || !w.exhausted() {
			t.Errorf("out = %v, exhausted = %v", out == nil, w.exhausted())
		}
	})

	t.Run("one projection is shared by the cache and the diff", func(t *testing.T) {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c", "create", at(0), "", obj("1", 1)))
		b := NewAuditBodies(auditFixture("u", "update", at(1), `{"metadata":{"resourceVersion":"1"}}`, obj("2", 2)))
		if _, source := ComputeChanges(b, c); source != ChangeSourceCache {
			t.Fatalf("source = %q", source)
		}
		first := b.proj
		c.ObserveBodies(b)
		if b.proj == nil || fmt.Sprintf("%p", first) != fmt.Sprintf("%p", b.proj) {
			t.Error("projection recomputed")
		}
	})
}
