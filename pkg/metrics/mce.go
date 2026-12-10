// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

// Package metrics registers and populates the Prometheus metrics that expose
// MultiClusterEngine health. The metrics are served on the operator's existing
// metrics endpoint through the controller-runtime registry, so they are
// scrapeable by the OpenShift built-in monitoring stack without requiring ACM
// Observability.
package metrics

import (
	"maps"
	"sync"
	"time"

	backplanev1 "github.com/stolostron/backplane-operator/api/v1"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	// PhaseMetricName is the name of the MultiClusterEngine phase gauge.
	PhaseMetricName = "mce_phase"

	// ComponentConditionMetricName is the name of the per-component health gauge.
	ComponentConditionMetricName = "mce_component_conditions"

	// ReadyMetricName is the name of the overall-ready gauge.
	ReadyMetricName = "mce_ready"

	// ConditionMetricName is the name of the per-condition gauge.
	ConditionMetricName = "mce_condition"

	// ComponentLastTransitionTSMetricName is the name of the per-component
	// last-transition timestamp gauge.
	ComponentLastTransitionTSMetricName = "mce_component_last_transition_timestamp_seconds"

	// ConditionLastTransitionTSMetricName is the name of the per-condition
	// last-transition timestamp gauge.
	ConditionLastTransitionTSMetricName = "mce_condition_last_transition_timestamp_seconds"

	// LastReconcileTSMetricName is the name of the last-successful-reconcile
	// timestamp gauge.
	LastReconcileTSMetricName = "mce_last_reconcile_timestamp_seconds"
)

// allMCEPhases lists every phase a MultiClusterEngine can report. Publishing a
// series for each phase (0 for inactive phases) lets consumers alert on a
// specific phase without first testing for series presence.
var allMCEPhases = []backplanev1.PhaseType{
	backplanev1.MultiClusterEnginePhaseProgressing,
	backplanev1.MultiClusterEnginePhasePaused,
	backplanev1.MultiClusterEnginePhaseAvailable,
	backplanev1.MultiClusterEnginePhaseUninstalling,
	backplanev1.MultiClusterEnginePhaseError,
	backplanev1.MultiClusterEnginePhaseUnimplemented,
	backplanev1.MultiClusterEnginePhaseUpdating,
}

// mcePhase is the mce_phase gauge. Each MultiClusterEngine has one series per
// entry in allMCEPhases, identified by the name and phase labels; exactly one of
// those series is 1 (the current phase) and the rest are 0.
var mcePhase = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: PhaseMetricName,
		Help: "Current phase of the MultiClusterEngine. The active phase reports 1; all other phases report 0.",
	},
	[]string{"name", "phase"},
)

// allMCEConditionTypes lists every condition type a MultiClusterEngine can
// report. Publishing a series for each type lets consumers alert on a specific
// condition without first testing for series presence.
var allMCEConditionTypes = []backplanev1.MultiClusterEngineConditionType{
	backplanev1.MultiClusterEngineAvailable,
	backplanev1.MultiClusterEngineProgressing,
	backplanev1.MultiClusterEngineComponentFailure,
	backplanev1.MultiClusterEngineFailure,
	backplanev1.MultiClusterEngineComponentsExternallyManaged,
}

// mceComponentConditions is the mce_component_conditions gauge. Each component
// in the MultiClusterEngine status contributes one series, labelled with the raw
// Kubernetes kind so it can be joined against kube-state-metrics.
var mceComponentConditions = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: ComponentConditionMetricName,
		Help: "Condition of each MultiClusterEngine component. 1 = the condition status is True, 0 = False or Unknown.",
	},
	[]string{"name", "component", "kind", "condition"},
)

// componentConditionSeries identifies a single mce_component_conditions series
// for an MCE. Tracking the label set lets a series be deleted when its component is
// disabled, paused, or removed.
type componentConditionSeries struct {
	component string
	kind      string
	condition string
}

// mceReady is the mce_ready gauge. 1 when Phase == Available AND
// Available condition == True; 0 otherwise.
var mceReady = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: ReadyMetricName,
		Help: "Whether the MultiClusterEngine is fully ready. 1 = Phase is Available and Available condition is True.",
	},
	[]string{"name"},
)

// mceCondition is the mce_condition gauge. Each condition type in the
// MultiClusterEngine status contributes one series. 1 = True, 0 = False/Unknown.
var mceCondition = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: ConditionMetricName,
		Help: "Condition of the MultiClusterEngine. 1 = condition status is True, 0 = False or Unknown.",
	},
	[]string{"name", "condition"},
)

