package praxis

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Operator-facing metrics (#124). Conditions are the user's signal
// (per-resource state); these are the operator's (what the control
// plane is doing in aggregate): reconcile outcomes — including the
// terminal-in-status failures that return no error and that
// controller-runtime's built-in counter records as success — the
// unresolved-reference poll level, failed attempts and affected proxies, and
// the optimistic-lock contention on shared policy status.
//
// Everything is registered on controller-runtime's metrics Registry,
// so the custom series are served on the manager's endpoint alongside
// the built-ins (controller_runtime_reconcile_total and friends, the
// workqueue family).
//
// Cardinality: every label value is a constant declared in this file.
// Names, namespaces, and spec content never appear in a label —
// per-object detail is what conditions and logs are for — so the
// number of series is fixed at compile time.

// reconcileOutcome classifies how a reconcile ended. The vocabulary is
// closed: succeeded and error need no explanation; not_found is the
// no-op reconcile of a deleted object; the rest name the
// terminal-in-status failure each controller reports in conditions
// while returning nil.
type reconcileOutcome string

const (
	outcomeSucceeded             reconcileOutcome = "succeeded"
	outcomeError                 reconcileOutcome = "error"
	outcomeNotFound              reconcileOutcome = "not_found"
	outcomeValidationError       reconcileOutcome = "validation_error"
	outcomeRenderError           reconcileOutcome = "render_error"
	outcomeServiceFamilyConflict reconcileOutcome = "service_family_conflict"
	outcomeUnresolvedRefs        reconcileOutcome = "unresolved_refs"
	outcomeInvalidDocument       reconcileOutcome = "invalid_document"
)

// controller label values: the reconciler the outcome belongs to.
const (
	controllerProxy  = "proxy"
	controllerPolicy = "policy"
)

// publicationStage label values: the child resource whose write
// failed. The type keeps the vocabulary closed at compile time.
type publicationStage string

const (
	stageConfigMap       publicationStage = "configmap"
	stagePolicyDocuments publicationStage = "policydocuments"
	stageDeployment      publicationStage = "deployment"
	stageService         publicationStage = "service"
)

// policyStatusWriter label values: which of the two writers lost the
// optimistic lock. The type keeps the vocabulary closed at compile
// time.
type policyStatusWriter string

const (
	writerPolicy policyStatusWriter = "policy"
	writerProxy  policyStatusWriter = "proxy"
)

// metricsRecorder holds the controller's custom collectors. The
// process default is registered on controller-runtime's Registry;
// tests build private instances on their own registries so assertions
// are exact despite the package's parallel tests.
type metricsRecorder struct {
	reconcileOutcomes     *prometheus.CounterVec
	publicationFailures   *prometheus.CounterVec
	policyStatusConflicts *prometheus.CounterVec

	// Remember successes as well as failures. Stored status can lag the
	// last write attempt when a status patch conflicts.
	publicationFailedProxies prometheus.Gauge
	publications             map[types.NamespacedName]publicationState

	// unresolvedRefs reports the size of unresolvedRefKeys: proxies
	// whose last reconcile ended in the unresolved-reference requeue.
	// The map is process state, so the gauge starts empty and is
	// repopulated by the startup informer wave re-reconciling every
	// proxy; a single leader-elected replica makes one process the
	// only writer.
	unresolvedRefs    prometheus.Gauge
	unresolvedRefKeys map[types.NamespacedName]struct{}
	mu                sync.Mutex
}

// newMetricsRecorder builds the collectors and registers them on the
// given registerer.
func newMetricsRecorder(registerer prometheus.Registerer) *metricsRecorder {
	rec := &metricsRecorder{
		reconcileOutcomes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_controller_reconcile_outcomes_total",
			Help: "Reconciles per controller by outcome. Unlike controller_runtime_reconcile_total, " +
				"this counts terminal-in-status failures that return no error (validation errors, " +
				"config render errors, service family conflicts, unresolved references, invalid documents).",
		}, []string{"controller", "outcome"}),
		publicationFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_controller_publication_failures_total",
			Help: "Failed writes of a proxy's child resources, by stage. The reconcile returns an " +
				"error and the workqueue retries.",
		}, []string{"stage"}),
		publicationFailedProxies: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gateway_controller_publication_failed_proxies",
			Help: "Proxies whose last observed publication attempt failed. Rebuilt as proxies reconcile after startup.",
		}),
		publications: make(map[types.NamespacedName]publicationState),
		policyStatusConflicts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_controller_policy_status_conflicts_total",
			Help: "Optimistic-lock conflicts while patching policy status, by writer. The workqueue " +
				"retries from a fresh read; the counter surfaces two-writer contention that is " +
				"otherwise silent.",
		}, []string{"writer"}),
		unresolvedRefs: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gateway_controller_unresolved_reference_proxies",
			Help: "Proxies whose references are unresolved, each requeued to poll every 30s. " +
				"Process state: empty until the first reconcile after a restart.",
		}),
		unresolvedRefKeys: make(map[types.NamespacedName]struct{}),
	}
	registerer.MustRegister(rec.reconcileOutcomes, rec.publicationFailures, rec.publicationFailedProxies,
		rec.policyStatusConflicts, rec.unresolvedRefs)
	return rec
}

