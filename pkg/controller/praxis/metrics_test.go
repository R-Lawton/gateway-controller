package praxis

// Operator-facing metrics (#124).
//
// The recorder is the operator's signal: reconcile outcomes (including
// the terminal-in-status failures that controller-runtime's built-ins
// count as success), the unresolved-reference poll level, publication
// failures by stage, and policy-status optimistic-lock conflicts by
// writer. These tests pin the recorder's classification semantics and
// prove each reconciler increments the metrics on the paths that claim
// them.
//
// Every test builds its recorder on a private registry: the process
// default is shared and tests in this package run in parallel, so a
// private recorder keeps the assertions exact.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// newTestMetrics builds a recorder on a private registry.
func newTestMetrics() *metricsRecorder {
	return newMetricsRecorder(prometheus.NewRegistry())
}

func metricsOutcomeCount(t *testing.T, rec *metricsRecorder, controllerName string, outcome reconcileOutcome) float64 {
	t.Helper()
	return testutil.ToFloat64(rec.reconcileOutcomes.WithLabelValues(controllerName, string(outcome)))
}

func metricsUnresolvedGauge(t *testing.T, rec *metricsRecorder) float64 {
	t.Helper()
	return testutil.ToFloat64(rec.unresolvedRefs)
}

func metricsPublicationFailures(t *testing.T, rec *metricsRecorder, stage publicationStage) float64 {
	t.Helper()
	return testutil.ToFloat64(rec.publicationFailures.WithLabelValues(string(stage)))
}

func metricsPolicyConflicts(t *testing.T, rec *metricsRecorder, writer policyStatusWriter) float64 {
	t.Helper()
	return testutil.ToFloat64(rec.policyStatusConflicts.WithLabelValues(string(writer)))
}

// conflictError builds the error the apiserver (and the fake client)
// return when an optimistic-lock patch races a concurrent write.
func conflictError() error {
	return apierrors.NewConflict(
		schema.GroupResource{Group: "praxis.io", Resource: "policies"}, "policy-a",
		errors.New("the object has been modified; please apply your changes to the latest version"))
}

// TestMetricsRecorderClassifiesReconcileOutcomes pins the outcome
// classification: a returned error outranks the stated outcome, and
// each controller's outcomes are counted separately.
func TestMetricsRecorderClassifiesReconcileOutcomes(t *testing.T) {
	t.Parallel()
	rec := newTestMetrics()
	key := types.NamespacedName{Namespace: "default", Name: "gw"}

	rec.recordProxyReconcile(key, outcomeValidationError, nil)
	rec.recordProxyReconcile(key, outcomeSucceeded, errors.New("apiserver unreachable"))
	rec.recordPolicyReconcile(outcomeInvalidDocument, nil)
	rec.recordPolicyReconcile(outcomeSucceeded, nil)

	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeValidationError); got != 1 {
		t.Errorf("proxy %s outcomes = %v, want 1", outcomeValidationError, got)
	}
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeError); got != 1 {
		t.Errorf("proxy %s outcomes = %v, want 1: an error return must not count as the stated outcome", outcomeError, got)
	}
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeSucceeded); got != 0 {
		t.Errorf("proxy %s outcomes = %v, want 0: the errored reconcile must not count as succeeded", outcomeSucceeded, got)
	}
	if got := metricsOutcomeCount(t, rec, controllerPolicy, outcomeInvalidDocument); got != 1 {
		t.Errorf("policy %s outcomes = %v, want 1", outcomeInvalidDocument, got)
	}
	if got := metricsOutcomeCount(t, rec, controllerPolicy, outcomeSucceeded); got != 1 {
		t.Errorf("policy %s outcomes = %v, want 1", outcomeSucceeded, got)
	}
}

