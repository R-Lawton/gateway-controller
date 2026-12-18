package praxis

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestUpdateReadyStatus_DesiredWorkload(t *testing.T) {
	t.Parallel()
	for _, current := range []bool{false, true} {
		name := "stale cached deployment"
		if current {
			name = "desired deployment"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			proxy := guardTestProxy()
			proxy.Status.DesiredRevision = "new-config"
			proxy.Status.PublishedRevision = "new-config"
			startupRevision, err := computeStartupRevision(&proxy.Spec)
			if err != nil {
				t.Fatal(err)
			}
			if !current {
				startupRevision = "previous-startup-config"
			}
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: proxy.Name, Namespace: proxy.Namespace, Generation: 1},
				Spec:       appsv1.DeploymentSpec{Replicas: new(int32(1)), Template: buildPodTemplate(proxy, startupRevision, configMapName(proxy, "test"), nil, "", "", nil)},
				Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1},
			}
			scheme := proxyTestScheme(t)
			cl := proxyTestClientBuilder(scheme).WithObjects(deploy).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			if err := r.updateReadyStatus(context.Background(), proxy); err != nil {
				t.Fatal(err)
			}
			condition := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
			want := metav1.ConditionFalse
			if current {
				want = metav1.ConditionTrue
			}
			if condition == nil || condition.Status != want {
				t.Errorf("Ready = %+v, want %s", condition, want)
			}
			if proxy.Status.PublishedRevision != "new-config" {
				t.Errorf("workload observation changed the published config revision")
			}
		})
	}
}

func TestUpdateReadyStatus_StaleScale(t *testing.T) {
	t.Parallel()
	proxy := guardTestProxy()
	proxy.Spec.Replicas = new(int32(3))
	startupRevision, err := computeStartupRevision(&proxy.Spec)
	if err != nil {
		t.Fatal(err)
	}
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: proxy.Name, Namespace: proxy.Namespace, Generation: 1},
		Spec:       appsv1.DeploymentSpec{Replicas: new(int32(1)), Template: buildPodTemplate(proxy, startupRevision, configMapName(proxy, "test"), nil, "", "", nil)},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1},
	}
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithObjects(deploy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	if err := r.updateReadyStatus(context.Background(), proxy); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "RollingOut" {
		t.Errorf("Ready = %+v, want False/RollingOut for desired scale", condition)
	}
}