// mceComponentLastTransitionTS is the mce_component_last_transition_timestamp_seconds
// gauge. Each component contributes one series with the Unix-seconds timestamp of
// its last status transition.
var mceComponentLastTransitionTS = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: ComponentLastTransitionTSMetricName,
		Help: "Timestamp of the last status transition for each MCE component, in Unix seconds.",
	},
	[]string{"name", "component", "kind"},
)

// componentTSSeries identifies a single mce_component_last_transition_timestamp_seconds
// series for stale-series cleanup.
type componentTSSeries struct {
	component string
	kind      string
}

// mceConditionLastTransitionTS is the mce_condition_last_transition_timestamp_seconds
// gauge. Each condition type contributes one series with the Unix-seconds timestamp
// of its last status transition.
var mceConditionLastTransitionTS = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: ConditionLastTransitionTSMetricName,
		Help: "Timestamp of the last status transition for each MCE condition type, in Unix seconds.",
	},
	[]string{"name", "condition"},
)

// mceLastReconcileTS is the mce_last_reconcile_timestamp_seconds gauge. One series
// per MCE, set to the Unix-seconds wall-clock time of the last successful reconcile
// that reached the status-sync path.
var mceLastReconcileTS = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: LastReconcileTSMetricName,
		Help: "Timestamp of the last successful reconcile reaching the MCE status sync, in Unix seconds.",
	},
	[]string{"name"},
)

// mceMetricsMu serializes updates to every MultiClusterEngine metric family and to the
// tracking maps below, so a published series always matches the tracked state.
var mceMetricsMu sync.Mutex

// unknownPhases tracks the last unknown phase published for each MCE (by name),
// so it can be removed on the next phase change.
var unknownPhases = map[string]string{}

// publishedPhases tracks the last phase published for each MCE (by name) so
// SetMCEPhase can report whether the gauge actually changed.
var publishedPhases = map[string]string{}

// publishedComponentConditions tracks the condition series published for each MCE
// so series belonging to components that are no longer reported can be removed.
var publishedComponentConditions = map[string]map[componentConditionSeries]float64{}

// publishedReady tracks the last published ready value for each MCE (by name).
var publishedReady = map[string]float64{}

// publishedConditions tracks the last published condition values for each MCE
// (by name) so stale series can be removed.
var publishedConditions = map[string]map[string]float64{}

// publishedComponentTimestamps tracks the last published component-timestamp
// series for each MCE so series for removed components can be deleted.
var publishedComponentTimestamps = map[string]map[componentTSSeries]float64{}

// publishedConditionTimestamps tracks the last published condition-timestamp
// series for each MCE so series for removed condition types can be deleted.
var publishedConditionTimestamps = map[string]map[string]float64{}

// publishedReconcileTimestamps tracks the last published reconcile timestamp
// for each MCE (by name).
var publishedReconcileTimestamps = map[string]float64{}

func init() {
	ctrlmetrics.Registry.MustRegister(mcePhase)
	ctrlmetrics.Registry.MustRegister(mceComponentConditions)
	ctrlmetrics.Registry.MustRegister(mceReady)
	ctrlmetrics.Registry.MustRegister(mceCondition)
	ctrlmetrics.Registry.MustRegister(mceComponentLastTransitionTS)
	ctrlmetrics.Registry.MustRegister(mceConditionLastTransitionTS)
	ctrlmetrics.Registry.MustRegister(mceLastReconcileTS)
}

// SetMCEPhase publishes the phase of the given MultiClusterEngine, reporting 1 for
// the active phase and 0 for every other known phase. It reports whether the
// active phase changed, so callers can log transitions instead of every update.
func SetMCEPhase(name string, phase backplanev1.PhaseType) bool {
	mceMetricsMu.Lock()
	defer mceMetricsMu.Unlock()

	changed := publishedPhases[name] != string(phase)
	publishedPhases[name] = string(phase)

	known := false
	for _, candidate := range allMCEPhases {
		if candidate == phase {
			known = true
		}
		mcePhase.WithLabelValues(name, string(candidate)).Set(boolToFloat(candidate == phase))
	}

	if known {
		// Drop any previously reported unknown phase so it cannot stay active
		// alongside the known phase.
		if previous, ok := unknownPhases[name]; ok {
			mcePhase.DeleteLabelValues(name, previous)
			delete(unknownPhases, name)
		}
		return changed
	}

	// A phase added to the API but not to allMCEPhases would otherwise leave every
	// series at 0. Report it as active instead of losing the signal, replacing any
	// different unknown phase previously reported for this MCE.
	if previous, ok := unknownPhases[name]; ok && previous != string(phase) {
		mcePhase.DeleteLabelValues(name, previous)
	}
	unknownPhases[name] = string(phase)
	mcePhase.WithLabelValues(name, string(phase)).Set(1)
	return changed
}

