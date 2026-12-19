package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/klog/v2"

	"go.miloapis.com/activity/internal/metrics"
	"go.miloapis.com/activity/internal/types"
)

// ClickHouseEventsBackend implements the EventsBackend interface using ClickHouse.
type ClickHouseEventsBackend struct {
	conn      driver.Conn
	config    ClickHouseEventsConfig
	natsConn  NATSConnection   // Optional NATS connection for watch support
	publisher *EventsPublisher // Optional NATS publisher for event ingestion
}

// NATSConnection defines the interface for NATS operations needed by the events backend.
// This allows for easy mocking in tests.
type NATSConnection interface {
	Publish(subject string, data []byte) error
	Subscribe(subject string, cb func(*NATSMessage)) (NATSSubscription, error)
}

// NATSMessage represents a NATS message.
type NATSMessage struct {
	Subject string
	Data    []byte
}

// NATSSubscription represents a NATS subscription.
type NATSSubscription interface {
	Unsubscribe() error
}

// ClickHouseEventsConfig configures the ClickHouse events storage.
type ClickHouseEventsConfig struct {
	Database     string
	MaxPageBytes int64 // Maximum encoded size of a page; DefaultMaxPageBytes if unset
}

const (
	eventListDefaultLimit = int64(500)
	eventListMaxLimit     = int64(1000)
)

// eventListToken identifies the last event of a page by its insertion time and
// UID. Events inserted together share a time, so the time alone would skip the
// rest of them.
func eventListToken(insertedAt int64, uid string) string {
	return strconv.FormatInt(insertedAt, 10) + "/" + uid
}

func parseEventListToken(token string) (insertedAt int64, uid string, err error) {
	nanos, uid, _ := strings.Cut(token, "/")
	insertedAt, err = strconv.ParseInt(nanos, 10, 64)
	return insertedAt, uid, err
}

// NewClickHouseEventsBackend creates a new ClickHouse-backed events storage.
func NewClickHouseEventsBackend(conn driver.Conn, config ClickHouseEventsConfig) *ClickHouseEventsBackend {
	return &ClickHouseEventsBackend{
		conn:   conn,
		config: config,
	}
}

// SetPublisher sets the NATS publisher for publishing events to the data pipeline.
// When a publisher is set, Create/Update operations will publish to NATS instead of
// writing directly to ClickHouse. Vector will consume from NATS and write to ClickHouse.
func (b *ClickHouseEventsBackend) SetPublisher(publisher *EventsPublisher) {
	b.publisher = publisher
}