func TestSetDeploymentReadyStatus_ProgressDeadline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		stale        bool
		ready        int32
		updated      int32
		progressing  corev1.ConditionStatus
		reason       string
		wantReason   string
		wantDeadline bool
	}{
		{name: "stalled with old replica serving", ready: 1, progressing: corev1.ConditionFalse, reason: "ProgressDeadlineExceeded", wantReason: "RollingOut", wantDeadline: true},
		{name: "stalled without serving replicas", progressing: corev1.ConditionFalse, reason: "ProgressDeadlineExceeded", wantReason: "NoReadyReplicas", wantDeadline: true},
		{name: "previous generation failure", stale: true, ready: 1, progressing: corev1.ConditionFalse, reason: "ProgressDeadlineExceeded", wantReason: "RollingOut"},
		{name: "progressing", ready: 1, progressing: corev1.ConditionTrue, reason: "ReplicaSetUpdated", wantReason: "RollingOut"},
		{name: "different failure", ready: 1, progressing: corev1.ConditionFalse, reason: "ReplicaSetCreateError", wantReason: "RollingOut"},
		{name: "recovered despite lingering failure condition", ready: 1, updated: 1, progressing: corev1.ConditionFalse, reason: "ProgressDeadlineExceeded", wantReason: "DeploymentReady"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			proxy := guardTestProxy()
			proxy.Generation = 7
			startupRevision, err := computeStartupRevision(&proxy.Spec)
			if err != nil {
				t.Fatal(err)
			}
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Spec: appsv1.DeploymentSpec{
					Replicas: new(int32(1)),
					Template: buildPodTemplate(proxy, startupRevision, configMapName(proxy, "test"), nil, "", "", nil),
				},
				Status: appsv1.DeploymentStatus{
					ObservedGeneration: 3, ReadyReplicas: tc.ready, UpdatedReplicas: tc.updated,
					Conditions: []appsv1.DeploymentCondition{{
						Type: appsv1.DeploymentProgressing, Status: tc.progressing, Reason: tc.reason,
						Message: "upstream detail must not be copied into Proxy status",
					}},
				},
			}
			if tc.stale {
				deploy.Status.ObservedGeneration--
			}
			if err := setDeploymentReadyStatus(proxy, deploy); err != nil {
				t.Fatal(err)
			}
			ready := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
			wantStatus := metav1.ConditionFalse
			if tc.wantReason == "DeploymentReady" {
				wantStatus = metav1.ConditionTrue
			}
			if ready == nil || ready.Status != wantStatus || ready.Reason != tc.wantReason || ready.ObservedGeneration != proxy.Generation {
				t.Fatalf("Ready = %+v, want %s/%s at generation %d", ready, wantStatus, tc.wantReason, proxy.Generation)
			}
			if got := strings.Contains(strings.ToLower(ready.Message), "progress deadline"); got != tc.wantDeadline {
				t.Errorf("Ready message = %q, want progress deadline diagnostic: %t", ready.Message, tc.wantDeadline)
			}
			if strings.Contains(ready.Message, "upstream detail") {
				t.Errorf("Ready message copied arbitrary Deployment diagnostic: %q", ready.Message)
			}
			if proxy.Status.ServingReplicas != tc.ready {
				t.Errorf("servingReplicas = %d, want %d", proxy.Status.ServingReplicas, tc.ready)
			}
		})
	}
}

