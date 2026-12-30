package processor

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// nestedObject builds an object with depth levels of keyLen-byte keys and
// as many leaves as fit in 64 KiB.
func nestedObject(keyLen, depth int, rv string) string {
	var b strings.Builder
	b.WriteString(`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"` + rv + `"},"spec":`)
	key := strings.Repeat("ab", keyLen/2)
	for i := 0; i < depth; i++ {
		b.WriteString(`{"` + key + `":`)
	}
	b.WriteString("{")
	for i := 0; b.Len() < 64<<10-depth-200; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"k%d":1`, i)
	}
	b.WriteString("}" + strings.Repeat("}", depth) + "}")
	return b.String()
}

func TestHostileNestingIsCheap(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	var flat time.Duration
	for _, tc := range []struct{ keyLen, depth int }{{8, 1}, {128, 7}, {256, 4}, {256, 32}, {256, 62}} {
		obj := nestedObject(tc.keyLen, tc.depth, "1")
		start := time.Now()
		NewObjectCache(10).Observe(auditFixture("c", "create", t0, "", obj))
		took := time.Since(start)
		if tc.depth == 1 {
			flat = took
		}
		t.Logf("keys=%dB depth=%d size=%dB observe=%v", tc.keyLen, tc.depth, len(obj), took)
		if took > 10*flat+50*time.Millisecond {
			t.Errorf("keys=%dB depth=%d: observe took %v (flat %v)", tc.keyLen, tc.depth, took, flat)
		}
	}
}

func TestShapeAllowList(t *testing.T) {
	for _, s := range []string{"r5a.2xlarge", "e2-standard-4", "v1alpha1", "c5.4xlarge", "redis:7", "nginx:2", "example.com:8080", "nginx:1.27-alpine"} {
		if !safeString(s) {
			t.Errorf("safeString(%q) = false, want shown", s)
		}
	}
	for _, s := range []string{"A3-ASWWYB-798JRY-LJVD4-23DC2-86TVM-H43EB", "7KQ2P-M9X4T-R8W3J-H6V5N-B2C9D", "a1b2-c3d4-e5f6-g7h8",
		"1a2b3-4c5d6", "admin:12345", "svc.deploy:hunter2", "john.doe:hunter2"} {
		if safeString(s) {
			t.Errorf("safeString(%q) = true, want hidden", s)
		}
	}
}

func TestSensitiveKeyDenylist(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	hidden := []string{
		`{"spec":{"passcode":"hunter2"}}`, `{"spec":{"pin":"4821"}}`, `{"spec":{"otp":"492817"}}`, `{"spec":{"pat":"abc"}}`,
		`{"spec":{"seed":"letmein"}}`, `{"spec":{"salt":"changeme"}}`, `{"spec":{"recoveryCode":"abcde-12345"}}`,
		`{"spec":{"productKey":"abc"}}`, `{"spec":{"activationCode":"abc"}}`, `{"spec":{"authKey":"hunter2"}}`, `{"spec":{"authkey":"hunter2"}}`,
		`{"spec":{"sig":"deadbeefcafe"}}`, `{"spec":{"cardNumber":378282246310005}}`, `{"spec":{"headers":{"X-Auth-Key":"hunter2"}}}`,
		`{"spec":{"headers":{"X-Session-Id":"abc"}}}`, `{"spec":{"passwordRef":{"value":"hunter2"}}}`,
		`{"spec":{"tokenSecretRef":{"literal":"hunter2"}}}`, `{"spec":{"masterKeyRef":{"value":"hunter2"}}}`,
		`{"spec":{"passwordFile":"hunter2"}}`, `{"spec":{"webhook":{"url":"https://hooks.example.com/t/x"}}}`,
		`{"spec":{"extraEnv":[{"name":"ADMIN_PIN","value":"4821"}]}}`, `{"spec":{"vars":{"ADMIN_PASSCODE":"hunter2"}}}`,
		`{"spec":{"proxy":"admin:12345"}}`,
	}
	for _, patch := range hidden {
		body := decodeJSON([]byte(patch)).(map[string]any)
		body["metadata"] = map[string]any{"name": "flurry-web", "uid": "u1"}
		ev := auditFixture("p", "patch", t0, patch, compactJSON(body))
		listBodies(t, ev)
		got, _ := ComputeAuditChanges(ev, nil)
		if len(got) == 0 {
			t.Errorf("%s: no changes", patch)
			continue
		}
		for _, c := range got {
			if c.New != hiddenValue {
				t.Errorf("%s: shown %+v", patch, c)
			}
		}
	}
	// Reference fields of a credential reference stay visible.
	patch := `{"spec":{"passwordRef":{"name":"db","key":"password"}}}`
	ev := auditFixture("p", "patch", t0, patch, `{"metadata":{"name":"flurry-web","uid":"u1"},"spec":{"passwordRef":{"name":"db","key":"password"}}}`)
	listBodies(t, ev)
	got, _ := ComputeAuditChanges(ev, nil)
	assertChanges(t, got, []ch{{Field: "spec.passwordRef.key", New: "password"}, {Field: "spec.passwordRef.name", New: "db"}})
}

func TestCredentialPathSegments(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	resp := `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"2"},"spec":{"apiKeys":{"hunter2":"ci"},"tokens":[{"name":"hunter3","scope":"ro"}],"auth":{"user":"a"}}}`
	req := `{"spec":{"apiKeys":{"hunter2":"ci"},"tokens":[{"name":"hunter3","scope":"ro"}],"auth":{"user":"a"}}}`

	patch := auditFixture("p", "patch", at(1), req, resp)
	listBodies(t, patch)
	got, _ := ComputeAuditChanges(patch, nil)
	assertChanges(t, got, []ch{
		{Field: "spec.apiKeys[redacted]", New: "[hidden]"},
		{Field: "spec.auth.user", New: "[hidden]"},
		{Field: "spec.tokens[redacted].scope", New: "[hidden]"},
	})

	c := NewObjectCache(10)
	c.Observe(auditFixture("c", "create", at(0), "", `{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":"1"},"spec":{"apiKeys":{},"tokens":[{"name":"hunter3","scope":"rw"}]}}`))
	got, _ = ComputeAuditChanges(auditFixture("u", "update", at(1), `{"metadata":{"resourceVersion":"1"}}`, resp), c)
	out := formatChanges(got)
	if strings.Contains(out, "hunter") {
		t.Errorf("credential in paths: %s", out)
	}
	assertChanges(t, got, []ch{
		{Field: "spec.apiKeys[redacted]", New: "[hidden]"},
		{Field: "spec.auth", New: "{user}"},
		{Field: "spec.tokens[redacted].scope", Old: "[hidden]", New: "[hidden]"},
	})
}

func TestUnprovenWriteNotReportedUnchanged(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	obj := func(rv, a string) string {
		return fmt.Sprintf(`{"metadata":{"name":"flurry-web","uid":"u1","resourceVersion":%q},"spec":{"a":%q,"b":"x"}}`, rv, a)
	}
	for _, noopFirst := range []bool{true, false} {
		c := NewObjectCache(10)
		c.Observe(auditFixture("c0", "create", at(0), "", obj("1", "old")))
		real := auditFixture("real", "patch", at(50), `{"spec":{"a":"new"}}`, obj("2", "new"))
		noop := auditFixture("noop", "patch", at(5), `{"spec":{"b":"x"}}`, obj("2", "new"))
		first, second := real, noop
		if noopFirst {
			first, second = noop, real
		}
		_, s1 := ComputeAuditChanges(first, c)
		c.Observe(first)
		_, s2 := ComputeAuditChanges(second, c)
		c.Observe(second)
		if s1 == ChangeSourceUnchanged || s2 == ChangeSourceUnchanged {
			t.Errorf("noopFirst=%v: sources %q, %q; an unproven write was reported unchanged", noopFirst, s1, s2)
		}
	}
}