// Create stores a new event in ClickHouse.
func (b *ClickHouseEventsBackend) Create(ctx context.Context, event *eventsv1.Event, scope ScopeContext) (*eventsv1.Event, error) {
	ctx, span := tracer.Start(ctx, "clickhouse.events.create",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("db.system", "clickhouse"),
			attribute.String("db.name", b.config.Database),
			attribute.String("db.operation", "INSERT"),
			attribute.String("event.namespace", event.Namespace),
			attribute.String("event.name", event.Name),
		),
	)
	defer span.End()

	// Generate UID if not set
	if event.UID == "" {
		event.UID = k8stypes.UID(uuid.New().String())
	}

	// Set timestamps if not set
	now := metav1.Now()
	nowMicro := metav1.NewMicroTime(now.Time)
	if event.EventTime.Time.IsZero() {
		event.EventTime = nowMicro
	}
	// Initialize deprecated timestamps for compatibility
	if event.DeprecatedFirstTimestamp.IsZero() {
		event.DeprecatedFirstTimestamp = now
	}
	if event.DeprecatedLastTimestamp.IsZero() {
		event.DeprecatedLastTimestamp = now
	}
	if event.DeprecatedCount == 0 {
		event.DeprecatedCount = 1
	}

	// Set scope annotations
	if event.Annotations == nil {
		event.Annotations = make(map[string]string)
	}
	if scope.Type != "" && scope.Type != types.TenantTypePlatform {
		event.Annotations["platform.miloapis.com/scope.type"] = scope.Type
		event.Annotations["platform.miloapis.com/scope.name"] = scope.Name
	}

	// If NATS publisher is configured, publish to NATS instead of writing to ClickHouse
	// Vector will consume from NATS and write to ClickHouse
	if b.publisher != nil {
		if err := b.publisher.Publish(ctx, event); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "failed to publish event to NATS")
			return nil, fmt.Errorf("failed to publish event to NATS: %w", err)
		}

		// Set ResourceVersion to a temporary value
		// The actual ResourceVersion will be set by Vector when it writes to ClickHouse
		insertTime := time.Now()
		event.ResourceVersion = strconv.FormatInt(insertTime.UnixNano(), 10)

		span.SetStatus(codes.Ok, "event published to NATS")
		klog.V(4).InfoS("Published event to NATS",
			"namespace", event.Namespace,
			"name", event.Name,
			"uid", event.UID,
			"resourceVersion", event.ResourceVersion,
		)

		return event, nil
	}

	// Fallback: Write directly to ClickHouse if no publisher configured
	// Serialize event to JSON
	eventJSON, err := json.Marshal(event)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to marshal event")
		return nil, fmt.Errorf("failed to marshal event: %w", err)
	}

	// Insert into ClickHouse
	insertTime := time.Now()
	query := fmt.Sprintf("INSERT INTO %s.%s (event_json, inserted_at) VALUES (?, ?)",
		b.config.Database, "k8s_events")

	if err := b.conn.Exec(ctx, query, string(eventJSON), insertTime); err != nil {
		metrics.ClickHouseQueryErrors.WithLabelValues("insert").Inc()
		span.RecordError(err)
		span.SetStatus(codes.Error, "insert failed")
		klog.ErrorS(err, "Failed to insert event",
			"namespace", event.Namespace,
			"name", event.Name,
		)
		return nil, fmt.Errorf("failed to insert event: %w", err)
	}

	// Set ResourceVersion from insertion time (nanoseconds for uniqueness)
	event.ResourceVersion = strconv.FormatInt(insertTime.UnixNano(), 10)

	span.SetStatus(codes.Ok, "event created")
	klog.V(4).InfoS("Created event",
		"namespace", event.Namespace,
		"name", event.Name,
		"uid", event.UID,
		"resourceVersion", event.ResourceVersion,
	)

	return event, nil
}

// Get retrieves a single event by namespace and name.
func (b *ClickHouseEventsBackend) Get(ctx context.Context, namespace, name string, scope ScopeContext) (*eventsv1.Event, error) {
	ctx, span := tracer.Start(ctx, "clickhouse.events.get",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("db.system", "clickhouse"),
			attribute.String("db.name", b.config.Database),
			attribute.String("db.operation", "SELECT"),
			attribute.String("event.namespace", namespace),
			attribute.String("event.name", name),
		),
	)
	defer span.End()

	var conditions []string
	var args []interface{}

	conditions = append(conditions, "namespace = ?", "name = ?")
	args = append(args, namespace, name)

	// Add scope filtering
	scopeConds, scopeArgs := b.buildScopeConditions(scope)
	conditions = append(conditions, scopeConds...)
	args = append(args, scopeArgs...)

	query := fmt.Sprintf(
		"SELECT event_json, inserted_at FROM %s.%s WHERE %s ORDER BY inserted_at DESC LIMIT 1",
		b.config.Database, "k8s_events", strings.Join(conditions, " AND "))

	row := b.conn.QueryRow(ctx, query, args...)

	var eventJSON string
	var insertedAt time.Time
	if err := row.Scan(&eventJSON, &insertedAt); err != nil {
		if strings.Contains(err.Error(), "no rows") {
			return nil, errors.NewNotFound(eventsv1.Resource("events"), name)
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, "query failed")
		return nil, fmt.Errorf("failed to get event: %w", err)
	}

	var event eventsv1.Event
	if err := json.Unmarshal([]byte(eventJSON), &event); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "unmarshal failed")
		return nil, fmt.Errorf("failed to unmarshal event: %w", err)
	}

	// Set ResourceVersion from insertion timestamp
	event.ResourceVersion = strconv.FormatInt(insertedAt.UnixNano(), 10)

	span.SetStatus(codes.Ok, "event retrieved")
	return &event, nil
}

