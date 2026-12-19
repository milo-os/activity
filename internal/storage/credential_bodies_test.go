package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"

	"go.miloapis.com/activity/internal/types"
	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

const credentialMarker = "synthetic-credential"

type auditRowConn struct {
	driver.Conn
	rows []string
}

func (c *auditRowConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	return &auditRows{rows: c.rows}, nil
}

type auditRows struct {
	driver.Rows
	rows []string
	next int
}

func (r *auditRows) Next() bool {
	r.next++
	return r.next <= len(r.rows)
}

func (r *auditRows) Scan(dest ...any) error {
	*dest[0].(*string) = r.rows[r.next-1]
	return nil
}

func (r *auditRows) Err() error   { return nil }
func (r *auditRows) Close() error { return nil }

func recordedEvent(ref *auditv1.ObjectReference) auditv1.Event {
	return auditv1.Event{
		Level: auditv1.LevelRequestResponse, AuditID: "id", Stage: auditv1.StageResponseComplete,
		Verb: "update", ObjectRef: ref, UserAgent: "kubectl/v1.36.0",
		RequestURI: "/api/v1/things/s?fieldManager=" + credentialMarker,
		ResponseStatus: &metav1.Status{
			Status: "Failure", Reason: metav1.StatusReasonInvalid, Code: 422,
			Message: "invalid value: " + credentialMarker,
			Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Message: credentialMarker}}},
		},
		RequestObject:  &runtime.Unknown{Raw: []byte(`{"data":"` + credentialMarker + `"}`)},
		ResponseObject: &runtime.Unknown{Raw: []byte(`{"data":"` + credentialMarker + `"}`)},
		Annotations: map[string]string{
			"patch.webhook.admission.k8s.io/round_0_index_0": credentialMarker,
			"policy.example.com/value":                       credentialMarker,
			"authorization.k8s.io/decision":                  "allow",
			"authorization.k8s.io/reason":                    "bound",
			"platform.miloapis.com/scope.type":               "Project",
			"platform.miloapis.com/scope.name":               "p",
			"quota.miloapis.com/outcome":                     "denied",
			"tenant.type":                                    "Project",
			"tenant.name":                                    "p",
		},
	}
}

