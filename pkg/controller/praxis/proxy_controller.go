package praxis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"path"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const (
	reasonConfigMapPublicationFailed       = "ConfigMapPublicationFailed"
	reasonPolicyDocumentsPublicationFailed = "PolicyDocumentsPublicationFailed"
	reasonDeploymentPublicationFailed      = "DeploymentPublicationFailed"
	reasonServicePublicationFailed         = "ServicePublicationFailed"

	containerName                 = "praxis"
	defaultTerminationGracePeriod = int64(30)
	// volumeDefaultMode mirrors the mode the API server defaults
	// ConfigMap and Secret volumes to when it is left unset.
	volumeDefaultMode = 0o644
	// tlsCertificateKey and tlsPrivateKeyKey are the keys a
	// kubernetes.io/tls Secret carries; the Deployment mounts them at
	// the paths the rendered config points Praxis at.
	tlsCertificateKey = "tls.crt"
	tlsPrivateKeyKey  = "tls.key"
	// unresolvedRefRequeueInterval polls for referenced objects that do
	// not exist yet and whose creation triggers no reconcile: Secrets a
	// secretEnv or file reference names, and user-owned ConfigMaps.
	// Listener certificate Secrets have a watch; the poll backstops it.
	unresolvedRefRequeueInterval = 30 * time.Second
	// configMapPruneRequeueInterval backstops the prune of an orphaned
	// config ConfigMap that survived a reconcile because its Deployment
	// had not yet rolled out: the owned Deployment's status updates
	// normally re-trigger reconciliation as the rollout proceeds, but
	// this polls as a safety net in case that signal is ever missed.
	configMapPruneRequeueInterval = 15 * time.Second
)

type ProxyReconciler struct {
	client.Client

	// APIReader reads straight from the API server, bypassing the manager
	// cache. Referenced Secrets, ConfigMaps and ServiceAccounts are read
	// through it so lookups do not start typed informers or depend on cache
	// scoping. This also works in downstream managers that do not use the
	// ClientOptions supplied by this package.
	APIReader client.Reader

	Scheme *runtime.Scheme
	// metrics records the operator-facing outcome of each reconcile.
	// Nil means the process default, whose series are registered on
	// controller-runtime's metrics Registry.
	metrics *metricsRecorder
}

// recorder returns the reconciler's metrics, falling back to the
// process default when none was injected.
func (r *ProxyReconciler) recorder() *metricsRecorder {
	if r.metrics != nil {
		return r.metrics
	}
	return defaultMetrics
}

// +kubebuilder:rbac:groups=praxis.io,resources=proxies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=praxis.io,resources=proxies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=praxis.io,resources=proxies/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=praxis.io,resources=policies,verbs=get;list;watch
// +kubebuilder:rbac:groups=praxis.io,resources=policies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch

// Reconcile records the operator-facing outcome of the
// reconciliation around the work itself, so every exit path is
// classified exactly once and the unresolved-reference gauge
// converges on any outcome — including the NotFound no-op of a proxy
// deleted while its references were unresolved.
func (r *ProxyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	result, outcome, err := r.reconcile(ctx, req)
	r.recorder().recordProxyReconcile(req.NamespacedName, outcome, err)
	return result, err
}

func (r *ProxyReconciler) reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, _ reconcileOutcome, resultErr error) {
	logger := log.FromContext(ctx)

	var proxy praxisv1alpha1.Proxy
	if err := r.Get(ctx, req.NamespacedName, &proxy); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, outcomeNotFound, nil
		}
		return ctrl.Result{}, "", err
	}
	publication := priorPublicationFailure(&proxy)
	defer func() {
		r.recorder().observePublication(req.NamespacedName, proxy.UID, publication)
	}()
	observation := reconcileStatusObservation{}
	defer func() {
		resultErr = errors.Join(resultErr, r.refreshReconcileStatus(ctx, &proxy, observation))
	}()
	// Include discovered inventory in the eventual status patch without making
	// diagnostic persistence a prerequisite for publication.
	patch := client.MergeFromWithOptions(proxy.DeepCopy(), client.MergeFromWithOptimisticLock{})
	reader, failure, skip, err := r.prepareTokenReferences(ctx, &proxy)
	observation.projectionFailure, observation.skip = failure, skip
	if err != nil {
		if !skip {
			err = errors.Join(err, r.Status().Patch(ctx, &proxy, patch))
		}
		return ctrl.Result{}, "", err
	}

	logger.V(1).Info("reconciling proxy", "name", req.Name, "namespace", req.Namespace)

	proxy.Status.ObservedGeneration = proxy.Generation

	if validationErrs := validateProxySpec(&proxy.Spec); len(validationErrs) > 0 {
		setProxyValidationConditions(&proxy, joinValidationErrors(validationErrs))
		if err := r.Status().Patch(ctx, &proxy, patch); err != nil {
			return ctrl.Result{}, "", err
		}
		return ctrl.Result{}, outcomeValidationError, nil
	}
	apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
		Type:               praxisv1alpha1.ConditionTypeAccepted,
		Status:             metav1.ConditionTrue,
		Reason:             "Valid",
		Message:            "Proxy specification is valid",
		ObservedGeneration: proxy.Generation,
	})

	// The pod network's primary family decides which wildcard the
	// readiness path can bind and which spec listeners the probe can
	// reach: an IPv6 wildcard needs IPv6 in the pod netns, which an
	// IPv4-primary network cannot promise. An absent signal (no
	// default/kubernetes Service) keeps the family-agnostic behavior.
	primary, err := clusterPrimaryIPFamily(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, "", fmt.Errorf("read cluster primary IP family: %w", err)
	}

	rendered, err := renderProxyConfig(ctx, reader, &proxy.Spec, proxy.Namespace, primary)
	if err != nil {
		// Render errors quote spec content (filter names, referenced
		// documents), which validation does not length-bound, so the
		// message is truncated to what the API server accepts in a
		// condition before it reaches status.
		message := truncateToRuneBoundary(err.Error(), maxConditionMessageLen)
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeAccepted,
			Status:             metav1.ConditionFalse,
			Reason:             "ConfigRenderError",
			Message:            message,
			ObservedGeneration: proxy.Generation,
		})
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeResolvedRefs,
			Status:             metav1.ConditionFalse,
			Reason:             "ConfigRenderError",
			Message:            message,
			ObservedGeneration: proxy.Generation,
		})
		if patchErr := r.Status().Patch(ctx, &proxy, patch); patchErr != nil {
			return ctrl.Result{}, "", patchErr
		}
		observation.blockedCondition = praxisv1alpha1.ConditionTypeAccepted
		return ctrl.Result{}, outcomeRenderError, nil
	}

	// Canonicalise the projection order once so reference resolution, the
	// mount-layout key, and the rendered volumes all see a stable ordering.
	// planProjections preserves declaration order, so without this a pure
	// reordering of file declarations — identical mount layout — would
	// reorder the pod template's volumes and roll the Deployment for nothing.
	sortProjections(rendered.Projections)

	// Reference resolution completes before anything is published.
	// Rendering resolved the policy references — their documents are
	// part of the rendered config — and the Secrets the Deployment
	// mounts and projects are resolved here. An unresolved reference
	// is reported in status rather than published as a pod that can
	// never start: the Deployment would block on a missing Secret
	// volume or env key. Some referenced sources are not watched, so the
	// unresolved path also requeues to poll for them.
	// Render-time unresolved references (a cross-namespace Policy declaring
	// files, which needs an M2 copy) join the missing-object references the
	// resolver finds, so both surface in one ResolvedRefs=false message.
	blocking := append(r.resolveReferences(ctx, &proxy, rendered.Projections), rendered.UnresolvedRefs...)
	setProxyReferenceCondition(&proxy, blocking, rendered.MissingTokenProjections)
	if len(blocking) > 0 {
		if patchErr := r.Status().Patch(ctx, &proxy, patch); patchErr != nil {
			return ctrl.Result{}, "", patchErr
		}
		observation.blockedCondition = praxisv1alpha1.ConditionTypeResolvedRefs
		return ctrl.Result{RequeueAfter: unresolvedRefRequeueInterval}, outcomeUnresolvedRefs, nil
	}

	// The policy documents collected while rendering are carried through
	// the controller for the publication work that owns them (#19, #20).
	logger.V(1).Info("rendered praxis configuration",
		"policyDocuments", len(rendered.PolicyDocuments))
	configData := rendered.Config

	revision, err := desiredRevision(&proxy.Spec, configData, rendered.TokenProjections)
	if err != nil {
		return ctrl.Result{}, "", err
	}
	proxy.Status.DesiredRevision = revision

	// Reject oversized output before publishing either member of the ConfigMap
	// pair, preserving the running configuration and its PublishedRevision.
	if err := validateConfigMapSizes(configData, rendered.PolicyDocuments); err != nil {
		outcome, patchErr := r.reportConfigMapSizeFailure(ctx, &proxy, patch, err.Error())
		if patchErr == nil {
			observation.blockedCondition = praxisv1alpha1.ConditionTypeProgrammed
		}
		return ctrl.Result{}, outcome, patchErr
	}

	// A Service's allocated families are immutable, so a bind change
	// that would change them — dropping a family the Service retains
	// or adding one it lacks — can never be published while that
	// Service exists. Reject the change before the ConfigMap and
	// Deployment are updated, and report it in status rather than
	// failing after they are already published.
	var existingSvc corev1.Service
	if err := r.Get(ctx, client.ObjectKeyFromObject(&proxy), &existingSvc); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, "", fmt.Errorf("get service: %w", err)
	}
	if conflict := retainedFamilyConflict(&proxy, &existingSvc); conflict != nil {
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeProgrammed,
			Status:             metav1.ConditionFalse,
			Reason:             "ServiceFamilyConflict",
			Message:            conflict.Error(),
			ObservedGeneration: proxy.Generation,
		})
		if patchErr := r.Status().Patch(ctx, &proxy, patch); patchErr != nil {
			return ctrl.Result{}, "", patchErr
		}
		observation.blockedCondition = praxisv1alpha1.ConditionTypeProgrammed
		return ctrl.Result{}, outcomeServiceFamilyConflict, nil
	}

	// The config ConfigMap name is keyed on the pod's mount layout, not just
	// the config content: an edit that keeps the same mounts hot-reloads through
	// the existing ConfigMap, but one that changes which paths a pod must mount
	// can only take effect in a fresh pod, so it must publish under a new name
	// and roll the Deployment rather than mutate the ConfigMap pods have already
	// mounted. The layout covers file projections and the generated policy
	// document names: changing a config_path must publish a fresh pair so it
	// cannot race independent ConfigMap volume updates in running pods.
	layoutKey, err := publicationLayoutKey(rendered, &proxy.Spec)
	if err != nil {
		return ctrl.Result{}, "", err
	}
	cmName := configMapName(&proxy, layoutKey)

	// Earlier writes may have succeeded. Report the failed stage without
	// exposing API error details or advancing the last published revision.
	publicationFailed := func(stage publicationStage, reason string, cause error) error {
		publication = publicationWriteFailed
		r.recorder().recordPublicationFailure(stage)
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeProgrammed,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            fmt.Sprintf("Publication failed at stage %s. The controller will retry.", stage),
			ObservedGeneration: proxy.Generation,
		})
		if err := r.Status().Patch(ctx, &proxy, patch); err != nil {
			return errors.Join(cause, fmt.Errorf("patch publication failure: %w", err))
		}
		observation.blockedCondition = praxisv1alpha1.ConditionTypeProgrammed
		return cause
	}

	if err := r.reconcileConfigMap(ctx, &proxy, configData, cmName); err != nil {
		return ctrl.Result{}, "", publicationFailed(stageConfigMap, reasonConfigMapPublicationFailed, fmt.Errorf("reconcile configmap: %w", err))
	}

	// Publish the policy documents the Deployment mounts before it is
	// reconciled, so the ConfigMap exists when the pod template references it.
	// The policy-documents ConfigMap is keyed on the same mount layout as the
	// config ConfigMap, so a changed document filename or file projection rolls
	// onto a fresh pair. When a Proxy references no policy
	// documents nothing is published: any prior <proxy>-policies-<hash>
	// revision is reclaimed after rollout by pruneOrphanConfigMaps, never
	// deleted eagerly here (an eager delete would also risk removing a
	// like-named user-owned ConfigMap the controller does not own).
	policyDocsCMName := ""
	if len(rendered.PolicyDocuments) > 0 {
		policiesName := policiesConfigMapName(&proxy, layoutKey)
		if err := r.reconcilePolicyDocuments(ctx, &proxy, policiesName, rendered.PolicyDocuments); err != nil {
			return ctrl.Result{}, "", publicationFailed(stagePolicyDocuments, reasonPolicyDocumentsPublicationFailed, fmt.Errorf("reconcile policy documents: %w", err))
		}
		policyDocsCMName = policiesName
	}

	startupRevision, err := startupRevisionWithTokens(&proxy.Spec, rendered.TokenProjections)
	if err != nil {
		return ctrl.Result{}, "", err
	}
	if err := r.reconcileDeployment(ctx, &proxy, startupRevision, cmName, rendered.Projections, policyDocsCMName, primary, rendered.TokenProjections); err != nil {
		observation.projectionFailure = praxisv1alpha1.TokenProjectionsReasonApplyFailed
		return ctrl.Result{}, "", publicationFailed(stageDeployment, reasonDeploymentPublicationFailed, fmt.Errorf("reconcile deployment: %w", err))
	}

	// A mount-layout change publishes a new ConfigMap name without
	// removing the one the previous generation of pods mounted; prune it
	// once it is safe to, i.e. once the Deployment rollout that moved
	// pods onto the new name has fully converged.
	pendingPrune, err := r.pruneOrphanConfigMaps(ctx, &proxy, cmName, policyDocsCMName)
	if err != nil {
		return ctrl.Result{}, "", fmt.Errorf("prune orphan configmaps: %w", err)
	}

	if err := r.reconcileService(ctx, &proxy); err != nil {
		return ctrl.Result{}, "", publicationFailed(stageService, reasonServicePublicationFailed, fmt.Errorf("reconcile service: %w", err))
	}
	observation.published = true
	publication = publicationSucceeded

	if err := r.completePublication(ctx, &proxy, patch); err != nil {
		return ctrl.Result{}, "", err
	}
	observation.readyPersisted = true

	// ProgrammedBy bookkeeping follows the proxy's own status: the
	// publication it records is already persisted, so a failure here
	// only delays the policy status update until the retry.
	if err := r.reconcilePolicyProgrammedBy(ctx, &proxy, rendered.RenderedPolicies); err != nil {
		return ctrl.Result{}, "", fmt.Errorf("reconcile policy programmedBy: %w", err)
	}

	result, outcome := publicationResult(rendered.MissingTokenProjections.Total > 0, pendingPrune)
	return result, outcome, nil
}