// List retrieves events matching the given namespace and options.
func (b *ClickHouseEventsBackend) List(ctx context.Context, namespace string, opts metav1.ListOptions, scope ScopeContext) (*eventsv1.EventList, error) {
	ctx, span := tracer.Start(ctx, "clickhouse.events.list",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("db.system", "clickhouse"),
			attribute.String("db.name", b.config.Database),
			attribute.String("db.operation", "SELECT"),
			attribute.String("event.namespace", namespace),
			attribute.String("list.fieldSelector", opts.FieldSelector),
			attribute.Int64("list.limit", opts.Limit),
		),
	)
	defer span.End()

	var conditions []string
	var args []interface{}

	// Enforce a 24-hour lookback window for native List calls.
	// Use EventQuery for longer historical queries (up to 60 days).
	window24h := time.Now().Add(-24 * time.Hour)
	conditions = append([]string{"last_timestamp >= ?"}, conditions...)
	args = append([]interface{}{window24h}, args...)

	// Namespace filter (if specified)
	if namespace != "" {
		conditions = append(conditions, "namespace = ?")
		args = append(args, namespace)
	}

	// Add scope filtering
	scopeConds, scopeArgs := b.buildScopeConditions(scope)
	conditions = append(conditions, scopeConds...)
	args = append(args, scopeArgs...)

	// Parse and apply field selectors
	if opts.FieldSelector != "" {
		terms, err := ParseFieldSelector(opts.FieldSelector)
		if err != nil {
			return nil, errors.NewBadRequest(fmt.Sprintf("invalid field selector: %s", err))
		}
		fieldConds, fieldArgs := FieldSelectorTermsToSQL(terms)
		conditions = append(conditions, fieldConds...)
		args = append(args, fieldArgs...)
	}

	if opts.Continue != "" {
		insertedAt, uid, err := parseEventListToken(opts.Continue)
		if err != nil {
			return nil, errors.NewBadRequest("the continue token is invalid. Remove the continue parameter to start a new list")
		}
		// Bound as a time, the token would lose everything below a second.
		const last = "fromUnixTimestamp64Nano(toInt64(?))"
		conditions = append(conditions, fmt.Sprintf("(inserted_at < %s OR (inserted_at = %s AND uid < ?))", last, last))
		args = append(args, insertedAt, insertedAt, uid)
	}

	limit := eventListDefaultLimit
	if opts.Limit > 0 {
		limit = min(opts.Limit, eventListMaxLimit)
	}

	// inserted_at is the ResourceVersion, so this maintains chronological order
	query := pageQuery{
		from:       b.config.Database + ".k8s_events",
		json:       "event_json",
		conditions: conditions,
		keys:       []string{"inserted_at", "uid"},
		returns:    []string{"toUnixTimestamp64Nano(page_key1)", "page_key2"},
		limit:      int32(limit),
		maxBytes:   b.config.MaxPageBytes,
	}.sql()

	klog.V(4).InfoS("Executing events list query",
		"query", query,
		"args", args,
	)

	rows, err := b.conn.Query(ctx, query, args...)
	if err != nil {
		metrics.ClickHouseQueryErrors.WithLabelValues("query").Inc()
		span.RecordError(err)
		span.SetStatus(codes.Error, "query failed")
		return nil, fmt.Errorf("failed to list events: %w", err)
	}
	defer rows.Close()

	var events []eventsv1.Event
	var lastRV, lastToken string
	page := newPageLimiter(int32(limit), b.config.MaxPageBytes)
	for rows.Next() {
		var eventJSON, uid string
		var sent bool
		var insertedAt int64
		if err := rows.Scan(&eventJSON, &sent, &insertedAt, &uid); err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("failed to scan event: %w", err)
		}
		if !page.admit(eventJSON, sent) {
			break
		}
		lastToken = eventListToken(insertedAt, uid)

		var event eventsv1.Event
		if err := json.Unmarshal([]byte(eventJSON), &event); err != nil {
			klog.ErrorS(err, "Failed to unmarshal event, skipping", "json", eventJSON[:min(len(eventJSON), 200)])
			continue
		}

		event.ResourceVersion = strconv.FormatInt(insertedAt, 10)
		lastRV = event.ResourceVersion
		events = append(events, event)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("error iterating events: %w", err)
	}

	var continueToken string
	if page.more {
		continueToken = lastToken
	}
	page.observe("event_list")

	result := &eventsv1.EventList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "events.k8s.io/v1",
			Kind:       "EventList",
		},
		ListMeta: metav1.ListMeta{
			ResourceVersion: lastRV,
			Continue:        continueToken,
		},
		Items: events,
	}

	span.SetAttributes(attribute.Int("events.count", len(events)))
	span.SetStatus(codes.Ok, "events listed")
	return result, nil
}