func TestUpdateReadyStatus_TokenProjectionMounts(t *testing.T) {
	t.Parallel()
	baseline := guardTestProxy()
	baseline.Generation = 7
	baseline.Spec.ServiceAccountName = "caller"
	baseline.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}, {Name: "audit"}}
	plans, err := planServiceAccountTokens(baseline.Spec.ServiceAccountTokens)
	if err != nil {
		t.Fatal(err)
	}
	startupRevision, err := computeStartupRevision(&baseline.Spec)
	if err != nil {
		t.Fatal(err)
	}
	target := plans[1]
	extra := target.Mount
	extra.MountPath += "-extra"
	writable := target.Mount
	writable.ReadOnly = false
	subPath := target.Mount
	subPath.SubPath = "token"
	wrongName := target.Mount
	wrongName.Name += "-other"
	for _, tc := range []struct {
		name, volume string
		mounts       []corev1.VolumeMount
		ready        bool
	}{
		{name: "expected mount", mounts: []corev1.VolumeMount{target.Mount}, ready: true},
		{name: "expected mount before extra mount", mounts: []corev1.VolumeMount{target.Mount, extra}, ready: true},
		{name: "expected mount after extra mount", mounts: []corev1.VolumeMount{extra, target.Mount}, ready: true},
		{name: "missing token volume", mounts: []corev1.VolumeMount{target.Mount}, volume: "missing"},
		{name: "wrong token volume source", mounts: []corev1.VolumeMount{target.Mount}, volume: "wrong source"},
		{name: "wrong token projection audience", mounts: []corev1.VolumeMount{target.Mount}, volume: "wrong audience"},
		{name: "expected mount only in sidecar"},
		{name: "wrong runtime mount path", mounts: []corev1.VolumeMount{extra}},
		{name: "wrong runtime mount name", mounts: []corev1.VolumeMount{wrongName}},
		{name: "runtime mount is writable", mounts: []corev1.VolumeMount{writable}},
		{name: "runtime mount uses subpath", mounts: []corev1.VolumeMount{subPath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			proxy := baseline.DeepCopy()
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: proxy.Name, Namespace: proxy.Namespace, Generation: 3},
				Spec: appsv1.DeploymentSpec{
					Replicas: new(int32(1)),
					Template: buildPodTemplate(proxy, startupRevision, configMapName(proxy, "test"), nil, "", "", plans),
				},
				Status: appsv1.DeploymentStatus{ObservedGeneration: 3, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1},
			}
			pod := &deployment.Spec.Template.Spec
			runtimeContainer := &pod.Containers[0]
			runtimeContainer.VolumeMounts = slices.DeleteFunc(runtimeContainer.VolumeMounts,
				func(mount corev1.VolumeMount) bool { return mount.Name == target.Mount.Name })
			runtimeContainer.VolumeMounts = append(runtimeContainer.VolumeMounts, tc.mounts...)
			// A matching sidecar mount must never satisfy the runtime's token
			// declaration, even when that sidecar precedes the runtime container.
			pod.Containers = append([]corev1.Container{{Name: "sidecar", VolumeMounts: []corev1.VolumeMount{target.Mount}}}, pod.Containers...)
			switch tc.volume {
			case "missing":
				pod.Volumes = slices.DeleteFunc(pod.Volumes, func(volume corev1.Volume) bool { return volume.Name == target.Volume.Name })
			case "wrong source":
				pod.Volumes = slices.DeleteFunc(pod.Volumes, func(volume corev1.Volume) bool { return volume.Name == target.Volume.Name })
				pod.Volumes = append(pod.Volumes, corev1.Volume{
					Name: target.Volume.Name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
				})
			case "wrong audience":
				pod.Volumes = slices.DeleteFunc(pod.Volumes, func(volume corev1.Volume) bool { return volume.Name == target.Volume.Name })
				volume := target.Volume.DeepCopy()
				volume.Projected.Sources[0].ServiceAccountToken.Audience = "wrong-audience"
				pod.Volumes = append(pod.Volumes, *volume)
			}
			scheme := proxyTestScheme(t)
			cl := proxyTestClientBuilder(scheme).WithObjects(deployment).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			if err := r.updateReadyStatus(t.Context(), proxy); err != nil {
				t.Fatal(err)
			}
			ready := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
			wantStatus, wantReason := metav1.ConditionFalse, "RollingOut"
			if tc.ready {
				wantStatus, wantReason = metav1.ConditionTrue, "DeploymentReady"
			}
			if ready == nil || ready.Status != wantStatus || ready.Reason != wantReason || ready.ObservedGeneration != proxy.Generation {
				t.Fatalf("Ready = %+v, want %s/%s at generation %d", ready, wantStatus, wantReason, proxy.Generation)
			}
		})
	}
}

type blockedReadinessCase struct {
	name, blocker, reason, workload, wantBase   string
	stale, advanced, observationOnly, wantError bool
}

