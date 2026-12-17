package praxis

import (
	"context"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func proxyTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := praxisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("register proxy types: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("register core types: %v", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("register apps types: %v", err)
	}
	return scheme
}

// proxyTestClientBuilder returns a fake client builder carrying the
// field indexes and status subresources the proxy reconcile path
// exercises, so tests that run a full Reconcile see the same
// semantics as the manager: without the Policy status subresource,
// the fake client silently applies status patches to the whole
// object, hiding writes that would touch spec through status.
func proxyTestClientBuilder(scheme *runtime.Scheme) *fake.ClientBuilder {
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithIndex(&praxisv1alpha1.Policy{}, IndexProgrammedBy, extractProgrammedBy).
		WithStatusSubresource(&praxisv1alpha1.Policy{})
}

func guardTestProxy() *praxisv1alpha1.Proxy {
	return &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gw",
			Namespace: "default",
			UID:       "proxy-uid",
		},
		Spec: praxisv1alpha1.ProxySpec{
			Image: "ghcr.io/praxis-proxy/praxis:latest",
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "main",
				Filters: []praxisv1alpha1.FilterEntry{{
					Name:         "rl",
					InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"},
				}},
			}},
			Listeners: []praxisv1alpha1.Listener{{
				Name:         "http",
				Port:         8080,
				FilterChains: []string{"main"},
			}},
		},
	}
}

func controllerRefFor(proxy *praxisv1alpha1.Proxy) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "praxis.io/v1alpha1",
		Kind:       "Proxy",
		Name:       proxy.Name,
		UID:        proxy.UID,
		Controller: new(true),
	}
}

func foreignControllerRef() metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       "someone-elses",
		UID:        "foreign-uid",
		Controller: new(true),
	}
}

// TestReconcilePolicyDocuments_RefusesUnowned verifies reconcilePolicyDocuments
// never adopts or overwrites a <proxy>-policies ConfigMap it does not control:
// an unowned or foreign-controller-owned object must produce a conflict error
// and stay untouched.
func TestReconcilePolicyDocuments_RefusesUnowned(t *testing.T) {
	t.Parallel()

	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()

	for _, tc := range []struct {
		name     string
		existing client.Object
		wantUID  types.UID // "" means no controller owner expected
	}{
		{name: "without controller owner", existing: unownedPoliciesConfigMap()},
		{name: "controlled by another controller", existing: withForeignOwner(unownedPoliciesConfigMap()), wantUID: "foreign-uid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cl := proxyTestClientBuilder(scheme).
				WithObjects(proxy.DeepCopy(), tc.existing).
				Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}

			err := r.reconcilePolicyDocuments(context.Background(), proxy, "gw-policies", map[string]string{"default_guard.yaml": "doc"})
			if !apierrors.IsConflict(err) {
				t.Fatalf("expected conflict error, got: %v", err)
			}

			cm := &corev1.ConfigMap{}
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "gw-policies"}, cm); err != nil {
				t.Fatalf("fetch policies ConfigMap: %v", err)
			}
			if cm.Data["owner"] != "user-managed" || cm.Data["default_guard.yaml"] != "" {
				t.Errorf("policies ConfigMap was overwritten: %v", cm.Data)
			}
			owner := metav1.GetControllerOf(cm)
			if tc.wantUID == "" {
				if owner != nil {
					t.Errorf("unowned policies ConfigMap was adopted by %q", owner.Name)
				}
			} else if owner == nil || owner.UID != tc.wantUID {
				t.Errorf("foreign controller owner was replaced: %+v", owner)
			}
		})
	}
}

// TestReconcilePolicyDocuments_EmptyPreservesExisting proves that when a Proxy
// references no policy documents, reconcilePolicyDocuments never deletes a
// like-named ConfigMap the controller does not own. A blind Delete here would
// remove a user-owned <proxy>-policies object; prior controller-owned
// revisions are layout-keyed and reclaimed after rollout by
// pruneOrphanConfigMaps instead.
func TestReconcilePolicyDocuments_EmptyPreservesExisting(t *testing.T) {
	t.Parallel()

	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()

	userOwned := unownedPoliciesConfigMap()
	userKeyed := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gw-policies-deadbeef",
			Namespace: "default",
			UID:       "policies-keyed-uid",
		},
		Data: map[string]string{"owner": "user-managed"},
	}

	cl := proxyTestClientBuilder(scheme).
		WithObjects(proxy.DeepCopy(), userOwned, userKeyed).
		Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}

	for _, name := range []string{"gw-policies", "gw-policies-deadbeef"} {
		if err := r.reconcilePolicyDocuments(context.Background(), proxy, name, nil); err != nil {
			t.Fatalf("reconcilePolicyDocuments(%q, nil) = %v, want nil", name, err)
		}
		got := &corev1.ConfigMap{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, got); err != nil {
			t.Fatalf("ConfigMap %q was deleted or unreadable: %v", name, err)
		}
		if got.Data["owner"] != "user-managed" {
			t.Errorf("ConfigMap %q was mutated: %v", name, got.Data)
		}
		if owner := metav1.GetControllerOf(got); owner != nil {
			t.Errorf("ConfigMap %q was adopted by %q", name, owner.Name)
		}
	}
}

func unownedConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "gw-config-test",
			Namespace:         "default",
			UID:               "cm-uid",
			CreationTimestamp: metav1.Now(),
		},
		Data: map[string]string{configFileName: "user-managed"},
	}
}

func unownedDeployment() *appsv1.Deployment {
	replicas := int32(7)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "gw",
			Namespace:         "default",
			UID:               "deploy-uid",
			CreationTimestamp: metav1.Now(),
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: podTemplateWithImage("user-image:custom"),
		},
	}
}

func unownedService() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "gw",
			Namespace:         "default",
			UID:               "svc-uid",
			CreationTimestamp: metav1.Now(),
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{
				Name: "user", Port: 9999, Protocol: corev1.ProtocolTCP,
			}},
		},
	}
}

func unownedPoliciesConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "gw-policies",
			Namespace:         "default",
			UID:               "policies-uid",
			CreationTimestamp: metav1.Now(),
		},
		Data: map[string]string{"owner": "user-managed"},
	}
}

func podTemplateWithImage(image string) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "user", Image: image}},
		},
	}
}

// TestReconcileResources_RefuseUnownedObjects verifies that the reconciler
// never adopts or overwrites existing objects it does not control: an
// object with no controller owner, or one controlled by another
// controller, must produce a conflict error and remain untouched.
func TestReconcileResources_RefuseUnownedObjects(t *testing.T) {
	t.Parallel()

	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()

	tests := []struct {
		name      string
		existing  client.Object
		reconcile func(ctx context.Context, r *ProxyReconciler) error
		key       types.NamespacedName
		fetch     func() client.Object
		check     func(t *testing.T, got client.Object)
	}{
		{
			name:     "configmap without controller owner",
			existing: unownedConfigMap(),
			reconcile: func(ctx context.Context, r *ProxyReconciler) error {
				return r.reconcileConfigMap(ctx, proxy, "rendered-config", configMapName(proxy, "test"))
			},
			key:   types.NamespacedName{Namespace: "default", Name: "gw-config-test"},
			fetch: func() client.Object { return &corev1.ConfigMap{} },
			check: func(t *testing.T, got client.Object) {
				cm := got.(*corev1.ConfigMap)
				if cm.Data[configFileName] != "user-managed" {
					t.Errorf("unowned ConfigMap was overwritten: %q", cm.Data[configFileName])
				}
				if owner := metav1.GetControllerOf(cm); owner != nil {
					t.Errorf("unowned ConfigMap was adopted by %q", owner.Name)
				}
			},
		},
		{
			name:     "configmap controlled by another controller",
			existing: withForeignOwner(unownedConfigMap()),
			reconcile: func(ctx context.Context, r *ProxyReconciler) error {
				return r.reconcileConfigMap(ctx, proxy, "rendered-config", configMapName(proxy, "test"))
			},
			key:   types.NamespacedName{Namespace: "default", Name: "gw-config-test"},
			fetch: func() client.Object { return &corev1.ConfigMap{} },
			check: func(t *testing.T, got client.Object) {
				cm := got.(*corev1.ConfigMap)
				if cm.Data[configFileName] != "user-managed" {
					t.Errorf("foreign-owned ConfigMap was overwritten: %q", cm.Data[configFileName])
				}
				if owner := metav1.GetControllerOf(cm); owner == nil || owner.UID != "foreign-uid" {
					t.Errorf("foreign controller owner was replaced: %+v", owner)
				}
			},
		},
		{
			name:     "deployment without controller owner",
			existing: unownedDeployment(),
			reconcile: func(ctx context.Context, r *ProxyReconciler) error {
				return r.reconcileDeployment(ctx, proxy, "rev", configMapName(proxy, "test"), nil, "", "", nil)
			},
			key:   types.NamespacedName{Namespace: "default", Name: "gw"},
			fetch: func() client.Object { return &appsv1.Deployment{} },
			check: func(t *testing.T, got client.Object) {
				deploy := got.(*appsv1.Deployment)
				if len(deploy.Spec.Template.Spec.Containers) != 1 || deploy.Spec.Template.Spec.Containers[0].Image != "user-image:custom" {
					t.Errorf("unowned Deployment was overwritten: %+v", deploy.Spec.Template.Spec.Containers)
				}
				if deploy.Spec.Replicas == nil || *deploy.Spec.Replicas != 7 {
					t.Errorf("unowned Deployment replicas were changed: %v", deploy.Spec.Replicas)
				}
				if owner := metav1.GetControllerOf(deploy); owner != nil {
					t.Errorf("unowned Deployment was adopted by %q", owner.Name)
				}
			},
		},
		{
			name:     "deployment controlled by another controller",
			existing: withForeignOwner(unownedDeployment()),
			reconcile: func(ctx context.Context, r *ProxyReconciler) error {
				return r.reconcileDeployment(ctx, proxy, "rev", configMapName(proxy, "test"), nil, "", "", nil)
			},
			key:   types.NamespacedName{Namespace: "default", Name: "gw"},
			fetch: func() client.Object { return &appsv1.Deployment{} },
			check: func(t *testing.T, got client.Object) {
				deploy := got.(*appsv1.Deployment)
				if len(deploy.Spec.Template.Spec.Containers) != 1 || deploy.Spec.Template.Spec.Containers[0].Image != "user-image:custom" {
					t.Errorf("foreign-owned Deployment was overwritten: %+v", deploy.Spec.Template.Spec.Containers)
				}
				if owner := metav1.GetControllerOf(deploy); owner == nil || owner.UID != "foreign-uid" {
					t.Errorf("foreign controller owner was replaced: %+v", owner)
				}
			},
		},
		{
			name:      "service without controller owner",
			existing:  unownedService(),
			reconcile: func(ctx context.Context, r *ProxyReconciler) error { return r.reconcileService(ctx, proxy) },
			key:       types.NamespacedName{Namespace: "default", Name: "gw"},
			fetch:     func() client.Object { return &corev1.Service{} },
			check: func(t *testing.T, got client.Object) {
				svc := got.(*corev1.Service)
				if svc.Spec.Type != corev1.ServiceTypeNodePort {
					t.Errorf("unowned Service type was changed: %s", svc.Spec.Type)
				}
				if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 9999 {
					t.Errorf("unowned Service ports were changed: %+v", svc.Spec.Ports)
				}
				if owner := metav1.GetControllerOf(svc); owner != nil {
					t.Errorf("unowned Service was adopted by %q", owner.Name)
				}
			},
		},
		{
			name:      "service controlled by another controller",
			existing:  withForeignOwner(unownedService()),
			reconcile: func(ctx context.Context, r *ProxyReconciler) error { return r.reconcileService(ctx, proxy) },
			key:       types.NamespacedName{Namespace: "default", Name: "gw"},
			fetch:     func() client.Object { return &corev1.Service{} },
			check: func(t *testing.T, got client.Object) {
				svc := got.(*corev1.Service)
				if svc.Spec.Type != corev1.ServiceTypeNodePort {
					t.Errorf("foreign-owned Service type was changed: %s", svc.Spec.Type)
				}
				if owner := metav1.GetControllerOf(svc); owner == nil || owner.UID != "foreign-uid" {
					t.Errorf("foreign controller owner was replaced: %+v", owner)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Seed a per-subtest copy: the fake client assigns resource
			// versions to seeded objects during Build, and subtests run
			// in parallel.
			cl := proxyTestClientBuilder(scheme).
				WithObjects(proxy.DeepCopy(), tt.existing).
				Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}

			err := tt.reconcile(context.Background(), r)
			if !apierrors.IsConflict(err) {
				t.Fatalf("expected conflict error, got: %v", err)
			}

			got := tt.fetch()
			if err := cl.Get(context.Background(), tt.key, got); err != nil {
				t.Fatalf("fetch object after reconcile: %v", err)
			}
			tt.check(t, got)
		})
	}
}