// Update modifies an existing event.
func (b *ClickHouseEventsBackend) Update(ctx context.Context, event *eventsv1.Event, scope ScopeContext) (*eventsv1.Event, error) {
	ctx, span := tracer.Start(ctx, "clickhouse.events.update",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("db.system", "clickhouse"),
			attribute.String("db.name", b.config.Database),
			attribute.String("db.operation", "INSERT"),
			attribute.String("event.namespace", event.Namespace),
			attribute.String("event.name", event.Name),
		),
	)
	defer span.End()

	// Get existing event to verify it exists and check scope
	existing, err := b.Get(ctx, event.Namespace, event.Name, scope)
	if err != nil {
		return nil, err
	}

	// Preserve UID from existing event
	if event.UID == "" {
		event.UID = existing.UID
	}

	// Update timestamps
	now := metav1.Now()
	nowMicro := metav1.NewMicroTime(now.Time)
	event.EventTime = nowMicro
	event.DeprecatedLastTimestamp = now

	// Update series for event aggregation
	if event.Series == nil {
		event.Series = &eventsv1.EventSeries{
			Count:            1,
			LastObservedTime: nowMicro,
		}
	}
	event.Series.Count = existing.Series.Count + 1
	event.Series.LastObservedTime = nowMicro
	event.DeprecatedCount = event.Series.Count

	// Preserve firstTimestamp from original
	if event.DeprecatedFirstTimestamp.IsZero() {
		event.DeprecatedFirstTimestamp = existing.DeprecatedFirstTimestamp
	}

	// Set scope annotations
	if event.Annotations == nil {
		event.Annotations = make(map[string]string)
	}
	if scope.Type != "" && scope.Type != types.TenantTypePlatform {
		event.Annotations["platform.miloapis.com/scope.type"] = scope.Type
		event.Annotations["platform.miloapis.com/scope.name"] = scope.Name
	}

	// If NATS publisher is configured, publish to NATS instead of writing to ClickHouse
	// Vector will consume from NATS and write to ClickHouse
	if b.publisher != nil {
		if err := b.publisher.Publish(ctx, event); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "failed to publish event update to NATS")
			return nil, fmt.Errorf("failed to publish event update to NATS: %w", err)
		}

		// Set ResourceVersion to a temporary value
		// The actual ResourceVersion will be set by Vector when it writes to ClickHouse
		insertTime := time.Now()
		event.ResourceVersion = strconv.FormatInt(insertTime.UnixNano(), 10)

		span.SetStatus(codes.Ok, "event update published to NATS")
		klog.V(4).InfoS("Published event update to NATS",
			"namespace", event.Namespace,
			"name", event.Name,
			"uid", event.UID,
			"count", event.Series.Count,
			"resourceVersion", event.ResourceVersion,
		)

		return event, nil
	}

	// Fallback: Write directly to ClickHouse if no publisher configured
	// Serialize event to JSON
	eventJSON, err := json.Marshal(event)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to marshal event")
		return nil, fmt.Errorf("failed to marshal event: %w", err)
	}

	// Insert new version (ReplacingMergeTree will deduplicate by namespace, name, uid)
	insertTime := time.Now()
	query := fmt.Sprintf("INSERT INTO %s.%s (event_json, inserted_at) VALUES (?, ?)",
		b.config.Database, "k8s_events")

	if err := b.conn.Exec(ctx, query, string(eventJSON), insertTime); err != nil {
		metrics.ClickHouseQueryErrors.WithLabelValues("insert").Inc()
		span.RecordError(err)
		span.SetStatus(codes.Error, "update failed")
		return nil, fmt.Errorf("failed to update event: %w", err)
	}

	// Set ResourceVersion from insertion time
	event.ResourceVersion = strconv.FormatInt(insertTime.UnixNano(), 10)

	span.SetStatus(codes.Ok, "event updated")
	klog.V(4).InfoS("Updated event",
		"namespace", event.Namespace,
		"name", event.Name,
		"uid", event.UID,
		"count", event.Series.Count,
		"resourceVersion", event.ResourceVersion,
	)

	return event, nil
}