func TestRefreshBlockedReadyStatus_PublicationContext(t *testing.T) {
	t.Parallel()
	for _, tc := range []blockedReadinessCase{
		{name: "rejected filter", blocker: "Accepted", reason: "ConfigRenderError", wantBase: "1/1 replicas ready"},
		{name: "missing reference at the same generation", blocker: "ResolvedRefs", reason: "UnresolvedRefs", wantBase: "1/1 replicas ready"},
		{name: "rejected publication", blocker: "Programmed", reason: "ConfigMapSizeLimitExceeded", wantBase: "1/1 replicas ready"},
		{name: "stale rejection", blocker: "Accepted", reason: "ConfigRenderError", stale: true, wantBase: "1/1 replicas ready"},
		{name: "no persisted rejection", wantBase: "1/1 replicas ready"},
		{name: "nonblocking reference diagnostic", blocker: "ResolvedRefs", reason: "UnresolvedRefs", observationOnly: true, wantBase: "1/1 replicas ready"},
		{name: "generation advanced during observation", blocker: "Accepted", reason: "ConfigRenderError", advanced: true, wantBase: "1/1 replicas ready"},
		{name: "changed listener", blocker: "Accepted", reason: "ConfigRenderError", workload: "listener", wantBase: "1/1 updated, 1/1 ready"},
		{name: "existing rollout", blocker: "Accepted", reason: "ConfigRenderError", workload: "rolling", wantBase: "1/1 updated, 1/1 ready"},
		{name: "unready workload", blocker: "Accepted", reason: "ConfigRenderError", workload: "unready", wantBase: "0/1 replicas ready"},
		{name: "missing workload", blocker: "Accepted", reason: "ConfigRenderError", workload: "missing", wantBase: "Deployment not found"},
		{name: "invalid startup revision", blocker: "Accepted", reason: "ConfigRenderError", workload: "invalid startup", wantBase: "Cannot determine the desired startup revision", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			proxy := guardTestProxy()
			proxy.Generation = 2
			proxy.Status.DesiredRevision = "published"
			proxy.Status.PublishedRevision = "published"
			meta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
				Type: "Programmed", Status: metav1.ConditionTrue, Reason: "ConfigPublished", Message: "Configuration published", ObservedGeneration: 1,
			})
			if tc.blocker != "" {
				generation := proxy.Generation
				if tc.stale {
					generation--
				}
				meta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
					Type: tc.blocker, Status: metav1.ConditionFalse, Reason: tc.reason, Message: "Configuration rejected", ObservedGeneration: generation,
				})
			}
			// A previous message must be replaced by the new observation, not
			// appended to it or left behind once its blocker is stale.
			meta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
				Type: "Ready", Status: metav1.ConditionTrue, Reason: "DeploymentReady", Message: "outdated blocked publication message", ObservedGeneration: 1,
			})
			startupRevision, err := computeStartupRevision(&proxy.Spec)
			if err != nil {
				t.Fatal(err)
			}
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: proxy.Name, Namespace: proxy.Namespace, Generation: 1, OwnerReferences: []metav1.OwnerReference{controllerRefFor(proxy)}},
				Spec:       appsv1.DeploymentSpec{Replicas: new(int32(1)), Template: buildPodTemplate(proxy, startupRevision, configMapName(proxy, "test"), nil, "", "", nil)},
				Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1},
			}
			switch tc.workload {
			case "listener":
				proxy.Spec.Listeners[0].Port++
			case "rolling":
				deployment.Status.UnavailableReplicas = 1
			case "unready":
				deployment.Status.ReadyReplicas = 0
			case "invalid startup":
				proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "../invalid"}}
			}
			objects := []client.Object{proxy}
			if tc.workload != "missing" {
				objects = append(objects, deployment)
			}
			scheme := proxyTestScheme(t)
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(objects...).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(proxy), proxy); err != nil {
				t.Fatal(err)
			}
			reconciled := proxy.DeepCopy()
			if tc.advanced {
				reconciled.Generation--
			}
			blockedCondition := tc.blocker
			if tc.observationOnly {
				blockedCondition = ""
			}
			var previous *praxisv1alpha1.Proxy
			for range 2 {
				err := r.refreshBlockedReadyStatus(ctx, reconciled, blockedCondition)
				if (err != nil) != tc.wantError {
					t.Fatalf("refresh error = %v, want error = %t", err, tc.wantError)
				}
				var current praxisv1alpha1.Proxy
				if err := cl.Get(ctx, client.ObjectKeyFromObject(proxy), &current); err != nil {
					t.Fatal(err)
				}
				assertBlockedReadinessObservation(t, tc, proxy, &current)
				if previous != nil && (!reflect.DeepEqual(previous.Status, current.Status) || previous.ResourceVersion != current.ResourceVersion) {
					t.Error("repeated readiness observation changed persisted status")
				}
				previous = current.DeepCopy()
			}
		})
	}
}