func priorPublicationFailure(proxy *praxisv1alpha1.Proxy) publicationOutcome {
	programmed := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if programmed == nil || programmed.Status != metav1.ConditionFalse {
		return publicationNotAttempted
	}
	switch programmed.Reason {
	case reasonConfigMapPublicationFailed, reasonPolicyDocumentsPublicationFailed,
		reasonDeploymentPublicationFailed, reasonServicePublicationFailed:
		return publicationStoredFailure
	default:
		return publicationNotAttempted
	}
}

// completePublication assigns PublishedRevision only after all child writes,
// including the Deployment and Service, have succeeded. A partial publication
// leaves PublishedRevision at the last successful revision. DesiredRevision,
// set before the writes, records intent.
func (r *ProxyReconciler) completePublication(ctx context.Context, proxy *praxisv1alpha1.Proxy, patch client.Patch) error {
	proxy.Status.PublishedRevision = proxy.Status.DesiredRevision
	apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
		Type:               praxisv1alpha1.ConditionTypeProgrammed,
		Status:             metav1.ConditionTrue,
		Reason:             "ConfigPublished",
		Message:            "Configuration published to ConfigMap, Deployment, and Service",
		ObservedGeneration: proxy.Generation,
	})
	if err := r.updateReadyStatus(ctx, proxy); err != nil {
		return err
	}
	// Even an unchanged cached success must check the resource version.
	// An earlier attempt may have persisted a failure since that read.
	return r.Status().Patch(ctx, proxy, patch)
}

func setProxyValidationConditions(proxy *praxisv1alpha1.Proxy, message string) {
	for _, conditionType := range []string{
		praxisv1alpha1.ConditionTypeAccepted, praxisv1alpha1.ConditionTypeResolvedRefs,
		praxisv1alpha1.ConditionTypeProgrammed, praxisv1alpha1.ConditionTypeReady,
	} {
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               conditionType,
			Status:             metav1.ConditionFalse,
			Reason:             "ValidationError",
			Message:            message,
			ObservedGeneration: proxy.Generation,
		})
	}
}

func publicationResult(missingTokens, pendingPrune bool) (ctrl.Result, reconcileOutcome) {
	if missingTokens {
		requeue := unresolvedRefRequeueInterval
		if pendingPrune && configMapPruneRequeueInterval < requeue {
			requeue = configMapPruneRequeueInterval
		}
		return ctrl.Result{RequeueAfter: requeue}, outcomeUnresolvedRefs
	}
	if pendingPrune {
		return ctrl.Result{RequeueAfter: configMapPruneRequeueInterval}, outcomeSucceeded
	}
	return ctrl.Result{}, outcomeSucceeded
}

