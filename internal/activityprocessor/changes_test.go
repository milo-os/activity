package activityprocessor

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	authnv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"

	"go.miloapis.com/activity/internal/processor"
	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

// capturingJetStream records the activities the processor publishes.
type capturingJetStream struct {
	nats.JetStreamContext
	mu         sync.Mutex
	activities []v1alpha1.Activity
}

func (c *capturingJetStream) Publish(_ string, data []byte, _ ...nats.PubOpt) (*nats.PubAck, error) {
	var a v1alpha1.Activity
	if err := json.Unmarshal(data, &a); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activities = append(c.activities, a)
	return &nats.PubAck{Stream: "ACTIVITIES"}, nil
}

// staticMapper is a RESTMapper with nothing to reset.
type staticMapper struct{ meta.RESTMapper }

func (staticMapper) Reset() {}

func newChangesTestProcessor(t *testing.T) (*Processor, *capturingJetStream) {
	t.Helper()
	gv := schema.GroupVersion{Group: "networking.datumapis.com", Version: "v1alpha"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
	mapper.Add(gv.WithKind("HTTPProxy"), meta.RESTScopeNamespace)

	js := &capturingJetStream{}
	p := &Processor{
		config:       DefaultConfig(),
		policyCache:  NewPolicyCache(),
		objectCache:  processor.NewObjectCache(100),
		outputJS:     js,
		mapper:       staticMapper{mapper},
		dlqPublisher: processor.NewDLQPublisher(nil, processor.DLQConfig{Enabled: false}),
		ctx:          context.Background(),
	}
	policy := &v1alpha1.ActivityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "httpproxy", Generation: 1},
		Spec: v1alpha1.ActivityPolicySpec{
			Resource: v1alpha1.ActivityPolicyResource{APIGroup: "networking.datumapis.com", Kind: "HTTPProxy"},
			AuditRules: []v1alpha1.ActivityPolicyRule{
				{Name: "create", Match: "audit.verb == 'create'", Summary: "created a proxy"},
				{Name: "update", Match: "audit.verb in ['update', 'patch'] && !has(audit.objectRef.subresource)", Summary: "updated a proxy"},
			},
		},
	}
	if err := p.policyCache.Add(policy, "httpproxies"); err != nil {
		t.Fatalf("add policy: %v", err)
	}
	return p, js
}

