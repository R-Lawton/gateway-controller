package praxis

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// assertTokenInventory compares the published template with the canonical plan.
// Independent planner tests pin the actual projected-volume values.
func assertTokenInventory(t *testing.T, deploy *appsv1.Deployment, declarations []praxisv1alpha1.ServiceAccountToken) {
	t.Helper()
	plans, err := planServiceAccountTokens(declarations)
	if err != nil {
		t.Fatal(err)
	}
	want := make(map[string]serviceAccountTokenPlan, len(plans))
	for _, plan := range plans {
		want[plan.Volume.Name] = plan
	}
	volumes := make(map[string]corev1.Volume)
	for _, volume := range deploy.Spec.Template.Spec.Volumes {
		isToken := strings.HasPrefix(volume.Name, "sat-")
		if volume.Projected != nil {
			for _, source := range volume.Projected.Sources {
				isToken = isToken || source.ServiceAccountToken != nil
			}
		}
		if isToken {
			if _, exists := volumes[volume.Name]; exists {
				t.Errorf("duplicate token volume %q", volume.Name)
			}
			volumes[volume.Name] = volume
		}
	}
	mounts := make(map[string]corev1.VolumeMount)
	if len(deploy.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("expected one container, got %d", len(deploy.Spec.Template.Spec.Containers))
	}
	for _, mount := range deploy.Spec.Template.Spec.Containers[0].VolumeMounts {
		_, isVolume := volumes[mount.Name]
		if isVolume || strings.HasPrefix(mount.Name, "sat-") ||
			strings.HasPrefix(mount.MountPath, serviceAccountProjectionRoot+"/") {
			if _, exists := mounts[mount.Name]; exists {
				t.Errorf("duplicate token mount %q", mount.Name)
			}
			mounts[mount.Name] = mount
		}
	}
	if len(volumes) != len(want) || len(mounts) != len(want) {
		t.Errorf("token inventory: got %d volumes and %d mounts, want %d", len(volumes), len(mounts), len(want))
	}
	for name, plan := range want {
		volume, found := volumes[name]
		if !found || !reflect.DeepEqual(volume, plan.Volume) {
			gotJSON, gotErr := json.Marshal(volume)
			wantJSON, wantErr := json.Marshal(plan.Volume)
			if gotErr != nil || wantErr != nil {
				t.Fatalf("marshal token volume: got %v, want %v", gotErr, wantErr)
			}
			t.Errorf("token volume %q: got %s, want %s", name, gotJSON, wantJSON)
		}
		if mount, found := mounts[name]; !found || !reflect.DeepEqual(mount, plan.Mount) {
			t.Errorf("token mount %q: got %+v, want %+v", name, mount, plan.Mount)
		}
	}
}