// reconcilePolicyProgrammedBy records this proxy on the status of the
// policies its published configuration renders: each policy the render
// resolved gains the "{namespace}/{name}" of the proxy in ProgrammedBy
// and a Programmed=True condition reporting the generation the render
// consumed. Policies that still list this proxy in ProgrammedBy but
// are no longer referenced lose the entry, and a policy whose
// ProgrammedBy becomes empty reports Programmed=False with reason
// NotRendered.
func (r *ProxyReconciler) reconcilePolicyProgrammedBy(ctx context.Context, proxy *praxisv1alpha1.Proxy, renderedPolicies map[types.NamespacedName]renderedPolicy) error {
	proxyKey := client.ObjectKeyFromObject(proxy).String()

	referencedSet := make(map[types.NamespacedName]bool, len(renderedPolicies))
	for nn := range renderedPolicies {
		referencedSet[nn] = true
	}

	// The index finds every policy that still records this proxy,
	// including ones in other namespaces the spec used to reference.
	var tracked praxisv1alpha1.PolicyList
	if err := r.List(ctx, &tracked, client.MatchingFields{IndexProgrammedBy: proxyKey}); err != nil {
		return fmt.Errorf("list policies tracking proxy: %w", err)
	}

	// Each policy's bookkeeping is an independent write; a failure on
	// one must not block the others. The errors are combined so the
	// reconcile still retries the failures.
	var errs []error
	for nn, state := range renderedPolicies {
		if err := r.recordProxyOnPolicy(ctx, nn, proxyKey, state); err != nil {
			errs = append(errs, err)
		}
	}
	for i := range tracked.Items {
		policy := &tracked.Items[i]
		if referencedSet[types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name}] {
			continue
		}
		if err := r.removeProxyFromPolicy(ctx, policy, proxyKey); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// recordProxyOnPolicy adds the proxy key to the policy's ProgrammedBy
// and sets its Programmed condition, unless the status already reports
// the generation the render consumed. A policy missing from the
// cluster was deleted after rendering resolved it, so there is nothing
// to record.
func (r *ProxyReconciler) recordProxyOnPolicy(ctx context.Context, nn types.NamespacedName, proxyKey string, rendered renderedPolicy) error {
	policy := &praxisv1alpha1.Policy{}
	if err := r.Get(ctx, nn, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get policy %s: %w", nn, err)
	}

	// A UID differing from the rendered one means the policy was
	// deleted and recreated between the render and this write —
	// including a recreation at the same generation number, which a
	// generation comparison cannot see. The rendered document belongs
	// to the previous incarnation, and no generation of the current
	// object is rendered, so fail and let the reconcile rerun the
	// render against the new object. A matching UID with a newer
	// generation is an ordinary edit: the rendered generation is
	// still the honest claim.
	if policy.UID != rendered.UID {
		return fmt.Errorf("policy %s was replaced during the reconcile: rendered uid %q, current uid %q",
			nn, rendered.UID, policy.UID)
	}

	tracked := slices.Contains(policy.Status.ProgrammedBy, proxyKey)
	cond := apimeta.FindStatusCondition(policy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if tracked && cond != nil && cond.Status == metav1.ConditionTrue &&
		cond.ObservedGeneration == rendered.Generation {
		return nil
	}

	patch := client.MergeFromWithOptions(policy.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if !tracked {
		policy.Status.ProgrammedBy = append(policy.Status.ProgrammedBy, proxyKey)
		slices.Sort(policy.Status.ProgrammedBy)
	}
	// The condition reports the generation the render consumed — the
	// generation whose document the published configuration contains —
	// never the policy's current generation: the render and this write
	// read the cache at different times, and a policy edit in between
	// must not make status claim an unrendered generation.
	setCondition(&policy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed,
		metav1.ConditionTrue, "Rendered",
		"Policy is rendered into published proxy configurations", rendered.Generation)
	if err := r.Status().Patch(ctx, policy, patch); err != nil {
		r.recorder().recordPolicyStatusConflict(writerProxy, err)
		// The Get read the cache, so the policy can be deleted before
		// the patch lands; a missing policy has nothing to record on.
		return client.IgnoreNotFound(fmt.Errorf("patch policy %s status: %w", nn, err))
	}
	return nil
}

// removeProxyFromPolicy drops the proxy key from the policy's
// ProgrammedBy; a policy left with no proxies reports Programmed=False
// with reason NotRendered.
func (r *ProxyReconciler) removeProxyFromPolicy(ctx context.Context, policy *praxisv1alpha1.Policy, proxyKey string) error {
	remaining := slices.DeleteFunc(slices.Clone(policy.Status.ProgrammedBy),
		func(entry string) bool { return entry == proxyKey })
	if len(remaining) == len(policy.Status.ProgrammedBy) {
		return nil
	}

	patch := client.MergeFromWithOptions(policy.DeepCopy(), client.MergeFromWithOptimisticLock{})
	policy.Status.ProgrammedBy = remaining
	if len(remaining) == 0 {
		setCondition(&policy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed,
			metav1.ConditionFalse, "NotRendered",
			"Policy is not rendered into any published proxy configuration", policy.Generation)
	}
	if err := r.Status().Patch(ctx, policy, patch); err != nil {
		r.recorder().recordPolicyStatusConflict(writerProxy, err)
		// The tracked list read the cache, so the policy can be gone
		// by the time this patch lands; a missing policy has nothing
		// left to untrack. Ignoring the NotFound avoids requeueing the
		// proxy until the cache drops the deleted policy.
		return client.IgnoreNotFound(fmt.Errorf("patch policy %s status: %w",
			types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name}, err))
	}
	return nil
}

// setProxyReferenceCondition reports missing tokens independently of blocking dependencies.
func setProxyReferenceCondition(proxy *praxisv1alpha1.Proxy, blocking []string, uses missingTokenProjections) {
	budget := maxConditionMessageLen
	if len(blocking) > 0 && uses.Total > 0 {
		budget /= 2
	}
	message := formatMissingTokenProjections(uses, budget)
	if sources := strings.Join(blocking, "; "); sources != "" {
		const separator = "; "
		if message != "" {
			message += separator
		}
		message += truncateToRuneBoundary(sources, maxConditionMessageLen-len(message))
	}
	condition := metav1.Condition{Type: praxisv1alpha1.ConditionTypeResolvedRefs,
		Status: metav1.ConditionFalse, Reason: "UnresolvedRefs", Message: message,
		ObservedGeneration: proxy.Generation}
	if message == "" {
		condition.Status = metav1.ConditionTrue
		condition.Reason = "ResolvedRefs"
		condition.Message = "All references resolved"
	}
	apimeta.SetStatusCondition(&proxy.Status.Conditions, condition)
}

// resolveReferences reports the spec references that do not resolve
// against the cluster: the TLS certificate Secret each listener mounts
// and the Secret keys projected as environment variables. Policy
// references are resolved while rendering the configuration, because
// their documents are part of the rendered config. An empty return
// means every reference resolves — trivially so for inline-only
// proxies, which reference nothing.
func (r *ProxyReconciler) resolveReferences(ctx context.Context, proxy *praxisv1alpha1.Proxy, projections []sourceProjection) []string {
	var unresolved []string
	for i := range proxy.Spec.Listeners {
		listener := &proxy.Spec.Listeners[i]
		if listener.TLS == nil {
			continue
		}
		name := listener.TLS.CertificateRef.Name
		secret := &corev1.Secret{}
		err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: name}, secret)
		switch {
		case apierrors.IsNotFound(err):
			unresolved = append(unresolved, fmt.Sprintf("listener %q: TLS certificate secret %q not found", listener.Name, name))
		case err != nil:
			unresolved = append(unresolved, fmt.Sprintf("listener %q: get TLS certificate secret %q: %v", listener.Name, name, err))
		default:
			for _, key := range []string{tlsCertificateKey, tlsPrivateKeyKey} {
				if _, ok := secret.Data[key]; !ok {
					unresolved = append(unresolved, fmt.Sprintf("listener %q: TLS certificate secret %q lacks key %q", listener.Name, name, key))
				}
			}
		}
	}
	for _, env := range proxy.Spec.SecretEnv {
		secret := &corev1.Secret{}
		err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: env.SecretRef.Name}, secret)
		switch {
		case apierrors.IsNotFound(err):
			unresolved = append(unresolved, fmt.Sprintf("secretEnv %q: secret %q not found", env.Name, env.SecretRef.Name))
		case err != nil:
			unresolved = append(unresolved, fmt.Sprintf("secretEnv %q: get secret %q: %v", env.Name, env.SecretRef.Name, err))
		default:
			if _, ok := secret.Data[env.SecretRef.Key]; !ok {
				unresolved = append(unresolved, fmt.Sprintf("secretEnv %q: secret %q lacks key %q", env.Name, env.SecretRef.Name, env.SecretRef.Key))
			}
		}
	}
	// File projections resolve against same-namespace Secrets/ConfigMaps.
	// Both are read uncached via APIReader, like the TLS and SecretEnv
	// Secrets above: both source informers retain metadata only. Every key a
	// reference explicitly requested (proj.RequiredKeys) must be present, even
	// when the whole source is mounted — a sibling reference may mount the
	// whole source while another names a specific key, and that key is still
	// required. A projection that requests no explicit key (pure whole-source)
	// has no RequiredKeys and so tolerates any contents. Messages name only the
	// kind, source and key — never values — so an unresolved reference never
	// leaks Secret contents.
	for _, proj := range projections {
		switch proj.Kind {
		case sourceKindSecret:
			secret := &corev1.Secret{}
			err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: proj.Namespace, Name: proj.Source}, secret)
			switch {
			case apierrors.IsNotFound(err):
				unresolved = append(unresolved, fmt.Sprintf("filter chain %q: file secret %q not found", proj.Chain, proj.Source))
			case err != nil:
				unresolved = append(unresolved, fmt.Sprintf("filter chain %q: get file secret %q: %v", proj.Chain, proj.Source, err))
			default:
				for _, key := range proj.RequiredKeys {
					if _, ok := secret.Data[key]; !ok {
						unresolved = append(unresolved, fmt.Sprintf("filter chain %q: file secret %q lacks key %q", proj.Chain, proj.Source, key))
					}
				}
			}
		case sourceKindConfigMap:
			cm := &corev1.ConfigMap{}
			err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: proj.Namespace, Name: proj.Source}, cm)
			switch {
			case apierrors.IsNotFound(err):
				unresolved = append(unresolved, fmt.Sprintf("filter chain %q: file configmap %q not found", proj.Chain, proj.Source))
			case err != nil:
				unresolved = append(unresolved, fmt.Sprintf("filter chain %q: get file configmap %q: %v", proj.Chain, proj.Source, err))
			default:
				for _, key := range proj.RequiredKeys {
					_, inData := cm.Data[key]
					_, inBinary := cm.BinaryData[key]
					if !inData && !inBinary {
						unresolved = append(unresolved, fmt.Sprintf("filter chain %q: file configmap %q lacks key %q", proj.Chain, proj.Source, key))
					}
				}
			}
		}
	}

	// If an explicit ServiceAccount is selected, verify it exists. The
	// SA watch is metadata-only, so reads go
	// through APIReader rather than the manager cache. A missing account
	// blocks publication but does not delete the account; creation of the
	// account cannot trigger a reconcile without the metadata watch.
	if proxy.Spec.ServiceAccountName != "" {
		sa := &corev1.ServiceAccount{}
		err := r.APIReader.Get(ctx, client.ObjectKey{
			Namespace: proxy.Namespace,
			Name:      proxy.Spec.ServiceAccountName,
		}, sa)
		switch {
		case apierrors.IsNotFound(err):
			unresolved = append(unresolved, fmt.Sprintf("serviceAccount %q not found", proxy.Spec.ServiceAccountName))
		case err != nil:
			unresolved = append(unresolved, fmt.Sprintf("get serviceAccount %q: %v", proxy.Spec.ServiceAccountName, err))
		}
	}

	return unresolved
}