func queryRecorded(t *testing.T, recorded string) string {
	t.Helper()
	s := &ClickHouseStorage{
		conn:   &auditRowConn{rows: []string{recorded}},
		config: ClickHouseConfig{Database: "audit", MaxPageSize: 10},
	}
	result, err := s.QueryAuditLogs(context.Background(),
		v1alpha1.AuditLogQuerySpec{StartTime: "now-1h", EndTime: "now", Limit: 10},
		ScopeContext{Type: types.TenantTypePlatform})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 1 {
		t.Fatalf("got %d events, want 1", len(result.Events))
	}
	return toJSON(t, result.Events[0])
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestQueryAuditLogs_OmitsCredentialContent(t *testing.T) {
	for _, tc := range []struct {
		name string
		ref  *auditv1.ObjectReference
	}{
		{"a secret", &auditv1.ObjectReference{Resource: "secrets", Name: "s"}},
		{"a secret's subresource", &auditv1.ObjectReference{Resource: "secrets", Subresource: "status"}},
		{"a secret's joined subresource", &auditv1.ObjectReference{Resource: "secrets/status"}},
		{"a secret in another case", &auditv1.ObjectReference{Resource: "Secrets"}},
		{"a service account token", &auditv1.ObjectReference{Resource: "serviceaccounts", Subresource: "token"}},
		{"a joined service account token", &auditv1.ObjectReference{Resource: "serviceaccounts/token"}},
		{"a service account token in another case", &auditv1.ObjectReference{Resource: "ServiceAccounts", Subresource: "Token"}},
		{"a joined service account token in another case", &auditv1.ObjectReference{Resource: "serviceAccounts/Token"}},
		{"a machine account key", &auditv1.ObjectReference{APIGroup: "identity.miloapis.com", Resource: "machineaccountkeys"}},
		{"a service account key", &auditv1.ObjectReference{APIGroup: "identity.miloapis.com", Resource: "serviceaccountkeys"}},
		{"a service account key in another case", &auditv1.ObjectReference{APIGroup: "Identity.miloapis.com", Resource: "serviceAccountKeys"}},
		{"an email", &auditv1.ObjectReference{APIGroup: "notification.miloapis.com", Resource: "emails"}},
		{"an email's status", &auditv1.ObjectReference{APIGroup: "notification.miloapis.com", Resource: "emails", Subresource: "status"}},
		{"a token review", &auditv1.ObjectReference{APIGroup: "authentication.k8s.io", Resource: "tokenreviews"}},
		{"an audit query", &auditv1.ObjectReference{APIGroup: "activity.miloapis.com", Resource: "auditlogqueries"}},
		{"an activity query", &auditv1.ObjectReference{APIGroup: "activity.miloapis.com", Resource: "activityqueries"}},
		{"an event query", &auditv1.ObjectReference{APIGroup: "activity.miloapis.com", Resource: "eventqueries"}},
		{"a policy preview", &auditv1.ObjectReference{APIGroup: "activity.miloapis.com", Resource: "policypreviews"}},
		{"no object", nil},
		{"an object without a resource", &auditv1.ObjectReference{Name: "s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := recordedEvent(tc.ref)
			want.RequestObject, want.ResponseObject = nil, nil
			want.RequestURI = "/api/v1/things/s"
			want.ResponseStatus.Message, want.ResponseStatus.Details = "", nil
			delete(want.Annotations, "patch.webhook.admission.k8s.io/round_0_index_0")
			delete(want.Annotations, "policy.example.com/value")

			got := queryRecorded(t, toJSON(t, recordedEvent(tc.ref)))
			if strings.Contains(got, credentialMarker) {
				t.Errorf("a recorded value was served: %s", got)
			}
			if want := toJSON(t, want); got != want {
				t.Errorf("served\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestQueryAuditLogs_KeepsEveryOtherEventIdentical(t *testing.T) {
	bodiless := recordedEvent(nil)
	bodiless.RequestObject, bodiless.ResponseObject = nil, nil
	events := map[string]auditv1.Event{"no object and no body": bodiless}
	for name, ref := range map[string]*auditv1.ObjectReference{
		"a config map":                        {Resource: "configmaps", Name: "c"},
		"a service account":                   {Resource: "serviceaccounts", Name: "a"},
		"a service account's status":          {Resource: "serviceaccounts", Subresource: "status"},
		"another group's secrets":             {APIGroup: "example.com", Resource: "secrets"},
		"another group's service account":     {APIGroup: "iam.miloapis.com", Resource: "serviceaccounts"},
		"an activity policy":                  {APIGroup: "activity.miloapis.com", Resource: "activitypolicies"},
		"an email template":                   {APIGroup: "notification.miloapis.com", Resource: "emailtemplates"},
		"another group's emails":              {APIGroup: "example.com", Resource: "emails"},
		"an audit facets query":               {APIGroup: "activity.miloapis.com", Resource: "auditlogfacetsqueries"},
		"a resource with a similar name":      {Resource: "secretsets"},
		"a resource without name or version":  {APIGroup: "apps", Resource: "deployments", Subresource: "scale"},
		"a subresource named like a secret":   {APIGroup: "example.com", Resource: "things/secrets"},
		"a subject access review with a body": {APIGroup: "authorization.k8s.io", Resource: "subjectaccessreviews"},
	} {
		events[name] = recordedEvent(ref)
	}
	for name, event := range events {
		t.Run(name, func(t *testing.T) {
			recorded := toJSON(t, event)
			if got := queryRecorded(t, recorded); got != recorded {
				t.Errorf("served\n%s\nwant\n%s", got, recorded)
			}
		})
	}
}

func TestQueryAuditLogs_CredentialRequestURI(t *testing.T) {
	for recorded, want := range map[string]string{
		"/api/v1/namespaces/n/secrets/s":                           "/api/v1/namespaces/n/secrets/s",
		"/api/v1/namespaces/n/secrets/s?pretty=x":                  "/api/v1/namespaces/n/secrets/s",
		"/api/v1/namespaces/n/secrets/s?dryRun=":                   "/api/v1/namespaces/n/secrets/s",
		"/api/v1/namespaces/n/secrets/s?dryRun=All":                "/api/v1/namespaces/n/secrets/s?dryRun=All",
		"/api/v1/namespaces/n/secrets/s?pretty=x&dryRun=unchecked": "/api/v1/namespaces/n/secrets/s?dryRun=All",
		"/api/v1/namespaces/n/secrets/s?bad=%zz&dryRun=All":        "/api/v1/namespaces/n/secrets/s?dryRun=All",
		"": "",
	} {
		event := auditv1.Event{RequestURI: recorded, ObjectRef: &auditv1.ObjectReference{Resource: "secrets"}}
		var served auditv1.Event
		if err := json.Unmarshal([]byte(queryRecorded(t, toJSON(t, event))), &served); err != nil {
			t.Fatal(err)
		}
		if served.RequestURI != want {
			t.Errorf("requestURI %q was served as %q, want %q", recorded, served.RequestURI, want)
		}
	}
}

func TestQueryAuditLogs_OmitsEveryFormOfSecretContent(t *testing.T) {
	const secret = `{"apiVersion":"v1","kind":"Secret","data":{"k":"` + credentialMarker + `"}}`
	const applied = `{"metadata":{"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"` + credentialMarker + `"}}}`
	for name, tc := range map[string]struct{ verb, request, response string }{
		"a list":                     {"list", "", `{"kind":"SecretList","items":[` + secret + `]}`},
		"a collection delete":        {"deletecollection", `{"kind":"DeleteOptions"}`, `{"kind":"SecretList","items":[` + secret + `]}`},
		"a JSON patch":               {"patch", `[{"op":"add","path":"/data/k","value":"` + credentialMarker + `"}]`, secret},
		"a merge patch":              {"patch", `{"stringData":{"k":"` + credentialMarker + `"}}`, secret},
		"a last applied annotation":  {"update", applied, applied},
		"a response without request": {"get", "", secret},
	} {
		t.Run(name, func(t *testing.T) {
			event := auditv1.Event{
				Verb: tc.verb, Level: auditv1.LevelRequestResponse,
				ObjectRef:      &auditv1.ObjectReference{Resource: "secrets", Namespace: "n"},
				ResponseObject: &runtime.Unknown{Raw: []byte(tc.response)},
			}
			if tc.request != "" {
				event.RequestObject = &runtime.Unknown{Raw: []byte(tc.request)}
			}
			want := event
			want.RequestObject, want.ResponseObject = nil, nil
			if got, want := queryRecorded(t, toJSON(t, event)), toJSON(t, want); got != want {
				t.Errorf("served\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// contentFields are paths to recorded content, or to all of the stored event.
var contentFields = []string{
	"requestObject", "responseObject", "requestObject.data", "responseObject.data.k",
	"responseStatus.message", "responseStatus.details", "requestURI", "annotations",
	"objectRef.data", "user.extra", "event_json",
}

func TestAuditLogs_ContentCannotBeSearchedOrCounted(t *testing.T) {
	ctx := context.Background()
	s := &ClickHouseStorage{conn: &auditRowConn{}, config: ClickHouseConfig{Database: "audit", MaxPageSize: 10}}
	scope := ScopeContext{Type: types.TenantTypePlatform}

	if _, err := s.QueryAuditLogs(ctx, v1alpha1.AuditLogQuerySpec{Filter: `objectRef.resource == "secrets"`}, scope); err != nil {
		t.Fatalf("a search refused a supported filter: %v", err)
	}
	if _, err := s.QueryAuditLogFacets(ctx, AuditLogFacetQuerySpec{Facets: []FacetFieldSpec{{Field: "verb"}}}, scope); err != nil {
		t.Fatalf("a facet query refused a supported field: %v", err)
	}

	for _, field := range contentFields {
		t.Run(field, func(t *testing.T) {
			for _, filter := range []string{
				field + ` == "x"`,
				field + `.contains("x")`,
				field + `.startsWith("x")`,
				`verb == "get" || ` + field + ` == "x"`,
				`"x" in ` + field,
			} {
				if _, err := s.QueryAuditLogs(ctx, v1alpha1.AuditLogQuerySpec{Filter: filter}, scope); err == nil {
					t.Errorf("a search accepted the filter %s", filter)
				}
				if _, err := s.QueryAuditLogFacets(ctx, AuditLogFacetQuerySpec{
					Filter: filter, Facets: []FacetFieldSpec{{Field: "verb"}},
				}, scope); err == nil {
					t.Errorf("a facet query accepted the filter %s", filter)
				}
			}
			if _, err := s.QueryAuditLogFacets(ctx, AuditLogFacetQuerySpec{Facets: []FacetFieldSpec{{Field: field}}}, scope); err == nil {
				t.Errorf("a facet query counted %s", field)
			}
		})
	}

	for _, filter := range []string{`objectRef["data"] == "x"`, `responseStatus["message"].contains("x")`, `has(responseStatus.message)`} {
		if _, err := s.QueryAuditLogs(ctx, v1alpha1.AuditLogQuerySpec{Filter: filter}, scope); err == nil {
			t.Errorf("a search accepted the filter %s", filter)
		}
	}
}

func TestQueryAuditLogs_CursorHoldsNoContent(t *testing.T) {
	event := toJSON(t, recordedEvent(&auditv1.ObjectReference{Resource: "secrets"}))
	s := &ClickHouseStorage{
		conn:   &auditRowConn{rows: []string{event, event}},
		config: ClickHouseConfig{Database: "audit", MaxPageSize: 10},
	}
	result, err := s.QueryAuditLogs(context.Background(), v1alpha1.AuditLogQuerySpec{Limit: 1},
		ScopeContext{Type: types.TenantTypePlatform})
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := base64.URLEncoding.DecodeString(result.Continue)
	if err != nil || len(cursor) == 0 {
		t.Fatalf("got cursor %q, error %v", cursor, err)
	}
	if strings.Contains(string(cursor), credentialMarker) {
		t.Errorf("the cursor holds a recorded value: %s", cursor)
	}
}