// TestReconcileResources_MutateOwnedAndCreateObjects verifies the guard
// does not interfere with the intended flows: objects already controlled
// by the proxy are updated, and absent objects are created.
func TestReconcileResources_MutateOwnedAndCreateObjects(t *testing.T) {
	t.Parallel()

	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()

	tests := []struct {
		name      string
		existing  client.Object // nil: object absent
		reconcile func(ctx context.Context, r *ProxyReconciler) error
		key       types.NamespacedName
		fetch     func() client.Object
		check     func(t *testing.T, got client.Object)
	}{
		{
			name:     "configmap absent is created",
			existing: nil,
			reconcile: func(ctx context.Context, r *ProxyReconciler) error {
				return r.reconcileConfigMap(ctx, proxy, "rendered-config", configMapName(proxy, "test"))
			},
			key:   types.NamespacedName{Namespace: "default", Name: "gw-config-test"},
			fetch: func() client.Object { return &corev1.ConfigMap{} },
			check: func(t *testing.T, got client.Object) {
				cm := got.(*corev1.ConfigMap)
				if cm.Data[configFileName] != "rendered-config" {
					t.Errorf("config data: %q", cm.Data[configFileName])
				}
				if owner := metav1.GetControllerOf(cm); owner == nil || owner.UID != proxy.UID {
					t.Errorf("controller owner: %+v", owner)
				}
			},
		},
		{
			name:     "configmap owned by proxy is updated",
			existing: withControllerOwner(unownedConfigMap(), proxy),
			reconcile: func(ctx context.Context, r *ProxyReconciler) error {
				return r.reconcileConfigMap(ctx, proxy, "rendered-config", configMapName(proxy, "test"))
			},
			key:   types.NamespacedName{Namespace: "default", Name: "gw-config-test"},
			fetch: func() client.Object { return &corev1.ConfigMap{} },
			check: func(t *testing.T, got client.Object) {
				cm := got.(*corev1.ConfigMap)
				if cm.Data[configFileName] != "rendered-config" {
					t.Errorf("config data: %q", cm.Data[configFileName])
				}
			},
		},
		{
			name:     "deployment absent is created",
			existing: nil,
			reconcile: func(ctx context.Context, r *ProxyReconciler) error {
				return r.reconcileDeployment(ctx, proxy, "rev", configMapName(proxy, "test"), nil, "", "", nil)
			},
			key:   types.NamespacedName{Namespace: "default", Name: "gw"},
			fetch: func() client.Object { return &appsv1.Deployment{} },
			check: func(t *testing.T, got client.Object) {
				deploy := got.(*appsv1.Deployment)
				if len(deploy.Spec.Template.Spec.Containers) != 1 || deploy.Spec.Template.Spec.Containers[0].Name != containerName {
					t.Errorf("praxis container missing: %+v", deploy.Spec.Template.Spec.Containers)
				}
				assertLiveConfigMount(t, deploy)
				if owner := metav1.GetControllerOf(deploy); owner == nil || owner.UID != proxy.UID {
					t.Errorf("controller owner: %+v", owner)
				}
			},
		},
		{
			name:     "deployment owned by proxy is updated",
			existing: withControllerOwner(unownedDeployment(), proxy),
			reconcile: func(ctx context.Context, r *ProxyReconciler) error {
				return r.reconcileDeployment(ctx, proxy, "rev", configMapName(proxy, "test"), nil, "", "", nil)
			},
			key:   types.NamespacedName{Namespace: "default", Name: "gw"},
			fetch: func() client.Object { return &appsv1.Deployment{} },
			check: func(t *testing.T, got client.Object) {
				deploy := got.(*appsv1.Deployment)
				if len(deploy.Spec.Template.Spec.Containers) != 1 || deploy.Spec.Template.Spec.Containers[0].Name != containerName {
					t.Errorf("praxis container missing: %+v", deploy.Spec.Template.Spec.Containers)
				}
				if deploy.Spec.Replicas == nil || *deploy.Spec.Replicas != 1 {
					t.Errorf("replicas: %v", deploy.Spec.Replicas)
				}
			},
		},
		{
			name:      "service absent is created",
			existing:  nil,
			reconcile: func(ctx context.Context, r *ProxyReconciler) error { return r.reconcileService(ctx, proxy) },
			key:       types.NamespacedName{Namespace: "default", Name: "gw"},
			fetch:     func() client.Object { return &corev1.Service{} },
			check: func(t *testing.T, got client.Object) {
				svc := got.(*corev1.Service)
				if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8080 || svc.Spec.Ports[0].Name != "http" {
					t.Errorf("service ports: %+v", svc.Spec.Ports)
				}
				if owner := metav1.GetControllerOf(svc); owner == nil || owner.UID != proxy.UID {
					t.Errorf("controller owner: %+v", owner)
				}
			},
		},
		{
			name:      "service owned by proxy is updated",
			existing:  withControllerOwner(unownedService(), proxy),
			reconcile: func(ctx context.Context, r *ProxyReconciler) error { return r.reconcileService(ctx, proxy) },
			key:       types.NamespacedName{Namespace: "default", Name: "gw"},
			fetch:     func() client.Object { return &corev1.Service{} },
			check: func(t *testing.T, got client.Object) {
				svc := got.(*corev1.Service)
				if svc.Spec.Type != corev1.ServiceTypeClusterIP {
					t.Errorf("service type: %s", svc.Spec.Type)
				}
				if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8080 {
					t.Errorf("service ports: %+v", svc.Spec.Ports)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			builder := proxyTestClientBuilder(scheme).WithObjects(proxy.DeepCopy())
			if tt.existing != nil {
				builder = builder.WithObjects(tt.existing)
			}
			cl := builder.Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}

			if err := tt.reconcile(context.Background(), r); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			got := tt.fetch()
			if err := cl.Get(context.Background(), tt.key, got); err != nil {
				t.Fatalf("fetch object after reconcile: %v", err)
			}
			tt.check(t, got)
		})
	}
}

func TestConfigMapName(t *testing.T) {
	t.Parallel()

	proxy := guardTestProxy()

	if got, want := configMapName(proxy, "abc123"), "gw-config-abc123"; got != want {
		t.Errorf("configMapName(proxy, \"abc123\") = %q, want %q", got, want)
	}
	if got, want := policiesConfigMapName(proxy, "abc123"), "gw-policies-abc123"; got != want {
		t.Errorf("policiesConfigMapName(proxy, \"abc123\") = %q, want %q", got, want)
	}
}

func TestDeploymentRolledOut(t *testing.T) {
	t.Parallel()

	converged := func() *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Spec:       appsv1.DeploymentSpec{Replicas: new(int32(3))},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 2,
				UpdatedReplicas:    3,
				Replicas:           3,
				AvailableReplicas:  3,
			},
		}
	}

	t.Run("converged deployment is rolled out", func(t *testing.T) {
		t.Parallel()
		if !deploymentRolledOut(converged()) {
			t.Error("deploymentRolledOut() = false, want true for a converged deployment")
		}
	})

	t.Run("stale observed generation is not rolled out", func(t *testing.T) {
		t.Parallel()
		dep := converged()
		dep.Status.ObservedGeneration = 1
		if deploymentRolledOut(dep) {
			t.Error("deploymentRolledOut() = true, want false for a stale ObservedGeneration")
		}
	})

	t.Run("replicas not all updated is not rolled out", func(t *testing.T) {
		t.Parallel()
		dep := converged()
		dep.Status.UpdatedReplicas = 2
		if deploymentRolledOut(dep) {
			t.Error("deploymentRolledOut() = true, want false when not every replica is updated")
		}
	})

	t.Run("replicas not all available is not rolled out", func(t *testing.T) {
		t.Parallel()
		dep := converged()
		dep.Status.AvailableReplicas = 2
		if deploymentRolledOut(dep) {
			t.Error("deploymentRolledOut() = true, want false when not every replica is available")
		}
	})

	t.Run("nil replicas defaults desired to 1", func(t *testing.T) {
		t.Parallel()
		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Spec:       appsv1.DeploymentSpec{Replicas: nil},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				UpdatedReplicas:    1,
				Replicas:           1,
				AvailableReplicas:  1,
			},
		}
		if !deploymentRolledOut(dep) {
			t.Error("deploymentRolledOut() = false, want true when nil replicas defaults desired to 1")
		}
	})
}

func withForeignOwner(obj client.Object) client.Object {
	obj.SetOwnerReferences([]metav1.OwnerReference{foreignControllerRef()})
	return obj
}

func withControllerOwner(obj client.Object, proxy *praxisv1alpha1.Proxy) client.Object {
	obj.SetOwnerReferences([]metav1.OwnerReference{controllerRefFor(proxy)})
	return obj
}

func fetchConfigMap(t *testing.T, cl client.Client, name string) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, cm); err != nil {
		t.Fatalf("get configmap %q: %v", name, err)
	}
	return cm
}

// TestReconcileProxy_RenderErrorBoundsConditionMessage verifies the
// ConfigRenderError conditions stay within the condition-message limit
// the API server enforces: render errors quote spec content (the
// reserved-key rejection names the filter entry), and validation does
// not bound entry-name length, so the raw error can exceed the limit
// and make the status patch itself fail. Both conditions carry the
// same bounded, rune-safe message.
func TestReconcileProxy_RenderErrorBoundsConditionMessage(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)

	// A multibyte entry name long enough to push the render error past
	// the limit, with the truncation point landing inside a rune: a
	// naive byte-slice cut would leave invalid UTF-8 in the condition.
	proxy := guardTestProxy()
	proxy.Spec.FilterChains[0].Filters[0].Name = "a" + strings.Repeat("€", maxConditionMessageLen)
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{
		Raw: []byte(`{"filter":"evil"}`),
	}

	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile proxy: %v", err)
	}
	got := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, got); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	for _, conditionType := range []string{
		praxisv1alpha1.ConditionTypeAccepted, praxisv1alpha1.ConditionTypeResolvedRefs,
	} {
		cond := apimeta.FindStatusCondition(got.Status.Conditions, conditionType)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "ConfigRenderError" {
			t.Fatalf("%s condition = %+v, want False/ConfigRenderError", conditionType, cond)
		}
		if len(cond.Message) > maxConditionMessageLen {
			t.Errorf("%s message is %d bytes, want at most %d", conditionType, len(cond.Message), maxConditionMessageLen)
		}
		if !utf8.ValidString(cond.Message) {
			t.Errorf("%s message is not valid UTF-8", conditionType)
		}
	}
	accepted := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
	resolved := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if accepted.Message != resolved.Message {
		t.Errorf("Accepted message %q differs from ResolvedRefs message %q", accepted.Message, resolved.Message)
	}
}

