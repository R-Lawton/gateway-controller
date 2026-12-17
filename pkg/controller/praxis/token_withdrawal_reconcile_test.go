package praxis

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type withdrawalGateCase struct {
	name, condition, reason, message, fault string
	blockedBy                               string
	automount                               *bool
	edit                                    func(*praxisv1alpha1.Proxy, *praxisv1alpha1.Policy)
}

func TestWithdrawalBeforeReconcileGates(t *testing.T) {
	for _, tc := range []withdrawalGateCase{
		{name: "invalid config", condition: "Accepted", reason: "ValidationError", edit: func(p *praxisv1alpha1.Proxy, _ *praxisv1alpha1.Policy) {
			p.Spec.FilterChains[0].Filters = append(p.Spec.FilterChains[0].Filters, p.Spec.FilterChains[0].Filters[0])
		}},
		{name: "malformed policy", condition: "Accepted", reason: "ConfigRenderError", blockedBy: "Accepted=False (ConfigRenderError)", automount: new(false), edit: func(_ *praxisv1alpha1.Proxy, p *praxisv1alpha1.Policy) { p.Spec.Document = "broken: [" }},
		{name: "missing policy", condition: "Accepted", reason: "ConfigRenderError", blockedBy: "Accepted=False (ConfigRenderError)", fault: "missing policy", automount: new(true)},
		{name: "missing service account", condition: "ResolvedRefs", reason: "UnresolvedRefs", blockedBy: "ResolvedRefs=False (UnresolvedRefs)", message: "serviceaccount", fault: "missing account"},
		{name: "missing secret", condition: "ResolvedRefs", reason: "UnresolvedRefs", blockedBy: "ResolvedRefs=False (UnresolvedRefs)", message: "secret", edit: func(p *praxisv1alpha1.Proxy, _ *praxisv1alpha1.Policy) {
			p.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: "missing"}}
		}},
		{name: "missing configmap", condition: "ResolvedRefs", reason: "UnresolvedRefs", blockedBy: "ResolvedRefs=False (UnresolvedRefs)", message: "configmap", edit: func(p *praxisv1alpha1.Proxy, _ *praxisv1alpha1.Policy) {
			f := p.Spec.FilterChains[0].Filters[0].InlineFilter
			f.Files = append(f.Files, praxisv1alpha1.FileReference{Name: "ca", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "missing"}})
		}},
		{name: "native output too large", condition: "Programmed", reason: "ConfigMapSizeLimitExceeded", blockedBy: "Programmed=False (ConfigMapSizeLimitExceeded)", message: "native configuration", edit: func(p *praxisv1alpha1.Proxy, _ *praxisv1alpha1.Policy) {
			p.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"payload":"` + strings.Repeat("x", corev1.MaxSecretSize) + `"}`)}
		}},
		{name: "policy output too large", condition: "Programmed", reason: "ConfigMapSizeLimitExceeded", blockedBy: "Programmed=False (ConfigMapSizeLimitExceeded)", message: "policy documents", edit: func(_ *praxisv1alpha1.Proxy, p *praxisv1alpha1.Policy) {
			p.Spec.Document = sizedPolicyDocument(corev1.MaxSecretSize + 1)
		}},
		{name: "cluster family read", fault: "cluster family"},
		{name: "retained service family", condition: "Programmed", reason: "ServiceFamilyConflict", blockedBy: "Programmed=False (ServiceFamilyConflict)", fault: "family conflict"},
		{name: "config publication", condition: "Programmed", reason: "ConfigMapPublicationFailed", blockedBy: "Programmed=False (ConfigMapPublicationFailed)", message: "configmap", fault: "config publication"},
		{name: "last declaration and identity", condition: "Accepted", reason: "ValidationError", edit: func(p *praxisv1alpha1.Proxy, _ *praxisv1alpha1.Policy) {
			p.Spec.ServiceAccountName = ""
			p.Spec.FilterChains[0].Filters = append(p.Spec.FilterChains[0].Filters, p.Spec.FilterChains[0].Filters[0])
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			scheme := proxyTestScheme(t)
			proxy := guardTestProxy()
			proxy.Generation = 1
			proxy.Spec.ServiceAccountName = "caller"
			proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "remove"}}
			proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, praxisv1alpha1.FilterEntry{Name: "guard", Ref: &praxisv1alpha1.FilterReference{Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "guard"}})
			policy := guardPolicy("payload: initial\n")
			account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "caller", Namespace: proxy.Namespace}}
			fault := ""
			injected := errors.New("injected read or publication failure")
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, policy, account).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if fault == "cluster family" && key.Namespace == "default" && key.Name == "kubernetes" {
						if _, ok := obj.(*corev1.Service); ok {
							return injected
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if fault == "config publication" {
						if _, ok := obj.(*corev1.ConfigMap); ok {
							return injected
						}
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			key := client.ObjectKeyFromObject(proxy)
			req := ctrl.Request{NamespacedName: key}
			if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeSucceeded {
				t.Fatalf("baseline outcome %q: %v", outcome, err)
			}
			makeWithdrawalBaselineReady(t, cl, r, req)
			if err := cl.Get(ctx, key, proxy); err != nil {
				t.Fatal(err)
			}
			published := proxy.Status.PublishedRevision
			if published == "" {
				t.Fatal("baseline did not publish")
			}
			var before appsv1.Deployment
			if err := cl.Get(ctx, key, &before); err != nil {
				t.Fatal(err)
			}
			before.Spec.Template.Spec.AutomountServiceAccountToken = tc.automount
			before.Spec.Template.Spec.Volumes = append(before.Spec.Template.Spec.Volumes, corev1.Volume{Name: "default-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}}, {ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}}}}}}})
			before.Spec.Template.Spec.Containers[0].VolumeMounts = append(before.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "default-token", MountPath: "/default"})
			if err := cl.Update(ctx, &before); err != nil {
				t.Fatal(err)
			}
			if err := cl.Get(ctx, key, &before); err != nil {
				t.Fatal(err)
			}
			var mapsBefore corev1.ConfigMapList
			if err := cl.List(ctx, &mapsBefore, client.InNamespace(proxy.Namespace)); err != nil {
				t.Fatal(err)
			}
			proxy.Spec.ServiceAccountTokens = nil
			proxy.Generation++
			if err := cl.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
				t.Fatal(err)
			}
			if tc.edit != nil {
				tc.edit(proxy, policy)
			}
			if err := cl.Update(ctx, proxy); err != nil {
				t.Fatal(err)
			}
			switch tc.fault {
			case "missing policy":
				if err := cl.Delete(ctx, policy); err != nil {
					t.Fatal(err)
				}
			case "missing account":
				if err := cl.Delete(ctx, account); err != nil {
					t.Fatal(err)
				}
			case "family conflict":
				var svc corev1.Service
				if err := cl.Get(ctx, key, &svc); err != nil {
					t.Fatal(err)
				}
				svc.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv6Protocol}
				if err := cl.Update(ctx, &svc); err != nil {
					t.Fatal(err)
				}
			default:
				if tc.edit != nil {
					if err := cl.Update(ctx, policy); err != nil {
						t.Fatal(err)
					}
				}
			}
			fault = tc.fault
			assertWithdrawalGate(t, tc, r, cl, scheme, req, proxy, before, mapsBefore, published, injected)
		})
	}
}

func makeWithdrawalBaselineReady(t *testing.T, cl client.Client, r *ProxyReconciler, req ctrl.Request) {
	t.Helper()
	ctx := t.Context()
	var deployment appsv1.Deployment
	if err := cl.Get(ctx, req.NamespacedName, &deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}
	if err := cl.Status().Update(ctx, &deployment); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeSucceeded {
		t.Fatalf("healthy outcome %q: %v", outcome, err)
	}
	var proxy praxisv1alpha1.Proxy
	if err := cl.Get(ctx, req.NamespacedName, &proxy); err != nil {
		t.Fatal(err)
	}
	ready := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || proxy.Status.ServingReplicas != 1 {
		t.Fatalf("baseline ready = %+v, serving = %d", ready, proxy.Status.ServingReplicas)
	}
}

func assertWithdrawalGate(t *testing.T, tc withdrawalGateCase, r *ProxyReconciler, cl client.Client, scheme *runtime.Scheme, req ctrl.Request, proxy *praxisv1alpha1.Proxy, before appsv1.Deployment, mapsBefore corev1.ConfigMapList, published string, injected error) {
	t.Helper()
	ctx := t.Context()
	key := client.ObjectKeyFromObject(proxy)
	for attempt := range 3 {
		if attempt == 1 {
			var deployment appsv1.Deployment
			if err := cl.Get(ctx, key, &deployment); err != nil {
				t.Fatal(err)
			}
			deployment.Status.ReadyReplicas = 0
			deployment.Status.UpdatedReplicas = 0
			deployment.Status.UnavailableReplicas = 1
			if err := cl.Status().Update(ctx, &deployment); err != nil {
				t.Fatal(err)
			}
			before.ResourceVersion = deployment.ResourceVersion
		}
		if attempt == 2 {
			r = &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		}
		_, outcome, err := r.reconcile(ctx, req)
		if tc.fault == "cluster family" || tc.fault == "config publication" {
			if !errors.Is(err, injected) {
				t.Fatalf("outcome %q error %v", outcome, err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		var current praxisv1alpha1.Proxy
		if err := cl.Get(ctx, key, &current); err != nil {
			t.Fatal(err)
		}
		if tc.condition != "" {
			cond := apimeta.FindStatusCondition(current.Status.Conditions, tc.condition)
			if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != tc.reason || !strings.Contains(strings.ToLower(cond.Message), tc.message) {
				t.Fatalf("outcome %q condition %+v", outcome, cond)
			}
		}
		if current.Status.PublishedRevision != published {
			t.Fatal("published revision changed")
		}
		assertBlockedReadiness(t, tc, &current, attempt)
		assertProgrammedRetained(t, tc, proxy, &current)
		var after appsv1.Deployment
		if err := cl.Get(ctx, key, &after); err != nil {
			t.Fatal(err)
		}
		plans, err := planServiceAccountTokens([]praxisv1alpha1.ServiceAccountToken{{Name: "remove"}})
		if err != nil {
			t.Fatal(err)
		}
		want := before.DeepCopy()
		vols := want.Spec.Template.Spec.Volumes[:0]
		for _, v := range want.Spec.Template.Spec.Volumes {
			if v.Name != plans[0].Volume.Name {
				vols = append(vols, v)
			}
		}
		want.Spec.Template.Spec.Volumes = vols
		mounts := want.Spec.Template.Spec.Containers[0].VolumeMounts[:0]
		for _, m := range want.Spec.Template.Spec.Containers[0].VolumeMounts {
			if m.Name != plans[0].Volume.Name {
				mounts = append(mounts, m)
			}
		}
		want.Spec.Template.Spec.Containers[0].VolumeMounts = mounts
		if !reflect.DeepEqual(after.Spec, want.Spec) {
			t.Fatal("deployment changed beyond withdrawal")
		}
		if attempt == 0 {
			before.ResourceVersion = after.ResourceVersion
		} else if after.ResourceVersion != before.ResourceVersion {
			t.Fatal("repeat wrote Deployment")
		}
		var mapsAfter corev1.ConfigMapList
		if err := cl.List(ctx, &mapsAfter, client.InNamespace(proxy.Namespace)); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(mapsBefore.Items, mapsAfter.Items) {
			t.Fatal("previous ConfigMaps changed")
		}
	}
}

func assertProgrammedRetained(t *testing.T, tc withdrawalGateCase, before, after *praxisv1alpha1.Proxy) {
	t.Helper()
	if tc.condition == "Programmed" || tc.reason == "ValidationError" {
		return
	}
	previous := apimeta.FindStatusCondition(before.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	programmed := apimeta.FindStatusCondition(after.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if !reflect.DeepEqual(previous, programmed) {
		t.Fatalf("fallback changed Programmed: before %+v, after %+v", previous, programmed)
	}
}

func assertBlockedReadiness(t *testing.T, tc withdrawalGateCase, current *praxisv1alpha1.Proxy, attempt int) {
	t.Helper()
	ready := apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	if ready == nil || ready.Status != metav1.ConditionFalse {
		t.Fatalf("attempt %d: Ready = %+v, want False", attempt, ready)
	}
	const blockedPrefix = "Configuration publication is blocked by "
	if tc.blockedBy != "" {
		if !strings.Contains(ready.Message, blockedPrefix+tc.blockedBy) {
			t.Fatalf("attempt %d: Ready message = %q, want context %q", attempt, ready.Message, tc.blockedBy)
		}
	} else if strings.Contains(ready.Message, blockedPrefix) {
		t.Fatalf("attempt %d: unexpected blocked-publication context: %q", attempt, ready.Message)
	}
	if tc.reason == "ValidationError" && ready.Reason != "ValidationError" {
		t.Fatalf("attempt %d: validation Ready = %+v", attempt, ready)
	}
	if tc.reason == "ValidationError" {
		for _, conditionType := range []string{praxisv1alpha1.ConditionTypeAccepted, praxisv1alpha1.ConditionTypeResolvedRefs, praxisv1alpha1.ConditionTypeProgrammed} {
			condition := apimeta.FindStatusCondition(current.Status.Conditions, conditionType)
			if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "ValidationError" {
				t.Fatalf("attempt %d: validation %s = %+v", attempt, conditionType, condition)
			}
		}
	}
	if attempt > 0 && tc.reason != "ValidationError" && ready.Reason != "NoReadyReplicas" {
		t.Fatalf("attempt %d: Ready = %+v, want NoReadyReplicas", attempt, ready)
	}
	want := int32(0)
	if attempt == 0 {
		want = 1
	}
	if current.Status.ServingReplicas != want {
		t.Fatalf("attempt %d: servingReplicas = %d, want %d", attempt, current.Status.ServingReplicas, want)
	}
}

func TestBlockedReadinessPreservesPublicationError(t *testing.T) {
	for _, failure := range []string{"deployment read", "status patch"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			proxy := guardTestProxy()
			scheme := proxyTestScheme(t)
			publicationErr := errors.New("publication failure")
			refreshErr := errors.New("readiness refresh failure")
			active := false
			deploymentReads := 0
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if active {
						if _, ok := obj.(*appsv1.Deployment); ok {
							deploymentReads++
							if failure == "deployment read" && deploymentReads == 2 {
								return refreshErr
							}
						}
						if _, ok := obj.(*corev1.Service); ok && key.Namespace == "default" && key.Name == "kubernetes" {
							return publicationErr
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if active && failure == "status patch" && subResource == "status" {
						return refreshErr
					}
					return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
			if _, _, err := r.reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			var deployment appsv1.Deployment
			if err := cl.Get(ctx, req.NamespacedName, &deployment); err != nil {
				t.Fatal(err)
			}
			deployment.Status.ReadyReplicas = 1
			if err := cl.Status().Update(ctx, &deployment); err != nil {
				t.Fatal(err)
			}
			active = true
			_, _, err := r.reconcile(ctx, req)
			if !errors.Is(err, publicationErr) || !errors.Is(err, refreshErr) {
				t.Fatalf("error %v does not preserve both failures", err)
			}
			var current praxisv1alpha1.Proxy
			if err := cl.Get(ctx, req.NamespacedName, &current); err != nil {
				t.Fatal(err)
			}
			if current.Status.ServingReplicas != 0 {
				t.Fatalf("failed refresh changed serving replicas to %d", current.Status.ServingReplicas)
			}
		})
	}
}

func TestBlockedReadinessInvalidStartupRevision(t *testing.T) {
	ctx := t.Context()
	proxy := guardTestProxy()
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "../invalid"}}
	proxy.Status.ServingReplicas = 3
	apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{Type: praxisv1alpha1.ConditionTypeReady, Status: metav1.ConditionTrue, Reason: "DeploymentReady", Message: "3 replicas ready"})
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: proxy.Name, Namespace: proxy.Namespace, OwnerReferences: []metav1.OwnerReference{{APIVersion: praxisv1alpha1.GroupVersion.String(), Kind: "Proxy", Name: proxy.Name, UID: proxy.UID, Controller: new(true)}}},
		Status:     appsv1.DeploymentStatus{ReadyReplicas: 1},
	}
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, deployment).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	if err := r.refreshBlockedReadyStatus(ctx, proxy, ""); err == nil {
		t.Fatal("invalid startup revision should return an error")
	}
	var current praxisv1alpha1.Proxy
	if err := cl.Get(ctx, client.ObjectKeyFromObject(proxy), &current); err != nil {
		t.Fatal(err)
	}
	ready := apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	if current.Status.ServingReplicas != 1 || ready == nil || ready.Status != metav1.ConditionFalse {
		t.Fatalf("serving = %d, Ready = %+v", current.Status.ServingReplicas, ready)
	}
}

func TestBlockedReadinessRestoredToken(t *testing.T) {
	ctx := t.Context()
	proxy := guardTestProxy()
	proxy.Spec.ServiceAccountName = "caller"
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "caller", Namespace: proxy.Namespace}}
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, account).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	req := ctrl.Request{NamespacedName: key}
	if _, _, err := r.reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	makeWithdrawalBaselineReady(t, cl, r, req)
	if err := cl.Get(ctx, key, proxy); err != nil {
		t.Fatal(err)
	}
	proxy.Spec.ServiceAccountTokens = nil
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Files = []praxisv1alpha1.FileReference{{
		Name: "missing", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "missing"},
	}}
	if err := cl.Update(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeUnresolvedRefs {
		t.Fatalf("withdrawal outcome %q: %v", outcome, err)
	}
	if err := cl.Get(ctx, key, proxy); err != nil {
		t.Fatal(err)
	}
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	if err := cl.Update(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	var deployment appsv1.Deployment
	if err := cl.Get(ctx, key, &deployment); err != nil {
		t.Fatal(err)
	}
	revision, err := computeStartupRevision(&proxy.Spec)
	if err != nil || deployment.Spec.Template.Annotations[startupRevisionAnnotation] != revision {
		t.Fatalf("old annotation must match restored revision %q: %v", revision, err)
	}
	if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeUnresolvedRefs {
		t.Fatalf("blocked outcome %q: %v", outcome, err)
	}
	proxy = assertTokenReadiness(t, cl, key, metav1.ConditionFalse, "RollingOut")
	// Both the volume and mount must be restored before readiness can recover.
	plans, err := planServiceAccountTokens(proxy.Spec.ServiceAccountTokens)
	if err != nil {
		t.Fatal(err)
	}
	deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, plans[0].Volume)
	if err := cl.Update(ctx, &deployment); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeUnresolvedRefs {
		t.Fatalf("missing mount outcome %q: %v", outcome, err)
	}
	assertTokenReadiness(t, cl, key, metav1.ConditionFalse, "RollingOut")
	deployment.Spec.Template.Spec.Containers[0].VolumeMounts = append(deployment.Spec.Template.Spec.Containers[0].VolumeMounts, plans[0].Mount)
	if err := cl.Update(ctx, &deployment); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeUnresolvedRefs {
		t.Fatalf("restored outcome %q: %v", outcome, err)
	}
	assertTokenReadiness(t, cl, key, metav1.ConditionTrue, "DeploymentReady")
}

func assertTokenReadiness(t *testing.T, cl client.Client, key client.ObjectKey, status metav1.ConditionStatus, reason string) *praxisv1alpha1.Proxy {
	t.Helper()
	var proxy praxisv1alpha1.Proxy
	if err := cl.Get(t.Context(), key, &proxy); err != nil {
		t.Fatal(err)
	}
	ready := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	if ready == nil || ready.Status != status || ready.Reason != reason {
		t.Fatalf("Ready = %+v, want %s/%s", ready, status, reason)
	}
	return &proxy
}

func TestBlockedReadinessIgnoresForeignDeployment(t *testing.T) {
	ctx := t.Context()
	proxy := guardTestProxy()
	proxy.Status.ServingReplicas = 3
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: proxy.Name, Namespace: proxy.Namespace}, Status: appsv1.DeploymentStatus{ReadyReplicas: 1}}
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, deployment).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	if err := r.refreshBlockedReadyStatus(ctx, proxy, ""); err != nil {
		t.Fatal(err)
	}
	var current praxisv1alpha1.Proxy
	if err := cl.Get(ctx, client.ObjectKeyFromObject(proxy), &current); err != nil {
		t.Fatal(err)
	}
	if current.Status.ServingReplicas != 3 {
		t.Fatalf("foreign Deployment changed servingReplicas to %d", current.Status.ServingReplicas)
	}
}

func danglingAliasFixture(kind string) (*praxisv1alpha1.Proxy, *praxisv1alpha1.Policy, *corev1.ServiceAccount) {
	proxy := guardTestProxy()
	proxy.Spec.ServiceAccountName = "caller"
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "caller", Namespace: proxy.Namespace}}
	alias := praxisv1alpha1.FileReference{Name: "credential", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"}}
	policy := guardPolicy("token: praxis://files/credential\n")
	if kind == "inline" {
		filter := proxy.Spec.FilterChains[0].Filters[0].InlineFilter
		filter.Files = []praxisv1alpha1.FileReference{alias}
		filter.Config = &runtime.RawExtension{Raw: []byte(`{"token":"praxis://files/credential"}`)}
	} else {
		proxy.Spec.FilterChains = policyRefProxy().Spec.FilterChains
		policy.Spec.Files = []praxisv1alpha1.FileReference{alias}
	}
	return proxy, policy, account
}

func TestWithdrawalWithDanglingAliasesPublicationSucceeds(t *testing.T) {
	for _, kind := range []string{"inline", "policy"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			proxy, policy, account := danglingAliasFixture(kind)
			scheme := proxyTestScheme(t)
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, policy, account).Build()
			key := client.ObjectKeyFromObject(proxy)
			req := ctrl.Request{NamespacedName: key}
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeSucceeded {
				t.Fatalf("baseline outcome %q: %v", outcome, err)
			}
			if err := cl.Get(ctx, key, proxy); err != nil {
				t.Fatal(err)
			}
			previous := proxy.Status.PublishedRevision
			proxy.Spec.ServiceAccountTokens = nil
			if err := cl.Update(ctx, proxy); err != nil {
				t.Fatal(err)
			}
			assertDanglingAliasPublication(t, kind, r, cl, scheme, req, proxy, previous)
		})
	}
}

func TestWithdrawalWithDanglingAliasesPublicationFails(t *testing.T) {
	for _, kind := range []string{"inline", "policy"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			proxy, policy, account := danglingAliasFixture(kind)
			scheme := proxyTestScheme(t)
			injected := errors.New("config publication failed")
			blockPublication := false
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, policy, account).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*corev1.ConfigMap); ok && blockPublication {
						return injected
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build()
			key := client.ObjectKeyFromObject(proxy)
			req := ctrl.Request{NamespacedName: key}
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeSucceeded {
				t.Fatalf("baseline outcome %q: %v", outcome, err)
			}
			if err := cl.Get(ctx, key, proxy); err != nil {
				t.Fatal(err)
			}
			published := proxy.Status.PublishedRevision
			if published == "" {
				t.Fatal("baseline did not publish")
			}
			var deployment appsv1.Deployment
			if err := cl.Get(ctx, key, &deployment); err != nil {
				t.Fatal(err)
			}
			assertAliasTokenProjection(t, &deployment, true)
			var mapsBefore corev1.ConfigMapList
			if err := cl.List(ctx, &mapsBefore, client.InNamespace(proxy.Namespace)); err != nil {
				t.Fatal(err)
			}
			if len(mapsBefore.Items) == 0 {
				t.Fatal("baseline ConfigMaps missing")
			}
			proxy.Spec.ServiceAccountTokens = nil
			if err := cl.Update(ctx, proxy); err != nil {
				t.Fatal(err)
			}
			blockPublication = true
			assertDanglingAliasPublicationFailure(t, r, cl, scheme, req, published, mapsBefore, injected)
		})
	}
}

func assertDanglingAliasPublicationFailure(t *testing.T, r *ProxyReconciler, cl client.Client, scheme *runtime.Scheme, req ctrl.Request, published string, mapsBefore corev1.ConfigMapList, injected error) {
	t.Helper()
	ctx := t.Context()
	var version string
	for attempt := range 3 {
		if attempt == 2 {
			r = &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		}
		if _, _, err := r.reconcile(ctx, req); !errors.Is(err, injected) {
			t.Fatalf("publication error = %v, want %v", err, injected)
		}
		var proxy praxisv1alpha1.Proxy
		if err := cl.Get(ctx, req.NamespacedName, &proxy); err != nil {
			t.Fatal(err)
		}
		if proxy.Status.PublishedRevision != published {
			t.Fatalf("published revision = %q, want %q", proxy.Status.PublishedRevision, published)
		}
		var deployment appsv1.Deployment
		if err := cl.Get(ctx, req.NamespacedName, &deployment); err != nil {
			t.Fatal(err)
		}
		assertAliasTokenProjection(t, &deployment, false)
		if attempt == 0 {
			version = deployment.ResourceVersion
		} else if deployment.ResourceVersion != version {
			t.Fatal("repeat wrote Deployment")
		}
		var mapsAfter corev1.ConfigMapList
		if err := cl.List(ctx, &mapsAfter, client.InNamespace(proxy.Namespace)); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(mapsBefore.Items, mapsAfter.Items) {
			t.Fatal("previous ConfigMaps changed")
		}
	}
}

func assertAliasTokenProjection(t *testing.T, deployment *appsv1.Deployment, want bool) {
	t.Helper()
	plans, err := planServiceAccountTokens([]praxisv1alpha1.ServiceAccountToken{{Name: "api"}})
	if err != nil {
		t.Fatal(err)
	}
	var volume, mount bool
	for _, v := range deployment.Spec.Template.Spec.Volumes {
		volume = volume || v.Name == plans[0].Volume.Name
	}
	for _, c := range deployment.Spec.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			mount = mount || m.Name == plans[0].Mount.Name
		}
	}
	if volume != want || mount != want {
		t.Fatalf("token volume = %t, mount = %t, want %t", volume, mount, want)
	}
}

func assertDanglingAliasPublication(t *testing.T, kind string, r *ProxyReconciler, cl client.Client, scheme *runtime.Scheme, req ctrl.Request, proxy *praxisv1alpha1.Proxy, previous string) {
	t.Helper()
	ctx := t.Context()
	key := client.ObjectKeyFromObject(proxy)
	var version string
	for attempt := range 3 {
		if attempt == 2 {
			r = &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		}
		if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeUnresolvedRefs {
			t.Fatalf("outcome %q: %v", outcome, err)
		}
		if err := cl.Get(ctx, key, proxy); err != nil {
			t.Fatal(err)
		}
		cond := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "UnresolvedRefs" || !strings.Contains(cond.Message, "credential") {
			t.Fatalf("condition: %+v", cond)
		}
		if proxy.Status.PublishedRevision == "" || proxy.Status.PublishedRevision == previous {
			t.Fatal("missing alias must not block publication")
		}
		var deployment appsv1.Deployment
		if err := cl.Get(ctx, key, &deployment); err != nil {
			t.Fatal(err)
		}
		assertAliasTokenProjection(t, &deployment, false)
		if attempt == 0 {
			version = deployment.ResourceVersion
		} else if version != deployment.ResourceVersion {
			t.Fatal("repeat wrote Deployment")
		}
		assertMountedAliasConfig(t, kind, cl, proxy.Namespace, &deployment)
	}
}

func assertMountedAliasConfig(t *testing.T, kind string, cl client.Client, namespace string, deployment *appsv1.Deployment) {
	t.Helper()
	ctx := t.Context()
	volumeName := configVolumeName
	if kind == "policy" {
		volumeName = policyVolumeName
	}
	var mapName string
	for _, v := range deployment.Spec.Template.Spec.Volumes {
		if v.Name == volumeName && v.ConfigMap != nil {
			mapName = v.ConfigMap.Name
		}
	}
	if mapName == "" {
		t.Fatal("published ConfigMap volume missing")
	}
	var cm corev1.ConfigMap
	if err := cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: mapName}, &cm); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, data := range cm.Data {
		found = found || strings.Contains(data, "/var/run/praxis/service-account-tokens/api/token")
		if strings.Contains(data, "praxis://files/credential") {
			t.Fatal("published config retains unresolved URI")
		}
	}
	if !found {
		t.Fatal("expected token path missing from published config")
	}
}

func TestWithdrawalReconcileReadAndConflictRetry(t *testing.T) {
	for _, fault := range []string{"read", "conflict"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			proxy, deployment := withdrawalFixture(t)
			proxy.Spec.ServiceAccountName = "identity"
			account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: proxy.Namespace}}
			proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, proxy.Spec.FilterChains[0].Filters[0])
			scheme := proxyTestScheme(t)
			active := true
			injected := errors.New("deployment read failed")
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, deployment, account).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if active && fault == "read" {
						if _, ok := obj.(*appsv1.Deployment); ok {
							return injected
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if active && fault == "conflict" {
						if _, ok := obj.(*appsv1.Deployment); ok {
							return apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, obj.GetName(), errors.New("concurrent update"))
						}
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			_, _, err := r.reconcile(ctx, req)
			if (fault == "read" && !errors.Is(err, injected)) || (fault == "conflict" && !apierrors.IsConflict(err)) {
				t.Fatalf("unexpected error: %v", err)
			}
			active = false
			var before appsv1.Deployment
			if err := cl.Get(ctx, req.NamespacedName, &before); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before.Spec, deployment.Spec) {
				t.Fatal("failed attempt modified deployment")
			}
			r = &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeValidationError {
				t.Fatalf("retry %q: %v", outcome, err)
			}
			var after appsv1.Deployment
			if err := cl.Get(ctx, req.NamespacedName, &after); err != nil {
				t.Fatal(err)
			}
			if len(after.Spec.Template.Spec.Volumes) != 2 || len(after.Spec.Template.Spec.Containers[0].VolumeMounts) != 2 {
				t.Fatal("retry did not withdraw token")
			}
		})
	}
}

func TestWithdrawalReconcileMissingOrForeignDeployment(t *testing.T) {
	for _, missing := range []bool{true, false} {
		name := "foreign"
		if missing {
			name = "missing"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			proxy, deployment := withdrawalFixture(t)
			proxy.Spec.ServiceAccountName = "identity"
			account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: proxy.Namespace}}
			proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, proxy.Spec.FilterChains[0].Filters[0])
			deployment.OwnerReferences = nil
			scheme := proxyTestScheme(t)
			objects := []client.Object{proxy, account}
			if !missing {
				objects = append(objects, deployment)
			}
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(objects...).Build()
			key := client.ObjectKeyFromObject(proxy)
			var before appsv1.Deployment
			if !missing {
				if err := cl.Get(ctx, key, &before); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
				if _, outcome, err := r.reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil || outcome != outcomeValidationError {
					t.Fatalf("outcome %q: %v", outcome, err)
				}
				var after appsv1.Deployment
				err := cl.Get(ctx, key, &after)
				if missing {
					if !apierrors.IsNotFound(err) {
						t.Fatalf("deployment unexpectedly present: %v", err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(before.Spec, after.Spec) || !reflect.DeepEqual(before.OwnerReferences, after.OwnerReferences) || before.ResourceVersion != after.ResourceVersion {
					t.Fatal("foreign deployment changed")
				}
			}
		})
	}
}

func TestWithdrawalBeforeServicePublicationFailure(t *testing.T) {
	ctx := t.Context()
	proxy := guardTestProxy()
	proxy.Spec.ServiceAccountName = "caller"
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "caller", Namespace: proxy.Namespace}}
	scheme := proxyTestScheme(t)
	active := false
	injected := errors.New("service update failed")
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, account).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if active {
				if _, ok := obj.(*corev1.Service); ok {
					return injected
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	}).Build()
	key := client.ObjectKeyFromObject(proxy)
	req := ctrl.Request{NamespacedName: key}
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeSucceeded {
		t.Fatalf("baseline %q: %v", outcome, err)
	}
	if err := cl.Get(ctx, key, proxy); err != nil {
		t.Fatal(err)
	}
	published := proxy.Status.PublishedRevision
	var oldMaps corev1.ConfigMapList
	if err := cl.List(ctx, &oldMaps, client.InNamespace(proxy.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(oldMaps.Items) == 0 || published == "" {
		t.Fatal("baseline publication missing")
	}
	proxy.Spec.ServiceAccountTokens = nil
	proxy.Spec.Listeners[0].Port = 8081
	if err := cl.Update(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	active = true
	var version string
	for attempt := range 3 {
		if attempt == 2 {
			r = &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		}
		if _, _, err := r.reconcile(ctx, req); !errors.Is(err, injected) || !strings.Contains(err.Error(), "reconcile service") {
			t.Fatalf("service error: %v", err)
		}
		if err := cl.Get(ctx, key, proxy); err != nil {
			t.Fatal(err)
		}
		if proxy.Status.PublishedRevision != published {
			t.Fatal("failed publication advanced revision")
		}
		var deployment appsv1.Deployment
		if err := cl.Get(ctx, key, &deployment); err != nil {
			t.Fatal(err)
		}
		plans, err := planServiceAccountTokens([]praxisv1alpha1.ServiceAccountToken{{Name: "api"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, volume := range deployment.Spec.Template.Spec.Volumes {
			if volume.Name == plans[0].Volume.Name {
				t.Fatal("token volume restored")
			}
		}
		for _, container := range deployment.Spec.Template.Spec.Containers {
			for _, mount := range container.VolumeMounts {
				if mount.Name == plans[0].Volume.Name {
					t.Fatal("token mount restored")
				}
			}
		}
		if attempt == 0 {
			version = deployment.ResourceVersion
		} else if version != deployment.ResourceVersion {
			t.Fatal("repeat wrote Deployment")
		}
		for _, old := range oldMaps.Items {
			var current corev1.ConfigMap
			if err := cl.Get(ctx, client.ObjectKeyFromObject(&old), &current); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(old, current) {
				t.Fatal("previous ConfigMap changed")
			}
		}
	}
}