func TestReconcileProxy_RolloutTriggers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		setup         func(*praxisv1alpha1.Proxy) // applied before the first reconcile
		change        func(*praxisv1alpha1.Proxy)
		wantRollout   bool
		wantNewConfig bool
		keepOldConfig bool
	}{
		{
			name: "empty telemetry leaves the published config and pods unchanged",
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Telemetry = &praxisv1alpha1.Telemetry{}
			},
		},
		{
			name: "empty logging leaves the published config and pods unchanged",
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Runtime = &praxisv1alpha1.ProxyRuntime{Logging: &praxisv1alpha1.RuntimeLogging{}}
			},
		},
		{
			name: "filter configuration reloads without a rollout",
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{
					Raw: []byte(`{"requests_per_second":25}`),
				}
			},
			wantNewConfig: true,
		},
		{
			name: "filter chain readiness name collision reloads without a rollout",
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.FilterChains = append(proxy.Spec.FilterChains, praxisv1alpha1.ProxyFilterChain{
					Name: "readiness",
					Filters: []praxisv1alpha1.FilterEntry{{
						Name: "id", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "request_id"},
					}},
				})
			},
			wantNewConfig: true,
		},
		{
			name: "scaling changes replicas without a rollout",
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Replicas = new(int32(3))
			},
		},
		{
			name: "listener port change rolls pods",
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Listeners[0].Port = 9090
			},
			wantRollout:   true,
			wantNewConfig: true,
		},
		{
			name: "listener bind change rolls pods",
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Listeners[0].BindAddress = new("127.0.0.1")
			},
			wantRollout:   true,
			wantNewConfig: true,
		},
		{
			name: "adding the admin block rolls pods",
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Admin = &praxisv1alpha1.Admin{Address: "127.0.0.1:19901", MetricsAddress: "127.0.0.1:19902"}
			},
			wantRollout:   true,
			wantNewConfig: true,
		},
		{
			name: "management address change rolls pods",
			setup: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Admin = &praxisv1alpha1.Admin{Address: "127.0.0.1:19901", MetricsAddress: "127.0.0.1:19902"}
			},
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Admin.Address = "127.0.0.1:19903"
			},
			wantRollout:   true,
			wantNewConfig: true,
		},
		{
			name: "metrics address change rolls pods",
			setup: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Admin = &praxisv1alpha1.Admin{Address: "127.0.0.1:19901", MetricsAddress: "127.0.0.1:19902"}
			},
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Admin.MetricsAddress = "127.0.0.1:19903"
			},
			keepOldConfig: true,
			wantRollout:   true,
			wantNewConfig: true,
		},
		{
			name: "runtime logging change rolls pods",
			setup: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Runtime = &praxisv1alpha1.ProxyRuntime{
					Logging: &praxisv1alpha1.RuntimeLogging{Output: new("stdout")},
				}
			},
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Runtime.Logging.NonBlocking = new(false)
			},
			wantRollout:   true,
			wantNewConfig: true,
		},
		{
			// The D3 guard: logOverrides hot-reload, so they must never
			// reach the startup revision — hashing the whole ProxyRuntime
			// would roll pods on every level edit and fail here.
			name: "log override change reloads without a rollout",
			setup: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Runtime = &praxisv1alpha1.ProxyRuntime{
					LogOverrides: []praxisv1alpha1.LogOverride{
						{Module: "praxis", Level: "info"},
					},
				}
			},
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Runtime.LogOverrides[0].Level = "debug"
			},
			wantNewConfig: true,
		},
		{
			// filter_duration hot-reloads: the runtime re-applies metric
			// collection settings on config reload, so the toggle must
			// never reach the startup revision.
			name: "filter duration change reloads without a rollout",
			setup: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Metrics = &praxisv1alpha1.ProxyMetrics{FilterDuration: new(false)}
			},
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Metrics.FilterDuration = new(true)
			},
			wantNewConfig: true,
		},
		{
			name: "adding the telemetry block rolls pods",
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Telemetry = &praxisv1alpha1.Telemetry{
					ServiceName:     "praxis-edge",
					OTLPEndpoint:    "http://collector.observability:4317",
					SamplingRatePpm: new(int32(100000)),
				}
			},
			keepOldConfig: true,
			wantRollout:   true,
			wantNewConfig: true,
		},
		{
			// The runtime holds its tracing provider for the process
			// lifetime and silently ignores telemetry changes on reload,
			// so every telemetry edit must roll pods: the rollout is the
			// only signal the change took effect.
			name: "telemetry sampling rate change rolls pods",
			setup: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Telemetry = &praxisv1alpha1.Telemetry{
					ServiceName:     "praxis-edge",
					OTLPEndpoint:    "http://collector.observability:4317",
					SamplingRatePpm: new(int32(100000)),
				}
			},
			change: func(proxy *praxisv1alpha1.Proxy) {
				proxy.Spec.Telemetry.SamplingRatePpm = new(int32(1000000))
			},
			wantRollout:   true,
			wantNewConfig: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			scheme := proxyTestScheme(t)
			proxy := guardTestProxy()
			if tt.setup != nil {
				tt.setup(proxy)
			}
			cl := proxyTestClientBuilder(scheme).
				WithStatusSubresource(&praxisv1alpha1.Proxy{}).
				WithObjects(proxy).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			key := client.ObjectKeyFromObject(proxy)
			reconcile := func() {
				t.Helper()
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
					t.Fatalf("reconcile proxy: %v", err)
				}
			}
			reconcile()
			var before appsv1.Deployment
			if err := cl.Get(ctx, key, &before); err != nil {
				t.Fatalf("get original deployment: %v", err)
			}
			originalConfig := fetchConfigMap(t, cl, configVolumeCMName(t, &before)).Data[configFileName]

			if err := cl.Get(ctx, key, proxy); err != nil {
				t.Fatalf("get proxy: %v", err)
			}
			tt.change(proxy)
			if err := cl.Update(ctx, proxy); err != nil {
				t.Fatalf("update proxy: %v", err)
			}
			reconcile()
			var after appsv1.Deployment
			if err := cl.Get(ctx, key, &after); err != nil {
				t.Fatalf("get updated deployment: %v", err)
			}
			if changed := !reflect.DeepEqual(before.Spec.Template, after.Spec.Template); changed != tt.wantRollout {
				t.Errorf("pod template changed = %t, want %t", changed, tt.wantRollout)
			}
			if tt.keepOldConfig {
				previous := configVolumeCMName(t, &before)
				if previous == configVolumeCMName(t, &after) || fetchConfigMap(t, cl, previous).Data[configFileName] != originalConfig {
					t.Error("old pods must keep their startup configuration during replacement")
				}
			}
			newConfig := fetchConfigMap(t, cl, configVolumeCMName(t, &after)).Data[configFileName]
			if changed := newConfig != originalConfig; changed != tt.wantNewConfig {
				t.Errorf("published config changed = %t, want %t", changed, tt.wantNewConfig)
			}
			if proxy.Spec.Replicas != nil && (after.Spec.Replicas == nil || *after.Spec.Replicas != *proxy.Spec.Replicas) {
				t.Errorf("deployment replica count does not match the requested scale")
			}
		})
	}
}

