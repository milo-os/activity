package reindex

import (
	"context"
	"testing"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"

	"go.miloapis.com/activity/internal/activityprocessor"
	"go.miloapis.com/activity/internal/processor"
	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

// staticResolver resolves a single user by metadata.name.
type staticResolver struct{ user processor.UserInfo }

func (s staticResolver) LookupByName(name string) (processor.UserInfo, bool) {
	return s.user, name == s.user.Name
}
func (staticResolver) LookupByUID(string) (processor.UserInfo, bool) {
	return processor.UserInfo{}, false
}
func (staticResolver) LookupByEmail(string) (processor.UserInfo, bool) {
	return processor.UserInfo{}, false
}

// TestEvaluateAuditBatch_EnrichesActor asserts re-indexing uses the same
// display-name enrichment as the live processor, so history can be backfilled.
func TestEvaluateAuditBatch_EnrichesActor(t *testing.T) {
	policy := &v1alpha1.ActivityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "proxies"},
		Spec: v1alpha1.ActivityPolicySpec{
			Resource: v1alpha1.ActivityPolicyResource{APIGroup: "networking.datumapis.com", Kind: "HTTPProxy"},
			AuditRules: []v1alpha1.ActivityPolicyRule{{
				Name:    "create",
				Match:   `audit.verb == "create"`,
				Summary: `{{ actor }} created HTTPProxy {{ audit.objectRef.name }}`,
			}},
		},
	}
	cache := activityprocessor.NewPolicyCache()
	if err := cache.Add(policy, "httpproxies"); err != nil {
		t.Fatalf("add policy: %v", err)
	}

	r := &Reindexer{
		policyCache: cache,
		UserResolver: staticResolver{user: processor.UserInfo{
			Name:      "340583683847098197",
			GivenName: "Smith", FamilyName: "Nelson", AvatarURL: "https://a.example/s.png",
		}},
	}

	audit := &auditv1.Event{
		AuditID:   types.UID("audit-1"),
		Verb:      "create",
		UserAgent: "datumctl/v0.9.0 (darwin/arm64) kubernetes/abc",
		User:      authnv1.UserInfo{Username: "smith@datum.net", UID: "340583683847098197"},
		ObjectRef: &auditv1.ObjectReference{
			APIGroup: "networking.datumapis.com", Resource: "httpproxies", Name: "api-gateway",
		},
	}

	activities, err := r.evaluateAuditBatch(context.Background(), []*auditv1.Event{audit})
	if err != nil {
		t.Fatalf("evaluateAuditBatch: %v", err)
	}
	if len(activities) != 1 {
		t.Fatalf("len(activities) = %d, want 1", len(activities))
	}
	a := activities[0]
	if a.Spec.Actor.DisplayName != "Smith Nelson" || a.Spec.Actor.AvatarURL != "https://a.example/s.png" {
		t.Errorf("actor = %+v, want display name and avatar", a.Spec.Actor)
	}
	if a.Spec.Interface == nil || a.Spec.Interface.Type != "cli" || a.Spec.Interface.Client != "datumctl" {
		t.Errorf("Interface = %+v, want cli/datumctl (backfilled on re-index)", a.Spec.Interface)
	}
	if want := "smith@datum.net created HTTPProxy api-gateway"; a.Spec.Summary != want {
		t.Errorf("Summary = %q, want %q (summaries are never rewritten)", a.Spec.Summary, want)
	}
	if len(a.Spec.Links) != 1 || a.Spec.Links[0].Resource.Kind != "User" ||
		a.Spec.Links[0].Resource.Name != "340583683847098197" || a.Spec.Links[0].DisplayName != "Smith Nelson" {
		t.Errorf("links = %+v, want one enriched iam User link for the actor", a.Spec.Links)
	}
}