// TestReconcileProxy_PublishedRevisionRecordsCompletedWrites verifies
// PublishedRevision advances only when every publish write completes:
// the assignment sits after the Deployment and Service reconciles,
// whose error returns skip it, so a failed write leaves the previously
// published revision in status — even when an earlier write in the
// same reconcile already succeeded.
func TestReconcileProxy_PublishedRevisionRecordsCompletedWrites(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                     string
		unowned                  client.Object
		wantErrSub               string
		deploymentWriteCompletes bool
	}{
		{
			name:       "deployment write fails",
			unowned:    unownedDeployment(),
			wantErrSub: "reconcile deployment:",
		},
		{
			name:                     "service write fails",
			unowned:                  unownedService(),
			wantErrSub:               "reconcile service:",
			deploymentWriteCompletes: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			scheme := proxyTestScheme(t)

			// The proxy carries a revision published by an earlier
			// reconcile; the failed publish must leave it in place.
			proxy := guardTestProxy()
			proxy.Status.PublishedRevision = "published-earlier"

			cl := proxyTestClientBuilder(scheme).
				WithStatusSubresource(&praxisv1alpha1.Proxy{}).
				WithObjects(proxy, tc.unowned).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			key := client.ObjectKeyFromObject(proxy)

			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("reconcile error = %v, want one containing %q", err, tc.wantErrSub)
			}
			got := &praxisv1alpha1.Proxy{}
			if err := cl.Get(ctx, key, got); err != nil {
				t.Fatalf("get proxy: %v", err)
			}
			if got.Status.PublishedRevision != "published-earlier" {
				t.Errorf("PublishedRevision = %q, want the previously published revision", got.Status.PublishedRevision)
			}
			if tc.deploymentWriteCompletes {
				// The Deployment write finished before the Service
				// write failed: a completed write alone must not
				// advance PublishedRevision.
				deploy := &appsv1.Deployment{}
				if err := cl.Get(ctx, key, deploy); err != nil || !metav1.IsControlledBy(deploy, proxy) {
					t.Errorf("deployment should be published and controlled before the service write fails, got %v", err)
				}
			}
		})
	}
}

// TestReconcileProxy_UnresolvedReferences verifies reference
// resolution gates publication: a spec referencing a Secret that does
// not exist is reported as ResolvedRefs=False and publishes nothing —
// the Deployment would mount or project the missing Secret and never
// start — and the proxy publishes once the reference resolves.
// Referenced Secrets are not owned by the proxy, so their creation
// cannot trigger a reconcile; the unresolved path requeues to poll.
func TestReconcileProxy_UnresolvedReferences(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)

	proxy := guardTestProxy()
	proxy.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{
		CertificateRef: praxisv1alpha1.LocalReference{Name: "gw-cert"},
	}

	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("reconcile proxy: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("reconcile of unresolved references must requeue, got %+v", res)
	}
	got := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, got); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	accepted := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
	if accepted == nil || accepted.Status != metav1.ConditionTrue || accepted.Reason != "Valid" {
		t.Errorf("Accepted condition = %+v, want True/Valid: the spec itself is valid", accepted)
	}
	resolved := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if resolved == nil || resolved.Status != metav1.ConditionFalse || resolved.Reason != "UnresolvedRefs" {
		t.Fatalf("ResolvedRefs condition = %+v, want False/UnresolvedRefs", resolved)
	}
	if !strings.Contains(resolved.Message, `secret "gw-cert" not found`) {
		t.Errorf("ResolvedRefs message %q does not name the missing secret", resolved.Message)
	}
	for _, obj := range []client.Object{
		&corev1.ConfigMap{},
		&appsv1.Deployment{},
		&corev1.Service{},
	} {
		if err := cl.Get(ctx, key, obj); !apierrors.IsNotFound(err) {
			t.Errorf("%T must not be published while references are unresolved, got %v", obj, err)
		}
	}

	// Creating the referenced secret lets the next reconcile publish.
	cert := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "gw-cert", Namespace: proxy.Namespace},
		Data:       map[string][]byte{tlsCertificateKey: []byte("cert"), tlsPrivateKeyKey: []byte("key")},
	}
	if err := cl.Create(ctx, cert); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile proxy after the secret appears: %v", err)
	}
	got = &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, got); err != nil {
		t.Fatalf("get proxy after the secret appears: %v", err)
	}
	resolved = apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if resolved == nil || resolved.Status != metav1.ConditionTrue || resolved.Reason != "ResolvedRefs" {
		t.Errorf("ResolvedRefs condition = %+v, want True/ResolvedRefs after the secret appears", resolved)
	}
	programmed := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if programmed == nil || programmed.Status != metav1.ConditionTrue {
		t.Errorf("Programmed condition = %+v, want True after the secret appears", programmed)
	}
}

// TestReconcileProxy_UnresolvedReferencesBoundsMessage verifies the
// unresolved-reference report stays within the condition-message limit
// the API server enforces: the report quotes reference names from the
// spec, which validation does not length-bound.
func TestReconcileProxy_UnresolvedReferencesBoundsMessage(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)

	proxy := guardTestProxy()
	proxy.Spec.SecretEnv = []praxisv1alpha1.SecretEnv{{
		Name:      strings.Repeat("e", maxConditionMessageLen),
		SecretRef: praxisv1alpha1.SecretKeyRef{Name: "missing", Key: "api_key"},
	}}

	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile proxy: %v", err)
	}
	got := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, got); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	resolved := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if resolved == nil || resolved.Status != metav1.ConditionFalse || resolved.Reason != "UnresolvedRefs" {
		t.Fatalf("ResolvedRefs condition = %+v, want False/UnresolvedRefs", resolved)
	}
	if len(resolved.Message) > maxConditionMessageLen {
		t.Errorf("ResolvedRefs message is %d bytes, want at most %d", len(resolved.Message), maxConditionMessageLen)
	}
}

