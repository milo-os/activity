package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.miloapis.com/activity/internal/types"
	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

// recordConn answers every query with the same records, all of them sent.
type recordConn struct {
	driver.Conn
	records []string
}

func (c *recordConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	return &recordRows{records: c.records}, nil
}

type recordRows struct {
	driver.Rows
	records []string
	next    int
}

func (r *recordRows) Next() bool {
	r.next++
	return r.next <= len(r.records)
}

func (r *recordRows) Scan(dest ...any) error {
	*dest[0].(*string) = r.records[r.next-1]
	for _, d := range dest[1:] {
		if sent, ok := d.(*bool); ok {
			*sent = true
		}
	}
	return nil
}

func (r *recordRows) Err() error   { return nil }
func (r *recordRows) Close() error { return nil }

func largeRecords(count, size int, fill string) []string {
	records := make([]string, count)
	for i := range records {
		records[i] = fmt.Sprintf(`{"auditID":"%d","objectRef":{"resource":"configmaps"},"metadata":{"name":"%d","creationTimestamp":"2026-01-01T00:00:00Z"},"requestObject":{"data":"%s"},"spec":{"summary":"%s"},"note":"%s"}`,
			i, i, strings.Repeat(fill, size), strings.Repeat(fill, size), strings.Repeat(fill, size))
	}
	return records
}

// Every query that returns stored records stops a page at the byte budget,
// counted as encoded, and says there is more.
func TestPagesStayWithinByteBudget(t *testing.T) {
	const maxBytes = 1 << 20
	platform := ScopeContext{Type: types.TenantTypePlatform}

	// Each returns the number of records, their encoded size, and the cursor.
	queries := map[string]func(*testing.T, driver.Conn) (int, int, string){
		"audit logs": func(t *testing.T, conn driver.Conn) (int, int, string) {
			s := &ClickHouseStorage{conn: conn, config: ClickHouseConfig{MaxPageSize: 1000, MaxPageBytes: maxBytes}}
			result, err := s.QueryAuditLogs(context.Background(), v1alpha1.AuditLogQuerySpec{Limit: 1000}, platform)
			if err != nil {
				t.Fatal(err)
			}
			return len(result.Events), len(toJSON(t, result.Events)), result.Continue
		},
		"activities": func(t *testing.T, conn driver.Conn) (int, int, string) {
			s := &ClickHouseStorage{conn: conn, config: ClickHouseConfig{MaxPageSize: 1000, MaxPageBytes: maxBytes}}
			result, err := s.QueryActivities(context.Background(), ActivityQuerySpec{Limit: 1000}, platform)
			if err != nil {
				t.Fatal(err)
			}
			size := 0
			for _, activity := range result.Activities {
				size += len(toJSON(t, json.RawMessage(activity)))
			}
			return len(result.Activities), size, result.Continue
		},
		"event query": func(t *testing.T, conn driver.Conn) (int, int, string) {
			b := NewClickHouseEventQueryBackend(conn, ClickHouseEventsConfig{MaxPageBytes: maxBytes})
			result, err := b.QueryEvents(context.Background(), v1alpha1.EventQuerySpec{Limit: 1000}, platform)
			if err != nil {
				t.Fatal(err)
			}
			return len(result.Events), len(toJSON(t, result.Events)), result.Continue
		},
		"event list": func(t *testing.T, conn driver.Conn) (int, int, string) {
			b := NewClickHouseEventsBackend(conn, ClickHouseEventsConfig{MaxPageBytes: maxBytes})
			result, err := b.List(context.Background(), "", metav1.ListOptions{Limit: 1000}, platform)
			if err != nil {
				t.Fatal(err)
			}
			return len(result.Items), len(toJSON(t, result.Items)), result.Continue
		},
	}

	for name, query := range queries {
		for _, tc := range []struct {
			name    string
			records []string
			want    func(count, size int) bool
			more    bool
		}{
			{"large records", largeRecords(50, 50_000, "x"), func(n, size int) bool { return n > 1 && size <= maxBytes }, true},
			{"records that grow when encoded", largeRecords(50, 50_000, "<"), func(n, size int) bool { return n >= 1 && n < 3 }, true},
			{"a record over the budget", largeRecords(3, 2*maxBytes, "x"), func(n, _ int) bool { return n == 1 }, true},
			{"a last record over the budget", largeRecords(1, 2*maxBytes, "x"), func(n, _ int) bool { return n == 1 }, false},
			{"small records", largeRecords(50, 10, "x"), func(n, _ int) bool { return n == 50 }, false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				count, size, cursor := query(t, &recordConn{records: tc.records})
				if !tc.want(count, size) {
					t.Errorf("got %d records of %d bytes", count, size)
				}
				if (cursor != "") != tc.more {
					t.Errorf("cursor = %q, want one: %v", cursor, tc.more)
				}
			})
		}
	}
}

// A record that can't be decoded must not hide the pages after it.
func TestQueryAuditLogs_UnreadableRecordKeepsPaging(t *testing.T) {
	records := append([]string{"not json"}, largeRecords(3, 10, "x")...)
	s := &ClickHouseStorage{conn: &recordConn{records: records}, config: ClickHouseConfig{MaxPageSize: 1000}}
	result, err := s.QueryAuditLogs(context.Background(), v1alpha1.AuditLogQuerySpec{Limit: 3}, ScopeContext{Type: types.TenantTypePlatform})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 2 || result.Continue == "" {
		t.Errorf("got %d events, cursor %q, want 2 events and a cursor", len(result.Events), result.Continue)
	}
}

// While size ends each page, the next one reads a few times as many rows
// rather than the full limit, and the limit grows back when results shrink.
func TestAuditPageLimit(t *testing.T) {
	s := &ClickHouseStorage{config: ClickHouseConfig{MaxPageSize: 1000}}
	for _, tc := range []struct{ limit, rows, want int32 }{
		{1000, 0, 1000}, {1000, 1, 10}, {1000, 15, 60}, {1000, 240, 960}, {1000, 400, 1000}, {5, 1, 5},
	} {
		spec := v1alpha1.AuditLogQuerySpec{Limit: tc.limit}
		spec.Continue = encodeCursorData(cursorData{AuditID: "id", Rows: tc.rows}, spec)
		if got := s.auditPageLimit(spec); got != tc.want {
			t.Errorf("limit %d after a page of %d rows: got %d, want %d", tc.limit, tc.rows, got, tc.want)
		}
	}
}
