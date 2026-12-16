package storage

import (
	"encoding/json"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
)

func TestOmitCredentialBodies(t *testing.T) {
	const marker = "synthetic-credential"
	for _, tc := range []struct {
		name    string
		ref     *auditv1.ObjectReference
		omitted bool
	}{
		{"a secret", &auditv1.ObjectReference{Resource: "secrets", Name: "s"}, true},
		{"a secret's subresource", &auditv1.ObjectReference{Resource: "secrets", Subresource: "status"}, true},
		{"a service account token", &auditv1.ObjectReference{Resource: "serviceaccounts", Subresource: "token"}, true},
		{"a machine account key", &auditv1.ObjectReference{APIGroup: "identity.miloapis.com", Resource: "machineaccountkeys"}, true},
		{"a service account key", &auditv1.ObjectReference{APIGroup: "identity.miloapis.com", Resource: "serviceaccountkeys"}, true},
		{"a token review", &auditv1.ObjectReference{APIGroup: "authentication.k8s.io", Resource: "tokenreviews"}, true},
		{"an audit query", &auditv1.ObjectReference{APIGroup: "activity.miloapis.com", Resource: "auditlogqueries"}, true},
		{"a policy preview", &auditv1.ObjectReference{APIGroup: "activity.miloapis.com", Resource: "policypreviews"}, true},
		{"an activity policy", &auditv1.ObjectReference{APIGroup: "activity.miloapis.com", Resource: "activitypolicies"}, false},
		{"a service account", &auditv1.ObjectReference{Resource: "serviceaccounts"}, false},
		{"another group's secrets", &auditv1.ObjectReference{APIGroup: "example.com", Resource: "secrets"}, false},
		{"a config map", &auditv1.ObjectReference{Resource: "configmaps"}, false},
		{"no object", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := auditv1.Event{
				AuditID: "id", Verb: "update", ObjectRef: tc.ref,
				RequestObject:  &runtime.Unknown{Raw: []byte(`{"data":"` + marker + `"}`)},
				ResponseObject: &runtime.Unknown{Raw: []byte(`{"data":"` + marker + `"}`)},
				Annotations: map[string]string{
					admissionPatchAnnotationPrefix + "round_0_index_0": marker,
					"authorization.k8s.io/decision":                    "allow",
				},
			}
			omitCredentialBodies(&event)
			served, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			if got := !strings.Contains(string(served), marker); got != tc.omitted {
				t.Fatalf("omitted = %v, want %v: %s", got, tc.omitted, served)
			}
			if event.Verb != "update" || event.ObjectRef != tc.ref || event.Annotations["authorization.k8s.io/decision"] != "allow" {
				t.Fatalf("the rest of the event changed: %+v", event)
			}
		})
	}
}
