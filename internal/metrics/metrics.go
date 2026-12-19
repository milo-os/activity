package metrics

import (
	"k8s.io/component-base/metrics"
	"k8s.io/component-base/metrics/legacyregistry"
)

const (
	namespace = "activity"
)

var (
	// ClickHouseQueryDuration tracks the duration of ClickHouse queries
	ClickHouseQueryDuration = metrics.NewHistogramVec(
		&metrics.HistogramOpts{
			Namespace:      namespace,
			Name:           "clickhouse_query_duration_seconds",
			Help:           "Duration of ClickHouse queries in seconds",
			StabilityLevel: metrics.ALPHA,
			// Buckets from 1ms to ~10s for query latency
			Buckets: metrics.ExponentialBuckets(0.001, 2, 14),
		},
		[]string{"operation"},
	)

	// ClickHouseQueryTotal tracks the total number of ClickHouse queries
	ClickHouseQueryTotal = metrics.NewCounterVec(
		&metrics.CounterOpts{
			Namespace:      namespace,
			Name:           "clickhouse_query_total",
			Help:           "Total number of ClickHouse queries",
			StabilityLevel: metrics.ALPHA,
		},
		[]string{"status"},
	)

	// ClickHouseQueryErrors tracks failed ClickHouse queries
	ClickHouseQueryErrors = metrics.NewCounterVec(
		&metrics.CounterOpts{
			Namespace:      namespace,
			Name:           "clickhouse_query_errors_total",
			Help:           "Total number of failed ClickHouse queries",
			StabilityLevel: metrics.ALPHA,
		},
		[]string{"error_type"},
	)

	// AuditLogQueryResults tracks the distribution of result counts per query
	AuditLogQueryResults = metrics.NewHistogram(
		&metrics.HistogramOpts{
			Namespace:      namespace,
			Name:           "auditlog_query_results_total",
			Help:           "Distribution of number of results returned per query",
			StabilityLevel: metrics.ALPHA,
			// Buckets: 1, 10, 100, 1k (max page size: 1000)
			Buckets: metrics.ExponentialBuckets(1, 10, 4),
		},
	)

	// QueryShortPages tracks pages that ended early because their results were large
	QueryShortPages = metrics.NewCounterVec(
		&metrics.CounterOpts{
			Namespace:      namespace,
			Name:           "query_short_pages_total",
			Help:           "Total number of result pages that held fewer results than requested because of their size",
			StabilityLevel: metrics.ALPHA,
		},
		[]string{"query"},
	)

	// SearchesInFlight tracks searches that hold a page of results in memory
	SearchesInFlight = metrics.NewGauge(
		&metrics.GaugeOpts{
			Namespace:      namespace,
			Name:           "searches_in_flight",
			Help:           "Number of searches being served",
			StabilityLevel: metrics.ALPHA,
		},
	)

	// SearchesRejectedTotal tracks searches refused because too many were running
	SearchesRejectedTotal = metrics.NewCounterVec(
		&metrics.CounterOpts{
			Namespace:      namespace,
			Name:           "searches_rejected_total",
			Help:           "Total number of searches refused because too many were running for the user or the server",
			StabilityLevel: metrics.ALPHA,
		},
		[]string{"limit"},
	)

	// CELFilterParseDuration tracks CEL filter parsing time
	CELFilterParseDuration = metrics.NewHistogram(
		&metrics.HistogramOpts{
			Namespace:      namespace,
			Name:           "cel_filter_parse_duration_seconds",
			Help:           "Duration of CEL filter parsing in seconds",
			StabilityLevel: metrics.ALPHA,
			// Buckets from 100μs to ~100ms for parsing time
			Buckets: metrics.ExponentialBuckets(0.0001, 2, 11),
		},
	)

	// CELFilterErrors tracks CEL filter parse errors
	CELFilterErrors = metrics.NewCounterVec(
		&metrics.CounterOpts{
			Namespace:      namespace,
			Name:           "cel_filter_errors_total",
			Help:           "Total number of CEL filter parse errors",
			StabilityLevel: metrics.ALPHA,
		},
		[]string{"error_type"},
	)

	// AuditLogQueriesByScope tracks queries by scope type
	AuditLogQueriesByScope = metrics.NewCounterVec(
		&metrics.CounterOpts{
			Namespace:      namespace,
			Name:           "auditlog_queries_by_scope_total",
			Help:           "Total number of audit log queries by scope type",
			StabilityLevel: metrics.ALPHA,
		},
		[]string{"scope_type"},
	)

	// AuditLogQueryLookbackDuration tracks how far back in time users are querying
	AuditLogQueryLookbackDuration = metrics.NewHistogram(
		&metrics.HistogramOpts{
			Namespace:      namespace,
			Name:           "auditlog_query_lookback_duration_seconds",
			Help:           "Time between query start time and current time (how far back users query)",
			StabilityLevel: metrics.ALPHA,
			// Buckets from 1 minute to 90 days
			// 1min, 5min, 15min, 1h, 6h, 1d, 3d, 7d, 14d, 30d, 60d, 90d
			Buckets: []float64{60, 300, 900, 3600, 21600, 86400, 259200, 604800, 1209600, 2592000, 5184000, 7776000},
		},
	)

	// AuditLogQueryTimeRange tracks the duration of the time range being queried
	AuditLogQueryTimeRange = metrics.NewHistogram(
		&metrics.HistogramOpts{
			Namespace:      namespace,
			Name:           "auditlog_query_time_range_seconds",
			Help:           "Time range duration between startTime and endTime in queries",
			StabilityLevel: metrics.ALPHA,
			// Buckets from 1 minute to 30 days
			// 1min, 5min, 15min, 1h, 6h, 1d, 3d, 7d, 14d, 30d
			Buckets: []float64{60, 300, 900, 3600, 21600, 86400, 259200, 604800, 1209600, 2592000},
		},
	)

	// EventsPublishedTotal tracks the total number of Kubernetes events published to NATS
	EventsPublishedTotal = metrics.NewCounterVec(
		&metrics.CounterOpts{
			Namespace:      namespace,
			Name:           "events_published_total",
			Help:           "Total number of Kubernetes events published to NATS",
			StabilityLevel: metrics.ALPHA,
		},
		[]string{"namespace", "reason"},
	)

	// EventsPublishErrorsTotal tracks errors publishing events to NATS
	EventsPublishErrorsTotal = metrics.NewCounter(
		&metrics.CounterOpts{
			Namespace:      namespace,
			Name:           "events_publish_errors_total",
			Help:           "Total number of errors publishing events to NATS",
			StabilityLevel: metrics.ALPHA,
		},
	)

	// EventsNATSConnectionStatus tracks NATS connection status for the events publisher
	EventsNATSConnectionStatus = metrics.NewGauge(
		&metrics.GaugeOpts{
			Namespace:      namespace,
			Name:           "events_nats_connection_status",
			Help:           "NATS connection status for events publisher (1 = connected, 0 = disconnected)",
			StabilityLevel: metrics.ALPHA,
		},
	)

	// EventsPublishLatencySeconds tracks latency of NATS publish operations for events
	EventsPublishLatencySeconds = metrics.NewHistogram(
		&metrics.HistogramOpts{
			Namespace:      namespace,
			Name:           "events_publish_latency_seconds",
			Help:           "Latency of NATS publish operations for events",
			StabilityLevel: metrics.ALPHA,
			Buckets:        metrics.DefBuckets,
		},
	)
)

// init registers all custom metrics with the legacy registry
// This ensures they're included in the /metrics endpoint
func init() {
	legacyregistry.MustRegister(
		ClickHouseQueryDuration,
		ClickHouseQueryTotal,
		ClickHouseQueryErrors,
		AuditLogQueryResults,
		QueryShortPages,
		SearchesInFlight,
		SearchesRejectedTotal,
		CELFilterParseDuration,
		CELFilterErrors,
		AuditLogQueriesByScope,
		AuditLogQueryLookbackDuration,
		AuditLogQueryTimeRange,
		EventsPublishedTotal,
		EventsPublishErrorsTotal,
		EventsNATSConnectionStatus,
		EventsPublishLatencySeconds,
	)
}