// Delete removes an event by namespace and name.
// Note: In ClickHouse, we use a lightweight delete which marks rows for deletion
// during the next merge. For immediate consistency, we rely on the Get/List
// operations to filter out deleted events.
func (b *ClickHouseEventsBackend) Delete(ctx context.Context, namespace, name string, scope ScopeContext) error {
	ctx, span := tracer.Start(ctx, "clickhouse.events.delete",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("db.system", "clickhouse"),
			attribute.String("db.name", b.config.Database),
			attribute.String("db.operation", "DELETE"),
			attribute.String("event.namespace", namespace),
			attribute.String("event.name", name),
		),
	)
	defer span.End()

	// Verify event exists and is within scope
	_, err := b.Get(ctx, namespace, name, scope)
	if err != nil {
		if errors.IsNotFound(err) {
			// Already deleted - success
			span.SetStatus(codes.Ok, "event already deleted")
			return nil
		}
		return err
	}

	var conditions []string
	var args []interface{}

	conditions = append(conditions, "namespace = ?", "name = ?")
	args = append(args, namespace, name)

	// Add scope filtering
	scopeConds, scopeArgs := b.buildScopeConditions(scope)
	conditions = append(conditions, scopeConds...)
	args = append(args, scopeArgs...)

	// Use lightweight delete (ALTER TABLE ... DELETE)
	query := fmt.Sprintf(
		"ALTER TABLE %s.%s DELETE WHERE %s",
		b.config.Database, "k8s_events", strings.Join(conditions, " AND "))

	if err := b.conn.Exec(ctx, query, args...); err != nil {
		metrics.ClickHouseQueryErrors.WithLabelValues("delete").Inc()
		span.RecordError(err)
		span.SetStatus(codes.Error, "delete failed")
		return fmt.Errorf("failed to delete event: %w", err)
	}

	span.SetStatus(codes.Ok, "event deleted")
	klog.V(4).InfoS("Deleted event",
		"namespace", namespace,
		"name", name,
	)

	return nil
}

// Watch returns a watch.Interface that streams event changes.
// Watch is implemented via NATS JetStream at the REST layer (EventsREST.Watch),
// not through the ClickHouse backend. This method exists only to satisfy the
// EventsBackend interface but should not be called directly.
//
// The REST layer uses EventsNATSWatcher (internal/watch/events_watcher.go) for
// real-time event streaming via NATS JetStream subscriptions.
func (b *ClickHouseEventsBackend) Watch(ctx context.Context, namespace string, opts metav1.ListOptions, scope ScopeContext) (watch.Interface, error) {
	return nil, errors.NewMethodNotSupported(eventsv1.Resource("events"), "watch")
}

// buildScopeConditions creates SQL conditions for scope filtering.
func (b *ClickHouseEventsBackend) buildScopeConditions(scope ScopeContext) ([]string, []interface{}) {
	var conditions []string
	var args []interface{}

	if scope.Type == "" || scope.Type == types.TenantTypePlatform {
		// Platform scope sees all events
		return conditions, args
	}

	switch scope.Type {
	case types.TenantTypeUser:
		// User scope: filter by user UID (not implemented for events)
		// Events don't have a user field in the same way as audit logs
		// For now, fall through to organization/project filtering
		fallthrough
	case types.TenantTypeOrganization, types.TenantTypeProject:
		conditions = append(conditions, "scope_type = ?", "scope_name = ?")
		args = append(args, scope.Type, scope.Name)
	}

	return conditions, args
}

