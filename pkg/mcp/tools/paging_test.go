package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

// Summaries count every activity they are meant to cover when the server
// returns it over several short pages.
func TestSummariesFollowShortPages(t *testing.T) {
	client := newMockClient()
	client.activityQueries.createFunc = func(_ context.Context, query *v1alpha1.ActivityQuery, _ metav1.CreateOptions) (*v1alpha1.ActivityQuery, error) {
		next := map[string]string{"": "page-2", "page-2": "page-3", "page-3": ""}
		query.Status.Continue = next[query.Spec.Continue]
		query.Status.Results = make([]v1alpha1.Activity, 4)
		return query, nil
	}
	provider := NewToolProviderWithClient(client, "")

	result, _, err := provider.handleGetUserActivitySummary(context.Background(), nil, GetUserActivitySummaryArgs{Username: "alice"})
	if err != nil || result.IsError {
		t.Fatalf("result %+v, error %v", result, err)
	}
	var summary struct{ TotalActivities int }
	if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.TotalActivities != 12 {
		t.Errorf("got %d activities, want 12", summary.TotalActivities)
	}
}

func TestQueryAuditLogsPassesTheCursor(t *testing.T) {
	client := newMockClient()
	var got string
	client.auditLogQueries.createFunc = func(_ context.Context, query *v1alpha1.AuditLogQuery, _ metav1.CreateOptions) (*v1alpha1.AuditLogQuery, error) {
		got = query.Spec.Continue
		return query, nil
	}
	if _, _, err := NewToolProviderWithClient(client, "").handleQueryAuditLogs(context.Background(), nil, QueryAuditLogsArgs{Continue: "page-2"}); err != nil {
		t.Fatal(err)
	}
	if got != "page-2" {
		t.Errorf("got cursor %q, want page-2", got)
	}
}