// TestResolveReferences verifies the pre-publication reference check:
// every Secret the spec references — listener TLS certificates and
// projected environment keys — must exist with the keys the Deployment
// mounts and projects, every unresolved reference is reported, and a
// spec without references resolves trivially.
func TestResolveReferences(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	tlsListener := func(secret string) praxisv1alpha1.Listener {
		return praxisv1alpha1.Listener{
			Name:         "https",
			Port:         8443,
			FilterChains: []string{"main"},
			TLS:          &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: secret}},
		}
	}
	certSecret := func(name string, keys ...string) *corev1.Secret {
		data := map[string][]byte{}
		for _, key := range keys {
			data[key] = []byte(key)
		}
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Data: data}
	}

	tests := []struct {
		name        string
		proxy       *praxisv1alpha1.Proxy
		projections []sourceProjection
		objects     []client.Object
		want        []string
	}{
		{
			name:  "inline-only spec resolves trivially",
			proxy: guardTestProxy(),
		},
		{
			name: "missing TLS certificate secret",
			proxy: func() *praxisv1alpha1.Proxy {
				proxy := guardTestProxy()
				proxy.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{
					CertificateRef: praxisv1alpha1.LocalReference{Name: "missing-cert"},
				}
				return proxy
			}(),
			want: []string{`listener "http": TLS certificate secret "missing-cert" not found`},
		},
		{
			name: "TLS certificate secret lacking the private key",
			proxy: func() *praxisv1alpha1.Proxy {
				proxy := guardTestProxy()
				proxy.Spec.Listeners[0] = tlsListener("partial-cert")
				return proxy
			}(),
			objects: []client.Object{certSecret("partial-cert", tlsCertificateKey)},
			want:    []string{`listener "https": TLS certificate secret "partial-cert" lacks key "tls.key"`},
		},
		{
			name: "complete TLS certificate secret resolves",
			proxy: func() *praxisv1alpha1.Proxy {
				proxy := guardTestProxy()
				proxy.Spec.Listeners[0] = tlsListener("full-cert")
				return proxy
			}(),
			objects: []client.Object{certSecret("full-cert", tlsCertificateKey, tlsPrivateKeyKey)},
		},
		{
			name: "missing secretEnv secret",
			proxy: func() *praxisv1alpha1.Proxy {
				proxy := guardTestProxy()
				proxy.Spec.SecretEnv = []praxisv1alpha1.SecretEnv{{
					Name:      "API_KEY",
					SecretRef: praxisv1alpha1.SecretKeyRef{Name: "api-creds", Key: "api_key"},
				}}
				return proxy
			}(),
			want: []string{`secretEnv "API_KEY": secret "api-creds" not found`},
		},
		{
			name: "secretEnv secret lacking the key",
			proxy: func() *praxisv1alpha1.Proxy {
				proxy := guardTestProxy()
				proxy.Spec.SecretEnv = []praxisv1alpha1.SecretEnv{{
					Name:      "API_KEY",
					SecretRef: praxisv1alpha1.SecretKeyRef{Name: "api-creds", Key: "api_key"},
				}}
				return proxy
			}(),
			objects: []client.Object{certSecret("api-creds", "other_key")},
			want:    []string{`secretEnv "API_KEY": secret "api-creds" lacks key "api_key"`},
		},
		{
			name: "complete secretEnv secret resolves",
			proxy: func() *praxisv1alpha1.Proxy {
				proxy := guardTestProxy()
				proxy.Spec.SecretEnv = []praxisv1alpha1.SecretEnv{{
					Name:      "API_KEY",
					SecretRef: praxisv1alpha1.SecretKeyRef{Name: "api-creds", Key: "api_key"},
				}}
				return proxy
			}(),
			objects: []client.Object{certSecret("api-creds", "api_key")},
		},
		{
			name: "every unresolved reference is reported",
			proxy: func() *praxisv1alpha1.Proxy {
				proxy := guardTestProxy()
				proxy.Spec.Listeners[0] = tlsListener("missing-cert")
				proxy.Spec.SecretEnv = []praxisv1alpha1.SecretEnv{{
					Name:      "API_KEY",
					SecretRef: praxisv1alpha1.SecretKeyRef{Name: "api-creds", Key: "api_key"},
				}}
				return proxy
			}(),
			want: []string{
				`listener "https": TLS certificate secret "missing-cert" not found`,
				`secretEnv "API_KEY": secret "api-creds" not found`,
			},
		},
		{
			name:  "file secret source not found",
			proxy: guardTestProxy(),
			projections: []sourceProjection{
				{Chain: "main", Kind: sourceKindSecret, Namespace: "default", Source: "creds", Keys: []string{"token"}, RequiredKeys: []string{"token"}},
			},
			want: []string{`filter chain "main": file secret "creds" not found`},
		},
		{
			name:  "file secret lacking the selected key",
			proxy: guardTestProxy(),
			projections: []sourceProjection{
				{Chain: "main", Kind: sourceKindSecret, Namespace: "default", Source: "creds", Keys: []string{"token"}, RequiredKeys: []string{"token"}},
			},
			objects: []client.Object{certSecret("creds", "other")},
			want:    []string{`filter chain "main": file secret "creds" lacks key "token"`},
		},
		{
			name:  "whole-source file secret tolerates a missing key",
			proxy: guardTestProxy(),
			projections: []sourceProjection{
				{Chain: "main", Kind: sourceKindSecret, Namespace: "default", Source: "creds", WholeSource: true},
			},
			objects: []client.Object{certSecret("creds", "other")},
		},
		{
			// A sibling keyed reference to the same source records the key
			// in RequiredKeys even though the whole source is mounted, so
			// an absent explicit key is still reported (PR #137 finding 2).
			name:  "whole-source file secret still validates an explicitly required key",
			proxy: guardTestProxy(),
			projections: []sourceProjection{
				{Chain: "main", Kind: sourceKindSecret, Namespace: "default", Source: "creds", WholeSource: true, RequiredKeys: []string{"token"}},
			},
			objects: []client.Object{certSecret("creds", "other")},
			want:    []string{`filter chain "main": file secret "creds" lacks key "token"`},
		},
		{
			name:  "whole-source file configmap still validates an explicitly required key",
			proxy: guardTestProxy(),
			projections: []sourceProjection{
				{Chain: "main", Kind: sourceKindConfigMap, Namespace: "default", Source: "cm1", WholeSource: true, RequiredKeys: []string{"overlay"}},
			},
			objects: []client.Object{&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "cm1", Namespace: "default"},
				Data:       map[string]string{"other": "x"},
			}},
			want: []string{`filter chain "main": file configmap "cm1" lacks key "overlay"`},
		},
		{
			name:  "complete file secret resolves",
			proxy: guardTestProxy(),
			projections: []sourceProjection{
				{Chain: "main", Kind: sourceKindSecret, Namespace: "default", Source: "creds", Keys: []string{"token"}, RequiredKeys: []string{"token"}},
			},
			objects: []client.Object{certSecret("creds", "token")},
		},
		{
			name:  "file configmap lacking the selected key",
			proxy: guardTestProxy(),
			projections: []sourceProjection{
				{Chain: "main", Kind: sourceKindConfigMap, Namespace: "default", Source: "cm1", Keys: []string{"overlay"}, RequiredKeys: []string{"overlay"}},
			},
			objects: []client.Object{&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "cm1", Namespace: "default"},
				Data:       map[string]string{"other": "x"},
			}},
			want: []string{`filter chain "main": file configmap "cm1" lacks key "overlay"`},
		},
		{
			name:  "file configmap key in binaryData resolves",
			proxy: guardTestProxy(),
			projections: []sourceProjection{
				{Chain: "main", Kind: sourceKindConfigMap, Namespace: "default", Source: "cm1", Keys: []string{"cert"}, RequiredKeys: []string{"cert"}},
			},
			objects: []client.Object{&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "cm1", Namespace: "default"},
				BinaryData: map[string][]byte{"cert": []byte("x")},
			}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cl := proxyTestClientBuilder(scheme).
				WithObjects(tc.objects...).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}

			got := r.resolveReferences(ctx, tc.proxy, tc.projections)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("resolveReferences() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestBuildPodTemplate_ReadinessProbe verifies the generated container
// carries a readiness probe wired to a listener the kubelet can reach
// through the pod IP. The Praxis runtime has no dedicated health
// endpoint, so a TCP probe on a bound, pod-IP-reachable listener is the
// readiness signal: a replacement pod remains unready during startup
// until Praxis has bound the listener and can accept traffic.
func TestBuildPodTemplate_ReadinessProbe(t *testing.T) {
	t.Parallel()

	t.Run("probes the first listener port by name", func(t *testing.T) {
		t.Parallel()
		proxy := guardTestProxy()
		// Bound to the dual-stack wildcard so the probe can target it
		// directly; the default bind renders the IPv4 wildcard, which is
		// not reachable through an IPv6 pod IP.
		dualStack := "::"
		proxy.Spec.Listeners[0].BindAddress = &dualStack
		template := buildPodTemplate(proxy, "rev", configMapName(proxy, "test"), nil, "", "", nil)
		containers := template.Spec.Containers
		if len(containers) != 1 {
			t.Fatalf("containers: %d", len(containers))
		}
		probe := containers[0].ReadinessProbe
		if probe == nil || probe.TCPSocket == nil {
			t.Fatalf("readiness probe must be a TCP probe, got: %+v", probe)
		}
		if got := probe.TCPSocket.Port.StrVal; got != "http" {
			t.Errorf("probe port %q must reference the first listener's named port", got)
		}
	})

	t.Run("keeps targeting the first listener with several listeners", func(t *testing.T) {
		t.Parallel()
		proxy := guardTestProxy()
		dualStack := "::"
		proxy.Spec.Listeners[0].BindAddress = &dualStack
		proxy.Spec.Listeners = append(proxy.Spec.Listeners, praxisv1alpha1.Listener{
			Name:         "health",
			Port:         8081,
			FilterChains: []string{"main"},
		})
		probe := buildPodTemplate(proxy, "rev", configMapName(proxy, "test"), nil, "", "", nil).Spec.Containers[0].ReadinessProbe
		if probe == nil || probe.TCPSocket == nil || probe.TCPSocket.Port.StrVal != "http" {
			t.Fatalf("probe must target the first listener, got: %+v", probe)
		}
	})

	t.Run("omits the probe without listeners", func(t *testing.T) {
		t.Parallel()
		proxy := guardTestProxy()
		proxy.Spec.Listeners = nil
		if probe := buildPodTemplate(proxy, "rev", configMapName(proxy, "test"), nil, "", "", nil).Spec.Containers[0].ReadinessProbe; probe != nil {
			t.Errorf("expected no readiness probe without listeners, got: %+v", probe)
		}
	})

	t.Run("probes the first listener bound to the dual-stack wildcard", func(t *testing.T) {
		t.Parallel()
		loopback := "127.0.0.1"
		dualStack := "::"
		proxy := guardTestProxy()
		proxy.Spec.Listeners[0].BindAddress = &loopback
		proxy.Spec.Listeners = append(proxy.Spec.Listeners, praxisv1alpha1.Listener{
			Name:         "public",
			Port:         8081,
			BindAddress:  &dualStack,
			FilterChains: []string{"main"},
		})
		probe := buildPodTemplate(proxy, "rev", configMapName(proxy, "test"), nil, "", "", nil).Spec.Containers[0].ReadinessProbe
		if probe == nil || probe.TCPSocket == nil || probe.TCPSocket.Port.StrVal != "public" {
			t.Fatalf("probe must target the first pod-IP-reachable listener, got: %+v", probe)
		}
	})

	t.Run("targets the dedicated readiness listener for IPv4-wildcard binds", func(t *testing.T) {
		t.Parallel()
		// The IPv4 wildcard is the API default; it never answers the
		// kubelet's dial to an IPv6 pod IP, so the probe must target the
		// controller's dedicated dual-stack listener instead.
		ipv4Wildcard := "0.0.0.0"
		proxy := guardTestProxy()
		proxy.Spec.Listeners[0].BindAddress = &ipv4Wildcard
		template := buildPodTemplate(proxy, "rev", configMapName(proxy, "test"), nil, "", "", nil)
		probe := template.Spec.Containers[0].ReadinessProbe
		if probe == nil || probe.TCPSocket == nil || probe.TCPSocket.Port.StrVal != "readiness" {
			t.Fatalf("probe must target the dedicated readiness listener, got: %+v", probe)
		}
		var readinessPort int32
		for _, port := range template.Spec.Containers[0].Ports {
			if port.Name == "readiness" {
				readinessPort = port.ContainerPort
			}
		}
		if readinessPort != 19902 {
			t.Errorf("container must declare the readiness port 19902, got: %d", readinessPort)
		}
	})

	t.Run("targets the dedicated readiness listener without a reachable listener", func(t *testing.T) {
		t.Parallel()
		loopback := "127.0.0.1"
		proxy := guardTestProxy()
		proxy.Spec.Listeners[0].BindAddress = &loopback
		template := buildPodTemplate(proxy, "rev", configMapName(proxy, "test"), nil, "", "", nil)
		probe := template.Spec.Containers[0].ReadinessProbe
		if probe == nil || probe.TCPSocket == nil || probe.TCPSocket.Port.StrVal != "readiness" {
			t.Fatalf("probe must target the dedicated readiness listener, got: %+v", probe)
		}
		var readinessPort int32
		for _, port := range template.Spec.Containers[0].Ports {
			if port.Name == "readiness" {
				readinessPort = port.ContainerPort
			}
		}
		if readinessPort != 19902 {
			t.Errorf("container must declare the readiness port 19902, got: %d", readinessPort)
		}
	})

}

// TestBuildPodTemplate_MetricsPort verifies the named metrics container
// port: declared only when the metrics bind is reachable through the pod IP
// (a loopback bind answers nothing there), carrying the parsed port, and
// never colliding with a listener's port name.
func TestBuildPodTemplate_MetricsPort(t *testing.T) {
	t.Parallel()

	proxyWith := func(admin *praxisv1alpha1.Admin) *praxisv1alpha1.Proxy {
		proxy := guardTestProxy()
		proxy.Spec.Admin = admin
		return proxy
	}
	portsByName := func(t *testing.T, proxy *praxisv1alpha1.Proxy) map[string]int32 {
		t.Helper()
		template := buildPodTemplate(proxy, "rev", configMapName(proxy, "test"), nil, "", corev1.IPv4Protocol, nil)
		ports := template.Spec.Containers[0].Ports
		byName := make(map[string]int32, len(ports))
		for _, port := range ports {
			byName[port.Name] = port.ContainerPort
		}
		return byName
	}

	t.Run("IPv6 primary requires an IPv6 wildcard", func(t *testing.T) {
		for _, bind := range []string{"0.0.0.0:19902", "[::]:19902"} {
			proxy := proxyWith(&praxisv1alpha1.Admin{MetricsAddress: bind})
			found := false
			for _, port := range buildContainerPorts(proxy, corev1.IPv6Protocol) {
				if port.Name == "metrics" {
					found = true
				}
			}
			if found != (bind == "[::]:19902") {
				t.Errorf("bind %s advertised = %t", bind, found)
			}
		}
	})

	t.Run("loopback metrics bind declares no port", func(t *testing.T) {
		t.Parallel()
		byName := portsByName(t, proxyWith(&praxisv1alpha1.Admin{MetricsAddress: "127.0.0.1:19902"}))
		if _, ok := byName["metrics"]; ok {
			t.Error("a loopback metrics bind is unreachable through the pod IP; no port should be declared")
		}
	})

	t.Run("pod-reachable metrics bind declares the named port", func(t *testing.T) {
		t.Parallel()
		byName := portsByName(t, proxyWith(&praxisv1alpha1.Admin{Address: "127.0.0.1:19901", MetricsAddress: "0.0.0.0:19902"}))
		if got := byName["metrics"]; got != 19902 {
			t.Errorf("expected metrics port 19902, got %d", got)
		}
	})

	t.Run("listener named metrics forces a suffixed port name", func(t *testing.T) {
		t.Parallel()
		proxy := proxyWith(&praxisv1alpha1.Admin{MetricsAddress: "0.0.0.0:19902"})
		proxy.Spec.Listeners = append(proxy.Spec.Listeners, praxisv1alpha1.Listener{
			Name: "metrics", Port: 9090, FilterChains: []string{"main"},
		})
		byName := portsByName(t, proxy)
		if got := byName["metrics-0"]; got != 19902 {
			t.Errorf("expected the metrics listener on name metrics-0 port 19902, got %v", byName)
		}
		if got := byName["metrics"]; got != 9090 {
			t.Errorf("the listener named metrics must keep its own port: got metrics=%d, want 9090", got)
		}
	})

	t.Run("no admin declares no metrics port", func(t *testing.T) {
		t.Parallel()
		byName := portsByName(t, guardTestProxy())
		if _, ok := byName["metrics"]; ok {
			t.Error("no admin means no metrics port")
		}
	})
}

// TestBuildPodTemplate_ReadinessProbeFamily verifies the probe wiring
// follows the pod network's primary family instead of always relying
// on a :: bind, which an IPv6-less or IPv6-only pod network cannot
// serve: on IPv4-primary clusters the default bind is probed directly
// and the dedicated readiness listener binds the IPv4 wildcard.
func TestBuildPodTemplate_ReadinessProbeFamily(t *testing.T) {
	t.Parallel()

	t.Run("probes the default bind directly on IPv4-primary clusters", func(t *testing.T) {
		t.Parallel()
		// The default bind renders the IPv4 wildcard, which answers the
		// kubelet's dial to the pod's IPv4 address: the probe targets
		// the spec listener and the container declares no dedicated
		// readiness port.
		proxy := guardTestProxy()
		template := buildPodTemplate(proxy, "rev", configMapName(proxy, "test"), nil, "", corev1.IPv4Protocol, nil)
		probe := template.Spec.Containers[0].ReadinessProbe
		if probe == nil || probe.TCPSocket == nil || probe.TCPSocket.Port.StrVal != "http" {
			t.Fatalf("probe must target the default-bound listener, got: %+v", probe)
		}
		for _, port := range template.Spec.Containers[0].Ports {
			if port.Name == "readiness" {
				t.Errorf("container must not declare a readiness port, got: %d", port.ContainerPort)
			}
		}
	})

	t.Run("targets the dedicated readiness listener for loopback binds on IPv4-primary clusters", func(t *testing.T) {
		t.Parallel()
		// Loopback binds are unreachable through the pod IP on any
		// family, so the probe targets the dedicated readiness listener;
		// it binds the primary family's IPv4 wildcard, not ::.
		loopback := "127.0.0.1"
		proxy := guardTestProxy()
		proxy.Spec.Listeners[0].BindAddress = &loopback
		template := buildPodTemplate(proxy, "rev", configMapName(proxy, "test"), nil, "", corev1.IPv4Protocol, nil)
		probe := template.Spec.Containers[0].ReadinessProbe
		if probe == nil || probe.TCPSocket == nil || probe.TCPSocket.Port.StrVal != "readiness" {
			t.Fatalf("probe must target the dedicated readiness listener, got: %+v", probe)
		}
		var readinessPort int32
		for _, port := range template.Spec.Containers[0].Ports {
			if port.Name == "readiness" {
				readinessPort = port.ContainerPort
			}
		}
		if readinessPort != 19902 {
			t.Errorf("container must declare the readiness port 19902, got: %d", readinessPort)
		}
	})
}

func TestReconcileConfigMap_LiveUpdates(t *testing.T) {
	t.Parallel()
	proxy := guardTestProxy()
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithObjects(proxy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	ctx := context.Background()
	for _, config := range []string{"config-v1", "config-v2", "config-v2"} {
		if err := r.reconcileConfigMap(ctx, proxy, config, configMapName(proxy, "test")); err != nil {
			t.Fatalf("publish config: %v", err)
		}
		cm := fetchConfigMap(t, cl, configMapName(proxy, "test"))
		if len(cm.Data) != 1 || cm.Data[configFileName] != config {
			t.Errorf("published config = %v, want only %q", cm.Data, config)
		}
		if owner := metav1.GetControllerOf(cm); owner == nil || owner.UID != proxy.UID {
			t.Errorf("config controller owner = %+v", owner)
		}
	}
	var maps corev1.ConfigMapList
	if err := cl.List(ctx, &maps); err != nil {
		t.Fatal(err)
	}
	if len(maps.Items) != 1 {
		t.Errorf("live publication created %d ConfigMaps, want 1", len(maps.Items))
	}
}

func assertLiveConfigMount(t *testing.T, deploy *appsv1.Deployment) {
	t.Helper()
	mounts := deploy.Spec.Template.Spec.Containers[0].VolumeMounts
	if len(mounts) != 1 {
		t.Fatalf("config volume mounts = %d, want 1", len(mounts))
	}
	if mounts[0].SubPath != "" || mounts[0].MountPath != configMountPath {
		t.Errorf("config volume must mount the live directory, got %+v", mounts[0])
	}
	volumes := deploy.Spec.Template.Spec.Volumes
	if len(volumes) != 1 || volumes[0].ConfigMap == nil || !strings.HasPrefix(volumes[0].ConfigMap.Name, "gw-config") {
		t.Errorf("config volume must reference the live ConfigMap, got %+v", volumes)
	}
}

// TestReconcileProxy_ChildNamingAndSelectors pins the derivations the
// child resources share with each other: the proxy name — validated by
// the CEL rules on the Proxy type to be a DNS label of at most 63
// characters — names the Deployment, the Service, and the
// app.kubernetes.io/instance label value (within the 63-character
// label-value limit), and the same label set selects the Deployment's
// pods and the Service's endpoints. Listener names — validated against
// the IANA_SVC_NAME port-name constraints (15 characters) — are reused
// as the container port name, the Service port name, and the Service
// targetPort.
func TestReconcileProxy_ChildNamingAndSelectors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile proxy: %v", err)
	}

	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	svc := &corev1.Service{}
	if err := cl.Get(ctx, key, svc); err != nil {
		t.Fatalf("get service: %v", err)
	}

	if deploy.Name != proxy.Name || svc.Name != proxy.Name {
		t.Errorf("child names = deployment %q, service %q, want the proxy name %q for both", deploy.Name, svc.Name, proxy.Name)
	}
	labels := proxyLabels(proxy)
	if instance := labels["app.kubernetes.io/instance"]; instance != proxy.Name {
		t.Errorf("app.kubernetes.io/instance = %q, want the proxy name %q", instance, proxy.Name)
	}
	if !reflect.DeepEqual(deploy.Spec.Selector.MatchLabels, labels) {
		t.Errorf("deployment selector = %v, want %v", deploy.Spec.Selector.MatchLabels, labels)
	}
	if !reflect.DeepEqual(deploy.Spec.Template.Labels, labels) {
		t.Errorf("pod template labels = %v, want %v", deploy.Spec.Template.Labels, labels)
	}
	if !reflect.DeepEqual(svc.Spec.Selector, labels) {
		t.Errorf("service selector = %v, want %v", svc.Spec.Selector, labels)
	}

	var containerPort *corev1.ContainerPort
	for i := range deploy.Spec.Template.Spec.Containers[0].Ports {
		if deploy.Spec.Template.Spec.Containers[0].Ports[i].Name == "http" {
			containerPort = &deploy.Spec.Template.Spec.Containers[0].Ports[i]
		}
	}
	if containerPort == nil {
		t.Fatalf("container ports %+v have no port named %q", deploy.Spec.Template.Spec.Containers[0].Ports, "http")
	}
	if containerPort.ContainerPort != 8080 {
		t.Errorf("container port = %d, want the listener port 8080", containerPort.ContainerPort)
	}
	if len(svc.Spec.Ports) != 1 {
		t.Fatalf("service ports = %+v, want one", svc.Spec.Ports)
	}
	if svc.Spec.Ports[0].Name != "http" || svc.Spec.Ports[0].TargetPort.String() != "http" {
		t.Errorf("service port = %+v, want name and targetPort to reuse the listener name %q", svc.Spec.Ports[0], "http")
	}
	if svc.Spec.Ports[0].Port != 8080 {
		t.Errorf("service port number = %d, want the listener port 8080", svc.Spec.Ports[0].Port)
	}
}