// An old pod restarting during a rollout still has its original probe and
// Secret references. Keep its config paired with them when a metrics bind
// moves the readiness port or the collector destination changes.
func publicationLayoutKey(rendered *renderedConfig, spec *praxisv1alpha1.ProxySpec) (string, error) {
	layout, err := mountLayoutKey(rendered.Projections, slices.Collect(maps.Keys(rendered.PolicyDocuments)),
		spec.ServiceAccountName, rendered.TokenProjections)
	if err != nil {
		return "", err
	}
	var metricsAddress, endpoint string
	if spec.Admin != nil {
		metricsAddress = spec.Admin.MetricsAddress
	}
	if spec.Telemetry != nil {
		endpoint = spec.Telemetry.OTLPEndpoint
	}
	if metricsAddress == "" && endpoint == "" {
		return layout, nil
	}
	return computeRevision(layout, metricsAddress, endpoint)
}

// configMapName returns the name the config ConfigMap publishes under.
// layoutKey is the key publicationLayoutKey derives from the proxy's
// mounts, identity, metrics bind and collector endpoint.
// A layout change selects a fresh ConfigMap for the new Deployment template.
func configMapName(proxy *praxisv1alpha1.Proxy, layoutKey string) string {
	return proxy.Name + "-config-" + layoutKey
}

// ensureControlledBy guards a reconciliation callback against adopting or
// overwriting objects this Proxy does not control. Objects that have not
// been persisted yet (the create path of controllerutil.CreateOrUpdate,
// where the object was never fetched) always pass. An existing object with
// no controller owner, or one controlled by a different controller, yields
// a conflict error and is never written.
func ensureControlledBy(obj client.Object, proxy *praxisv1alpha1.Proxy, resource schema.GroupResource) error {
	created := obj.GetCreationTimestamp()
	if created.IsZero() {
		return nil
	}
	if metav1.IsControlledBy(obj, proxy) {
		return nil
	}
	ownerDesc := "none"
	if ref := metav1.GetControllerOf(obj); ref != nil {
		ownerDesc = fmt.Sprintf("%s %q (uid %s)", ref.Kind, ref.Name, ref.UID)
	}
	return apierrors.NewConflict(resource, obj.GetName(),
		fmt.Errorf("object exists but is not controlled by proxy %s/%s (controller owner: %s); refusing to adopt or overwrite",
			proxy.Namespace, proxy.Name, ownerDesc))
}

// reconcileConfigMap publishes the live configuration at a stable name. Pods
// mount the directory so Kubernetes' atomic projection updates reach Praxis's
// config watcher without replacing the pod template.
func (r *ProxyReconciler) reconcileConfigMap(ctx context.Context, proxy *praxisv1alpha1.Proxy, configData, cmName string) error {
	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmName,
			Namespace: proxy.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, uncachedGetClient{Client: r.Client, reader: r.APIReader}, desired, func() error {
		if err := ensureControlledBy(desired, proxy, schema.GroupResource{Group: "", Resource: "configmaps"}); err != nil {
			return err
		}
		if err := controllerutil.SetControllerReference(proxy, desired, r.Scheme); err != nil {
			return err
		}
		setManagedByLabel(desired)
		desired.Data = map[string]string{configFileName: configData}
		return nil
	})
	return err
}

// policiesConfigMapName returns the name the per-proxy policy-documents
// ConfigMap publishes under. Like configMapName it carries the mount-layout key
// (mountLayoutKey). The key is non-empty whenever the proxy mounts any policy
// documents, so a filename or file-projection change publishes a fresh pair.
// Old pods keep reading the matching config and documents while their volumes
// update independently. A document-content edit leaves the key unchanged,
// so it updates in place and hot-reloads.
func policiesConfigMapName(proxy *praxisv1alpha1.Proxy, layoutKey string) string {
	return proxy.Name + "-policies-" + layoutKey
}

// reconcilePolicyDocuments publishes the rendered policy documents into the
// named per-proxy policy ConfigMap: one key per referenced policy, keyed by
// path.Base of the document's rendered config_path (policyDocumentKey), so the
// whole-mounted ConfigMap presents each file where the policy filter reads it.
// The Praxis policy filter re-reads config_path on hot reload, so a document
// edit that leaves the mount layout unchanged keeps the same name (see
// policiesConfigMapName) and updates in place without rolling the Deployment.
// When no documents are given this is a no-op: callers skip it for a Proxy with
// no policy references, and any prior controller-owned revision is reclaimed
// after rollout by pruneOrphanConfigMaps rather than deleted here.
func (r *ProxyReconciler) reconcilePolicyDocuments(ctx context.Context, proxy *praxisv1alpha1.Proxy, name string, documents map[string]string) error {
	if len(documents) == 0 {
		// Nothing to publish. A prior controller-owned revision is layout-keyed
		// (<proxy>-policies-<hash>) and reclaimed after rollout by
		// pruneOrphanConfigMaps; never issue a blind Delete here, which would
		// also remove a like-named user-owned ConfigMap the controller does
		// not own.
		return nil
	}

	data := make(map[string]string, len(documents))
	for configPath, document := range documents {
		data[path.Base(configPath)] = document
	}
	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: proxy.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, uncachedGetClient{Client: r.Client, reader: r.APIReader}, desired, func() error {
		if err := ensureControlledBy(desired, proxy, schema.GroupResource{Group: "", Resource: "configmaps"}); err != nil {
			return err
		}
		if err := controllerutil.SetControllerReference(proxy, desired, r.Scheme); err != nil {
			return err
		}
		setManagedByLabel(desired)
		desired.Data = data
		return nil
	})
	return err
}

// startupRevisionAnnotation changes only for settings that Praxis cannot reload.
const startupRevisionAnnotation = "praxis.io/startup-revision"

func (r *ProxyReconciler) reconcileDeployment(ctx context.Context, proxy *praxisv1alpha1.Proxy, revision, cmName string, projections []sourceProjection, policyDocsCMName string, primary corev1.IPFamily, tokens []serviceAccountTokenPlan) error {
	desired := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      proxy.Name,
			Namespace: proxy.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, desired, func() error {
		if err := ensureControlledBy(desired, proxy, schema.GroupResource{Group: "apps", Resource: "deployments"}); err != nil {
			return err
		}
		if err := controllerutil.SetControllerReference(proxy, desired, r.Scheme); err != nil {
			return err
		}
		setManagedByLabel(desired)
		replicas := int32(1)
		if proxy.Spec.Replicas != nil {
			replicas = *proxy.Spec.Replicas
		}
		desired.Spec.Replicas = &replicas
		desired.Spec.Selector = &metav1.LabelSelector{
			MatchLabels: proxyLabels(proxy),
		}
		desired.Spec.Template = buildPodTemplate(proxy, revision, cmName, projections, policyDocsCMName, primary, tokens)
		return nil
	})
	return err
}

// deploymentRolledOut reports whether every pod the Deployment's spec
// calls for is running the latest template: the status has observed the
// current spec generation, and every replica is updated, present, and
// available. A Deployment the API server has not written any status
// onto yet (the zero value) reports false, matching a rollout that has
// not started. This is a prerequisite for deleting a ConfigMap an
// in-progress rollout's old pods might still have mounted — it does not
// by itself prove no old pod remains, only that the Deployment no
// longer schedules any.
func deploymentRolledOut(dep *appsv1.Deployment) bool {
	if dep.Status.ObservedGeneration < dep.Generation {
		return false
	}
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	return dep.Status.UpdatedReplicas == desired &&
		dep.Status.Replicas == desired &&
		dep.Status.AvailableReplicas == desired
}

// pruneOrphanConfigMaps deletes config ConfigMaps this proxy controls
// that are no longer the one it just published (keepName): the
// leftovers of a mount-layout change, which publishes under a new name
// rather than reusing the old one. Deletion is gated on the Deployment
// having fully rolled out (deploymentRolledOut): an orphan is kept
// until then, because a pod from the previous rollout generation can
// still have it mounted, and deleting it out from under a running pod
// would break that pod's config reload. The returned bool reports
// whether an orphan exists that this call did not delete, so the caller
// can schedule a follow-up check; full garbage collection — reclaiming
// every orphan regardless of age, and across proxy renames — is
// deferred to a later milestone.
func (r *ProxyReconciler) pruneOrphanConfigMaps(ctx context.Context, proxy *praxisv1alpha1.Proxy, keepNames ...string) (bool, error) {
	// The ownership watch already maintains this metadata informer. A typed
	// list would create a second informer retaining complete ConfigMap data.
	configMaps := metav1.PartialObjectMetadataList{}
	configMaps.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMapList"))
	if err := r.List(ctx, &configMaps, client.InNamespace(proxy.Namespace), client.MatchingLabels{managedByLabel: managedByValue}); err != nil {
		return false, fmt.Errorf("list configmaps: %w", err)
	}

	keep := make(map[string]bool, len(keepNames))
	for _, name := range keepNames {
		if name != "" {
			keep[name] = true
		}
	}
	// Both the layout-keyed config ConfigMaps and the layout-keyed policy
	// ConfigMaps leave a prior-revision name behind when the mount layout
	// changes; both are reclaimed here once the rollout onto the kept names has
	// converged.
	bases := []string{proxy.Name + "-config", proxy.Name + "-policies"}
	belongsToBase := func(name string) bool {
		for _, base := range bases {
			// Match the exact base and its layout-keyed revisions
			// (<base>-<hash>) only, never <base>foo (e.g. "-configmap-"
			// from M2 cross-namespace copies) which shares a prefix.
			if name == base || strings.HasPrefix(name, base+"-") {
				return true
			}
		}
		return false
	}
	var orphans []metav1.PartialObjectMetadata
	for _, cm := range configMaps.Items {
		if keep[cm.Name] {
			continue
		}
		if !belongsToBase(cm.Name) {
			continue
		}
		if !metav1.IsControlledBy(&cm, proxy) {
			continue
		}
		cm.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMap"))
		orphans = append(orphans, cm)
	}
	if len(orphans) == 0 {
		return false, nil
	}

	var deploy appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKeyFromObject(proxy), &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			// Nothing has been rolled out yet; nothing can be pruned yet
			// either.
			return true, nil
		}
		return false, fmt.Errorf("get deployment: %w", err)
	}
	if !deploymentRolledOut(&deploy) {
		return true, nil
	}

	for i := range orphans {
		if err := r.Delete(ctx, &orphans[i]); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("delete orphan configmap %s: %w", orphans[i].Name, err)
		}
	}
	return false, nil
}

