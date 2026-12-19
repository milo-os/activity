package storage

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.miloapis.com/activity/internal/types"
	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

// The columns the queries read, with the types the migrations give them.
var pageTestTables = []string{
	`CREATE TABLE %s.audit_logs (
		event_json String,
		timestamp DateTime64(3) MATERIALIZED parseDateTime64BestEffort(JSONExtractString(event_json, 'requestReceivedTimestamp')),
		scope_type String MATERIALIZED JSONExtractString(event_json, 'annotations', 'platform.miloapis.com/scope.type'),
		scope_name String MATERIALIZED JSONExtractString(event_json, 'annotations', 'platform.miloapis.com/scope.name'),
		user String MATERIALIZED JSONExtractString(event_json, 'user', 'username'),
		user_uid String MATERIALIZED JSONExtractString(event_json, 'user', 'uid'),
		api_group LowCardinality(String) MATERIALIZED JSONExtractString(event_json, 'objectRef', 'apiGroup'),
		resource LowCardinality(String) MATERIALIZED JSONExtractString(event_json, 'objectRef', 'resource'),
		audit_id UUID MATERIALIZED toUUIDOrZero(JSONExtractString(event_json, 'auditID'))
	) ENGINE = MergeTree ORDER BY (toStartOfHour(timestamp), timestamp, scope_type, scope_name, user, audit_id)`,
	`CREATE TABLE %s.activities (
		activity_json String,
		timestamp DateTime64(3) MATERIALIZED parseDateTime64BestEffort(JSONExtractString(activity_json, 'metadata', 'creationTimestamp')),
		activity_name String MATERIALIZED JSONExtractString(activity_json, 'metadata', 'name')
	) ENGINE = MergeTree ORDER BY (toStartOfHour(timestamp), timestamp, activity_name)`,
	`CREATE TABLE %s.k8s_events (
		event_json String,
		inserted_at DateTime64(9) DEFAULT now64(9),
		last_timestamp DateTime64(3) MATERIALIZED parseDateTime64BestEffort(JSONExtractString(event_json, 'deprecatedLastTimestamp')),
		scope_type String MATERIALIZED '', scope_name String MATERIALIZED '',
		regarding_api_group String MATERIALIZED '', regarding_kind String MATERIALIZED '', type String MATERIALIZED '',
		uid String MATERIALIZED JSONExtractString(event_json, 'metadata', 'uid')
	) ENGINE = MergeTree ORDER BY (toStartOfHour(last_timestamp), last_timestamp, uid)`,
}