// TestMetricsRecorderUnresolvedGaugeTracksPollingProxies pins the
// gauge's level semantics: it counts proxies whose last reconcile
// ended in the unresolved-reference requeue, re-adding is idempotent,
// and any other outcome — resolution, deletion, error — removes the
// proxy. A gauge that misses a removal leaks upward forever, which is
// worse than no gauge at all.
func TestMetricsRecorderUnresolvedGaugeTracksPollingProxies(t *testing.T) {
	t.Parallel()
	rec := newTestMetrics()
	first := types.NamespacedName{Namespace: "default", Name: "first"}
	second := types.NamespacedName{Namespace: "default", Name: "second"}

	rec.recordProxyReconcile(first, outcomeUnresolvedRefs, nil)
	if got := metricsUnresolvedGauge(t, rec); got != 1 {
		t.Fatalf("gauge = %v, want 1 after one unresolved proxy", got)
	}
	// The 30s poll re-reconciles the same proxy: still one.
	rec.recordProxyReconcile(first, outcomeUnresolvedRefs, nil)
	if got := metricsUnresolvedGauge(t, rec); got != 1 {
		t.Fatalf("gauge = %v, want 1: re-reconciling an unresolved proxy must not double-count", got)
	}
	rec.recordProxyReconcile(second, outcomeUnresolvedRefs, nil)
	if got := metricsUnresolvedGauge(t, rec); got != 2 {
		t.Fatalf("gauge = %v, want 2 after a second unresolved proxy", got)
	}
	// References resolved: the proxy leaves the poll.
	rec.recordProxyReconcile(first, outcomeSucceeded, nil)
	if got := metricsUnresolvedGauge(t, rec); got != 1 {
		t.Fatalf("gauge = %v, want 1 after one proxy resolved", got)
	}
	// Deleted while unresolved: the NotFound reconcile removes it.
	rec.recordProxyReconcile(second, outcomeNotFound, nil)
	if got := metricsUnresolvedGauge(t, rec); got != 0 {
		t.Fatalf("gauge = %v, want 0 after the unresolved proxy was deleted", got)
	}
	// An error return also leaves the poll: error backoff replaces the
	// 30s requeue until a later reconcile reclassifies the proxy.
	rec.recordProxyReconcile(second, outcomeUnresolvedRefs, nil)
	rec.recordProxyReconcile(second, outcomeUnresolvedRefs, errors.New("transient apiserver error"))
	if got := metricsUnresolvedGauge(t, rec); got != 0 {
		t.Fatalf("gauge = %v, want 0: an errored reconcile is not in the requeue poll", got)
	}
}

func TestMetricsRecorderFailedPublicationGauge(t *testing.T) {
	t.Parallel()
	rec := newTestMetrics()
	first := types.NamespacedName{Namespace: "first", Name: "gw"}
	second := types.NamespacedName{Namespace: "second", Name: "gw"}
	check := func(want float64) {
		t.Helper()
		if got := testutil.ToFloat64(rec.publicationFailedProxies); got != want {
			t.Fatalf("proxies with failed publications = %v, want %v", got, want)
		}
	}
	check(0)
	rec.observePublication(first, "a", publicationWriteFailed)
	rec.observePublication(first, "a", publicationWriteFailed)
	check(1)
	rec.observePublication(second, "b", publicationWriteFailed)
	check(2)
	// A reconcile that stopped before publication cannot establish recovery.
	rec.recordProxyReconcile(first, outcomeUnresolvedRefs, nil)
	rec.observePublication(first, "a", publicationNotAttempted)
	check(2)
	rec.observePublication(first, "a", publicationSucceeded)
	rec.observePublication(first, "a", publicationSucceeded)
	rec.observePublication(first, "a", publicationStoredFailure)
	check(1)
	rec.recordProxyReconcile(second, outcomeNotFound, nil)
	check(0)

	// Deletion and recreation can be observed as a single queue entry.
	rec.observePublication(first, "a", publicationWriteFailed)
	rec.observePublication(first, "replacement", publicationNotAttempted)
	check(0)
}

