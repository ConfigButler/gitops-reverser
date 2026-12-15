// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// Metrics counts the runs of a process. No object and no message of a run becomes a label, so its series
// grow with the FolderAppliers alone.
type Metrics struct {
	runs     *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

// runBuckets go from an apply that changes a few objects to one at the longest spec.timeout.
func runBuckets() []float64 {
	return []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 900, 3600}
}

// NewMetrics registers the metrics with reg.
func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	labels := []string{"applier_namespace", "applier_name", "mode", "phase", "cause"}
	m := &Metrics{
		runs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "folder_apply_runs_total",
			Help: "Runs that ended, by FolderApplier, mode, phase and the cause of one that did not succeed.",
		}, labels),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "folder_apply_run_duration_seconds",
			Help:    "How long a run took, from its start to its end, by FolderApplier, mode, phase and cause.",
			Buckets: runBuckets(),
		}, labels),
	}
	for _, c := range []prometheus.Collector{m.runs, m.duration} {
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// of counts the runs of one FolderApplier; nil when m is.
func (m *Metrics) of(key types.NamespacedName) *applierMetrics {
	if m == nil {
		return nil
	}
	return &applierMetrics{metrics: m, key: key}
}

// forget drops the series of a FolderApplier that is gone.
func (m *Metrics) forget(key types.NamespacedName) {
	if m == nil {
		return
	}
	labels := prometheus.Labels{"applier_namespace": key.Namespace, "applier_name": key.Name}
	m.runs.DeletePartialMatch(labels)
	m.duration.DeletePartialMatch(labels)
}

// applierMetrics counts the runs of one FolderApplier. Nil counts nothing.
type applierMetrics struct {
	metrics *Metrics
	key     types.NamespacedName
}

func (a *applierMetrics) ended(mode protocol.Mode, end protocol.Event, took time.Duration) {
	if a == nil {
		return
	}
	labels := []string{a.key.Namespace, a.key.Name, string(mode), string(end.Phase), string(end.Cause)}
	a.metrics.runs.WithLabelValues(labels...).Inc()
	a.metrics.duration.WithLabelValues(labels...).Observe(took.Seconds())
}

// interrupted counts a run the process before this one did not end. How long it took is not known.
func (a *applierMetrics) interrupted(op protocol.Operation) {
	if a == nil {
		return
	}
	a.metrics.runs.WithLabelValues(a.key.Namespace, a.key.Name, string(op.Mode), string(op.Phase),
		string(op.Cause)).Inc()
}