// managedByLabel and managedByValue select the objects this
// controller owns; CacheOptions scopes the child informers on them.
const (
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "gateway-controller"
)

func proxyLabels(proxy *praxisv1alpha1.Proxy) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":     containerName,
		"app.kubernetes.io/instance": proxy.Name,
		managedByLabel:               managedByValue,
	}
}

// setManagedByLabel converges a child object onto the managed-by
// label the scoped child caches select on. It merges rather than
// replaces, so labels other actors placed on an owned child survive;
// the label itself is asserted, because an owned child without it is
// invisible to the child informers.
func setManagedByLabel(obj metav1.Object) {
	l := obj.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	l[managedByLabel] = managedByValue
	obj.SetLabels(l)
}

// buildPodTemplate returns the pod template for the Praxis Deployment.
// reconcileDeployment replaces the stored template wholesale, so every
// field the API server defaults on a stored pod template — pull policy
// and termination message on the container; restart policy, DNS
// policy, scheduler, termination grace period, security context, and
// volume defaultMode on the pod — is rendered here with the value the
// server defaults it to. An unrendered default would differ from the
// stored object on every reconcile and churn Deployment updates;
// TestReconcileProxy_UnchangedReconcileSkipsDeploymentUpdate simulates
// the server's defaulting and fails if an unchanged reconcile writes.
func buildPodTemplate(proxy *praxisv1alpha1.Proxy, revision, cmName string, projections []sourceProjection, policyDocsCMName string, primary corev1.IPFamily, tokens []serviceAccountTokenPlan) corev1.PodTemplateSpec {
	volumes, mounts := buildVolumes(proxy, cmName, projections, policyDocsCMName, tokens)
	gracePeriod := defaultTerminationGracePeriod
	container := corev1.Container{
		Name:                     containerName,
		Image:                    proxy.Spec.Image,
		Command:                  []string{containerName},
		Args:                     []string{"--config", configMountPath + "/" + configFileName},
		Ports:                    buildContainerPorts(proxy, primary),
		VolumeMounts:             mounts,
		Env:                      buildEnvVars(proxy),
		ReadinessProbe:           buildReadinessProbe(proxy, primary),
		ImagePullPolicy:          corev1.PullIfNotPresent,
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: proxyLabels(proxy),
			Annotations: map[string]string{
				startupRevisionAnnotation: revision,
			},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: proxy.Spec.ServiceAccountName,
			// The API server mirrors serviceAccountName into its deprecated alias.
			DeprecatedServiceAccount:      proxy.Spec.ServiceAccountName,
			Containers:                    []corev1.Container{container},
			Volumes:                       volumes,
			RestartPolicy:                 corev1.RestartPolicyAlways,
			DNSPolicy:                     corev1.DNSClusterFirst,
			TerminationGracePeriodSeconds: &gracePeriod,
			SchedulerName:                 corev1.DefaultSchedulerName,
			// The API server defaults an unset pod securityContext to
			// the empty value on the stored template; emit it explicitly
			// so an unchanged reconcile does not clear it and send a
			// Deployment update the API server only absorbs as a no-op.
			SecurityContext: &corev1.PodSecurityContext{},
		},
	}
}

func buildVolumes(proxy *praxisv1alpha1.Proxy, cmName string, projections []sourceProjection, policyDocsCMName string, tokens []serviceAccountTokenPlan) ([]corev1.Volume, []corev1.VolumeMount) {
	// The API server defaults an unset ConfigMap or Secret volume
	// defaultMode to 0644 on the stored template; emit it explicitly so
	// an unchanged reconcile does not clear it and send a Deployment
	// update the API server only absorbs as a no-op.
	defaultMode := new(int32(volumeDefaultMode))
	volumes := []corev1.Volume{{
		Name: configVolumeName,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: cmName},
				DefaultMode:          defaultMode,
			},
		},
	}}
	mounts := []corev1.VolumeMount{{
		Name:      configVolumeName,
		MountPath: configMountPath,
		ReadOnly:  true,
	}}

	for _, listener := range proxy.Spec.Listeners {
		if listener.TLS == nil {
			continue
		}
		volName := "tls-" + listener.Name
		volumes = append(volumes, corev1.Volume{
			Name: volName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  listener.TLS.CertificateRef.Name,
					DefaultMode: defaultMode,
				},
			},
		})
		mounts = append(mounts, corev1.VolumeMount{
			Name:      volName,
			MountPath: fmt.Sprintf("%s/%s", tlsMountPrefix, listener.Name),
			ReadOnly:  true,
		})
	}

	// One read-only volume per file projection, mounted at the source's
	// validated directory under the chain files root. A keyed projection
	// selects only its keys (each landing at its key name); a whole-source
	// projection mounts the entire Secret/ConfigMap.
	for _, proj := range projections {
		volName := projectionVolumeName(proj)
		var items []corev1.KeyToPath
		if !proj.WholeSource {
			items = make([]corev1.KeyToPath, 0, len(proj.Keys))
			for _, key := range proj.Keys {
				items = append(items, corev1.KeyToPath{Key: key, Path: key})
			}
		}
		var source corev1.VolumeSource
		switch proj.Kind {
		case sourceKindSecret:
			source = corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  proj.Source,
				DefaultMode: defaultMode,
				Items:       items,
			}}
		case sourceKindConfigMap:
			source = corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: proj.Source},
				DefaultMode:          defaultMode,
				Items:                items,
			}}
		}
		volumes = append(volumes, corev1.Volume{Name: volName, VolumeSource: source})
		mounts = append(mounts, corev1.VolumeMount{
			Name:      volName,
			MountPath: proj.Path,
			ReadOnly:  true,
		})
	}

	// One read-only volume whole-mounting the per-proxy policy documents
	// ConfigMap (no Items) at policyMountPath, present only when the proxy
	// references at least one Policy. A document edit that leaves the mount
	// layout unchanged reuses the same ConfigMap name and updates in place
	// (hot reload); a change that moves which file a pod mounts rolls onto a
	// new name (see policiesConfigMapName), as does crossing the has-policies
	// boundary.
	if policyDocsCMName != "" {
		volumes = append(volumes, corev1.Volume{
			Name: policyVolumeName,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: policyDocsCMName},
					DefaultMode:          defaultMode,
				},
			},
		})
		mounts = append(mounts, corev1.VolumeMount{
			Name:      policyVolumeName,
			MountPath: policyMountPath,
			ReadOnly:  true,
		})
	}
	for _, token := range tokens {
		volumes = append(volumes, token.Volume)
		mounts = append(mounts, token.Mount)
	}
	return volumes, mounts
}

// projectionVolumeName returns a deterministic, DNS-1123-label volume name
// for a file projection. The name hashes the projection's identity so it is
// stable across reconciles and distinct per source: (chain, source) is
// unique within a chain (planProjections rejects a same-name Secret and
// ConfigMap collision) and the chain differs across chains.
func projectionVolumeName(proj sourceProjection) string {
	// The NUL separator keeps distinct identities from colliding after
	// concatenation; the 12-hex digest keeps the name at 18 characters,
	// well under the 63-character DNS-1123 label limit.
	sum := sha256.Sum256([]byte(strings.Join(
		[]string{proj.Chain, string(proj.Kind), proj.Namespace, proj.Source}, "\x00")))
	return "files-" + hex.EncodeToString(sum[:])[:12]
}

// buildReadinessProbe gates pod readiness on Praxis actually serving.
// The metrics and health listener is optional. The probe uses a TCP
// connection to a listener the kubelet can reach through the pod IP
// (it dials the pod IP from the node): the first listener bound to a
// wildcard of the pod network's primary family. Listeners bound to
// specific addresses such as loopback, or to a wildcard of a family the
// pod IP does not have, cannot be reached, so the controller renders a
// dedicated wildcard-bound readiness listener into the config and the
// probe targets that instead. The port is referenced by name in both
// cases, so the wiring survives port renumbering; a replacement pod
// therefore stays unready during startup until Praxis has bound the
// listener and can accept traffic.
func buildReadinessProbe(proxy *praxisv1alpha1.Proxy, primary corev1.IPFamily) *corev1.Probe {
	if len(proxy.Spec.Listeners) == 0 {
		return nil
	}
	portName := listenerPortName(&proxy.Spec, readinessListenerBase)
	if reachable := podIPListener(&proxy.Spec, primary); reachable != nil {
		portName = reachable.Name
	}
	const (
		initialDelaySeconds = 5
		periodSeconds       = 5
		timeoutSeconds      = 2
		successThreshold    = 1
		failureThreshold    = 3
	)
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.FromString(portName),
			},
		},
		InitialDelaySeconds: initialDelaySeconds,
		PeriodSeconds:       periodSeconds,
		TimeoutSeconds:      timeoutSeconds,
		SuccessThreshold:    successThreshold,
		FailureThreshold:    failureThreshold,
	}
}