// TestMetricsRecorderCountsPublicationFailuresByStage pins the stage
// decomposition: a publish failure is counted once for the child
// resource it failed on, from a fixed stage vocabulary.
func TestMetricsRecorderCountsPublicationFailuresByStage(t *testing.T) {
	t.Parallel()
	rec := newTestMetrics()

	rec.recordPublicationFailure(stageConfigMap)
	rec.recordPublicationFailure(stageConfigMap)
	rec.recordPublicationFailure(stageService)

	if got := metricsPublicationFailures(t, rec, stageConfigMap); got != 2 {
		t.Errorf("%s publication failures = %v, want 2", stageConfigMap, got)
	}
	if got := metricsPublicationFailures(t, rec, stageDeployment); got != 0 {
		t.Errorf("%s publication failures = %v, want 0", stageDeployment, got)
	}
	if got := metricsPublicationFailures(t, rec, stageService); got != 1 {
		t.Errorf("%s publication failures = %v, want 1", stageService, got)
	}
}

// TestMetricsRecorderCountsPolicyStatusConflictsByWriter pins the
// conflict classification: only optimistic-lock conflicts are counted,
// attributed to the writer whose patch lost the race.
func TestMetricsRecorderCountsPolicyStatusConflictsByWriter(t *testing.T) {
	t.Parallel()
	rec := newTestMetrics()

	rec.recordPolicyStatusConflict(writerProxy, conflictError())
	rec.recordPolicyStatusConflict(writerPolicy, conflictError())
	rec.recordPolicyStatusConflict(writerPolicy, apierrors.NewBadRequest("not a conflict"))
	rec.recordPolicyStatusConflict(writerPolicy, nil)

	if got := metricsPolicyConflicts(t, rec, writerProxy); got != 1 {
		t.Errorf("proxy conflicts = %v, want 1", got)
	}
	if got := metricsPolicyConflicts(t, rec, writerPolicy); got != 1 {
		t.Errorf("policy conflicts = %v, want 1: only optimistic-lock conflicts are counted", got)
	}
}

// TestReconcileProxyRecordsOutcomeMetrics drives the proxy reconciler
// through every outcome class and asserts the outcome counter and the
// unresolved-reference gauge follow: terminal-in-status failures that
// return nil (validation, render), the unresolved requeue, full
// success, and the NotFound no-op after deletion.
func TestReconcileProxyRecordsOutcomeMetrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	rec := newTestMetrics()

	invalid := guardTestProxy()
	invalid.Name, invalid.UID = "invalid", "invalid-uid"
	invalid.Spec.Listeners[0].FilterChains = nil // listener with no filter chains

	renderErr := guardTestProxy()
	renderErr.Name, renderErr.UID = "render-err", "render-err-uid"
	renderErr.Spec.FilterChains[0].Filters[0].Name = "a" + strings.Repeat("€", maxConditionMessageLen)
	renderErr.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{
		Raw: []byte(`{"filter":"evil"}`),
	}

	pending := guardTestProxy()
	pending.Name, pending.UID = "pending", "pending-uid"
	pending.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{
		CertificateRef: praxisv1alpha1.LocalReference{Name: "gw-cert"},
	}

	gone := guardTestProxy()
	gone.Name, gone.UID = "gone", "gone-uid"
	gone.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{
		CertificateRef: praxisv1alpha1.LocalReference{Name: "gw-cert"},
	}

	healthy := guardTestProxy()
	healthy.Name, healthy.UID = "healthy", "healthy-uid"

	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(invalid, renderErr, pending, gone, healthy).
		Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme, metrics: rec}

	key := func(name string) ctrl.Request {
		return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}}
	}
	mustReconcile := func(name string) {
		t.Helper()
		if _, err := r.Reconcile(ctx, key(name)); err != nil {
			t.Fatalf("reconcile proxy %s: %v", name, err)
		}
	}

	mustReconcile("invalid")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeValidationError); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeValidationError, got)
	}

	mustReconcile("render-err")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeRenderError); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeRenderError, got)
	}

	mustReconcile("pending")
	mustReconcile("gone")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeUnresolvedRefs); got != 2 {
		t.Errorf("%s outcomes = %v, want 2", outcomeUnresolvedRefs, got)
	}
	if got := metricsUnresolvedGauge(t, rec); got != 2 {
		t.Errorf("unresolved gauge = %v, want 2 while both proxies poll", got)
	}

	mustReconcile("healthy")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeSucceeded); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeSucceeded, got)
	}
	if got := metricsUnresolvedGauge(t, rec); got != 2 {
		t.Errorf("unresolved gauge = %v, want 2: a healthy reconcile must not disturb it", got)
	}

	// Creating the referenced secret lets the next reconcile publish.
	cert := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "gw-cert", Namespace: "default"},
		Data:       map[string][]byte{tlsCertificateKey: []byte("cert"), tlsPrivateKeyKey: []byte("key")},
	}
	if err := cl.Create(ctx, cert); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	mustReconcile("pending")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeSucceeded); got != 2 {
		t.Errorf("%s outcomes = %v, want 2 after the references resolved", outcomeSucceeded, got)
	}
	if got := metricsUnresolvedGauge(t, rec); got != 1 {
		t.Errorf("unresolved gauge = %v, want 1 after one proxy resolved", got)
	}

	// Deleting the still-unresolved proxy: its final NotFound
	// reconcile must remove it from the gauge, not leak it.
	if err := cl.Delete(ctx, gone); err != nil {
		t.Fatalf("delete proxy: %v", err)
	}
	mustReconcile("gone")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeNotFound); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeNotFound, got)
	}
	if got := metricsUnresolvedGauge(t, rec); got != 0 {
		t.Errorf("unresolved gauge = %v, want 0 after the unresolved proxy was deleted", got)
	}
}