func assertBlockedReadinessObservation(t *testing.T, tc blockedReadinessCase, before, current *praxisv1alpha1.Proxy) {
	t.Helper()
	ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
	wantStatus, wantReason := metav1.ConditionTrue, "DeploymentReady"
	if tc.workload == "listener" || tc.workload == "rolling" || tc.wantError {
		wantStatus, wantReason = metav1.ConditionFalse, "RollingOut"
	} else if tc.workload == "unready" || tc.workload == "missing" {
		wantStatus, wantReason = metav1.ConditionFalse, "NoReadyReplicas"
	}
	if ready == nil || ready.Status != wantStatus || ready.Reason != wantReason || ready.ObservedGeneration != before.Generation {
		t.Fatalf("Ready = %+v, want %s/%s at generation %d", ready, wantStatus, wantReason, before.Generation)
	}
	wantMessage := tc.wantBase
	if tc.blocker != "" && !tc.stale && !tc.advanced && !tc.observationOnly && !tc.wantError {
		wantMessage += ". Configuration publication is blocked by " + tc.blocker + "=False (" + tc.reason + "); "
		if wantStatus == metav1.ConditionTrue {
			wantMessage += "the ready workload matches the requested startup settings, which does not confirm the latest filter configuration is active"
		} else {
			wantMessage += "resolve the publication failure before further workload changes can be applied"
		}
	}
	if ready.Message != wantMessage {
		t.Errorf("Ready message = %q, want %q", ready.Message, wantMessage)
	}
	for _, condition := range before.Status.Conditions {
		if condition.Type != "Ready" && !reflect.DeepEqual(&condition, meta.FindStatusCondition(current.Status.Conditions, condition.Type)) {
			t.Errorf("readiness observation changed %s", condition.Type)
		}
	}
	if current.Status.DesiredRevision != "published" || current.Status.PublishedRevision != "published" {
		t.Error("readiness observation changed configuration revisions")
	}
}

func TestBlockedReadiness_NonblockingTokenDiagnosticWithAPIError(t *testing.T) {
	ctx := t.Context()
	proxy, _, account := danglingAliasFixture("inline")
	proxy.Generation = 1
	proxy.Spec.ServiceAccountTokens = nil
	scheme := proxyTestScheme(t)
	injected := errors.New("cluster family lookup failed")
	fail := false
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, account).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Service); ok && fail && key.Namespace == "default" && key.Name == "kubernetes" {
				return injected
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	req := ctrl.Request{NamespacedName: key}
	if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeUnresolvedRefs {
		t.Fatalf("initial outcome %q: %v", outcome, err)
	}
	var deployment appsv1.Deployment
	if err := cl.Get(ctx, key, &deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}
	if err := cl.Status().Update(ctx, &deployment); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeUnresolvedRefs {
		t.Fatalf("ready outcome %q: %v", outcome, err)
	}
	var before praxisv1alpha1.Proxy
	if err := cl.Get(ctx, key, &before); err != nil {
		t.Fatal(err)
	}
	refs := meta.FindStatusCondition(before.Status.Conditions, "ResolvedRefs")
	if refs == nil || refs.Status != metav1.ConditionFalse || refs.Reason != "UnresolvedRefs" || refs.ObservedGeneration != before.Generation {
		t.Fatalf("missing nonblocking token diagnostic: %+v", refs)
	}
	programmed := meta.FindStatusCondition(before.Status.Conditions, "Programmed")
	if programmed == nil || programmed.Status != metav1.ConditionTrue || programmed.Reason != "ConfigPublished" || programmed.ObservedGeneration != before.Generation {
		t.Fatalf("configuration should already be published: %+v", programmed)
	}
	fail = true
	if _, _, err := r.reconcile(ctx, req); !errors.Is(err, injected) {
		t.Fatalf("reconcile error = %v, want injected API failure", err)
	}
	var after praxisv1alpha1.Proxy
	if err := cl.Get(ctx, key, &after); err != nil {
		t.Fatal(err)
	}
	ready := meta.FindStatusCondition(after.Status.Conditions, "Ready")
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != "DeploymentReady" || ready.Message != "1/1 replicas ready" || ready.ObservedGeneration != after.Generation {
		t.Fatalf("nonblocking diagnostic was described as blocked publication: Ready = %+v", ready)
	}
	if !reflect.DeepEqual(before.Status, after.Status) {
		t.Fatal("API failure changed already published status")
	}
}