func buildContainerPorts(proxy *praxisv1alpha1.Proxy, primary corev1.IPFamily) []corev1.ContainerPort {
	ports := make([]corev1.ContainerPort, 0, len(proxy.Spec.Listeners))
	for _, listener := range proxy.Spec.Listeners {
		ports = append(ports, corev1.ContainerPort{
			Name:          listener.Name,
			ContainerPort: listener.Port,
			Protocol:      corev1.ProtocolTCP,
		})
	}
	// The metrics listener is scrape-relevant only when pod-network
	// consumers can reach it: a loopback bind answers nothing through the
	// pod IP. The named port gives scrapers and future NetworkPolicies a
	// stable reference that survives renumbering.
	if proxy.Spec.Admin != nil && proxy.Spec.Admin.MetricsAddress != "" {
		if parsed, err := parseAdminAddress(proxy.Spec.Admin.MetricsAddress); err == nil && podIPWildcard(parsed.Addr().AsSlice(), primary) {
			ports = append(ports, corev1.ContainerPort{
				Name:          listenerPortName(&proxy.Spec, metricsPortBase),
				ContainerPort: int32(parsed.Port()),
				Protocol:      corev1.ProtocolTCP,
			})
		}
	}
	// The readiness probe targets the controller-rendered readiness
	// listener when no spec listener is reachable through the pod IP;
	// declare its port so the probe's named reference resolves.
	if podIPListener(&proxy.Spec, primary) == nil {
		ports = append(ports, corev1.ContainerPort{
			Name:          listenerPortName(&proxy.Spec, readinessListenerBase),
			ContainerPort: readinessPort(&proxy.Spec),
			Protocol:      corev1.ProtocolTCP,
		})
	}
	return ports
}

func buildEnvVars(proxy *praxisv1alpha1.Proxy) []corev1.EnvVar {
	if len(proxy.Spec.SecretEnv) == 0 {
		return nil
	}
	envVars := make([]corev1.EnvVar, 0, len(proxy.Spec.SecretEnv))
	for _, secretEnv := range proxy.Spec.SecretEnv {
		envVars = append(envVars, corev1.EnvVar{
			Name: secretEnv.Name,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secretEnv.SecretRef.Name},
					Key:                  secretEnv.SecretRef.Key,
				},
			},
		})
	}
	return envVars
}

func (r *ProxyReconciler) reconcileService(ctx context.Context, proxy *praxisv1alpha1.Proxy) error {
	desired := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      proxy.Name,
			Namespace: proxy.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, desired, func() error {
		if err := ensureControlledBy(desired, proxy, schema.GroupResource{Group: "", Resource: "services"}); err != nil {
			return err
		}
		if err := controllerutil.SetControllerReference(proxy, desired, r.Scheme); err != nil {
			return err
		}
		setManagedByLabel(desired)
		desired.Spec.Selector = proxyLabels(proxy)
		desired.Spec.Type = serviceType(proxy)
		// On update, CreateOrUpdate has already fetched the stored
		// Service into desired, so its ports still carry the node
		// ports the API server allocated. Capture them before the
		// rebuild — a desired port list without them differs from the
		// stored Service on every reconcile and leans on the API
		// server's update-time stickiness to keep the allocation —
		// and carry them onto the rebuilt ports with matching names
		// while the desired type still allocates node ports. Leaving
		// the NodePort type (or never having used it) rebuilds the
		// ports unallocated, which clears node ports the API server
		// rejects on a ClusterIP Service.
		allocated := nodePortsByName(desired.Spec.Ports)
		desired.Spec.Ports = buildServicePorts(proxy)
		if serviceTypeAllocatesNodePorts(desired.Spec.Type) {
			retainNodePorts(desired.Spec.Ports, allocated)
		}
		families, familyPolicy := serviceIPFamilies(proxy)
		desired.Spec.IPFamilyPolicy = &familyPolicy
		// A nil family list asks the API server to allocate what the
		// cluster supports, so the field stays unset on create and is
		// never rewritten on update, where the families are immutable.
		if families != nil {
			desired.Spec.IPFamilies = families
		}
		return nil
	})
	return err
}

// serviceIPFamilies returns the address families the proxy's Service
// must allocate cluster IPs in, and the policy that requests them, so a
// published Service only carries traffic the proxy's application
// listeners can accept.
//
// A listener binds IPv4 unless it names an IPv6 address: the spec default
// (and the renderer's default bind) is the IPv4 wildcard, which never
// accepts a connection to an IPv6 address, while the IPv6 wildcard ::
// accepts both families. The Service therefore follows the listeners.
// IPv4-only and IPv6-only binds keep their family explicitly — today's
// behavior on IPv4 clusters, and a compatible choice on dual-stack
// clusters whose primary family is IPv6, where a defaulted Service would
// be unreachable for the default binds.
//
// Listeners that each accept both families (the IPv6 wildcard) are
// unconstrained: the Service requests PreferDualStack and leaves the
// families unset, so the API server allocates what the cluster supports —
// both on dual-stack clusters, the one available family on single-family
// clusters, instead of rejecting the Service for requesting a family the
// cluster cannot allocate.
//
// A mix of IPv4-only and IPv6-only listeners leaves no single family that
// serves every listener, so the Service must carry both and requests them
// explicitly; single-family clusters reject it rather than publish a
// Service half the listeners cannot accept. A proxy without listeners
// keeps the explicit IPv4 default the controller has always published.
func serviceIPFamilies(proxy *praxisv1alpha1.Proxy) ([]corev1.IPFamily, corev1.IPFamilyPolicy) {
	if len(proxy.Spec.Listeners) == 0 {
		return []corev1.IPFamily{corev1.IPv4Protocol}, corev1.IPFamilyPolicySingleStack
	}
	onlyV4, onlyV6 := false, false
	for i := range proxy.Spec.Listeners {
		v4, v6 := listenerBindFamilies(proxy.Spec.Listeners[i].BindAddress)
		onlyV4, onlyV6 = onlyV4 || (v4 && !v6), onlyV6 || (v6 && !v4)
	}
	switch {
	case onlyV4 && onlyV6:
		return []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol}, corev1.IPFamilyPolicyPreferDualStack
	case onlyV6:
		return []corev1.IPFamily{corev1.IPv6Protocol}, corev1.IPFamilyPolicySingleStack
	case onlyV4:
		return []corev1.IPFamily{corev1.IPv4Protocol}, corev1.IPFamilyPolicySingleStack
	default:
		return nil, corev1.IPFamilyPolicyPreferDualStack
	}
}

// retainedFamilyConflict reports a spec whose Service family request
// cannot be met by the existing Service. The request is the family set
// serviceIPFamilies computes and reconcileService writes, so the two
// stay consistent: a spec that keeps requesting exactly the allocated
// families never conflicts — including mixed single-family binds,
// where each family serves only the listeners that accept it and the
// dual-stack Service carries traffic for both. Service IP families are
// immutable, so a request that changes the allocated set — dropping a
// family the Service retains, or adding one it lacks — can never be
// published while that Service exists; the caller rejects the change
// before publishing configuration or workloads. A spec that leaves the
// families for the cluster to choose accepts any allocation, and a
// Service with no allocated families constrains nothing. Existing Services
// not controlled by the Proxy are left to reconcileService's ownership guard.
func retainedFamilyConflict(proxy *praxisv1alpha1.Proxy, svc *corev1.Service) error {
	if !svc.CreationTimestamp.IsZero() && !metav1.IsControlledBy(svc, proxy) {
		return nil
	}
	if len(svc.Spec.IPFamilies) == 0 {
		return nil
	}
	desired, _ := serviceIPFamilies(proxy)
	if desired == nil || slices.Equal(desired, svc.Spec.IPFamilies) {
		return nil
	}
	dropped := familiesOnlyIn(svc.Spec.IPFamilies, desired)
	added := familiesOnlyIn(desired, svc.Spec.IPFamilies)
	var conflicts []string
	for i := range proxy.Spec.Listeners {
		listener := &proxy.Spec.Listeners[i]
		acceptsV4, acceptsV6 := listenerBindFamilies(listener.BindAddress)
		bind := "0.0.0.0" // the spec default for an unset bind
		if listener.BindAddress != nil {
			bind = *listener.BindAddress
		}
		for _, family := range dropped {
			if (family == corev1.IPv4Protocol && !acceptsV4) || (family == corev1.IPv6Protocol && !acceptsV6) {
				conflicts = append(conflicts, fmt.Sprintf("listener %q binds %s, which does not accept %s", listener.Name, bind, family))
			}
		}
		for _, family := range added {
			if (family == corev1.IPv4Protocol && acceptsV4 && !acceptsV6) || (family == corev1.IPv6Protocol && acceptsV6 && !acceptsV4) {
				conflicts = append(conflicts, fmt.Sprintf("listener %q binds %s, which requires %s", listener.Name, bind, family))
			}
		}
	}
	if len(conflicts) == 0 {
		// Every dropped or added family has a listener that no longer
		// accepts it or now requires it, except a spec whose listeners
		// were removed entirely; name the difference anyway so the
		// condition always explains the conflict.
		conflicts = append(conflicts, fmt.Sprintf("the spec requests %s while no listener binds them", familyList(desired)))
	}
	return fmt.Errorf("the Service %s/%s retains %s, but the proxy requests %s (%s); Service IP families are immutable, so revert the bindAddress or delete the Service to reallocate",
		svc.Namespace, svc.Name, familyList(svc.Spec.IPFamilies), familyList(desired), strings.Join(conflicts, "; "))
}

// familiesOnlyIn returns the families of a that b does not contain.
func familiesOnlyIn(a, b []corev1.IPFamily) []corev1.IPFamily {
	var only []corev1.IPFamily
	for _, family := range a {
		if !slices.Contains(b, family) {
			only = append(only, family)
		}
	}
	return only
}