func TestBuildPodTemplate_ConfigMountReceivesUpdates(t *testing.T) {
	t.Parallel()
	proxy := guardTestProxy()
	template := buildPodTemplate(proxy, "revision", configMapName(proxy, "test"), nil, "", "", nil)
	for _, volume := range template.Spec.Volumes {
		if volume.Name != configVolumeName {
			continue
		}
		if volume.ConfigMap == nil {
			t.Fatal("config volume must project a ConfigMap")
		}
		if volume.ConfigMap.Name != configMapName(proxy, "test") {
			t.Errorf("config source = %q, want live publication %q", volume.ConfigMap.Name, configMapName(proxy, "test"))
		}
		for _, container := range template.Spec.Containers {
			for _, mount := range container.VolumeMounts {
				if mount.Name == configVolumeName {
					if mount.SubPath != "" || mount.SubPathExpr != "" {
						t.Error("config mount uses subPath, preventing ConfigMap update propagation")
					}
					if mount.MountPath != configMountPath {
						t.Errorf("config mount path = %q, want directory %q", mount.MountPath, configMountPath)
					}
					return
				}
			}
		}
	}
	t.Fatal("pod template has no configuration mount")
}

func TestBuildPodTemplate_ConfigAndTLSMounts(t *testing.T) {
	t.Parallel()
	proxy := guardTestProxy()
	proxy.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{
		CertificateRef: praxisv1alpha1.LocalReference{Name: "gateway-tls"},
	}
	container := buildPodTemplate(proxy, "revision", configMapName(proxy, "test"), nil, "", "", nil).Spec.Containers[0]
	wantArgs := []string{"--config", "/etc/praxis/config/config.yaml"}
	if !reflect.DeepEqual(container.Args, wantArgs) {
		t.Errorf("args = %v, want %v", container.Args, wantArgs)
	}
	for i, mount := range container.VolumeMounts {
		for j, other := range container.VolumeMounts {
			if i != j && strings.HasPrefix(other.MountPath, mount.MountPath+"/") {
				t.Errorf("mount %q overlaps nested mount %q", mount.MountPath, other.MountPath)
			}
		}
	}
}