func blockPublicationWithMissingTLSSecret(t *testing.T, cl client.Client, proxy *praxisv1alpha1.Proxy) {
	t.Helper()
	ctx := t.Context()
	if err := cl.Get(ctx, client.ObjectKeyFromObject(proxy), proxy); err != nil {
		t.Fatal(err)
	}
	proxy.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{
		CertificateRef: praxisv1alpha1.LocalReference{Name: "missing"},
	}
	if err := cl.Update(ctx, proxy); err != nil {
		t.Fatal(err)
	}
}

// TestReconcileProxyRecordsPublicationFailures proves a refused
// publication — here a foreign object occupying the ConfigMap name —
// counts the stage it failed on and classifies the reconcile as an
// error, where the built-in reconcile counter also would.
func TestReconcileProxyRecordsPublicationFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	rec := newTestMetrics()
	proxy := guardTestProxy()
	layout, err := mountLayoutKey(nil, nil, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	foreign := unownedConfigMap()
	foreign.Name = configMapName(proxy, layout)

	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, foreign).
		Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme, metrics: rec}

	if _, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "gw"},
	}); err == nil {
		t.Fatal("reconcile against a foreign ConfigMap must fail")
	}

	if got := metricsPublicationFailures(t, rec, stageConfigMap); got != 1 {
		t.Errorf("%s publication failures = %v, want 1", stageConfigMap, got)
	}
	for _, stage := range []publicationStage{stageDeployment, stageService} {
		if got := metricsPublicationFailures(t, rec, stage); got != 0 {
			t.Errorf("%s publication failures = %v, want 0: the reconcile stopped at the ConfigMap", stage, got)
		}
	}
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeError); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeError, got)
	}

	// On startup a missing reference can prevent a fresh attempt. Rebuild
	// the gauge from the stored failure without counting another write.
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	blockPublicationWithMissingTLSSecret(t, cl, proxy)
	restarted := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme, metrics: newTestMetrics()}
	if result, err := restarted.Reconcile(ctx, req); err != nil || result.RequeueAfter == 0 {
		t.Fatalf("expected unresolved reference poll, got %+v, %v", result, err)
	}
	if got := testutil.ToFloat64(restarted.metrics.publicationFailedProxies); got != 1 {
		t.Errorf("failed proxies after restart = %v, want 1", got)
	}
	if got := metricsPublicationFailures(t, restarted.metrics, stageConfigMap); got != 0 {
		t.Errorf("new failed attempts after restart = %v, want 0", got)
	}
	if err := cl.Delete(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(restarted.metrics.publicationFailedProxies); got != 0 {
		t.Errorf("failed proxies after deletion = %v, want 0", got)
	}
}