func TestStatusOnlyProxyUpdate(t *testing.T) {
	t.Parallel()

	base := func() *praxisv1alpha1.Proxy {
		return &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gw", Generation: 1},
			Spec:       praxisv1alpha1.ProxySpec{Image: "ghcr.io/praxis-proxy/praxis:latest"},
		}
	}

	tests := []struct {
		name       string
		oldProxy   *praxisv1alpha1.Proxy
		newProxy   *praxisv1alpha1.Proxy
		wantStatus bool
	}{
		{
			name:       "identical proxies are a status-only update",
			oldProxy:   base(),
			newProxy:   base(),
			wantStatus: true,
		},
		{
			name:     "a status write alone is a status-only update",
			oldProxy: base(),
			newProxy: func() *praxisv1alpha1.Proxy {
				proxy := base()
				proxy.Status.ServingReplicas = 3
				return proxy
			}(),
			wantStatus: true,
		},
		{
			name:     "a spec change is not a status-only update",
			oldProxy: base(),
			newProxy: func() *praxisv1alpha1.Proxy {
				proxy := base()
				proxy.Generation = 2
				proxy.Spec.Image = "ghcr.io/praxis-proxy/praxis:other"
				return proxy
			}(),
			wantStatus: false,
		},
		{
			name:     "an annotation-only change is not a status-only update",
			oldProxy: base(),
			newProxy: func() *praxisv1alpha1.Proxy {
				proxy := base()
				proxy.Annotations = map[string]string{"praxis.io/resolved-touch": "true"}
				return proxy
			}(),
			wantStatus: false,
		},
		{
			// Status is a subresource, so the API server bumps
			// generation only for spec. Treating the bump alone as a
			// change is what lets the comparison skip the spec.
			name:     "a generation bump alone is not a status-only update",
			oldProxy: base(),
			newProxy: func() *praxisv1alpha1.Proxy {
				proxy := base()
				proxy.Generation = 2
				return proxy
			}(),
			wantStatus: false,
		},
		{
			// Deletion is delivered as an update first; the proxy must
			// reconcile to observe its own deletion timestamp.
			name:     "a deletion timestamp is not a status-only update",
			oldProxy: base(),
			newProxy: func() *praxisv1alpha1.Proxy {
				proxy := base()
				now := metav1.Now()
				proxy.DeletionTimestamp = &now
				proxy.Finalizers = []string{"praxis.io/test"}
				return proxy
			}(),
			wantStatus: false,
		},
		{
			// managedFields churns on every write without describing a
			// change the controller consumes.
			name:     "a managedFields-only change is a status-only update",
			oldProxy: base(),
			newProxy: func() *praxisv1alpha1.Proxy {
				proxy := base()
				proxy.ManagedFields = []metav1.ManagedFieldsEntry{{
					Manager:   "gateway-controller",
					Operation: metav1.ManagedFieldsOperationUpdate,
				}}
				return proxy
			}(),
			wantStatus: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := statusOnlyProxyUpdate(tt.oldProxy, tt.newProxy); got != tt.wantStatus {
				t.Errorf("statusOnlyProxyUpdate() = %v, want %v", got, tt.wantStatus)
			}
		})
	}
}

func TestIgnoreStatusOnlyProxyUpdates(t *testing.T) {
	t.Parallel()

	proxyPredicate := ignoreStatusOnlyProxyUpdates()

	// Every write the API server accepts bumps resourceVersion, so the
	// fixtures carry distinct ones: an update that shares a
	// resourceVersion is a resync, not a write.
	oldProxy := &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gw", ResourceVersion: "1"},
	}
	statusOnly := oldProxy.DeepCopy()
	statusOnly.ResourceVersion = "2"
	statusOnly.Status.ServingReplicas = 3
	specChanged := oldProxy.DeepCopy()
	specChanged.ResourceVersion = "2"
	specChanged.Generation = 2
	specChanged.Spec.Image = "changed"

	if proxyPredicate.Update(event.UpdateEvent{ObjectOld: oldProxy, ObjectNew: statusOnly}) {
		t.Error("Update() = true for a status-only change, want false")
	}
	if !proxyPredicate.Update(event.UpdateEvent{ObjectOld: oldProxy, ObjectNew: specChanged}) {
		t.Error("Update() = false for a spec change, want true")
	}
	// The informer's periodic resync is the safety net for a missed
	// event; filtering it as an unchanged object would remove it.
	if !proxyPredicate.Update(event.UpdateEvent{ObjectOld: oldProxy, ObjectNew: oldProxy.DeepCopy()}) {
		t.Error("Update() = false for a resync of an unchanged proxy, want true")
	}
	if !proxyPredicate.Create(event.CreateEvent{Object: oldProxy}) {
		t.Error("Create() = false, want true")
	}
	if !proxyPredicate.Delete(event.DeleteEvent{Object: oldProxy}) {
		t.Error("Delete() = false, want true")
	}
}

// proxyWithFileRef returns guardTestProxy's spec with a praxis file
// reference added to its one inline filter, so rendering plans a
// projection and mountLayoutKey returns a non-empty key.
func proxyWithFileRef() *praxisv1alpha1.Proxy {
	proxy := guardTestProxy()
	key := "token"
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Files = []praxisv1alpha1.FileReference{{
		Name:      "creds",
		SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-creds", Key: &key},
	}}
	return proxy
}

// fileRefSecret is the Secret proxyWithFileRef references; its presence
// lets resolveReferences pass so the proxy publishes.
func fileRefSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-creds", Namespace: "default"},
		Data:       map[string][]byte{"token": []byte("s3cr3t")},
	}
}

// TestBuildVolumes_Projections verifies file projections become read-only
// volumes mounted at their validated paths: a keyed source selects only its
// keys, a whole-source mounts the entire object, and volume names are stable,
// distinct per source, and valid DNS-1123 labels.
func TestBuildVolumes_Projections(t *testing.T) {
	t.Parallel()

	proxy := guardTestProxy()
	projections := []sourceProjection{
		{
			Chain:     "main",
			Kind:      sourceKindSecret,
			Namespace: "default",
			Source:    "creds",
			Keys:      []string{"token", "ca.pem"},
			Path:      "/var/run/praxis/filter-chains/main/files/default/creds",
		},
		{
			Chain:       "main",
			Kind:        sourceKindConfigMap,
			Namespace:   "default",
			Source:      "overlay",
			WholeSource: true,
			Path:        "/var/run/praxis/filter-chains/main/files/default/overlay",
		},
	}

	volumes, mounts := buildVolumes(proxy, "gw-config-abc", projections, "", nil)

	dns1123 := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	findVolume := func(mountPath string) (corev1.Volume, corev1.VolumeMount, bool) {
		for _, mount := range mounts {
			if mount.MountPath != mountPath {
				continue
			}
			for _, vol := range volumes {
				if vol.Name == mount.Name {
					return vol, mount, true
				}
			}
		}
		return corev1.Volume{}, corev1.VolumeMount{}, false
	}

	secVol, secMount, ok := findVolume("/var/run/praxis/filter-chains/main/files/default/creds")
	if !ok {
		t.Fatalf("no volume mounted at the keyed secret path; volumes=%+v mounts=%+v", volumes, mounts)
	}
	if !secMount.ReadOnly {
		t.Errorf("keyed secret mount must be read-only")
	}
	if secVol.Secret == nil || secVol.Secret.SecretName != "creds" {
		t.Fatalf("keyed projection must use the Secret source: %+v", secVol.VolumeSource)
	}
	gotKeys := make([]string, 0, len(secVol.Secret.Items))
	for _, item := range secVol.Secret.Items {
		if item.Key != item.Path {
			t.Errorf("item %q projects to path %q, want key==path", item.Key, item.Path)
		}
		gotKeys = append(gotKeys, item.Key)
	}
	if want := []string{"token", "ca.pem"}; !reflect.DeepEqual(gotKeys, want) {
		t.Errorf("Items keys = %v, want %v", gotKeys, want)
	}

	cmVol, cmMount, ok := findVolume("/var/run/praxis/filter-chains/main/files/default/overlay")
	if !ok {
		t.Fatalf("no volume mounted at the whole-source configmap path")
	}
	if !cmMount.ReadOnly {
		t.Errorf("whole-source configmap mount must be read-only")
	}
	if cmVol.ConfigMap == nil || cmVol.ConfigMap.Name != "overlay" {
		t.Fatalf("whole-source projection must use the ConfigMap source: %+v", cmVol.VolumeSource)
	}
	if cmVol.ConfigMap.Items != nil {
		t.Errorf("whole-source projection must not restrict Items, got %+v", cmVol.ConfigMap.Items)
	}

	for _, name := range []string{secVol.Name, cmVol.Name} {
		if len(name) > 63 || !dns1123.MatchString(name) {
			t.Errorf("volume name %q is not a valid DNS-1123 label", name)
		}
	}
	if secVol.Name == cmVol.Name {
		t.Errorf("distinct sources must get distinct volume names, both are %q", secVol.Name)
	}

	// Volume names are stable across calls for the same projection set.
	again, _ := buildVolumes(proxy, "gw-config-abc", projections, "", nil)
	if !reflect.DeepEqual(volumes, again) {
		t.Errorf("buildVolumes is not deterministic across calls")
	}
}