func proxyAudit(id, verb, subresource string, at time.Time, request, response string) *nats.Msg {
	ev := auditv1.Event{
		TypeMeta:   metav1.TypeMeta{APIVersion: "audit.k8s.io/v1", Kind: "Event"},
		AuditID:    types.UID(id),
		Stage:      auditv1.StageResponseComplete,
		Verb:       verb,
		RequestURI: "/apis/networking.datumapis.com/v1alpha/namespaces/default/httpproxies/web",
		User: authnv1.UserInfo{Username: "alice@example.com", Extra: map[string]authnv1.ExtraValue{
			"iam.miloapis.com/parent-type": {"Project"},
			"iam.miloapis.com/parent-name": {"p1"},
		}},
		ObjectRef: &auditv1.ObjectReference{
			APIGroup: "networking.datumapis.com", APIVersion: "v1alpha", Resource: "httpproxies",
			Namespace: "default", Name: "web", Subresource: subresource,
		},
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
	data, err := json.Marshal(&ev)
	if err != nil {
		panic(err)
	}
	return &nats.Msg{Data: data}
}

// TestProcessMessageRecordsChanges drives create, a controller's status
// write, a user's update and two patches through processMessage: writes with
// a resourceVersion precondition get old and new values, the one without gets
// new values from its body.
func TestProcessMessageRecordsChanges(t *testing.T) {
	p, js := newChangesTestProcessor(t)
	t0 := time.Unix(1700000000, 0)

	msgs := []*nats.Msg{
		proxyAudit("create-1", "create", "", t0, "",
			`{"kind":"HTTPProxy","metadata":{"name":"web","namespace":"default","uid":"u1","resourceVersion":"1","generation":1},
			  "spec":{"rules":[{"backends":[{"endpoint":"https://example.com"}]}]}}`),
		proxyAudit("status-1", "update", "status", t0.Add(time.Second), "",
			`{"kind":"HTTPProxy","metadata":{"name":"web","namespace":"default","uid":"u1","resourceVersion":"2","generation":1},
			  "spec":{"rules":[{"backends":[{"endpoint":"https://example.com"}]}]},"status":{"ready":true}}`),
		proxyAudit("update-1", "update", "", t0.Add(2*time.Second),
			`{"kind":"HTTPProxy","metadata":{"name":"web","namespace":"default","resourceVersion":"2"},
			  "spec":{"rules":[{"backends":[{"endpoint":"https://example.org"}]}]}}`,
			`{"kind":"HTTPProxy","metadata":{"name":"web","namespace":"default","uid":"u1","resourceVersion":"3","generation":2,
			  "annotations":{"networking.datumapis.com/activity-change":"x"}},
			  "spec":{"rules":[{"backends":[{"endpoint":"https://example.org"}]}]},"status":{"ready":true}}`),
		// No precondition: only the patch body describes it.
		proxyAudit("patch-1", "patch", "", t0.Add(3*time.Second),
			`[{"op":"add","path":"/metadata/labels","value":{"tier":"front"}}]`,
			`{"kind":"HTTPProxy","metadata":{"name":"web","namespace":"default","uid":"u1","resourceVersion":"4","generation":2,
			  "labels":{"tier":"front"}},
			  "spec":{"rules":[{"backends":[{"endpoint":"https://example.org"}]}]}}`),
		// A merge patch with a precondition gets old values again.
		proxyAudit("patch-2", "patch", "", t0.Add(4*time.Second),
			`{"metadata":{"resourceVersion":"4","labels":{"tier":"back"}}}`,
			`{"kind":"HTTPProxy","metadata":{"name":"web","namespace":"default","uid":"u1","resourceVersion":"5","generation":2,
			  "labels":{"tier":"back"}},
			  "spec":{"rules":[{"backends":[{"endpoint":"https://example.org"}]}]}}`),
	}
	for _, msg := range msgs {
		if err := p.processMessage(msg); err != nil {
			t.Fatalf("processMessage: %v", err)
		}
	}

	if len(js.activities) != 4 {
		t.Fatalf("published %d activities, want 4 (create, update, patch, patch)", len(js.activities))
	}
	if got := js.activities[0].Spec.Changes; len(got) != 0 {
		t.Errorf("create activity has changes: %+v", got)
	}
	wantUpdate := []v1alpha1.ActivityChange{
		{Field: "spec.rules[0].backends[0].endpoint", Old: "https://example.com", New: "https://example.org"},
	}
	if got := js.activities[1].Spec.Changes; !reflect.DeepEqual(got, wantUpdate) {
		t.Errorf("update changes = %+v, want %+v", got, wantUpdate)
	}
	wantPatch := []v1alpha1.ActivityChange{{Field: "metadata.labels", New: "{tier}"}}
	if got := js.activities[2].Spec.Changes; !reflect.DeepEqual(got, wantPatch) {
		t.Errorf("patch changes = %+v, want %+v", got, wantPatch)
	}
	wantPatch2 := []v1alpha1.ActivityChange{{Field: "metadata.labels.tier", Old: "[hidden]", New: "[hidden]"}}
	if got := js.activities[3].Spec.Changes; !reflect.DeepEqual(got, wantPatch2) {
		t.Errorf("second patch changes = %+v, want %+v", got, wantPatch2)
	}
}

// TestProcessMessageChangesWithoutCache checks a replica that never saw the
// object's earlier writes still describes a patch from its body.
func TestProcessMessageChangesWithoutCache(t *testing.T) {
	p, js := newChangesTestProcessor(t)
	p.objectCache = nil

	msg := proxyAudit("patch-1", "patch", "", time.Unix(1700000000, 0),
		`[{"op":"replace","path":"/spec/rules/0/backends/0/endpoint","value":"https://example.org"}]`,
		`{"kind":"HTTPProxy","metadata":{"name":"web","namespace":"default","uid":"u1"},
		  "spec":{"rules":[{"backends":[{"endpoint":"https://example.org"}]}]}}`)
	if err := p.processMessage(msg); err != nil {
		t.Fatalf("processMessage: %v", err)
	}
	if len(js.activities) != 1 {
		t.Fatalf("published %d activities, want 1", len(js.activities))
	}
	want := []v1alpha1.ActivityChange{{Field: "spec.rules[0].backends[0].endpoint", New: "https://example.org"}}
	if got := js.activities[0].Spec.Changes; !reflect.DeepEqual(got, want) {
		t.Errorf("changes = %+v, want %+v", got, want)
	}
}

// TestProcessMessageConcurrent runs workers over writes to a few objects at
// once, as the processor does; run with -race.
func TestProcessMessageConcurrent(t *testing.T) {
	p, js := newChangesTestProcessor(t)
	t0 := time.Unix(1700000000, 0)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				rv := w*1000 + i
				msg := proxyAudit(fmt.Sprintf("w%d-%d", w, i), "update", "", t0.Add(time.Duration(rv)*time.Millisecond),
					fmt.Sprintf(`{"metadata":{"resourceVersion":"%d"},"spec":{"n":%d}}`, rv-1, i),
					fmt.Sprintf(`{"kind":"HTTPProxy","metadata":{"name":"web","namespace":"default","uid":"u1","resourceVersion":"%d"},"spec":{"n":%d}}`, rv, i))
				if err := p.processMessage(msg); err != nil {
					t.Errorf("processMessage: %v", err)
				}
			}
		}(w)
	}
	wg.Wait()
	js.mu.Lock()
	defer js.mu.Unlock()
	if len(js.activities) != 200 {
		t.Errorf("published %d activities, want 200", len(js.activities))
	}
}