// TestReconcilePolicyRecordsOutcomeMetrics drives the policy
// reconciler through its outcome classes: an unparseable document is
// a terminal-in-status failure that returns nil, invisible to the
// built-in reconcile counter.
func TestReconcilePolicyRecordsOutcomeMetrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	rec := newTestMetrics()

	invalidDoc := programmedByTestPolicy("default", 1)
	invalidDoc.Spec.Document = "engine_settings: [unclosed"

	validDoc := programmedByTestPolicy("default", 1)
	validDoc.Name, validDoc.UID = "policy-b", "policy-b-uid"
	validDoc.Spec.Document = "engine_settings:\n  log_level: info\n"

	cl := proxyTestClientBuilder(scheme).
		WithIndex(&praxisv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs).
		WithStatusSubresource(&praxisv1alpha1.Policy{}).
		WithObjects(invalidDoc, validDoc).
		Build()
	r := &PolicyReconciler{Client: cl, Scheme: scheme, metrics: rec}

	reconcilePolicy := func(name string) {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: "default", Name: name},
		}); err != nil {
			t.Fatalf("reconcile policy %s: %v", name, err)
		}
	}

	reconcilePolicy("policy-a")
	if got := metricsOutcomeCount(t, rec, controllerPolicy, outcomeInvalidDocument); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeInvalidDocument, got)
	}

	reconcilePolicy("policy-b")
	if got := metricsOutcomeCount(t, rec, controllerPolicy, outcomeSucceeded); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeSucceeded, got)
	}
}

// TestReconcilePolicyCountsConflictOnStaleStatusPatch reproduces the
// two-writer race from the policy controller's side — the proxy
// controller's ProgrammedBy write lands between the policy
// controller's read and its status patch — and asserts the conflict
// is counted for the policy writer, with the reconcile classified as
// an error the workqueue retries.
func TestReconcilePolicyCountsConflictOnStaleStatusPatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("default", 1)
	policy.Spec.Document = "engine_settings:\n  log_level: info\n"
	policy.Status.Conditions = []metav1.Condition{{
		Type:               praxisv1alpha1.ConditionTypeAccepted,
		Status:             metav1.ConditionFalse,
		Reason:             "InvalidDocument",
		ObservedGeneration: 1,
	}}

	scheme := proxyTestScheme(t)
	rec := newTestMetrics()
	injected := false
	cl := proxyTestClientBuilder(scheme).
		WithIndex(&praxisv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs).
		WithStatusSubresource(&praxisv1alpha1.Policy{}).
		WithObjects(policy).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				if !injected {
					injected = true
					proxyReconciler := &ProxyReconciler{Client: c, APIReader: c, Scheme: scheme, metrics: rec}
					if err := proxyReconciler.recordProxyOnPolicy(ctx,
						types.NamespacedName{Namespace: "default", Name: policy.Name}, "default/gw",
						renderedPolicy{Generation: policy.Generation, UID: policy.UID}); err != nil {
						return err
					}
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := &PolicyReconciler{Client: cl, Scheme: scheme, metrics: rec}
	_, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: policy.Name},
	})

	if !apierrors.IsConflict(err) {
		t.Fatalf("reconcile error = %v, want a conflict from the stale status patch", err)
	}
	if got := metricsPolicyConflicts(t, rec, writerPolicy); got != 1 {
		t.Errorf("policy conflicts = %v, want 1", got)
	}
	if got := metricsOutcomeCount(t, rec, controllerPolicy, outcomeError); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeError, got)
	}
}