// defaultMetrics is the process recorder, registered on
// controller-runtime's metrics Registry so the custom series appear
// alongside the built-ins on the manager's endpoint. Reconcilers
// constructed without a recorder use it.
var defaultMetrics = newMetricsRecorder(metrics.Registry)

// recordProxyReconcile classifies a completed proxy reconcile: an
// error return outranks the stated outcome. The unresolved-reference
// gauge follows the classification — only a reconcile that ended in
// the unresolved requeue keeps its proxy in the poll; resolution,
// deletion, and error all remove it, so the gauge cannot leak
// upward.
func (m *metricsRecorder) recordProxyReconcile(key types.NamespacedName, outcome reconcileOutcome, err error) {
	if err != nil {
		outcome = outcomeError
	}
	m.reconcileOutcomes.WithLabelValues(controllerProxy, string(outcome)).Inc()

	m.mu.Lock()
	defer m.mu.Unlock()
	if outcome == outcomeUnresolvedRefs {
		m.unresolvedRefKeys[key] = struct{}{}
	} else {
		delete(m.unresolvedRefKeys, key)
	}
	m.unresolvedRefs.Set(float64(len(m.unresolvedRefKeys)))
	if outcome == outcomeNotFound {
		if m.publications[key].failed {
			m.publicationFailedProxies.Dec()
		}
		delete(m.publications, key)
	}
}

// recordPolicyReconcile classifies a completed policy reconcile the
// same way; the policy controller keeps no gauge.
func (m *metricsRecorder) recordPolicyReconcile(outcome reconcileOutcome, err error) {
	if err != nil {
		outcome = outcomeError
	}
	m.reconcileOutcomes.WithLabelValues(controllerPolicy, string(outcome)).Inc()
}

type publicationOutcome int

const (
	publicationNotAttempted publicationOutcome = iota
	publicationStoredFailure
	publicationWriteFailed
	publicationSucceeded
)

type publicationState struct {
	uid    types.UID
	failed bool
}

// Only seed from persisted status on the first observation of a Proxy.
// A replacement can reuse its name without an intervening NotFound.
func (m *metricsRecorder) observePublication(key types.NamespacedName, uid types.UID, outcome publicationOutcome) {
	m.mu.Lock()
	defer m.mu.Unlock()
	previous, seen := m.publications[key]
	if seen && previous.uid == uid && (outcome == publicationNotAttempted || outcome == publicationStoredFailure) {
		return
	}
	failed := outcome == publicationWriteFailed || outcome == publicationStoredFailure
	m.publications[key] = publicationState{uid: uid, failed: failed}
	if failed && !previous.failed {
		m.publicationFailedProxies.Inc()
	} else if !failed && previous.failed {
		m.publicationFailedProxies.Dec()
	}
}

// recordPublicationFailure counts a failed child-resource write.
func (m *metricsRecorder) recordPublicationFailure(stage publicationStage) {
	m.publicationFailures.WithLabelValues(string(stage)).Inc()
}

// recordPolicyStatusConflict counts the optimistic-lock conflicts in
// err; other errors and successes are not conflicts and leave the
// counter alone.
func (m *metricsRecorder) recordPolicyStatusConflict(writer policyStatusWriter, err error) {
	if apierrors.IsConflict(err) {
		m.policyStatusConflicts.WithLabelValues(string(writer)).Inc()
	}
}
