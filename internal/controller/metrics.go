package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	registry = promauto.With(metrics.Registry)

	activeWatches = registry.NewGauge(prometheus.GaugeOpts{
		Name: "katafygio_active_watches",
		Help: "Number of synchronized resource informers.",
	})
	lastSync = registry.NewGauge(prometheus.GaugeOpts{
		Name: "katafygio_last_sync_timestamp_seconds",
		Help: "Unix time of the last successful discovery and informer synchronization.",
	})
	watchErrors = registry.NewCounterVec(prometheus.CounterOpts{
		Name: "katafygio_watch_sync_errors_total",
		Help: "Number of failed informer registrations by resource.",
	}, []string{"resource"})
)
