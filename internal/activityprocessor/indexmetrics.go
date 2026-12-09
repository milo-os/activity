package activityprocessor

import (
	"github.com/prometheus/client_golang/prometheus"
)

// indexMetrics are the readiness metrics of the iam User index.
type indexMetrics struct {
	userSynced, userHealthy, userLastSync prometheus.Gauge
}

func newIndexMetrics(namespace string) *indexMetrics {
	return &indexMetrics{
		userSynced: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "user_index_synced",
			Help:      "1 once the iam User index has completed its initial sync and activities are enriched with actor display names, 0 before that",
		}),
		userHealthy: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "user_index_healthy",
			Help:      "1 when the iam User index's last list succeeded and no list/watch error has occurred since, 0 otherwise. While 0 after a sync, the last-known index keeps being served",
		}),
		userLastSync: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "user_index_last_sync_timestamp_seconds",
			Help:      "Unix time of the iam User index's last successful list",
		}),
	}
}

func (m *indexMetrics) userGauges() indexGauges {
	return indexGauges{synced: m.userSynced, healthy: m.userHealthy, lastSync: m.userLastSync}
}

func (m *indexMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.userSynced, m.userHealthy, m.userLastSync}
}

// activeIndexMetrics are the index metrics every index reports to.
var activeIndexMetrics = newIndexMetrics("activity_processor")

func currentIndexMetrics() *indexMetrics {
	return activeIndexMetrics
}