// familyList renders families for a condition message.
func familyList(families []corev1.IPFamily) string {
	parts := make([]string, 0, len(families))
	for _, family := range families {
		parts = append(parts, string(family))
	}
	return strings.Join(parts, ", ")
}

// listenerBindFamilies reports which address families a listener's bind
// address accepts. A nil bind renders as the IPv4 wildcard. An unparseable
// bind cannot name an IPv6 address, so it is treated like the IPv4 default
// rather than pinning the Service to a family the listener may not accept.
func listenerBindFamilies(bind *string) (v4, v6 bool) {
	if bind == nil {
		return true, false
	}
	ip := net.ParseIP(*bind)
	switch {
	case ip == nil, ip.To4() != nil:
		return true, false
	case ip.IsUnspecified():
		return true, true
	default:
		return false, true
	}
}

func serviceType(proxy *praxisv1alpha1.Proxy) corev1.ServiceType {
	if proxy.Spec.Service != nil && proxy.Spec.Service.Type != nil {
		return corev1.ServiceType(*proxy.Spec.Service.Type)
	}
	return corev1.ServiceTypeClusterIP
}

func buildServicePorts(proxy *praxisv1alpha1.Proxy) []corev1.ServicePort {
	ports := make([]corev1.ServicePort, 0, len(proxy.Spec.Listeners))
	for _, listener := range proxy.Spec.Listeners {
		ports = append(ports, corev1.ServicePort{
			Name:       listener.Name,
			Port:       listener.Port,
			TargetPort: intstr.FromString(listener.Name),
			Protocol:   corev1.ProtocolTCP,
		})
	}
	return ports
}

// serviceTypeAllocatesNodePorts reports whether the API server
// allocates node ports for Services of the type.
func serviceTypeAllocatesNodePorts(serviceType corev1.ServiceType) bool {
	return serviceType == corev1.ServiceTypeNodePort || serviceType == corev1.ServiceTypeLoadBalancer
}

// nodePortsByName maps port name to the node port the API server
// allocated for it.
func nodePortsByName(ports []corev1.ServicePort) map[string]int32 {
	allocated := make(map[string]int32, len(ports))
	for _, port := range ports {
		if port.NodePort > 0 {
			allocated[port.Name] = port.NodePort
		}
	}
	return allocated
}

// retainNodePorts carries allocated node ports onto rebuilt ports with
// matching names, keeping the allocations stable across reconciles.
// Ports without a matching allocation — added or renamed listeners, or
// a switch to a type without node ports — stay unallocated for the API
// server to assign or clear.
func retainNodePorts(ports []corev1.ServicePort, allocated map[string]int32) {
	for i := range ports {
		if nodePort, ok := allocated[ports[i].Name]; ok {
			ports[i].NodePort = nodePort
		}
	}
}

func (r *ProxyReconciler) updateReadyStatus(ctx context.Context, proxy *praxisv1alpha1.Proxy) error {
	var deploy appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKeyFromObject(proxy), &deploy); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get deployment: %w", err)
		}
		return setDeploymentReadyStatus(proxy, nil)
	}
	return setDeploymentReadyStatus(proxy, &deploy)
}

type reconcileStatusObservation struct {
	readyPersisted    bool
	blockedCondition  string
	published         bool
	projectionFailure string
	skip              bool
}

func (r *ProxyReconciler) refreshReconcileStatus(ctx context.Context, proxy *praxisv1alpha1.Proxy, observation reconcileStatusObservation) error {
	if observation.skip {
		return nil
	}
	var readyErr error
	if !observation.readyPersisted {
		readyErr = r.refreshBlockedReadyStatus(ctx, proxy, observation.blockedCondition)
	}
	tokenErr := r.refreshTokenProjectionStatus(ctx, proxy, observation.published, observation.projectionFailure)
	return errors.Join(readyErr, tokenErr)
}

// refreshBlockedReadyStatus observes the workload even when publication stops
// early. Read the persisted Proxy so this patch preserves the failure status.
func (r *ProxyReconciler) refreshBlockedReadyStatus(ctx context.Context, reconciled *praxisv1alpha1.Proxy, blockedCondition string) error {
	var proxy praxisv1alpha1.Proxy
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(reconciled), &proxy); err != nil {
		return client.IgnoreNotFound(err)
	}
	if proxy.UID != reconciled.UID {
		return nil
	}
	var deploy appsv1.Deployment
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(&proxy), &deploy)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get deployment for blocked readiness: %w", err)
	}
	var observed *appsv1.Deployment
	if err == nil {
		if !ownedByProxy(&deploy, &proxy) {
			return nil
		}
		observed = &deploy
	}
	err = nil
	before := proxy.DeepCopy()
	// Validation owns all four conditions, but the replica count remains an
	// independent observation even when the spec cannot be rendered.
	if len(validateProxySpec(&proxy.Spec)) > 0 {
		proxy.Status.ServingReplicas = 0
		if observed != nil {
			proxy.Status.ServingReplicas = observed.Status.ReadyReplicas
		}
	} else {
		err = setDeploymentReadyStatus(&proxy, observed)
		ready := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
		// A False condition can describe nonblocking diagnostics. Only the
		// reconcile path that persisted an actual blocker supplies its type.
		// Recompute from the base observation so context cannot accumulate or
		// survive recovery, and do not attribute a prior generation's blocker.
		blocked := apimeta.FindStatusCondition(proxy.Status.Conditions, blockedCondition)
		if err == nil && ready != nil && proxy.Generation == reconciled.Generation && blocked != nil && blocked.Status == metav1.ConditionFalse && blocked.ObservedGeneration == proxy.Generation {
			ready.Message += fmt.Sprintf(". Configuration publication is blocked by %s=False (%s); ", blocked.Type, blocked.Reason)
			if ready.Status == metav1.ConditionTrue {
				ready.Message += "the ready workload matches the requested startup settings, which does not confirm the latest filter configuration is active"
			} else {
				ready.Message += "resolve the publication failure before further workload changes can be applied"
			}
		}
	}
	if !apiequality.Semantic.DeepEqual(before.Status, proxy.Status) {
		patchErr := r.Status().Patch(ctx, &proxy, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		err = errors.Join(err, patchErr)
	}
	return err
}

func setDeploymentReadyStatus(proxy *praxisv1alpha1.Proxy, deploy *appsv1.Deployment) error {
	if deploy == nil {
		proxy.Status.ServingReplicas = 0
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             "NoReadyReplicas",
			Message:            "Deployment not found",
			ObservedGeneration: proxy.Generation,
		})
		return nil
	}
	proxy.Status.ServingReplicas = deploy.Status.ReadyReplicas

	desired := int32(1)
	if proxy.Spec.Replicas != nil {
		desired = *proxy.Spec.Replicas
	}
	startupRevision, err := computeStartupRevision(&proxy.Spec)
	if err != nil {
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             "RollingOut",
			Message:            "Cannot determine the desired startup revision",
			ObservedGeneration: proxy.Generation,
		})
		return err
	}
	rolloutComplete := deploy.Spec.Replicas != nil && *deploy.Spec.Replicas == desired &&
		deploy.Spec.Template.Annotations[startupRevisionAnnotation] == startupRevision &&
		deploy.Status.ObservedGeneration >= deploy.Generation &&
		deploy.Status.UpdatedReplicas == desired &&
		deploy.Status.ReadyReplicas == desired &&
		deploy.Status.UnavailableReplicas == 0 &&
		hasDesiredTokenProjections(deploy, &proxy.Spec)
	rolloutFailure := ""
	if deploy.Status.ObservedGeneration >= deploy.Generation && slices.ContainsFunc(deploy.Status.Conditions, func(condition appsv1.DeploymentCondition) bool {
		return condition.Type == appsv1.DeploymentProgressing && condition.Status == corev1.ConditionFalse && condition.Reason == "ProgressDeadlineExceeded"
	}) {
		rolloutFailure = ". Deployment progress deadline exceeded"
	}

	switch {
	case rolloutComplete:
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeReady,
			Status:             metav1.ConditionTrue,
			Reason:             "DeploymentReady",
			Message:            fmt.Sprintf("%d/%d replicas ready", deploy.Status.ReadyReplicas, desired),
			ObservedGeneration: proxy.Generation,
		})
	case deploy.Status.ReadyReplicas == 0:
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             "NoReadyReplicas",
			Message:            fmt.Sprintf("0/%d replicas ready", desired) + rolloutFailure,
			ObservedGeneration: proxy.Generation,
		})
	default:
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             "RollingOut",
			Message:            fmt.Sprintf("%d/%d updated, %d/%d ready", deploy.Status.UpdatedReplicas, desired, deploy.Status.ReadyReplicas, desired) + rolloutFailure,
			ObservedGeneration: proxy.Generation,
		})
	}
	return nil
}

// Withdrawal can remove a projection without changing the startup annotation.
// A restored declaration is ready only once its volume and mount exist again.
func hasDesiredTokenProjections(deploy *appsv1.Deployment, spec *praxisv1alpha1.ProxySpec) bool {
	tokens, err := planServiceAccountTokens(spec.ServiceAccountTokens)
	if err != nil {
		return false
	}
	if len(tokens) == 0 {
		return true
	}
	volumes := make(map[string]corev1.Volume, len(deploy.Spec.Template.Spec.Volumes))
	for _, volume := range deploy.Spec.Template.Spec.Volumes {
		volumes[volume.Name] = volume
	}
	mounts := make(map[string][]corev1.VolumeMount)
	for _, container := range deploy.Spec.Template.Spec.Containers {
		if container.Name == containerName {
			for _, mount := range container.VolumeMounts {
				mounts[mount.Name] = append(mounts[mount.Name], mount)
			}
			break
		}
	}
	for _, token := range tokens {
		volume, hasVolume := volumes[token.Volume.Name]
		hasMount := slices.ContainsFunc(mounts[token.Mount.Name], func(mount corev1.VolumeMount) bool {
			return apiequality.Semantic.DeepEqual(mount, token.Mount)
		})
		if !hasVolume || !hasMount || !apiequality.Semantic.DeepEqual(volume, token.Volume) {
			return false
		}
	}
	return true
}