// TestBuildVolumes_OrderIndependentOfDeclaration pins that reversing two
// otherwise-identical file declarations does not change the pod template's
// volume/mount ordering: planProjections canonicalises the order, so the
// layout key stays equal AND the rendered volumes match, avoiding a
// spurious Deployment rollout (PR #137 finding 4).
func TestBuildVolumes_OrderIndependentOfDeclaration(t *testing.T) {
	t.Parallel()

	proxy := guardTestProxy()
	refsAB := []praxisv1alpha1.FileReference{
		{Name: "a", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "sa"}},
		{Name: "b", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "sb"}},
	}
	refsBA := []praxisv1alpha1.FileReference{refsAB[1], refsAB[0]}

	projAB, err := planProjections("main", "default", refsAB)
	if err != nil {
		t.Fatalf("planProjections(AB): %v", err)
	}
	projBA, err := planProjections("main", "default", refsBA)
	if err != nil {
		t.Fatalf("planProjections(BA): %v", err)
	}
	// Reconcile canonicalises the projection order before rendering volumes;
	// mirror that here so the test exercises the shipped path.
	sortProjections(projAB)
	sortProjections(projBA)

	keyAB, err := mountLayoutKey(projAB, nil, "", nil)
	if err != nil {
		t.Fatalf("mountLayoutKey(AB): %v", err)
	}
	keyBA, err := mountLayoutKey(projBA, nil, "", nil)
	if err != nil {
		t.Fatalf("mountLayoutKey(BA): %v", err)
	}
	if keyAB != keyBA {
		t.Fatalf("layout keys differ across declaration order: %q vs %q", keyAB, keyBA)
	}

	volAB, mntAB := buildVolumes(proxy, "gw-config", projAB, "", nil)
	volBA, mntBA := buildVolumes(proxy, "gw-config", projBA, "", nil)
	if !reflect.DeepEqual(volAB, volBA) {
		t.Errorf("volumes differ across declaration order:\n AB=%+v\n BA=%+v", volAB, volBA)
	}
	if !reflect.DeepEqual(mntAB, mntBA) {
		t.Errorf("mounts differ across declaration order:\n AB=%+v\n BA=%+v", mntAB, mntBA)
	}
}

// TestReconcileProxy_ConfigMapNaming checks that each Deployment mounts its
// published configuration, with or without a file projection.
func TestReconcileProxy_ConfigMapNaming(t *testing.T) {
	t.Parallel()

	t.Run("no file references mounts the published configuration", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		scheme := proxyTestScheme(t)
		proxy := guardTestProxy()
		cl := proxyTestClientBuilder(scheme).
			WithStatusSubresource(&praxisv1alpha1.Proxy{}).
			WithObjects(proxy).Build()
		r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		key := client.ObjectKeyFromObject(proxy)

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile proxy: %v", err)
		}

		deploy := &appsv1.Deployment{}
		if err := cl.Get(ctx, key, deploy); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		cm := fetchConfigMap(t, cl, configVolumeCMName(t, deploy))
		if cm.Data[configFileName] == "" {
			t.Error("published ConfigMap has no configuration")
		}
		assertLiveConfigMount(t, deploy)
	})

	t.Run("a file reference keys the ConfigMap name to the mount layout", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		scheme := proxyTestScheme(t)
		proxy := proxyWithFileRef()
		cl := proxyTestClientBuilder(scheme).
			WithStatusSubresource(&praxisv1alpha1.Proxy{}).
			WithObjects(proxy, fileRefSecret()).Build()
		r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		key := client.ObjectKeyFromObject(proxy)

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile proxy: %v", err)
		}

		var maps corev1.ConfigMapList
		if err := cl.List(ctx, &maps, client.InNamespace("default")); err != nil {
			t.Fatalf("list configmaps: %v", err)
		}
		if len(maps.Items) != 1 {
			t.Fatalf("got %d ConfigMaps, want 1: %+v", len(maps.Items), maps.Items)
		}
		name := maps.Items[0].Name
		if !strings.HasPrefix(name, "gw-config-") {
			t.Errorf("ConfigMap name = %q, want a mount-layout-keyed name", name)
		}

		deploy := &appsv1.Deployment{}
		if err := cl.Get(ctx, key, deploy); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		var volumeName string
		for _, vol := range deploy.Spec.Template.Spec.Volumes {
			if vol.Name == configVolumeName && vol.ConfigMap != nil {
				volumeName = vol.ConfigMap.Name
			}
		}
		if volumeName != name {
			t.Errorf("deployment config volume references %q, want the published ConfigMap %q", volumeName, name)
		}
	})
}

// TestReconcileProxy_OrphanConfigMapPrune pins the conservative orphan
// prune: a mount-layout change publishes a new, differently-named
// ConfigMap, but the old one must survive until the Deployment rollout
// it belongs to has fully converged — otherwise a still-mounting old
// pod would lose its ConfigMap mid-rollout.
func TestReconcileProxy_OrphanConfigMapPrune(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, fileRefSecret()).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() ctrl.Result {
		t.Helper()
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		if err != nil {
			t.Fatalf("reconcile proxy: %v", err)
		}
		return res
	}

	reconcile()
	initialDeploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, initialDeploy); err != nil {
		t.Fatal(err)
	}
	oldName := configVolumeCMName(t, initialDeploy)
	fetchConfigMap(t, cl, oldName)

	// Add a file reference: the mount layout changes, so the published
	// ConfigMap must be renamed rather than updated in place.
	if err := cl.Get(ctx, key, proxy); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	fileKey := "token"
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Files = []praxisv1alpha1.FileReference{{
		Name:      "creds",
		SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-creds", Key: &fileKey},
	}}
	if err := cl.Update(ctx, proxy); err != nil {
		t.Fatalf("update proxy: %v", err)
	}
	res := reconcile()

	fetchConfigMap(t, cl, oldName) // the old ConfigMap remains until rollout
	var maps corev1.ConfigMapList
	if err := cl.List(ctx, &maps, client.InNamespace("default")); err != nil {
		t.Fatalf("list configmaps: %v", err)
	}
	if len(maps.Items) != 2 {
		t.Fatalf("got %d ConfigMaps, want 2 (old and newly keyed): %+v", len(maps.Items), maps.Items)
	}
	if res.RequeueAfter != configMapPruneRequeueInterval {
		t.Errorf("reconcile with an unrolled-out orphan must requeue after %v, got %+v", configMapPruneRequeueInterval, res)
	}

	// Simulate a completed Deployment rollout: no Deployment controller
	// runs against the fake client, so the status is advanced by hand.
	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	deploy.Status = appsv1.DeploymentStatus{
		ObservedGeneration: deploy.Generation,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  1,
	}
	if err := cl.Status().Update(ctx, deploy); err != nil {
		if err := cl.Update(ctx, deploy); err != nil {
			t.Fatalf("update deployment status: %v", err)
		}
	}

	reconcile()

	if err := cl.List(ctx, &maps, client.InNamespace("default")); err != nil {
		t.Fatalf("list configmaps: %v", err)
	}
	if len(maps.Items) != 1 {
		t.Fatalf("got %d ConfigMaps after rollout completes, want 1 (the orphan pruned): %+v", len(maps.Items), maps.Items)
	}
	if maps.Items[0].Name == oldName {
		t.Error("the old layout's ConfigMap was not pruned")
	}
}

func TestPruneOrphanConfigMaps_RetainsOldNamesUntilRollout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	proxy := guardTestProxy()
	oldConfig := unownedConfigMap()
	withControllerOwner(oldConfig, proxy)
	oldConfig.Name = "gw-config"
	oldPolicy := unownedPoliciesConfigMap()
	withControllerOwner(oldPolicy, proxy)
	foreign := unownedConfigMap()
	foreign.Name = "gw-config-foreign"
	for _, cm := range []*corev1.ConfigMap{oldConfig, oldPolicy, foreign} {
		setManagedByLabel(cm)
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: proxy.Name, Namespace: proxy.Namespace},
		Spec:       appsv1.DeploymentSpec{Replicas: new(int32(1))},
	}
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&appsv1.Deployment{}).
		WithObjects(proxy, oldConfig, oldPolicy, foreign, deployment).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	pending, err := r.pruneOrphanConfigMaps(ctx, proxy, "gw-config-new", "gw-policies-new")
	if err != nil || !pending {
		t.Fatalf("pending prune = %t, error = %v", pending, err)
	}
	for _, cm := range []*corev1.ConfigMap{oldConfig, oldPolicy, foreign} {
		if err := cl.Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{}); err != nil {
			t.Fatalf("ConfigMap %q removed before rollout: %v", cm.Name, err)
		}
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(deployment), deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{
		ObservedGeneration: deployment.Generation, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1,
	}
	if err := cl.Status().Update(ctx, deployment); err != nil {
		t.Fatal(err)
	}
	pending, err = r.pruneOrphanConfigMaps(ctx, proxy, "gw-config-new", "gw-policies-new")
	if err != nil || pending {
		t.Fatalf("pending prune after rollout = %t, error = %v", pending, err)
	}
	for _, cm := range []*corev1.ConfigMap{oldConfig, oldPolicy} {
		if err := cl.Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
			t.Errorf("old owned ConfigMap %q was not pruned: %v", cm.Name, err)
		}
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(foreign), &corev1.ConfigMap{}); err != nil {
		t.Errorf("foreign ConfigMap was removed: %v", err)
	}
}

// configVolumeCMName returns the ConfigMap the Deployment's config volume
// references, failing if the config volume is absent.
func configVolumeCMName(t *testing.T, deployment *appsv1.Deployment) string {
	t.Helper()
	for _, vol := range deployment.Spec.Template.Spec.Volumes {
		if vol.Name == configVolumeName && vol.ConfigMap != nil {
			return vol.ConfigMap.Name
		}
	}
	t.Fatalf("deployment has no config volume: %+v", deployment.Spec.Template.Spec.Volumes)
	return ""
}

// TestReconcileProxy_FileRefKeyEditRenamesConfigMap guards the layout-key
// invariant end to end: editing only the KEY a file reference selects changes
// the mounted file set, so the config ConfigMap must be renamed (keyed differs)
// and the Deployment rewritten — not hot-reloaded in place (PR #137 item A).
func TestReconcileProxy_FileRefKeyEditRenamesConfigMap(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	tokenKey := "token"
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Files = []praxisv1alpha1.FileReference{{
		Name:      "creds",
		SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-creds", Key: &tokenKey},
	}}
	// Back it with a Secret holding both keys so resolution passes before
	// and after the edit; only the selected key changes.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-creds", Namespace: "default"},
		Data:       map[string][]byte{"token": []byte("a"), "secret": []byte("b")},
	}
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, secret).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile proxy: %v", err)
		}
	}

	reconcile()
	deploy1 := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy1); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	name1 := configVolumeCMName(t, deploy1)
	rv1 := deploy1.ResourceVersion

	cur := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, cur); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	secretKey := "secret"
	cur.Spec.FilterChains[0].Filters[0].InlineFilter.Files[0].SecretRef.Key = &secretKey
	if err := cl.Update(ctx, cur); err != nil {
		t.Fatalf("update proxy: %v", err)
	}
	reconcile()

	deploy2 := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy2); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	name2 := configVolumeCMName(t, deploy2)

	if name1 == name2 {
		t.Errorf("editing the file ref key must rename the config ConfigMap, both are %q", name1)
	}
	if deploy2.ResourceVersion == rv1 {
		t.Errorf("editing the file ref key must rewrite the Deployment, resourceVersion unchanged at %q", rv1)
	}
}

