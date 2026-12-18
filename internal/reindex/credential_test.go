package reindex

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"

	"go.miloapis.com/activity/internal/activityprocessor"
	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

// TestEvaluateAuditBatch_KeepsActivitiesItCannotRebuild asserts a re-index does
// not replace an activity when audit results leave out the bodies it was built
// from.
func TestEvaluateAuditBatch_KeepsActivitiesItCannotRebuild(t *testing.T) {
	cache := activityprocessor.NewPolicyCache()
	for resource, kind := range map[string]string{"secrets": "Secret", "configmaps": "ConfigMap"} {
		if err := cache.Add(&v1alpha1.ActivityPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: resource},
			Spec: v1alpha1.ActivityPolicySpec{
				Resource: v1alpha1.ActivityPolicyResource{Kind: kind},
				AuditRules: []v1alpha1.ActivityPolicyRule{{
					Name: "create", Match: `audit.verb == "create"`, Summary: `created`,
				}},
			},
		}, resource); err != nil {
			t.Fatalf("add policy: %v", err)
		}
	}
	r := &Reindexer{policyCache: cache}

	for _, tc := range []struct {
		name     string
		resource string
		level    auditv1.Level
		want     int
	}{
		{"a secret recorded with its response", "secrets", auditv1.LevelRequestResponse, 0},
		{"a secret recorded with its request", "secrets", auditv1.LevelRequest, 0},
		{"a secret recorded without bodies", "secrets", auditv1.LevelMetadata, 1},
		{"a config map", "configmaps", auditv1.LevelRequestResponse, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			activities, err := r.evaluateAuditBatch(context.Background(), []*auditv1.Event{{
				AuditID: "id", Verb: "create", Level: tc.level,
				ObjectRef: &auditv1.ObjectReference{Resource: tc.resource, Name: "s"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if len(activities) != tc.want {
				t.Errorf("rebuilt %d activities, want %d", len(activities), tc.want)
			}
		})
	}
}
