// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// Metrics counts the runs of a process, and what they did. No object and no message of a run becomes a label, so its
// series grow with the FolderAppliers alone.
type Metrics struct {
	runs     *prometheus.CounterVec
	duration *prometheus.HistogramVec
	objects  *prometheus.CounterVec
	// notDeleted counts the objects that left the folder and are still there.
	notDeleted *prometheus.CounterVec
	steps      *prometheus.HistogramVec
}

// action is what a run did with an object.
type action string

const (
	actionCreated action = "created"
	// actionUpdated is one new version or more: a takeover of fields and the write after it are one.
	actionUpdated action = "updated"
	// actionUnchanged is an object that is as the folder has it.
	actionUnchanged action = "unchanged"
	actionDeleted   action = "deleted"
)

// notDeletedReason is why an object that left the folder is still there.
type notDeletedReason string

const (
	// notDeletedEdited is an object somebody edited since the version that Git had. It is counted by the run that
	// succeeds, so once for each push.
	notDeletedEdited notDeletedReason = "edited"
	// notDeletedRefused is a deletion the API server refused. The run fails, and every attempt counts.
	notDeletedRefused notDeletedReason = "refused"
	// notDeletedProtected is a Namespace or a CustomResourceDefinition, or an object whose annotation says so.
	notDeletedProtected notDeletedReason = "protected"
	// notDeletedOtherOwner is an object that is not this FolderApplier's, or not any more.
	notDeletedOtherOwner notDeletedReason = "other_owner"
)

// step is a part of a run. The stages of an apply go through stepRead to stepWait one after the other.
type step string

const (
	stepBuild  step = "build"
	stepRead   step = "read"
	stepDryRun step = "dry_run"
	stepWrite  step = "write"
	stepWait   step = "wait"
	stepPrune  step = "prune"
)

// runBuckets go from an apply that changes a few objects to one at the longest spec.timeout.
func runBuckets() []float64 {
	return []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 900, 3600}
}

// stepBuckets are runBuckets, and below them those of a step that takes milliseconds.
func stepBuckets() []float64 {
	return append([]float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05}, runBuckets()...)
}

// NewMetrics registers the metrics with reg.
func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	labels := []string{"applier_namespace", "applier_name", "phase", "cause"}
	m := &Metrics{
		runs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "folder_apply_runs_total",
			Help: "Runs that ended, by FolderApplier, phase and the cause of one that did not succeed.",
		}, labels),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "folder_apply_run_duration_seconds",
			Help:    "How long a run took, from its start to its end, by FolderApplier, phase and cause.",
			Buckets: runBuckets(),
		}, labels),
		objects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "folder_apply_objects_total",
			Help: "Objects the runs created, updated, found unchanged or deleted, each once per run, by FolderApplier.",
		}, []string{"applier_namespace", "applier_name", "action"}),
		notDeleted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "folder_apply_not_deleted_total",
			Help: "Objects that left the folder and were not deleted, by FolderApplier and reason.",
		}, []string{"applier_namespace", "applier_name", "reason"}),
		// Without the FolderApplier, which would multiply the series: the duration of a run says which folder is slow.
		steps: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "folder_apply_step_duration_seconds",
			Help:    "How long each step of a run took, summed over the stages of the apply, for the steps it reached.",
			Buckets: stepBuckets(),
		}, []string{"step"}),
	}
	for _, c := range []prometheus.Collector{m.runs, m.duration, m.objects, m.notDeleted, m.steps} {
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
	m.objects.DeletePartialMatch(labels)
	m.notDeleted.DeletePartialMatch(labels)
}

// applierMetrics counts the runs of one FolderApplier. Nil counts nothing.
type applierMetrics struct {
	metrics *Metrics
	key     types.NamespacedName
}

// ended counts a run that ended, with how long it and each step it reached took.
func (a *applierMetrics) ended(op protocol.Operation, took time.Duration, steps map[step]time.Duration) {
	if a == nil {
		return
	}
	labels := []string{a.key.Namespace, a.key.Name, string(op.Phase), string(op.Cause)}
	a.metrics.runs.WithLabelValues(labels...).Inc()
	a.metrics.duration.WithLabelValues(labels...).Observe(took.Seconds())
	for s, took := range steps {
		a.metrics.steps.WithLabelValues(string(s)).Observe(took.Seconds())
	}
}

// object counts what a run did with one object.
func (a *applierMetrics) object(did action) {
	if a == nil {
		return
	}
	a.metrics.objects.WithLabelValues(a.key.Namespace, a.key.Name, string(did)).Inc()
}

// left counts an object that left the folder and is still there.
func (a *applierMetrics) left(reason notDeletedReason) {
	if a == nil {
		return
	}
	a.metrics.notDeleted.WithLabelValues(a.key.Namespace, a.key.Name, string(reason)).Inc()
}

// interrupted counts a run the process before this one did not end. How long it took is not known.
func (a *applierMetrics) interrupted(op protocol.Operation) {
	if a == nil {
		return
	}
	a.metrics.runs.WithLabelValues(a.key.Namespace, a.key.Name, string(op.Phase), string(op.Cause)).Inc()
}