// TestReconcileProxy_UnchangedReconcileSkipsDeploymentUpdate pins the
// CreateOrUpdate contract for the pod template: the template the
// controller builds must equal the one the API server stores, which
// carries defaulted fields a raw template leaves unset — an empty pod
// securityContext and the ConfigMap/Secret volume defaultMode. A
// mismatch makes every unchanged reconcile send a Deployment update
// that only clears those defaults again.
func TestReconcileProxy_UnchangedReconcileSkipsDeploymentUpdate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	proxy.Spec.ServiceAccountName = "caller"
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "alpha"}}
	// A TLS listener mounts a Secret volume, so the check covers both
	// volume kinds the controller builds.
	proxy.Spec.Listeners = append(proxy.Spec.Listeners, praxisv1alpha1.Listener{
		Name: "tls", Port: 8443, FilterChains: []string{"main"},
		TLS: &praxisv1alpha1.ListenerTLS{
			CertificateRef: praxisv1alpha1.LocalReference{Name: "gw-tls"},
		},
	})

	var deploymentUpdates atomic.Int32
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "gw-tls", Namespace: proxy.Namespace},
			Data: map[string][]byte{
				tlsCertificateKey: []byte("cert"),
				tlsPrivateKeyKey:  []byte("key"),
			},
		}, &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "caller", Namespace: proxy.Namespace},
		}).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					deploymentUpdates.Add(1)
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile proxy: %v", err)
		}
	}

	reconcile()

	// Simulate the API server's pod-template defaulting on the stored
	// Deployment — the fields a real API server fills in when they are
	// left unset on a pod template (observed on a kind cluster): an
	// empty securityContext and resources, defaultMode 0644 on the
	// ConfigMap and Secret volumes, the pull policy and termination
	// message on the container, and the restart policy, DNS policy,
	// scheduler, and termination grace period on the pod. The rendered
	// template must match every one of them, or an unchanged reconcile
	// diffs against the stored object and churns updates.
	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	deploy.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{}
	deploy.Spec.Template.Spec.RestartPolicy = corev1.RestartPolicyAlways
	deploy.Spec.Template.Spec.DNSPolicy = corev1.DNSClusterFirst
	deploy.Spec.Template.Spec.SchedulerName = corev1.DefaultSchedulerName
	deploy.Spec.Template.Spec.DeprecatedServiceAccount = deploy.Spec.Template.Spec.ServiceAccountName
	deploy.Spec.Template.Spec.TerminationGracePeriodSeconds = new(defaultTerminationGracePeriod)
	deploy.Spec.Template.Spec.Containers[0].ImagePullPolicy = corev1.PullIfNotPresent
	deploy.Spec.Template.Spec.Containers[0].TerminationMessagePath = corev1.TerminationMessagePathDefault
	deploy.Spec.Template.Spec.Containers[0].TerminationMessagePolicy = corev1.TerminationMessageReadFile
	for i := range deploy.Spec.Template.Spec.Volumes {
		vol := &deploy.Spec.Template.Spec.Volumes[i]
		switch {
		case vol.ConfigMap != nil:
			vol.ConfigMap.DefaultMode = new(int32(volumeDefaultMode))
		case vol.Secret != nil:
			vol.Secret.DefaultMode = new(int32(volumeDefaultMode))
		}
	}
	if err := cl.Update(ctx, deploy); err != nil {
		t.Fatalf("seed API-defaulted deployment: %v", err)
	}
	deploymentUpdates.Store(0)

	// An unchanged reconcile against the API-defaulted Deployment must
	// make no Deployment update request.
	reconcile()
	if n := deploymentUpdates.Load(); n != 0 {
		t.Fatalf("unchanged reconcile sent %d Deployment update requests, want 0", n)
	}
}

func TestReconcileProxy_StableWithoutTokenDeclarations(t *testing.T) {
	for _, withPolicy := range []bool{false, true} {
		proxy := guardTestProxy()
		objects := []client.Object{proxy}
		if withPolicy {
			proxy = policyRefProxy()
			objects = []client.Object{proxy, guardPolicy("kind: guard\nv: 1")}
		}
		scheme := proxyTestScheme(t)
		cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).
			WithObjects(objects...).Build()
		r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		key := client.ObjectKeyFromObject(proxy)
		reconcile := func() (*praxisv1alpha1.Proxy, *appsv1.Deployment) {
			t.Helper()
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			current := &praxisv1alpha1.Proxy{}
			deploy := &appsv1.Deployment{}
			if err := cl.Get(t.Context(), key, current); err != nil {
				t.Fatal(err)
			}
			if err := cl.Get(t.Context(), key, deploy); err != nil {
				t.Fatal(err)
			}
			return current, deploy
		}
		before, old := reconcile()
		after, current := reconcile()
		if before.Status.DesiredRevision == "" || before.Status.DesiredRevision != after.Status.DesiredRevision ||
			old.Spec.Template.Annotations[startupRevisionAnnotation] == "" ||
			!reflect.DeepEqual(old.Spec.Template, current.Spec.Template) {
			t.Errorf("unchanged proxy (policy=%v) changed its revision or Pod template", withPolicy)
		}
		if current.Spec.Template.Spec.ServiceAccountName != "" ||
			current.Spec.Template.Spec.AutomountServiceAccountToken != nil {
			t.Errorf("unexpected identity: %+v", current.Spec.Template.Spec)
		}
		if _, found := findPolicyVolume(current); found != withPolicy {
			t.Errorf("policy volume present=%v, want %v", found, withPolicy)
		}
		if fetchConfigMap(t, cl, configVolumeCMName(t, current)).Data[configFileName] == "" {
			t.Error("published ConfigMap has no configuration")
		}
	}
}