// TestRecordProxyOnPolicyCountsConflictOnStaleStatusPatch reproduces
// the same race from the proxy controller's side: the policy
// controller's status write lands between recordProxyOnPolicy's read
// and its patch, and the lost optimistic lock is counted for the
// proxy writer.
func TestRecordProxyOnPolicyCountsConflictOnStaleStatusPatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("default", 1)
	policy.Spec.Document = "engine_settings:\n  log_level: info\n"

	scheme := proxyTestScheme(t)
	rec := newTestMetrics()
	injected := false
	cl := proxyTestClientBuilder(scheme).
		WithIndex(&praxisv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs).
		WithStatusSubresource(&praxisv1alpha1.Policy{}).
		WithObjects(policy).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				if p, ok := obj.(*praxisv1alpha1.Policy); ok && !injected {
					injected = true
					policyReconciler := &PolicyReconciler{Client: c, Scheme: scheme, metrics: rec}
					if _, err := policyReconciler.Reconcile(ctx, ctrl.Request{
						NamespacedName: types.NamespacedName{Namespace: p.Namespace, Name: p.Name},
					}); err != nil {
						return err
					}
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme, metrics: rec}
	err := r.recordProxyOnPolicy(ctx,
		types.NamespacedName{Namespace: "default", Name: policy.Name}, "default/gw",
		renderedPolicy{Generation: policy.Generation, UID: policy.UID})

	if !apierrors.IsConflict(err) {
		t.Fatalf("recordProxyOnPolicy error = %v, want a conflict from the stale status patch", err)
	}
	if got := metricsPolicyConflicts(t, rec, writerProxy); got != 1 {
		t.Errorf("proxy conflicts = %v, want 1", got)
	}
}

// TestReconcileProxyRecordsServiceFamilyConflict drives the retained-
// family rejection — a terminal-in-status failure that returns nil —
// and asserts the outcome is counted where the built-in counter would
// record a success.
func TestReconcileProxyRecordsServiceFamilyConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	rec := newTestMetrics()

	// A Service the cluster already allocated with IPv6 as its
	// primary family (the fake client stores it where a single-family
	// API server would refuse); the default bind cannot serve the
	// retained family.
	proxy := guardTestProxy()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "gw",
			Namespace:       "default",
			OwnerReferences: []metav1.OwnerReference{controllerRefFor(proxy)},
		},
		Spec: corev1.ServiceSpec{IPFamilies: []corev1.IPFamily{corev1.IPv6Protocol}},
	}
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, svc).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme, metrics: rec}

	if _, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "gw"},
	}); err != nil {
		t.Fatalf("reconcile proxy: %v", err)
	}
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeServiceFamilyConflict); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeServiceFamilyConflict, got)
	}
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeSucceeded); got != 0 {
		t.Errorf("%s outcomes = %v, want 0: the conflict path returns nil but is not a success", outcomeSucceeded, got)
	}
}

var errConfigMapCreate = errors.New("injected configmap write failure")

func failConfigMapCreate(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*corev1.ConfigMap); ok {
		return errConfigMapCreate
	}
	return c.Create(ctx, obj, opts...)
}