// TestReconcileProxy_RemovingFileRefsRenamesConfig verifies that removing the
// last file reference selects a new layout and retains the old one until rollout.
func TestReconcileProxy_RemovingFileRefsRenamesConfig(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	tokenKey := "token"
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Files = []praxisv1alpha1.FileReference{{
		Name:      "creds",
		SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-creds", Key: &tokenKey},
	}}
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, fileRefSecret()).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile proxy: %v", err)
		}
	}

	reconcile()
	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	keyedName := configVolumeCMName(t, deploy)
	// Remove every file reference: the mount layout changes.
	cur := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, cur); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	cur.Spec.FilterChains[0].Filters[0].InlineFilter.Files = nil
	if err := cl.Update(ctx, cur); err != nil {
		t.Fatalf("update proxy: %v", err)
	}
	reconcile()

	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	emptyName := configVolumeCMName(t, deploy)
	if emptyName == keyedName {
		t.Error("removing references did not select a new ConfigMap")
	}
	fetchConfigMap(t, cl, emptyName)

	// The keyed revision is an orphan now, but kept until the rollout that
	// moved pods onto the new layout has converged.
	var maps corev1.ConfigMapList
	if err := cl.List(ctx, &maps, client.InNamespace("default")); err != nil {
		t.Fatalf("list configmaps: %v", err)
	}
	if len(maps.Items) != 2 {
		t.Fatalf("got %d ConfigMaps before rollout converges, want 2: %+v", len(maps.Items), maps.Items)
	}

	// Simulate rollout convergence, as TestReconcileProxy_OrphanConfigMapPrune does.
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	deploy.Status = appsv1.DeploymentStatus{
		ObservedGeneration: deploy.Generation,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  1,
	}
	if err := cl.Status().Update(ctx, deploy); err != nil {
		if err := cl.Update(ctx, deploy); err != nil {
			t.Fatalf("update deployment status: %v", err)
		}
	}
	reconcile()

	if err := cl.List(ctx, &maps, client.InNamespace("default")); err != nil {
		t.Fatalf("list configmaps: %v", err)
	}
	if len(maps.Items) != 1 {
		t.Fatalf("got %d ConfigMaps after rollout converges, want 1 (keyed orphan pruned): %+v", len(maps.Items), maps.Items)
	}
	if maps.Items[0].Name != emptyName {
		t.Errorf("the survivor must be %q, got %q", emptyName, maps.Items[0].Name)
	}
}

// policyRefProxy returns guardTestProxy with its single filter replaced by a
// reference to a same-namespace Policy named "guard".
func policyRefProxy() *praxisv1alpha1.Proxy {
	proxy := guardTestProxy()
	proxy.Spec.FilterChains[0].Filters = []praxisv1alpha1.FilterEntry{{
		Name: "guard",
		Ref: &praxisv1alpha1.FilterReference{
			Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "guard",
		},
	}}
	return proxy
}

func guardPolicy(document string) *praxisv1alpha1.Policy {
	return &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
		Spec:       praxisv1alpha1.PolicySpec{Document: document},
	}
}

// findPolicyVolume returns the policy-documents volume from a Deployment pod
// template.
func findPolicyVolume(d *appsv1.Deployment) (corev1.Volume, bool) {
	for _, v := range d.Spec.Template.Spec.Volumes {
		if v.Name == policyVolumeName {
			return v, true
		}
	}
	return corev1.Volume{}, false
}

func findMount(d *appsv1.Deployment, name string) (corev1.VolumeMount, bool) {
	for _, m := range d.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.Name == name {
			return m, true
		}
	}
	return corev1.VolumeMount{}, false
}

// TestReconcileProxy_PolicyDocuments covers Task 1E-i: a referenced Policy's
// document is published to the per-proxy "<proxy>-policies" ConfigMap and
// whole-mounted read-only; editing the document hot-reloads in place without a
// rollout; removing the reference deletes the ConfigMap and its volume.
func TestReconcileProxy_PolicyDocuments(t *testing.T) {
	t.Parallel()

	t.Run("publishes and whole-mounts the policy document", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		scheme := proxyTestScheme(t)
		proxy := policyRefProxy()
		cl := proxyTestClientBuilder(scheme).
			WithStatusSubresource(&praxisv1alpha1.Proxy{}).
			WithObjects(proxy, guardPolicy("kind: guard\nv: 1")).Build()
		r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		key := client.ObjectKeyFromObject(proxy)

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}

		deploy := &appsv1.Deployment{}
		if err := cl.Get(ctx, key, deploy); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		vol, ok := findPolicyVolume(deploy)
		if !ok {
			t.Fatalf("deployment has no %q volume: %+v", policyVolumeName, deploy.Spec.Template.Spec.Volumes)
		}
		if vol.ConfigMap == nil {
			t.Fatalf("policies volume must whole-mount a ConfigMap: %+v", vol.VolumeSource)
		}
		// The policies ConfigMap name carries the mount-layout key.
		if !strings.HasPrefix(vol.ConfigMap.Name, "gw-policies-") {
			t.Errorf("policies ConfigMap name = %q, want the layout-keyed gw-policies-<key>", vol.ConfigMap.Name)
		}
		if vol.ConfigMap.Items != nil {
			t.Errorf("policies volume must whole-mount (no Items), got %+v", vol.ConfigMap.Items)
		}
		cm := fetchConfigMap(t, cl, vol.ConfigMap.Name)
		if got := cm.Data["default_guard.yaml"]; got != "kind: guard\nv: 1" {
			t.Errorf("policies ConfigMap data[%q] = %q, want the policy document", "default_guard.yaml", got)
		}
		mount, ok := findMount(deploy, policyVolumeName)
		if !ok {
			t.Fatalf("deployment has no %q mount", policyVolumeName)
		}
		if mount.MountPath != policyMountPath || !mount.ReadOnly {
			t.Errorf("policies mount = %+v, want read-only at %q", mount, policyMountPath)
		}
	})

	t.Run("editing the document hot-reloads without a rollout", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		scheme := proxyTestScheme(t)
		proxy := policyRefProxy()
		cl := proxyTestClientBuilder(scheme).
			WithStatusSubresource(&praxisv1alpha1.Proxy{}).
			WithObjects(proxy, guardPolicy("kind: guard\nv: 1")).Build()
		r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		key := client.ObjectKeyFromObject(proxy)

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		deploy1 := &appsv1.Deployment{}
		if err := cl.Get(ctx, key, deploy1); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		rv1 := deploy1.ResourceVersion
		vol, ok := findPolicyVolume(deploy1)
		if !ok || vol.ConfigMap == nil {
			t.Fatalf("deployment has no policies volume: %+v", deploy1.Spec.Template.Spec.Volumes)
		}
		policiesName := vol.ConfigMap.Name

		pol := &praxisv1alpha1.Policy{}
		if err := cl.Get(ctx, client.ObjectKey{Namespace: "default", Name: "guard"}, pol); err != nil {
			t.Fatalf("get policy: %v", err)
		}
		pol.Spec.Document = "kind: guard\nv: 2"
		if err := cl.Update(ctx, pol); err != nil {
			t.Fatalf("update policy: %v", err)
		}
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}

		cm := fetchConfigMap(t, cl, policiesName)
		if got := cm.Data["default_guard.yaml"]; got != "kind: guard\nv: 2" {
			t.Errorf("policies ConfigMap not updated in place: data = %q", got)
		}
		deploy2 := &appsv1.Deployment{}
		if err := cl.Get(ctx, key, deploy2); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		if deploy2.ResourceVersion != rv1 {
			t.Errorf("a document edit must not roll the Deployment: resourceVersion %q -> %q", rv1, deploy2.ResourceVersion)
		}
	})

}

// TestReconcileProxy_PolicyDocumentRemovalPrunesAfterRollout covers the removal
// transition: dropping the last policy removes the policy-documents volume and
// changes the mount layout, so the layout-keyed ConfigMap becomes an orphan that
// is pruned only once the rollout removing the volume converges — pods that still
// mount it keep reading their document until then.
func TestReconcileProxy_PolicyDocumentRemovalPrunesAfterRollout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := policyRefProxy()
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, guardPolicy("kind: guard")).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	vol, ok := findPolicyVolume(deploy)
	if !ok || vol.ConfigMap == nil {
		t.Fatalf("deployment has no policies volume: %+v", deploy.Spec.Template.Spec.Volumes)
	}
	policiesName := vol.ConfigMap.Name
	fetchConfigMap(t, cl, policiesName) // exists

	// Replace the policy reference with an inline filter: no documents.
	cur := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, cur); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	cur.Spec.FilterChains[0].Filters = []praxisv1alpha1.FilterEntry{{
		Name:         "rl",
		InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"},
	}}
	if err := cl.Update(ctx, cur); err != nil {
		t.Fatalf("update proxy: %v", err)
	}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	// Mid-rollout: the Deployment that removed the policies volume has not
	// converged (the fake client runs no Deployment controller), so the old
	// -policies-<hash> ConfigMap must survive with its document, and Reconcile
	// requeues to retry the prune.
	if res.RequeueAfter != configMapPruneRequeueInterval {
		t.Errorf("RequeueAfter = %v, want %v while the removal rollout is in progress", res.RequeueAfter, configMapPruneRequeueInterval)
	}
	retained := fetchConfigMap(t, cl, policiesName)
	if len(retained.Data) == 0 {
		t.Errorf("retained policies ConfigMap %q lost its document mid-rollout: %v", policiesName, retained.Data)
	}

	// The old ConfigMap is retained until the rollout that removed the volume
	// converges. Simulate convergence, then reconcile to prune (no Deployment
	// controller runs against the fake client).
	rolled := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, rolled); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if _, ok := findPolicyVolume(rolled); ok {
		t.Errorf("policies volume must be removed when no policies remain")
	}
	rolled.Status = appsv1.DeploymentStatus{
		ObservedGeneration: rolled.Generation,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  1,
	}
	if err := cl.Status().Update(ctx, rolled); err != nil {
		if err := cl.Update(ctx, rolled); err != nil {
			t.Fatalf("update deployment status: %v", err)
		}
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	policies := &corev1.ConfigMap{}
	err = cl.Get(ctx, client.ObjectKey{Namespace: "default", Name: policiesName}, policies)
	if !apierrors.IsNotFound(err) {
		t.Errorf("policies ConfigMap must be deleted after the removal rollout converges, got err=%v", err)
	}
}