func TestReconcileProxy_TokenMounts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity string
		tokens   []praxisv1alpha1.ServiceAccountToken
	}{
		{name: "omitted"},
		{name: "identity only", identity: "caller"},
		{name: "empty inventory", identity: "caller", tokens: []praxisv1alpha1.ServiceAccountToken{}},
		{name: "populated", identity: "caller", tokens: []praxisv1alpha1.ServiceAccountToken{
			{Name: "beta", Audience: new("receiver"), ExpirationSeconds: new(int64(7200))}, {Name: "alpha"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			proxy := policyRefProxy()
			proxy.Spec.ServiceAccountName = tc.identity
			proxy.Spec.ServiceAccountTokens = tc.tokens
			proxy.Spec.FilterChains = append(proxy.Spec.FilterChains, praxisv1alpha1.ProxyFilterChain{
				Name: "other", Filters: []praxisv1alpha1.FilterEntry{{
					Name: "id", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "request_id", Files: []praxisv1alpha1.FileReference{{
						Name: "credentials", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "keys"},
					}}},
				}},
			})
			proxy.Spec.Listeners[0].FilterChains = append(proxy.Spec.Listeners[0].FilterChains, "other")
			scheme := proxyTestScheme(t)
			objects := []client.Object{proxy, guardPolicy("kind: guard\n"), &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "keys", Namespace: "default"}, Data: map[string][]byte{"a": []byte("value")},
			}}
			if tc.identity != "" {
				objects = append(objects, &corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: tc.identity, Namespace: "default"},
				})
			}
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).
				WithObjects(objects...).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			key := client.ObjectKeyFromObject(proxy)
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			deploy := &appsv1.Deployment{}
			if err := cl.Get(t.Context(), key, deploy); err != nil {
				t.Fatal(err)
			}
			pod := deploy.Spec.Template.Spec
			if pod.ServiceAccountName != tc.identity || pod.DeprecatedServiceAccount != tc.identity ||
				pod.AutomountServiceAccountToken != nil {
				t.Errorf("identity=%q alias=%q automount=%v", pod.ServiceAccountName,
					pod.DeprecatedServiceAccount, pod.AutomountServiceAccountToken)
			}
			assertTokenInventory(t, deploy, tc.tokens)
			if _, ok := findPolicyVolume(deploy); !ok {
				t.Error("policy documents volume missing")
			}
			secretFound := false
			for _, volume := range pod.Volumes {
				if volume.Secret != nil && volume.Secret.SecretName == "keys" {
					secretFound = true
				}
			}
			if !secretFound {
				t.Error("existing Secret projection missing")
			}
		})
	}
}