func (r *ProxyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&praxisv1alpha1.Proxy{}, builder.WithPredicates(ignoreStatusOnlyProxyUpdates())).
		Owns(&corev1.ConfigMap{}, builder.OnlyMetadata).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Watches(&praxisv1alpha1.Policy{}, &handler.Funcs{
			CreateFunc: r.enqueuePolicyCreateProxies,
			UpdateFunc: r.enqueuePolicyUpdateProxies,
			DeleteFunc: r.enqueuePolicyDeleteProxies,
		}).
		// User-owned sources have no owner reference to enqueue consumers.
		// Metadata resource versions signal changes without caching contents;
		// source and TLS indexes bound fan-out.
		WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.mapSecretToProxies),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		WatchesMetadata(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.mapConfigMapToProxies),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		// Same rationale for ServiceAccounts: the watch retains only metadata;
		// IndexServiceAccountRef bounds
		// the fan-out to proxies that reference the changed account.
		WatchesMetadata(&corev1.ServiceAccount{}, handler.EnqueueRequestsFromMapFunc(r.mapServiceAccountToProxies)).
		Complete(r)
}

// mapSecretToProxies maps Secret metadata events to file and TLS consumers.
func (r *ProxyReconciler) mapSecretToProxies(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.mapFileSourceToProxies(ctx, obj, sourceKindSecret)
}

// mapServiceAccountToProxies returns the proxies whose spec explicitly
// selects the ServiceAccount the event carries. The index key is
// "namespace/name", so only same-namespace proxies are returned.
func (r *ProxyReconciler) mapServiceAccountToProxies(ctx context.Context, obj client.Object) []reconcile.Request {
	saKey := client.ObjectKeyFromObject(obj).String()
	var proxies praxisv1alpha1.ProxyList
	if err := r.List(ctx, &proxies, client.MatchingFields{IndexServiceAccountRef: saKey}); err != nil {
		log.FromContext(ctx).Error(err, "list proxies referencing service account", "serviceAccount", saKey)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(proxies.Items))
	for i := range proxies.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: proxies.Items[i].Namespace,
				Name:      proxies.Items[i].Name,
			},
		})
	}
	return requests
}

// ignoreStatusOnlyProxyUpdates skips reconciles for Proxy updates that
// changed only status: reconciling the controller's own status write
// just repeats the same render against unchanged inputs. Spec and
// other metadata changes still pass through, as does the periodic
// resync — it carries the same object on both sides, so it is matched
// on resourceVersion rather than filtered as an unchanged object.
func ignoreStatusOnlyProxyUpdates() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldProxy, oldOK := e.ObjectOld.(*praxisv1alpha1.Proxy)
			newProxy, newOK := e.ObjectNew.(*praxisv1alpha1.Proxy)
			if !oldOK || !newOK {
				return true
			}
			if oldProxy.ResourceVersion == newProxy.ResourceVersion {
				return true
			}
			return !statusOnlyProxyUpdate(oldProxy, newProxy)
		},
	}
}

// statusOnlyProxyUpdate reports whether an update changed only the
// proxy's status.
//
// Proxy models status as a subresource, so the API server bumps
// generation on writes to spec and on nothing else: an unchanged
// generation rules out a spec change without walking the filter
// chains. What remains is metadata — labels, annotations, finalizers,
// owner references, a deletion timestamp — compared with the two
// fields every write touches zeroed. This runs on every Proxy update
// event the informer delivers, so it compares metadata in place
// rather than deep-copying the object to clear its status.
func statusOnlyProxyUpdate(oldProxy, newProxy *praxisv1alpha1.Proxy) bool {
	if oldProxy.Generation != newProxy.Generation {
		return false
	}
	// Shallow struct copies: the assignments below rebind the copies'
	// own fields, and nothing here mutates the maps and slices the
	// copies share with the informer's objects.
	oldMeta, newMeta := oldProxy.ObjectMeta, newProxy.ObjectMeta
	oldMeta.ResourceVersion, newMeta.ResourceVersion = "", ""
	oldMeta.ManagedFields, newMeta.ManagedFields = nil, nil
	return apiequality.Semantic.DeepEqual(oldMeta, newMeta)
}

// enqueuePolicyCreateProxies maps a Policy create event to the
// proxies referencing the policy. A deleted and recreated policy is
// replaced, not updated: the replacement is announced only by a
// create event, so referencing proxies must be enqueued to render
// the new incarnation's document and record its UID. The same
// mapping picks up proxies referencing a policy that did not exist
// when they last rendered.
func (r *ProxyReconciler) enqueuePolicyCreateProxies(ctx context.Context, e event.CreateEvent, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	policy, ok := e.Object.(*praxisv1alpha1.Policy)
	if !ok {
		return
	}
	for _, req := range r.referencingProxies(ctx, policy) {
		queue.Add(req)
	}
}

// enqueuePolicyDeleteProxies maps a Policy delete event to the proxies
// whose published configuration still renders it. The policy's own
// bookkeeping dies with it, but the proxy side outlives the deletion:
// its ConfigMap still embeds the document and its status still reports
// Accepted=True, and no other watch enqueues it. Each enqueued proxy
// re-renders, fails on the missing reference and reports
// ConfigRenderError while the last valid configuration stays
// published. A delete and recreate can surface that state in between,
// though one close enough together is collapsed by the workqueue into
// a single reconcile that sees only the replacement. IndexPolicyRef
// indexes Proxy objects, so it still resolves once the Policy is gone.
func (r *ProxyReconciler) enqueuePolicyDeleteProxies(ctx context.Context, e event.DeleteEvent, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	policy, ok := e.Object.(*praxisv1alpha1.Policy)
	if !ok {
		return
	}
	for _, req := range r.referencingProxies(ctx, policy) {
		queue.Add(req)
	}
}

// enqueuePolicyUpdateProxies maps a Policy update event to the proxies
// that must reconcile because of it.
func (r *ProxyReconciler) enqueuePolicyUpdateProxies(ctx context.Context, e event.UpdateEvent, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	oldPolicy, oldOK := e.ObjectOld.(*praxisv1alpha1.Policy)
	newPolicy, newOK := e.ObjectNew.(*praxisv1alpha1.Policy)
	if !oldOK || !newOK {
		return
	}
	for _, req := range r.mapPolicyUpdateToProxies(ctx, oldPolicy, newPolicy) {
		queue.Add(req)
	}
}

// mapPolicyUpdateToProxies returns the proxies to reconcile for a
// policy update:
//
//   - A spec change (generation bump) enqueues every proxy that
//     currently references the policy, so their renders pick up the
//     new document.
//   - A ProgrammedBy membership change enqueues only the proxies whose
//     membership changed. The bookkeeping lists tracked policies
//     through the cache, so a tracking write can land after the
//     reconciling proxy has already missed it; the delayed observation
//     of that write re-enqueues the proxy to clean up after itself.
//   - Unrelated status changes enqueue nothing.
//
// One informer update can combine a spec change with a membership
// change, so the branches are evaluated independently. A proxy can
// land in both sets; the workqueue deduplicates identical requests.
func (r *ProxyReconciler) mapPolicyUpdateToProxies(ctx context.Context, oldPolicy, newPolicy *praxisv1alpha1.Policy) []reconcile.Request {
	var requests []reconcile.Request
	if newPolicy.Generation != oldPolicy.Generation {
		requests = append(requests, r.referencingProxies(ctx, newPolicy)...)
	}
	for _, key := range programmedByDifference(oldPolicy.Status.ProgrammedBy, newPolicy.Status.ProgrammedBy) {
		if nn, ok := parseProxyKey(key); ok {
			requests = append(requests, reconcile.Request{NamespacedName: nn})
		}
	}
	return requests
}

// referencingProxies returns a request for every proxy whose filter
// chains currently reference the policy.
func (r *ProxyReconciler) referencingProxies(ctx context.Context, policy *praxisv1alpha1.Policy) []reconcile.Request {
	policyKey := client.ObjectKeyFromObject(policy).String()
	var proxies praxisv1alpha1.ProxyList
	if err := r.List(ctx, &proxies, client.MatchingFields{IndexPolicyRef: policyKey}); err != nil {
		log.FromContext(ctx).Error(err, "list proxies referencing policy", "policy", policyKey)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(proxies.Items))
	for i := range proxies.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: proxies.Items[i].Namespace,
				Name:      proxies.Items[i].Name,
			},
		})
	}
	return requests
}

// programmedByDifference returns the entries whose membership differs
// between two ProgrammedBy lists.
func programmedByDifference(oldEntries, newEntries []string) []string {
	inOld := make(map[string]bool, len(oldEntries))
	for _, entry := range oldEntries {
		inOld[entry] = true
	}
	inNew := make(map[string]bool, len(newEntries))
	for _, entry := range newEntries {
		inNew[entry] = true
	}
	var diff []string
	for _, entry := range oldEntries {
		if !inNew[entry] {
			diff = append(diff, entry)
		}
	}
	for _, entry := range newEntries {
		if !inOld[entry] {
			diff = append(diff, entry)
		}
	}
	return diff
}

// parseProxyKey splits a "{namespace}/{name}" ProgrammedBy entry.
// Status is user-writable, so malformed entries are skipped rather
// than enqueued.
func parseProxyKey(key string) (types.NamespacedName, bool) {
	namespace, name, found := strings.Cut(key, "/")
	if !found || namespace == "" || name == "" || strings.Contains(name, "/") {
		return types.NamespacedName{}, false
	}
	return types.NamespacedName{Namespace: namespace, Name: name}, true
}
