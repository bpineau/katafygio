package output

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	registry = promauto.With(metrics.Registry)

	encodes = registry.NewCounter(prometheus.CounterOpts{
		Name: "katafygio_yaml_encodes_total",
		Help: "Manifest serialization attempts.",
	})
	fileWrites = registry.NewCounter(prometheus.CounterOpts{
		Name: "katafygio_file_writes_total",
		Help: "Atomic replacements of files in the archive.",
	})
	saveDuration = registry.NewHistogramVec(prometheus.HistogramOpts{
		Name: "katafygio_storage_operation_seconds",
		Help: "Storage latency, including time waiting for the writer.",
	}, []string{"operation"})
	lastCommit = registry.NewGauge(prometheus.GaugeOpts{
		Name: "katafygio_last_commit_timestamp_seconds",
		Help: "Unix time of the last successful local commit.",
	})
	lastPush = registry.NewGauge(prometheus.GaugeOpts{
		Name: "katafygio_last_push_timestamp_seconds",
		Help: "Unix time of the last successful push.",
	})
	publishErrors = registry.NewCounterVec(prometheus.CounterOpts{
		Name: "katafygio_git_errors_total",
		Help: "Failed continuous Git publication attempts.",
	}, []string{"operation"})
)

func observeSave(operation string, start time.Time) {
	saveDuration.WithLabelValues(operation).Observe(time.Since(start).Seconds())
}