func TestReconcileProxy_TokenRevisions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*praxisv1alpha1.Proxy)
		change  func(*praxisv1alpha1.Proxy)
		changed bool
	}{
		{"identity only", func(p *praxisv1alpha1.Proxy) {
			p.Spec.ServiceAccountName = ""
			p.Spec.ServiceAccountTokens = nil
		}, func(p *praxisv1alpha1.Proxy) { p.Spec.ServiceAccountName = "caller" }, true},
		{"identity", nil, func(p *praxisv1alpha1.Proxy) { p.Spec.ServiceAccountName = "other" }, true},
		{"identity removal", func(p *praxisv1alpha1.Proxy) { p.Spec.ServiceAccountTokens = nil },
			func(p *praxisv1alpha1.Proxy) { p.Spec.ServiceAccountName = "" }, true},
		{"add declaration", nil, func(p *praxisv1alpha1.Proxy) {
			p.Spec.ServiceAccountTokens = append(p.Spec.ServiceAccountTokens, praxisv1alpha1.ServiceAccountToken{Name: "gamma"})
		}, true},
		{"remove one", nil, func(p *praxisv1alpha1.Proxy) { p.Spec.ServiceAccountTokens = p.Spec.ServiceAccountTokens[1:] }, true},
		{"remove all", nil, func(p *praxisv1alpha1.Proxy) { p.Spec.ServiceAccountTokens = nil }, true},
		{"audience", nil, func(p *praxisv1alpha1.Proxy) { p.Spec.ServiceAccountTokens[0].Audience = new("receiver") }, true},
		{"lifetime", nil, func(p *praxisv1alpha1.Proxy) { p.Spec.ServiceAccountTokens[0].ExpirationSeconds = new(int64(7200)) }, true},
		{"reordering", nil, func(p *praxisv1alpha1.Proxy) {
			p.Spec.ServiceAccountTokens[0], p.Spec.ServiceAccountTokens[1] = p.Spec.ServiceAccountTokens[1], p.Spec.ServiceAccountTokens[0]
		}, false},
		{"explicit default", nil, func(p *praxisv1alpha1.Proxy) { p.Spec.ServiceAccountTokens[0].ExpirationSeconds = new(int64(3600)) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			proxy := policyRefProxy()
			proxy.Spec.ServiceAccountName = "caller"
			proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "alpha"}, {Name: "beta"}}
			if tc.setup != nil {
				tc.setup(proxy)
			}
			scheme := proxyTestScheme(t)
			// Add SAs for all identities the cases exercise so the SA
			// resolution step in resolveReferences does not block publication.
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).
				WithObjects(proxy, guardPolicy("kind: guard\n"),
					&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "caller", Namespace: "default"}},
					&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default"}},
				).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			key := client.ObjectKeyFromObject(proxy)
			reconcile := func() (*praxisv1alpha1.Proxy, *appsv1.Deployment) {
				t.Helper()
				if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
					t.Fatal(err)
				}
				result, deploy := &praxisv1alpha1.Proxy{}, &appsv1.Deployment{}
				if err := cl.Get(t.Context(), key, result); err != nil {
					t.Fatal(err)
				}
				if err := cl.Get(t.Context(), key, deploy); err != nil {
					t.Fatal(err)
				}
				return result, deploy
			}
			before, old := reconcile()
			tc.change(before)
			if err := cl.Update(t.Context(), before); err != nil {
				t.Fatal(err)
			}
			after, current := reconcile()
			oldPolicy, oldFound := findPolicyVolume(old)
			newPolicy, newFound := findPolicyVolume(current)
			if !oldFound || !newFound {
				t.Fatal("policy volume missing")
			}
			checks := map[string]bool{
				"desired revision": before.Status.DesiredRevision != after.Status.DesiredRevision,
				"startup revision": old.Spec.Template.Annotations[startupRevisionAnnotation] != current.Spec.Template.Annotations[startupRevisionAnnotation],
				"native ConfigMap": configVolumeCMName(t, old) != configVolumeCMName(t, current),
				"policy ConfigMap": oldPolicy.ConfigMap.Name != newPolicy.ConfigMap.Name,
				"pod template":     !reflect.DeepEqual(old.Spec.Template, current.Spec.Template),
			}
			for name, changed := range checks {
				if changed != tc.changed {
					t.Errorf("%s changed=%v, want %v", name, changed, tc.changed)
				}
			}
			if !reflect.DeepEqual(old.Spec.Strategy, current.Spec.Strategy) {
				t.Error("deployment strategy changed")
			}
			pod := current.Spec.Template.Spec
			if pod.ServiceAccountName != before.Spec.ServiceAccountName ||
				pod.DeprecatedServiceAccount != before.Spec.ServiceAccountName {
				t.Errorf("applied identity=%q alias=%q, want %q", pod.ServiceAccountName,
					pod.DeprecatedServiceAccount, before.Spec.ServiceAccountName)
			}
			if pod.AutomountServiceAccountToken != nil {
				t.Error("automount must remain unset")
			}
			assertTokenInventory(t, current, before.Spec.ServiceAccountTokens)
		})
	}
}