// openPageTestDatabase returns a connection to a new database on the server at
// ACTIVITY_TEST_CLICKHOUSE_ADDRESS.
func openPageTestDatabase(t *testing.T) (driver.Conn, string) {
	t.Helper()
	address := os.Getenv("ACTIVITY_TEST_CLICKHOUSE_ADDRESS")
	if address == "" {
		t.Skip("ACTIVITY_TEST_CLICKHOUSE_ADDRESS is not set")
	}
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{address}})
	if err != nil {
		t.Fatal(err)
	}
	database := "page_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	exec := func(statement string) {
		if err := conn.Exec(context.Background(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	exec("CREATE DATABASE " + database)
	t.Cleanup(func() {
		_ = conn.Exec(context.Background(), "DROP DATABASE "+database)
		_ = conn.Close()
	})
	for _, table := range pageTestTables {
		exec(fmt.Sprintf(table, database))
	}
	return conn, database
}

// Following the cursor returns every record once, whether the limit or the
// size of the records ends each page, including records that share a
// millisecond and records that were answered in a later second.
func TestPagingReturnsEveryRecordOnce(t *testing.T) {
	conn, database := openPageTestDatabase(t)
	ctx := context.Background()
	const total = 300
	start := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)

	auditLogs, activities, events := []string{}, []string{}, []string{}
	for i := range total {
		id := uuid.NewString()
		at := start.Add(time.Duration(i/3) * 70 * time.Millisecond)
		fill := strings.Repeat("x", 100)
		if i%7 == 0 {
			fill = strings.Repeat("x", 20_000)
		}
		if i == 150 {
			fill = strings.Repeat("x", 200_000)
		}
		auditLogs = append(auditLogs, fmt.Sprintf(`{"auditID":"%s","requestReceivedTimestamp":"%s","stageTimestamp":"%s","user":{"username":"u%d","uid":"me"},"objectRef":{"apiGroup":"g%d","resource":"r%d"},"annotations":{"platform.miloapis.com/scope.type":"Project","platform.miloapis.com/scope.name":"p"},"requestObject":{"d":"%s"}}`,
			id, at.Format("2006-01-02T15:04:05.000000Z"), at.Add(600*time.Millisecond).Format("2006-01-02T15:04:05.000000Z"), (i*7)%5, (i*3)%4, (i*5)%3, fill))
		activities = append(activities, fmt.Sprintf(`{"metadata":{"name":"%s","creationTimestamp":"%s"},"spec":{"summary":"%s"}}`,
			id, at.Format(time.RFC3339), fill))
		events = append(events, fmt.Sprintf(`{"metadata":{"uid":"%s","name":"%s"},"deprecatedLastTimestamp":"%s","note":"%s"}`,
			id, id, at.Format(time.RFC3339), fill))
	}
	for table, rows := range map[string][]string{"audit_logs (event_json)": auditLogs, "activities (activity_json)": activities, "k8s_events (event_json)": events} {
		batch, err := conn.PrepareBatch(ctx, "INSERT INTO "+database+"."+table)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if err := batch.Append(row); err != nil {
				t.Fatal(err)
			}
		}
		if err := batch.Send(); err != nil {
			t.Fatal(err)
		}
	}

	platform := ScopeContext{Type: types.TenantTypePlatform}
	for _, page := range []struct {
		name     string
		limit    int32
		maxBytes int64
	}{{"by limit", 7, 1 << 20}, {"by size", 100, 50_000}, {"one page", 1000, 10 << 20}} {
		store := &ClickHouseStorage{conn: conn, config: ClickHouseConfig{Database: database, MaxPageSize: 1000, MaxPageBytes: page.maxBytes}}
		eventsConfig := ClickHouseEventsConfig{Database: database, MaxPageBytes: page.maxBytes}
		from, to := start.Add(-time.Hour).Format(time.RFC3339), start.Add(time.Hour).Format(time.RFC3339)

		auditWalk := func(filter string, scope ScopeContext) func(string) ([]string, string, error) {
			return func(cursor string) (ids []string, next string, err error) {
				r, err := store.QueryAuditLogs(ctx, v1alpha1.AuditLogQuerySpec{StartTime: from, EndTime: to, Filter: filter, Limit: page.limit, Continue: cursor}, scope)
				if err != nil {
					return nil, "", err
				}
				for _, e := range r.Events {
					ids = append(ids, string(e.AuditID))
				}
				return ids, r.Continue, nil
			}
		}
		walks := map[string]func(cursor string) ([]string, string, error){
			"platform audit logs":         auditWalk("", platform),
			"platform audit logs by user": auditWalk(`user.username != "nobody"`, platform),
			"project audit logs":          auditWalk("", ScopeContext{Type: types.TenantTypeProject, Name: "p"}),
			"user audit logs":             auditWalk("", ScopeContext{Type: types.TenantTypeUser, Name: "me"}),
			"activities": func(cursor string) (ids []string, next string, err error) {
				r, err := store.QueryActivities(ctx, ActivityQuerySpec{StartTime: from, EndTime: to, Limit: page.limit, Continue: cursor}, platform)
				if err != nil {
					return nil, "", err
				}
				for _, a := range r.Activities {
					ids = append(ids, strings.Split(a, `"`)[5])
				}
				return ids, r.Continue, nil
			},
			"event query": func(cursor string) (ids []string, next string, err error) {
				r, err := NewClickHouseEventQueryBackend(conn, eventsConfig).QueryEvents(ctx,
					v1alpha1.EventQuerySpec{StartTime: from, EndTime: to, Limit: page.limit, Continue: cursor}, platform)
				if err != nil {
					return nil, "", err
				}
				for _, e := range r.Events {
					ids = append(ids, string(e.Event.UID))
				}
				return ids, r.Continue, nil
			},
			"event list": func(cursor string) (ids []string, next string, err error) {
				r, err := NewClickHouseEventsBackend(conn, eventsConfig).List(ctx, "", metav1.ListOptions{Limit: int64(page.limit), Continue: cursor}, platform)
				if err != nil {
					return nil, "", err
				}
				for _, e := range r.Items {
					ids = append(ids, string(e.UID))
				}
				return ids, r.Continue, nil
			},
		}
		for name, walk := range walks {
			t.Run(name+" "+page.name, func(t *testing.T) {
				seen := map[string]int{}
				cursor, pages, largest := "", 0, 0
				for {
					ids, next, err := walk(cursor)
					if err != nil {
						t.Fatal(err)
					}
					for _, id := range ids {
						seen[id]++
					}
					pages++
					largest = max(largest, len(ids))
					if cursor = next; cursor == "" || pages > total {
						break
					}
				}
				repeated := 0
				for _, count := range seen {
					if count > 1 {
						repeated++
					}
				}
				if len(seen) != total || repeated > 0 {
					t.Errorf("got %d of %d records, %d of them more than once, in %d pages", len(seen), total, repeated, pages)
				}
				if page.name == "by size" && largest >= int(page.limit) {
					t.Errorf("a page held %d records, want fewer than the limit", largest)
				}
			})
		}
	}
}