func TestReconcileProxyRecordsPublicationFailureStages(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		stage  publicationStage
		reason string
		// objects seeds the fake client; nil defaults to a lone
		// guardTestProxy with no policy references.
		objects []client.Object
		// failing rejects writes to one child type and passes
		// everything else through.
		failing func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error
	}{
		{
			name:    "configmap",
			stage:   stageConfigMap,
			reason:  "ConfigMapPublicationFailed",
			failing: failConfigMapCreate,
		},
		{
			name:    "policydocuments",
			stage:   stagePolicyDocuments,
			reason:  "PolicyDocumentsPublicationFailed",
			objects: []client.Object{policyRefProxy(), guardPolicy("kind: guard")},
			failing: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				// The config ConfigMap is written first and must succeed;
				// only the -policies ConfigMap write fails.
				if cm, ok := obj.(*corev1.ConfigMap); ok && strings.Contains(cm.Name, "-policies") {
					return errors.New("injected policy documents write failure")
				}
				return c.Create(ctx, obj, opts...)
			},
		},
		{
			name:   "deployment",
			stage:  stageDeployment,
			reason: "DeploymentPublicationFailed",
			failing: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return errors.New("injected deployment write failure")
				}
				return c.Create(ctx, obj, opts...)
			},
		},
		{
			name:   "service",
			stage:  stageService,
			reason: "ServicePublicationFailed",
			failing: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.Service); ok {
					return errors.New("injected service write failure")
				}
				return c.Create(ctx, obj, opts...)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			scheme := proxyTestScheme(t)
			rec := newTestMetrics()

			objects := tc.objects
			if objects == nil {
				objects = []client.Object{guardTestProxy()}
			}
			cl := proxyTestClientBuilder(scheme).
				WithStatusSubresource(&praxisv1alpha1.Proxy{}).
				WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{Create: tc.failing}).
				Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme, metrics: rec}

			if _, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: "default", Name: "gw"},
			}); err == nil {
				t.Fatal("reconcile with an injected publish failure must fail")
			}
			var got praxisv1alpha1.Proxy
			if err := cl.Get(ctx, client.ObjectKeyFromObject(objects[0]), &got); err != nil {
				t.Fatal(err)
			}
			programmed := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			if programmed == nil || programmed.Status != metav1.ConditionFalse || programmed.Reason != tc.reason ||
				programmed.ObservedGeneration != got.Generation || !strings.Contains(programmed.Message, string(tc.stage)) ||
				strings.Contains(programmed.Message, "injected") {
				t.Errorf("expected current failure naming only the failed stage, got %+v", programmed)
			}
			if got.Status.DesiredRevision == "" || got.Status.PublishedRevision != "" {
				t.Errorf("first failed attempt should record only the desired revision, got %+v", got.Status)
			}
			if got := metricsPublicationFailures(t, rec, tc.stage); got != 1 {
				t.Errorf("%s publication failures = %v, want 1", tc.stage, got)
			}
			for _, other := range []publicationStage{stageConfigMap, stagePolicyDocuments, stageDeployment, stageService} {
				if other == tc.stage {
					continue
				}
				if got := metricsPublicationFailures(t, rec, other); got != 0 {
					t.Errorf("%s publication failures = %v, want 0: only the failing stage is counted", other, got)
				}
			}
			if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeError); got != 1 {
				t.Errorf("%s outcomes = %v, want 1", outcomeError, got)
			}
		})
	}
}

func TestReconcileProxyPublicationRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	proxy.Generation = 1
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	rec := newTestMetrics()
	writeErr := errors.New("configmap update failed")
	fail := true
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(proxy).WithObjects(proxy).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok && fail {
					return writeErr
				}
				return c.Update(ctx, obj, opts...)
			},
		}).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme, metrics: rec}
	readProxy := func() *praxisv1alpha1.Proxy {
		t.Helper()
		var got praxisv1alpha1.Proxy
		if err := cl.Get(ctx, req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	first := readProxy()
	published := first.Status.PublishedRevision
	if published == "" || published != first.Status.DesiredRevision {
		t.Fatalf("initial publication: %+v", first.Status)
	}
	first.Generation++
	first.Spec.FilterChains[0].Filters[0].InlineFilter.Type = "access_log"
	if err := cl.Update(ctx, first); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := r.Reconcile(ctx, req); !errors.Is(err, writeErr) {
			t.Fatalf("expected configmap update failure, got %v", err)
		}
	}
	failed := readProxy()
	desired := failed.Status.DesiredRevision
	if desired == "" || desired == published || failed.Status.PublishedRevision != published {
		t.Fatalf("failed update should keep the last published revision: %+v", failed.Status)
	}
	if got := testutil.ToFloat64(rec.publicationFailedProxies); got != 1 {
		t.Fatalf("failed proxies before retry = %v, want 1", got)
	}

	fail = false
	for range 2 {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if got := readProxy().Status.PublishedRevision; got != desired {
		t.Errorf("retried publication = %q, want %q", got, desired)
	}
	if got := metricsPublicationFailures(t, rec, stageConfigMap); got != 2 {
		t.Errorf("failed attempts = %v, want 2", got)
	}

	// Replay a stale cache read after the recovery patch succeeded.
	r.Client = cachedProxyClient(cl, failed)
	if _, err := r.Reconcile(ctx, req); !apierrors.IsConflict(err) {
		t.Fatalf("stale recovery error = %v, want conflict", err)
	}
	if got := testutil.ToFloat64(rec.publicationFailedProxies); got != 0 {
		t.Errorf("failed proxies after recovery = %v, want 0", got)
	}
}

func TestPublicationRetryWithCachedSuccess(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	proxy.Generation = 1
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(proxy).WithObjects(proxy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme, metrics: newTestMetrics()}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, req.NamespacedName, proxy); err != nil {
		t.Fatal(err)
	}

	// A resync can fail without a spec or workload change.
	readErr := errors.New("configmap unavailable")
	r.APIReader = interceptor.NewClient(cl, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				return readErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if _, err := r.Reconcile(ctx, req); !errors.Is(err, readErr) {
		t.Fatalf("expected configmap failure, got %v", err)
	}
	r.APIReader = cl
	r.Client = cachedProxyClient(cl, proxy)
	if _, err := r.Reconcile(ctx, req); !apierrors.IsConflict(err) {
		t.Fatalf("retry with stale success must conflict, got %v", err)
	}
	r.Client = cl
	if got := testutil.ToFloat64(r.metrics.publicationFailedProxies); got != 0 {
		t.Fatalf("successful child writes should clear the gauge, got %v", got)
	}

	// The status conflict left the previous failure in storage. A missing
	// reference can now delay the next publication without failing a write.
	blockPublicationWithMissingTLSSecret(t, cl, proxy)
	if result, err := r.Reconcile(ctx, req); err != nil || result.RequeueAfter == 0 {
		t.Fatalf("expected unresolved reference poll, got %+v, %v", result, err)
	}
	if got := testutil.ToFloat64(r.metrics.publicationFailedProxies); got != 0 {
		t.Errorf("a blocked reconcile revived a recovered failure, got %v", got)
	}
	if err := cl.Get(ctx, req.NamespacedName, proxy); err != nil {
		t.Fatal(err)
	}
	proxy.Spec.Listeners[0].TLS = nil
	if err := cl.Update(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, req.NamespacedName, proxy); err != nil {
		t.Fatal(err)
	}
	got := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if got == nil || got.Status != metav1.ConditionTrue || got.Reason != "ConfigPublished" {
		t.Fatalf("expected recovery, got %+v", got)
	}
}

func cachedProxyClient(cl client.WithWatch, snapshot *praxisv1alpha1.Proxy) client.WithWatch {
	return interceptor.NewClient(cl, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if cached, ok := obj.(*praxisv1alpha1.Proxy); ok {
				snapshot.DeepCopyInto(cached)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

func TestReconcileProxyFailedStatusPatchDoesNotHidePublicationFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	proxy.Generation = 2
	proxy.Status.Conditions = []metav1.Condition{{
		Type: praxisv1alpha1.ConditionTypeProgrammed, Status: metav1.ConditionTrue,
		Reason: "ConfigPublished", ObservedGeneration: 1,
	}}
	patchErr := errors.New("status patch failed")
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(proxy).WithObjects(proxy).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: failConfigMapCreate,
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return patchErr
			},
		}).Build()
	rec := newTestMetrics()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme, metrics: rec}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	if _, err := r.Reconcile(ctx, req); !errors.Is(err, errConfigMapCreate) || !errors.Is(err, patchErr) {
		t.Fatalf("expected both publication and status errors, got %v", err)
	}
	if got := testutil.ToFloat64(rec.publicationFailedProxies); got != 1 {
		t.Fatalf("failed proxies after status error = %v, want 1", got)
	}

	// With the previous success still in storage, the next reconcile
	// stops at a missing reference before it can retry the publication.
	blockPublicationWithMissingTLSSecret(t, cl, proxy)
	if _, err := r.Reconcile(ctx, req); !errors.Is(err, patchErr) {
		t.Fatalf("expected status error, got %v", err)
	}
	if got := testutil.ToFloat64(rec.publicationFailedProxies); got != 1 {
		t.Errorf("retained success cleared the failure gauge, got %v", got)
	}
}