func TestReconcileProxy_TokenAndConfigChangeKeepsOldConfigMapPair(t *testing.T) {
	proxy := policyRefProxy()
	proxy.Spec.ServiceAccountName = "caller"
	proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, praxisv1alpha1.FilterEntry{
		Name: "rate", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit", Config: &runtime.RawExtension{Raw: []byte(`{"requests_per_second":10}`)}},
	})
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}, &appsv1.Deployment{}).
		WithObjects(proxy, guardPolicy("kind: guard\n"),
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "caller", Namespace: proxy.Namespace}},
		).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() *appsv1.Deployment {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		deploy := &appsv1.Deployment{}
		if err := cl.Get(t.Context(), key, deploy); err != nil {
			t.Fatal(err)
		}
		return deploy
	}
	old := reconcile()
	oldPolicy, ok := findPolicyVolume(old)
	if !ok {
		t.Fatal("policy volume missing")
	}
	oldConfig := fetchConfigMap(t, cl, configVolumeCMName(t, old))
	oldDocuments := fetchConfigMap(t, cl, oldPolicy.ConfigMap.Name)
	if err := cl.Get(t.Context(), key, proxy); err != nil {
		t.Fatal(err)
	}
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "alpha"}}
	proxy.Spec.FilterChains[0].Filters[1].InlineFilter.Config.Raw = []byte(`{"requests_per_second":25}`)
	if err := cl.Update(t.Context(), proxy); err != nil {
		t.Fatal(err)
	}
	current := reconcile()
	newPolicy, ok := findPolicyVolume(current)
	if !ok {
		t.Fatal("policy volume missing")
	}
	newConfig := fetchConfigMap(t, cl, configVolumeCMName(t, current))
	newDocuments := fetchConfigMap(t, cl, newPolicy.ConfigMap.Name)
	if oldConfig.Name == newConfig.Name || oldDocuments.Name == newDocuments.Name {
		t.Fatal("simultaneous change must select a new ConfigMap pair")
	}
	if strings.TrimPrefix(newConfig.Name, "gw-config-") != strings.TrimPrefix(newDocuments.Name, "gw-policies-") {
		t.Error("new ConfigMaps do not share the same layout key")
	}
	if oldConfig.Data[configFileName] == newConfig.Data[configFileName] {
		t.Error("new configuration was not published")
	}
	for _, cm := range []*corev1.ConfigMap{oldConfig, oldDocuments} {
		if got := fetchConfigMap(t, cl, cm.Name); !maps.Equal(got.Data, cm.Data) {
			t.Errorf("old ConfigMap %q was modified before rollout", cm.Name)
		}
	}

	// A later configuration-only edit keeps the new pair and hot-reloads.
	if err := cl.Get(t.Context(), key, proxy); err != nil {
		t.Fatal(err)
	}
	previousRevision := proxy.Status.DesiredRevision
	proxy.Spec.FilterChains[0].Filters[1].InlineFilter.Config.Raw = []byte(`{"requests_per_second":40}`)
	if err := cl.Update(t.Context(), proxy); err != nil {
		t.Fatal(err)
	}
	reloaded := reconcile()
	reloadedPolicy, ok := findPolicyVolume(reloaded)
	if !ok {
		t.Fatal("policy volume missing after hot reload")
	}
	if !reflect.DeepEqual(current.Spec.Template, reloaded.Spec.Template) ||
		configVolumeCMName(t, reloaded) != newConfig.Name || reloadedPolicy.ConfigMap.Name != newDocuments.Name {
		t.Error("configuration-only edit changed the template or ConfigMap pair")
	}
	if err := cl.Get(t.Context(), key, proxy); err != nil {
		t.Fatal(err)
	}
	if proxy.Status.DesiredRevision == previousRevision ||
		fetchConfigMap(t, cl, newConfig.Name).Data[configFileName] == newConfig.Data[configFileName] {
		t.Error("configuration-only edit did not publish the new configuration and revision")
	}
}

func TestReconcileProxy_TokenChangesPreserveRollingStrategy(t *testing.T) {
	proxy := guardTestProxy()
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy,
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "caller", Namespace: proxy.Namespace}},
	).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	deploy := &appsv1.Deployment{}
	if err := cl.Get(t.Context(), key, deploy); err != nil {
		t.Fatal(err)
	}
	strategy := appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: new(intstr.FromInt32(2))}}
	deploy.Spec.Strategy = strategy
	if err := cl.Update(t.Context(), deploy); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), key, proxy); err != nil {
		t.Fatal(err)
	}
	proxy.Spec.ServiceAccountName = "caller"
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "alpha"}}
	if err := cl.Update(t.Context(), proxy); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := cl.Get(t.Context(), key, deploy); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(deploy.Spec.Strategy, strategy) {
		t.Errorf("rollout strategy changed: %+v", deploy.Spec.Strategy)
	}
}