// SetMCEComponentMetrics publishes the health of every component reported in the
// MultiClusterEngine status. Components is a slice of ComponentCondition, each
// carrying its own Name, Kind, Type (condition type), and Status.
//
// Health series for components that are no longer reported are removed, so a
// disabled, paused, or removed component leaves no stale series behind. It reports
// whether any published series changed, so callers can log transitions instead of
// every update.
func SetMCEComponentMetrics(name string, components []backplanev1.ComponentCondition) bool {
	mceMetricsMu.Lock()
	defer mceMetricsMu.Unlock()

	desiredConditions := make(map[componentConditionSeries]float64, len(components))
	for _, component := range components {
		series := componentConditionSeries{
			component: component.Name,
			kind:      component.Kind,
			condition: component.Type,
		}
		// Guard against an empty condition label.
		if series.condition == "" {
			series.condition = "Available"
		}
		desiredConditions[series] = conditionStatusValue(component.Status)
	}

	changed := false
	previousConditions := publishedComponentConditions[name]
	for series := range previousConditions {
		if _, ok := desiredConditions[series]; !ok {
			mceComponentConditions.DeleteLabelValues(name, series.component, series.kind, series.condition)
		}
	}
	for series, value := range desiredConditions {
		mceComponentConditions.WithLabelValues(name, series.component, series.kind, series.condition).Set(value)
	}
	if !maps.Equal(previousConditions, desiredConditions) {
		changed = true
	}
	if len(desiredConditions) == 0 {
		delete(publishedComponentConditions, name)
	} else {
		publishedComponentConditions[name] = desiredConditions
	}

	return changed
}

// SetMCEReadyAndConditions publishes the overall-ready gauge and per-condition
// gauges for the given MultiClusterEngine.
//
// Ready is 1 when Phase == Available AND the Available condition is True; 0
// otherwise. Each condition type gets its own series: 1 = True, 0 = False/Unknown.
//
// It reports whether any published series changed, so callers can log transitions.
func SetMCEReadyAndConditions(name string, phase backplanev1.PhaseType, conditions []backplanev1.MultiClusterEngineCondition) bool {
	mceMetricsMu.Lock()
	defer mceMetricsMu.Unlock()

	changed := false

	// --- ready gauge ---
	// MCE is ready when Phase == Available AND the Available condition is True.
	availableCondTrue := false
	for _, c := range conditions {
		if c.Type == backplanev1.MultiClusterEngineAvailable && c.Status == metav1.ConditionTrue {
			availableCondTrue = true
			break
		}
	}
	readyVal := boolToFloat(phase == backplanev1.MultiClusterEnginePhaseAvailable && availableCondTrue)

	prevReady, prevReadyExists := publishedReady[name]
	if !prevReadyExists || prevReady != readyVal {
		changed = true
	}
	mceReady.WithLabelValues(name).Set(readyVal)
	publishedReady[name] = readyVal

	// --- per-condition gauges ---
	// Build the desired condition map from the status conditions.
	desiredConds := make(map[string]float64, len(allMCEConditionTypes))

	// Initialize all known condition types to 0.
	for _, ct := range allMCEConditionTypes {
		desiredConds[string(ct)] = 0
	}

	// Set values from actual conditions.
	for _, c := range conditions {
		desiredConds[string(c.Type)] = conditionStatusValue(c.Status)
	}

	// Clean up stale condition series.
	previousConds := publishedConditions[name]
	for condType := range previousConds {
		if _, ok := desiredConds[condType]; !ok {
			mceCondition.DeleteLabelValues(name, condType)
		}
	}

	// Publish desired conditions.
	for condType, value := range desiredConds {
		mceCondition.WithLabelValues(name, condType).Set(value)
	}

	if !maps.Equal(previousConds, desiredConds) {
		changed = true
	}
	if len(desiredConds) == 0 {
		delete(publishedConditions, name)
	} else {
		publishedConditions[name] = desiredConds
	}

	return changed
}

// SetMCEComponentTimestamps publishes the last-transition timestamp for every
// component reported in the MultiClusterEngine status. Components whose
// LastTransitionTime is zero are skipped. Series for components that are no
// longer reported are removed. It reports whether any published value changed.
func SetMCEComponentTimestamps(name string, components []backplanev1.ComponentCondition) bool {
	mceMetricsMu.Lock()
	defer mceMetricsMu.Unlock()

	desired := make(map[componentTSSeries]float64, len(components))
	for _, c := range components {
		if c.LastTransitionTime.IsZero() {
			continue
		}
		series := componentTSSeries{
			component: c.Name,
			kind:      c.Kind,
		}
		desired[series] = float64(c.LastTransitionTime.Unix())
	}

	changed := false
	previous := publishedComponentTimestamps[name]
	for series := range previous {
		if _, ok := desired[series]; !ok {
			mceComponentLastTransitionTS.DeleteLabelValues(name, series.component, series.kind)
		}
	}
	for series, value := range desired {
		mceComponentLastTransitionTS.WithLabelValues(name, series.component, series.kind).Set(value)
	}
	if !maps.Equal(previous, desired) {
		changed = true
	}
	if len(desired) == 0 {
		delete(publishedComponentTimestamps, name)
	} else {
		publishedComponentTimestamps[name] = desired
	}
	return changed
}