// TestPublishDropsOversizedChanges checks an activity whose changes would
// make it too large for NATS is still published, without them.
func TestPublishDropsOversizedChanges(t *testing.T) {
	p, js := newChangesTestProcessor(t)
	activity := &v1alpha1.Activity{}
	activity.Name = "act-1"
	activity.Spec.Summary = "updated a proxy"
	for i := 0; i < 2000; i++ {
		activity.Spec.Changes = append(activity.Spec.Changes, v1alpha1.ActivityChange{
			Field: fmt.Sprintf("spec.f%d", i), New: string(make([]byte, 1024)),
		})
	}
	policy := p.policyCache.Get("networking.datumapis.com", "httpproxies")[0]
	if err := p.publishActivity(activity, policy); err != nil {
		t.Fatalf("publishActivity: %v", err)
	}
	js.mu.Lock()
	defer js.mu.Unlock()
	if len(js.activities) != 1 {
		t.Fatalf("published %d activities, want 1", len(js.activities))
	}
	if got := js.activities[0]; len(got.Spec.Changes) != 0 || got.Spec.Summary != "updated a proxy" {
		t.Errorf("published %d changes, summary %q", len(got.Spec.Changes), got.Spec.Summary)
	}
}

// TestProcessMessageHostilePatchStaysPublishable drives a patch built to
// amplify its changes through processMessage and checks the activity stays
// small.
func TestProcessMessageHostilePatchStaysPublishable(t *testing.T) {
	p, js := newChangesTestProcessor(t)
	long := strings.Repeat("k", 200000)
	var leaves []string
	for i := 0; i < 60; i++ {
		leaves = append(leaves, fmt.Sprintf(`"a%d":%q`, i, strings.Repeat("v", 5000)))
	}
	inner := `{"` + long + `":{` + strings.Join(leaves, ",") + `}}`
	msg := proxyAudit("patch-1", "patch", "", time.Unix(1700000000, 0), `{"spec":`+inner+`}`,
		`{"kind":"HTTPProxy","metadata":{"name":"web","namespace":"default","uid":"u1","resourceVersion":"9"},"spec":`+inner+`}`)
	if err := p.processMessage(msg); err != nil {
		t.Fatalf("processMessage: %v", err)
	}
	js.mu.Lock()
	defer js.mu.Unlock()
	if len(js.activities) != 1 {
		t.Fatalf("published %d activities, want 1", len(js.activities))
	}
	data, _ := json.Marshal(js.activities[0])
	if len(data) > 64<<10 {
		t.Errorf("activity is %d bytes", len(data))
	}
}