// TestStartupRevisionIncludesAdmin pins the metrics listener into the
// startup revision: both admin listeners bind at startup in the runtime, so
// a metricsAddress edit must roll replacement pods rather than hot-reload.
// The whole spec.Admin is hashed, so the test guards the wiring by hashing
// the same spec with and without the metrics address.
func TestStartupRevisionIncludesAdmin(t *testing.T) {
	t.Parallel()

	base := &praxisv1alpha1.ProxySpec{
		Image:     "ghcr.io/praxis-proxy/praxis:latest",
		Admin:     &praxisv1alpha1.Admin{Address: "127.0.0.1:19901"},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	withMetrics := base.DeepCopy()
	withMetrics.Admin.MetricsAddress = "127.0.0.1:19902"

	before, err := startupRevisionWithTokens(base, nil)
	if err != nil {
		t.Fatalf("startup revision: %v", err)
	}
	after, err := startupRevisionWithTokens(withMetrics, nil)
	if err != nil {
		t.Fatalf("startup revision: %v", err)
	}
	if before == after {
		t.Error("a metricsAddress change must change the startup revision: the metrics listener binds at startup")
	}
}

// TestStartupRevisionLogOverrides pins the reload-semantics boundary inside
// the startup revision: the logging block participates (the subscriber is
// initialized once per process), while logOverrides must not (they
// hot-reload). A future change that hashes the whole ProxyRuntime fails
// here before it rolls pods on every level edit.
func TestStartupRevisionLogOverrides(t *testing.T) {
	t.Parallel()

	base := &praxisv1alpha1.ProxySpec{
		Image:     "ghcr.io/praxis-proxy/praxis:latest",
		Runtime:   &praxisv1alpha1.ProxyRuntime{},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	withOverrides := base.DeepCopy()
	withOverrides.Runtime.LogOverrides = []praxisv1alpha1.LogOverride{
		{Module: "praxis", Level: "debug"},
	}
	withLogging := base.DeepCopy()
	withLogging.Runtime.Logging = &praxisv1alpha1.RuntimeLogging{Output: new("stderr")}

	without, err := startupRevisionWithTokens(base, nil)
	if err != nil {
		t.Fatalf("startup revision: %v", err)
	}
	afterOverrides, err := startupRevisionWithTokens(withOverrides, nil)
	if err != nil {
		t.Fatalf("startup revision: %v", err)
	}
	if without != afterOverrides {
		t.Error("logOverrides hot-reload; they must not change the startup revision")
	}
	afterLogging, err := startupRevisionWithTokens(withLogging, nil)
	if err != nil {
		t.Fatalf("startup revision: %v", err)
	}
	if without == afterLogging {
		t.Error("a runtime.logging change must change the startup revision: the subscriber initializes once per process")
	}
}

// TestStartupRevisionIncludesTelemetry pins telemetry into the startup
// revision: the runtime initializes its tracing provider from the loaded
// config and holds it for the process lifetime — a reload silently ignores
// telemetry changes, so the rollout this hash triggers is the only signal an
// edit took effect.
func TestStartupRevisionIncludesTelemetry(t *testing.T) {
	t.Parallel()

	base := &praxisv1alpha1.ProxySpec{
		Image:     "ghcr.io/praxis-proxy/praxis:latest",
		Telemetry: &praxisv1alpha1.Telemetry{ServiceName: "praxis-edge"},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	withEndpoint := base.DeepCopy()
	withEndpoint.Telemetry.OTLPEndpoint = "http://collector.observability:4317"

	before, err := startupRevisionWithTokens(base, nil)
	if err != nil {
		t.Fatalf("startup revision: %v", err)
	}
	after, err := startupRevisionWithTokens(withEndpoint, nil)
	if err != nil {
		t.Fatalf("startup revision: %v", err)
	}
	if before == after {
		t.Error("a telemetry change must change the startup revision: the runtime ignores telemetry changes on reload")
	}
}

// TestStartupRevisionUpgradeTransparent pins the upgrade transparency the
// conditional inputs give the startup revision: a spec that sets no runtime
// logging and no telemetry hashes over exactly the inputs a controller
// without those fields used, so upgrading does not roll its pods. This test
// intentionally hardcodes the pre-observability input list — a future
// restart-required input added to startupRevisionWithTokens breaks it and
// forces a conscious choice between extending this list (rolling every
// proxy once on upgrade) and participating conditionally.
func TestStartupRevisionUpgradeTransparent(t *testing.T) {
	t.Parallel()

	spec := &praxisv1alpha1.ProxySpec{
		Image:     "ghcr.io/praxis-proxy/praxis:latest",
		Admin:     &praxisv1alpha1.Admin{Address: "127.0.0.1:19901"},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	got, err := startupRevisionWithTokens(spec, nil)
	if err != nil {
		t.Fatalf("startup revision: %v", err)
	}
	want, err := computeRevision(spec.Listeners, spec.Admin, spec.InsecureOptions, spec.Image, spec.SecretEnv,
		spec.ServiceAccountName, nil)
	if err != nil {
		t.Fatalf("reference revision: %v", err)
	}
	if got != want {
		t.Errorf("a spec without runtime logging or telemetry must hash identically to the pre-observability input list: got %s, want %s", got, want)
	}
}