// SetMCEConditionTimestamps publishes the last-transition timestamp for every
// condition type in the MultiClusterEngine status. Conditions whose
// LastTransitionTime is zero are skipped. Series for condition types that are
// no longer reported are removed. It reports whether any published value changed.
func SetMCEConditionTimestamps(name string, conditions []backplanev1.MultiClusterEngineCondition) bool {
	mceMetricsMu.Lock()
	defer mceMetricsMu.Unlock()

	desired := make(map[string]float64, len(conditions))
	for _, c := range conditions {
		if c.LastTransitionTime.IsZero() {
			continue
		}
		desired[string(c.Type)] = float64(c.LastTransitionTime.Unix())
	}

	changed := false
	previous := publishedConditionTimestamps[name]
	for condType := range previous {
		if _, ok := desired[condType]; !ok {
			mceConditionLastTransitionTS.DeleteLabelValues(name, condType)
		}
	}
	for condType, value := range desired {
		mceConditionLastTransitionTS.WithLabelValues(name, condType).Set(value)
	}
	if !maps.Equal(previous, desired) {
		changed = true
	}
	if len(desired) == 0 {
		delete(publishedConditionTimestamps, name)
	} else {
		publishedConditionTimestamps[name] = desired
	}
	return changed
}

// SetMCEReconcileTimestamp publishes the current wall-clock time as the
// last-successful-reconcile timestamp for the given MCE. It always reports
// changed=true because the timestamp advances on every call.
func SetMCEReconcileTimestamp(name string) bool {
	mceMetricsMu.Lock()
	defer mceMetricsMu.Unlock()

	ts := float64(time.Now().Unix())
	mceLastReconcileTS.WithLabelValues(name).Set(ts)

	prev, existed := publishedReconcileTimestamps[name]
	publishedReconcileTimestamps[name] = ts
	return !existed || prev != ts
}

// DeleteMCEMetrics removes every metric series belonging to the given
// MultiClusterEngine so that a deleted MCE does not leave stale series behind.
// All MultiClusterEngine-scoped metrics must be cleaned up here so callers only
// need a single entry point. It reports whether any series were removed, so
// callers can log cleanup once instead of on every teardown reconcile.
func DeleteMCEMetrics(name string) bool {
	mceMetricsMu.Lock()
	defer mceMetricsMu.Unlock()

	_, phaseExisted := publishedPhases[name]
	_, conditionsExisted := publishedComponentConditions[name]
	_, readyExisted := publishedReady[name]
	_, condsExisted := publishedConditions[name]
	_, compTSExisted := publishedComponentTimestamps[name]
	_, condTSExisted := publishedConditionTimestamps[name]
	_, reconcileTSExisted := publishedReconcileTimestamps[name]
	existed := phaseExisted || conditionsExisted || readyExisted || condsExisted ||
		compTSExisted || condTSExisted || reconcileTSExisted

	delete(unknownPhases, name)
	delete(publishedPhases, name)
	delete(publishedComponentConditions, name)
	delete(publishedReady, name)
	delete(publishedConditions, name)
	delete(publishedComponentTimestamps, name)
	delete(publishedConditionTimestamps, name)
	delete(publishedReconcileTimestamps, name)

	partialLabels := prometheus.Labels{
		"name": name,
	}
	mcePhase.DeletePartialMatch(partialLabels)
	mceComponentConditions.DeletePartialMatch(partialLabels)
	mceReady.DeletePartialMatch(partialLabels)
	mceCondition.DeletePartialMatch(partialLabels)
	mceComponentLastTransitionTS.DeletePartialMatch(partialLabels)
	mceConditionLastTransitionTS.DeletePartialMatch(partialLabels)
	mceLastReconcileTS.DeletePartialMatch(partialLabels)
	return existed
}

// conditionStatusValue maps a condition status to the gauge value. Only True
// reports healthy; False and Unknown both report 0.
func conditionStatusValue(status metav1.ConditionStatus) float64 {
	return boolToFloat(status == metav1.ConditionTrue)
}

func boolToFloat(value bool) float64 {
	if value {
		return 1
	}
	return 0
}