// TestReconcileProxy_PolicyFiles covers Policy.spec.files reference resolution: a
// Policy that declares spec.files has those sources resolved in status like an
// inline filter's, and a cross-namespace Policy declaring files is reported
// unresolved (its files would need copying into the proxy namespace).
func TestReconcileProxy_PolicyFiles(t *testing.T) {
	t.Parallel()

	policyDoc := "engine_settings:\n  key_file: praxis://files/keys\n"

	filesPolicy := func(namespace string) *praxisv1alpha1.Policy {
		return &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "guard"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: policyDoc,
				Files: []praxisv1alpha1.FileReference{{
					Name:         "keys",
					ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys"},
				}},
			},
		}
	}

	t.Run("a missing policy file source is unresolved, then resolves", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		scheme := proxyTestScheme(t)
		proxy := policyRefProxy()
		cl := proxyTestClientBuilder(scheme).
			WithStatusSubresource(&praxisv1alpha1.Proxy{}).
			WithObjects(proxy, filesPolicy("default")).Build()
		r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		key := client.ObjectKeyFromObject(proxy)

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		got := &praxisv1alpha1.Proxy{}
		if err := cl.Get(ctx, key, got); err != nil {
			t.Fatalf("get proxy: %v", err)
		}
		resolved := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
		if resolved == nil || resolved.Status != metav1.ConditionFalse || resolved.Reason != "UnresolvedRefs" {
			t.Fatalf("ResolvedRefs = %+v, want False/UnresolvedRefs while the policy file source is missing", resolved)
		}
		if !strings.Contains(resolved.Message, `configmap "api-keys" not found`) {
			t.Errorf("ResolvedRefs message %q does not name the missing policy file source", resolved.Message)
		}

		// Creating the source lets the next reconcile resolve and publish the
		// rewritten document.
		src := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "api-keys", Namespace: "default"},
			Data:       map[string]string{"api-keys.json": "{}"},
		}
		if err := cl.Create(ctx, src); err != nil {
			t.Fatalf("create source configmap: %v", err)
		}
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile after source appears: %v", err)
		}
		got = &praxisv1alpha1.Proxy{}
		if err := cl.Get(ctx, key, got); err != nil {
			t.Fatalf("get proxy after source appears: %v", err)
		}
		resolved = apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
		if resolved == nil || resolved.Status != metav1.ConditionTrue {
			t.Fatalf("ResolvedRefs = %+v, want True after the policy file source appears", resolved)
		}
		// A file-referencing policy's documents ConfigMap is layout-keyed; read
		// its name from the Deployment's policy volume rather than assuming the
		// stable name.
		deploy := &appsv1.Deployment{}
		if err := cl.Get(ctx, key, deploy); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		vol, ok := findPolicyVolume(deploy)
		if !ok || vol.ConfigMap == nil {
			t.Fatalf("expected a policy volume projecting from a ConfigMap, got %+v", deploy.Spec.Template.Spec.Volumes)
		}
		if vol.ConfigMap.Name == "gw-policies" {
			t.Errorf("a file-referencing policy's ConfigMap must be layout-keyed, got the stable name %q", vol.ConfigMap.Name)
		}
		policies := &corev1.ConfigMap{}
		if err := cl.Get(ctx, client.ObjectKey{Namespace: "default", Name: vol.ConfigMap.Name}, policies); err != nil {
			t.Fatalf("get policies ConfigMap: %v", err)
		}
		doc := policies.Data["main_default_guard.yaml"]
		wantPath, err := filePath("main", "default", "api-keys", nil)
		if err != nil {
			t.Fatalf("filePath: %v", err)
		}
		if !strings.Contains(doc, wantPath) {
			t.Errorf("published policy document %q does not contain the resolved file path %q", doc, wantPath)
		}
	})

	t.Run("a cross-namespace policy declaring files is unresolved", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		scheme := proxyTestScheme(t)
		proxy := policyRefProxy()
		proxy.Spec.FilterChains[0].Filters[0].Ref.Namespace = "other-ns"
		cl := proxyTestClientBuilder(scheme).
			WithStatusSubresource(&praxisv1alpha1.Proxy{}).
			WithObjects(proxy, filesPolicy("other-ns")).Build()
		r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		key := client.ObjectKeyFromObject(proxy)

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		got := &praxisv1alpha1.Proxy{}
		if err := cl.Get(ctx, key, got); err != nil {
			t.Fatalf("get proxy: %v", err)
		}
		resolved := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
		if resolved == nil || resolved.Status != metav1.ConditionFalse || resolved.Reason != "UnresolvedRefs" {
			t.Fatalf("ResolvedRefs = %+v, want False/UnresolvedRefs for a cross-namespace policy with files", resolved)
		}
		if !strings.Contains(resolved.Message, "other-ns/guard") ||
			!strings.Contains(resolved.Message, "cross-namespace") {
			t.Errorf("ResolvedRefs message %q should name the cross-namespace policy and the constraint", resolved.Message)
		}
	})

}

// TestReconcileProxy_PolicyFileMissingKey covers a Policy.spec.files entry that
// selects a key absent from an existing source: the reference is unresolved and
// the status message names the key without leaking the source's values.
func TestReconcileProxy_PolicyFileMissingKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := policyRefProxy()

	wantKey := "missing-key"
	policy := &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
		Spec: praxisv1alpha1.PolicySpec{
			Document: "engine_settings:\n  key_file: praxis://files/keys\n",
			Files: []praxisv1alpha1.FileReference{{
				Name:         "keys",
				ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys", Key: &wantKey},
			}},
		},
	}
	// The source exists but lacks the selected key; its present value must
	// never surface in the status message.
	source := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "api-keys", Namespace: "default"},
		Data:       map[string]string{"present-key": "s3cr3t-value"},
	}
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, policy, source).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, got); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	resolved := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if resolved == nil || resolved.Status != metav1.ConditionFalse || resolved.Reason != "UnresolvedRefs" {
		t.Fatalf("ResolvedRefs = %+v, want False/UnresolvedRefs when the selected policy file key is missing", resolved)
	}
	if !strings.Contains(resolved.Message, wantKey) {
		t.Errorf("ResolvedRefs message %q should name the missing key", resolved.Message)
	}
	if strings.Contains(resolved.Message, "s3cr3t-value") || strings.Contains(resolved.Message, "present-key") {
		t.Errorf("ResolvedRefs message %q leaked source contents", resolved.Message)
	}
}

// TestReconcileProxy_PolicyDocumentRevisionIsolation covers Task 1E-ii revision
// isolation: a file-referencing policy's documents ConfigMap is layout-keyed, so
// a change to the policy's file source identity rolls onto a fresh name (old
// pods keep the document matching their mounts) while a pure document edit
// reuses the name and hot-reloads in place.
func TestReconcileProxy_PolicyDocumentRevisionIsolation(t *testing.T) {
	t.Parallel()

	policyDoc := "engine_settings:\n  key_file: praxis://files/keys\n"

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := policyRefProxy()
	policy := &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
		Spec: praxisv1alpha1.PolicySpec{
			Document: policyDoc,
			Files: []praxisv1alpha1.FileReference{{
				Name: "keys", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "creds-v1"},
			}},
		},
	}
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, policy,
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "creds-v1", Namespace: "default"}},
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "creds-v2", Namespace: "default"}}).
		Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)

	policyCMName := func(t *testing.T) string {
		t.Helper()
		deploy := &appsv1.Deployment{}
		if err := cl.Get(ctx, key, deploy); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		vol, ok := findPolicyVolume(deploy)
		if !ok || vol.ConfigMap == nil {
			t.Fatalf("expected a policy volume, got %+v", deploy.Spec.Template.Spec.Volumes)
		}
		return vol.ConfigMap.Name
	}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile (v1): %v", err)
	}
	nameV1 := policyCMName(t)

	// The policy's file source identity changes: the published document now
	// points at creds-v2, so it must roll onto a new ConfigMap name rather
	// than hot-reload a path the old pods do not mount (revision isolation).
	cur := &praxisv1alpha1.Policy{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(policy), cur); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	cur.Spec.Files[0].ConfigMapRef.Name = "creds-v2"
	if err := cl.Update(ctx, cur); err != nil {
		t.Fatalf("update policy source: %v", err)
	}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("reconcile (v2): %v", err)
	}
	nameV2 := policyCMName(t)
	if nameV2 == nameV1 {
		t.Fatalf("a file-source identity change must roll onto a new policy ConfigMap name; stayed %q", nameV1)
	}

	// Mid-rollout: the Deployment onto the v2 ConfigMap has not converged, so
	// the old v1 ConfigMap must survive with its v1 document (old pods still
	// mount it) and Reconcile requeues to retry the prune.
	if res.RequeueAfter != configMapPruneRequeueInterval {
		t.Errorf("RequeueAfter = %v, want %v while the revision rollout is in progress", res.RequeueAfter, configMapPruneRequeueInterval)
	}
	oldV1 := fetchConfigMap(t, cl, nameV1)
	if doc := oldV1.Data["main_default_guard.yaml"]; !strings.Contains(doc, "creds-v1") {
		t.Errorf("retained v1 ConfigMap %q lost its original document: %q", nameV1, doc)
	}

	// Converge the Deployment, then reconcile: the superseded v1 ConfigMap is
	// pruned once the rollout onto v2 completes.
	rolled := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, rolled); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	rolled.Status = appsv1.DeploymentStatus{
		ObservedGeneration: rolled.Generation,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  1,
	}
	if err := cl.Status().Update(ctx, rolled); err != nil {
		t.Fatalf("update deployment status: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile (prune v1): %v", err)
	}
	if err := cl.Get(ctx, client.ObjectKey{Namespace: "default", Name: nameV1}, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Errorf("superseded v1 ConfigMap %q must be pruned after convergence, got err=%v", nameV1, err)
	}

	// A pure document edit leaves the mount layout unchanged, so it reuses
	// the same ConfigMap name and hot-reloads in place.
	if err := cl.Get(ctx, client.ObjectKeyFromObject(policy), cur); err != nil {
		t.Fatalf("get policy before document edit: %v", err)
	}
	cur.Spec.Document = policyDoc + "# edited\n"
	if err := cl.Update(ctx, cur); err != nil {
		t.Fatalf("update policy document: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile (doc edit): %v", err)
	}
	if got := policyCMName(t); got != nameV2 {
		t.Errorf("a pure document edit must reuse the policy ConfigMap name %q, got %q", nameV2, got)
	}
}

// TestResolveReferences_UsesAPIReaderForFileProjections proves file-projection
// Secrets and ConfigMaps are read uncached through APIReader, not the cached
// Client. The Client is wrapped to fail (and count) any Get of the file-source
// Secret or user-owned ConfigMap — simulating RBAC-denied Secret list/watch and
// the managed-by-scoped ConfigMap cache hiding unlabeled sources. Resolution
// must still succeed via APIReader, and no such read may hit the Client.
func TestResolveReferences_UsesAPIReaderForFileProjections(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)

	const (
		fileSecret    = "api-creds"
		fileConfigMap = "api-keys"
	)
	tokenKey := "token"

	// Chain "main": a Policy ref whose document references a ConfigMap file
	// source, plus an inline filter projecting a Secret file source.
	proxy := policyRefProxy()
	proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, praxisv1alpha1.FilterEntry{
		Name: "rl",
		InlineFilter: &praxisv1alpha1.InlineFilter{
			Type: "rate_limit",
			Files: []praxisv1alpha1.FileReference{{
				Name:      "creds",
				SecretRef: &praxisv1alpha1.FileSourceRef{Name: fileSecret, Key: &tokenKey},
			}},
		},
	})
	policy := &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
		Spec: praxisv1alpha1.PolicySpec{
			Document: "engine_settings:\n  key_file: praxis://files/keys\n",
			Files: []praxisv1alpha1.FileReference{{
				Name:         "keys",
				ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: fileConfigMap},
			}},
		},
	}
	// The sources are unlabeled, user-owned objects: absent from the
	// managed-by-scoped informer cache.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fileSecret},
		Data:       map[string][]byte{tokenKey: []byte("s3cr3t")},
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fileConfigMap},
		Data:       map[string]string{"api-keys.json": "{}"},
	}

	base := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, policy, secret, configMap).
		Build()

	// Client fails (and counts) Gets of the file sources; APIReader is the
	// underlying store that holds them.
	var clientSourceReads int
	wrapped := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch obj.(type) {
			case *corev1.Secret:
				if key.Name == fileSecret {
					clientSourceReads++
					// Simulate the RBAC get-only Secret path: a cached read
					// would start a denied list/watch informer.
					return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, key.Name, nil)
				}
			case *corev1.ConfigMap:
				if key.Name == fileConfigMap {
					clientSourceReads++
					// Simulate the managed-by-scoped cache: an unlabeled
					// user ConfigMap reads back as NotFound.
					return apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, key.Name)
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	r := &ProxyReconciler{Client: wrapped, APIReader: base, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := &praxisv1alpha1.Proxy{}
	if err := base.Get(ctx, key, got); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	resolved := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if resolved == nil || resolved.Status != metav1.ConditionTrue {
		t.Fatalf("ResolvedRefs = %+v, want True: file sources must resolve via APIReader", resolved)
	}
	if clientSourceReads != 0 {
		t.Errorf("file-source reads hit the cached Client %d times, want 0 (must use APIReader)", clientSourceReads)
	}
}
