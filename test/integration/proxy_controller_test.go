package integration

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

const proxyReconcileTimeout = 5 * time.Second

func validProxy(name string) *praxisv1alpha1.Proxy {
	return &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: name + "-",
			Namespace:    "default",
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

func acceptedCondition(ctx context.Context, proxy *praxisv1alpha1.Proxy) *metav1.Condition {
	got := &praxisv1alpha1.Proxy{}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
	proxy.Status = got.Status
	proxy.ResourceVersion = got.ResourceVersion
	proxy.Generation = got.Generation
	return meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
}

func createProxy(ctx context.Context, proxy *praxisv1alpha1.Proxy) {
	Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
	DeferCleanup(func(ctx context.Context) error {
		return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
	})
}

// expectKubernetesServiceFamily pins the primary-family signal the
// controller reads: clusterPrimaryIPFamily inspects the
// default/kubernetes Service, which the envtest control plane
// bootstraps from its own service network. Tests that assert
// family-aware readiness wiring call this so a changed bootstrap fails
// here with a clear message instead of as unrelated readiness assertion
// failures.
func expectKubernetesServiceFamily(ctx context.Context, family corev1.IPFamily) error {
	kubernetes := &corev1.Service{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "kubernetes"}, kubernetes); err != nil {
		return fmt.Errorf("get default/kubernetes service: %w", err)
	}
	if len(kubernetes.Spec.IPFamilies) != 1 || kubernetes.Spec.IPFamilies[0] != family {
		return fmt.Errorf("default/kubernetes reports families %v, want [%s]", kubernetes.Spec.IPFamilies, family)
	}
	return nil
}

// configCMName returns the config ConfigMap name the proxy's Deployment mounts.
// The name carries the mount-layout key; resolve it from the Deployment volume.
func configCMName(ctx context.Context, proxy *praxisv1alpha1.Proxy) (string, error) {
	deploy := &appsv1.Deployment{}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy); err != nil {
		return "", err
	}
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name == "praxis-config" && v.ConfigMap != nil {
			return v.ConfigMap.Name, nil
		}
	}
	return "", fmt.Errorf("deployment %s mounts no praxis-config volume", proxy.Name)
}

// emptyLayoutConfigName obtains the current empty-layout suffix from a live
// proxy, so ownership tests can occupy the target name before it is created.
func emptyLayoutConfigName(ctx context.Context, target string) string {
	probe := validProxy("layout-probe")
	createProxy(ctx, probe)
	var name string
	Eventually(func(ctx context.Context) error {
		var err error
		name, err = configCMName(ctx, probe)
		return err
	}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	return target + strings.TrimPrefix(name, probe.Name)
}

func expectNoProxyConfigMap(ctx context.Context, proxy *praxisv1alpha1.Proxy) {
	var configMaps corev1.ConfigMapList
	Expect(k8sClient.List(ctx, &configMaps, client.InNamespace(proxy.Namespace))).To(Succeed())
	for _, configMap := range configMaps.Items {
		Expect(strings.HasPrefix(configMap.Name, proxy.Name+"-config")).To(BeFalse())
	}
}

// policyRefEntry returns a filter entry referencing a Policy in the
// proxy's namespace.
func policyRefEntry(name string) praxisv1alpha1.FilterEntry {
	return praxisv1alpha1.FilterEntry{
		Name: "policy",
		Ref: &praxisv1alpha1.FilterReference{
			Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: name,
		},
	}
}

var _ = Describe("Proxy Controller", func() {
	expectValidationError := func(ctx context.Context, proxy *praxisv1alpha1.Proxy, substring string) {
		Eventually(func(gom Gomega, ctx context.Context) {
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(cond.Reason).To(Equal("ValidationError"))
			gom.Expect(cond.Message).To(ContainSubstring(substring))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	}

	It("should set Accepted=True for a valid proxy spec", func(ctx context.Context) {
		proxy := validProxy("valid")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(cond.Reason).To(Equal("Valid"))
			gom.Expect(proxy.Status.ObservedGeneration).To(Equal(proxy.Generation))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should reject duplicate entry names within a chain", func(ctx context.Context) {
		proxy := validProxy("dup-entry")
		proxy.Spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
			Name: "chain",
			Filters: []praxisv1alpha1.FilterEntry{
				{Name: "dup", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
				{Name: "dup", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
			},
		}}
		proxy.Spec.Listeners[0].FilterChains = []string{"chain"}
		createProxy(ctx, proxy)

		expectValidationError(ctx, proxy, "duplicate entry name")
	})

	It("should reject duplicate entry names within a listener pipeline", func(ctx context.Context) {
		proxy := validProxy("dup-pipeline-name")
		proxy.Spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{
			{Name: "chain-a", Filters: []praxisv1alpha1.FilterEntry{
				{Name: "shared", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
			}},
			{Name: "chain-b", Filters: []praxisv1alpha1.FilterEntry{
				{Name: "shared", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "access_log"}},
			}},
		}
		proxy.Spec.Listeners[0].FilterChains = []string{"chain-a", "chain-b"}
		createProxy(ctx, proxy)

		expectValidationError(ctx, proxy, `duplicate entry name "shared" in listener "http" pipeline`)
	})

	It("should reject terminal filter that is not last in chain", func(ctx context.Context) {
		proxy := validProxy("terminal-not-last")
		proxy.Spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
			Name: "chain",
			Filters: []praxisv1alpha1.FilterEntry{
				{Name: "term", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "iterative_request_router"}},
				{Name: "after", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
			},
		}}
		proxy.Spec.Listeners[0].FilterChains = []string{"chain"}
		createProxy(ctx, proxy)

		expectValidationError(ctx, proxy, "terminal filter")
	})

	It("should reject listener referencing undefined chain", func(ctx context.Context) {
		proxy := validProxy("undefined-chain-ref")
		proxy.Spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
			Name: "real",
			Filters: []praxisv1alpha1.FilterEntry{{
				Name: "f", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"},
			}},
		}}
		proxy.Spec.Listeners[0].FilterChains = []string{"real", "ghost"}
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(cond.Reason).To(Equal("ValidationError"))
			gom.Expect(cond.Message).To(ContainSubstring("undefined chain"))
			gom.Expect(cond.Message).To(ContainSubstring("ghost"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should report multiple validation errors together", func(ctx context.Context) {
		proxy := validProxy("multi-error")
		proxy.Spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
			Name: "chain",
			Filters: []praxisv1alpha1.FilterEntry{
				{Name: "dup", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
				{Name: "dup", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
			},
		}}
		proxy.Spec.Listeners[0].FilterChains = []string{"missing"}
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(cond.Reason).To(Equal("ValidationError"))
			gom.Expect(cond.Message).To(ContainSubstring("duplicate entry name"))
			gom.Expect(cond.Message).To(ContainSubstring("undefined chain"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should transition Accepted from False to True when spec is fixed", func(ctx context.Context) {
		proxy := validProxy("fix-transition")
		proxy.Spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
			Name: "chain",
			Filters: []praxisv1alpha1.FilterEntry{
				{Name: "term", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "iterative_request_router"}},
				{Name: "after", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
			},
		}}
		proxy.Spec.Listeners[0].FilterChains = []string{"chain"}
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		proxy.Spec.FilterChains[0].Filters = []praxisv1alpha1.FilterEntry{
			{Name: "after", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
			{Name: "term", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "iterative_request_router"}},
		}
		Expect(k8sClient.Update(ctx, proxy)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(proxy.Status.ObservedGeneration).To(Equal(proxy.Generation))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should transition Accepted from True to False when spec becomes invalid", func(ctx context.Context) {
		proxy := validProxy("regress-transition")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		proxy.Spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
			Name: "main",
			Filters: []praxisv1alpha1.FilterEntry{
				{Name: "term", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "iterative_request_router"}},
				{Name: "after", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
			},
		}}
		Expect(k8sClient.Update(ctx, proxy)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(cond.Reason).To(Equal("ValidationError"))
			gom.Expect(proxy.Status.ObservedGeneration).To(Equal(proxy.Generation))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should create a ConfigMap with rendered config for a valid proxy", func(ctx context.Context) {
		proxy := validProxy("cm-create")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data).To(HaveKey("config.yaml"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("listeners"))
			gom.Expect(cm.OwnerReferences).To(HaveLen(1))
			gom.Expect(cm.OwnerReferences[0].Name).To(Equal(proxy.Name))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should mount the live configuration directory", func(ctx context.Context) {
		proxy := validProxy("live-config")
		createProxy(ctx, proxy)
		Eventually(func(gom Gomega, ctx context.Context) {
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			volumes := deploy.Spec.Template.Spec.Volumes
			gom.Expect(volumes).To(HaveLen(1))
			gom.Expect(volumes[0].ConfigMap).NotTo(BeNil())
			mounts := deploy.Spec.Template.Spec.Containers[0].VolumeMounts
			gom.Expect(mounts).To(HaveLen(1))
			gom.Expect(mounts[0].MountPath).To(Equal("/etc/praxis/config"))
			gom.Expect(mounts[0].SubPath).To(BeEmpty())
			maps := &corev1.ConfigMapList{}
			gom.Expect(k8sClient.List(ctx, maps, client.InNamespace(proxy.Namespace))).To(Succeed())
			var owned []corev1.ConfigMap
			for _, cm := range maps.Items {
				if metav1.IsControlledBy(&cm, proxy) {
					owned = append(owned, cm)
				}
			}
			gom.Expect(owned).To(HaveLen(1))
			gom.Expect(volumes[0].ConfigMap.Name).To(Equal(owned[0].Name))
			gom.Expect(owned[0].Data["config.yaml"]).To(ContainSubstring("listeners"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("targets a dedicated readiness listener when no listener is pod-IP-reachable", func(ctx context.Context) {
		// renderedListener mirrors the listener entries of the rendered
		// Praxis config for structural assertions on config.yaml.
		type renderedListener struct {
			Name         string   `json:"name"`
			Address      string   `json:"address"`
			FilterChains []string `json:"filter_chains"`
		}
		type renderedChain struct {
			Name    string           `json:"name"`
			Filters []map[string]any `json:"filters"`
		}
		type renderedConfig struct {
			Listeners    []renderedListener `json:"listeners"`
			FilterChains []renderedChain    `json:"filter_chains"`
		}
		proxy := validProxy("readiness-dedicated")
		loopback := "127.0.0.1"
		proxy.Spec.Listeners[0].BindAddress = &loopback
		// This control plane bootstraps an IPv4-primary service network
		// (the same signal the controller reads), so the dedicated
		// readiness listener binds the IPv4 wildcard, not ::.
		Expect(expectKubernetesServiceFamily(ctx, corev1.IPv4Protocol)).To(Succeed())
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			// The kubelet dials the pod IP, which no specifically-bound
			// listener answers; the probe must target the controller's
			// dedicated readiness listener instead.
			probe := deploy.Spec.Template.Spec.Containers[0].ReadinessProbe
			gom.Expect(probe).NotTo(BeNil())
			gom.Expect(probe.TCPSocket).NotTo(BeNil())
			gom.Expect(probe.TCPSocket.Port.StrVal).To(Equal("readiness"))

			var readinessPort int32
			for _, port := range deploy.Spec.Template.Spec.Containers[0].Ports {
				if port.Name == "readiness" {
					readinessPort = port.ContainerPort
				}
			}
			gom.Expect(readinessPort).To(Equal(int32(19902)))

			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			// The dedicated readiness listener must be health-only: it
			// binds the wildcard of the pod network's primary family —
			// IPv4 here, since the control plane reports IPv4 as
			// primary — so the kubelet's dial to the pod IP succeeds,
			// and its chain cannot route application traffic.
			var rendered renderedConfig
			gom.Expect(yaml.Unmarshal([]byte(cm.Data["config.yaml"]), &rendered)).To(Succeed())
			var readiness *renderedListener
			for i := range rendered.Listeners {
				if rendered.Listeners[i].Name == "readiness" {
					readiness = &rendered.Listeners[i]
				}
			}
			gom.Expect(readiness).NotTo(BeNil())
			gom.Expect(readiness.Address).To(Equal("0.0.0.0:19902"))
			// The readiness listener references a dedicated health-only
			// chain — the Praxis validator rejects chainless HTTP
			// listeners — whose single static_response filter answers
			// with a fixed response without contacting any upstream.
			gom.Expect(readiness.FilterChains).To(Equal([]string{"readiness"}))
			var healthChain *renderedChain
			for i := range rendered.FilterChains {
				if rendered.FilterChains[i].Name == "readiness" {
					healthChain = &rendered.FilterChains[i]
				}
			}
			gom.Expect(healthChain).NotTo(BeNil())
			gom.Expect(healthChain.Filters).To(HaveLen(1))
			gom.Expect(healthChain.Filters[0]["filter"]).To(Equal("static_response"))
			gom.Expect(healthChain.Filters[0]["status"]).To(Equal(float64(200)))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should set Programmed condition and revision for a valid proxy", func(ctx context.Context) {
		proxy := validProxy("programmed")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(cond.Reason).To(Equal("ConfigPublished"))
			gom.Expect(got.Status.DesiredRevision).NotTo(BeEmpty())
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should set ResolvedRefs condition for a valid proxy", func(ctx context.Context) {
		proxy := validProxy("resolved")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(cond.Reason).To(Equal("ResolvedRefs"))
			// The Proxy status schema declares a fixed field set; reading
			// the reconciled object back as raw JSON proves the stored
			// status carries exactly those fields and nothing else.
			raw := &unstructured.Unstructured{}
			raw.SetGroupVersionKind(praxisv1alpha1.GroupVersion.WithKind("Proxy"))
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), raw)).To(Succeed())
			_, foundListeners, err := unstructured.NestedFieldNoCopy(raw.Object, "status", "listeners")
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(foundListeners).To(BeFalse(), "status.listeners must not be present")
			_, foundFilters, err := unstructured.NestedFieldNoCopy(raw.Object, "status", "availableFilters")
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(foundFilters).To(BeFalse(), "status.availableFilters must not be present")
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should not create ConfigMap for invalid proxy", func(ctx context.Context) {
		proxy := validProxy("cm-no-create")
		proxy.Spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
			Name: "chain",
			Filters: []praxisv1alpha1.FilterEntry{
				{Name: "dup", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
				{Name: "dup", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
			},
		}}
		proxy.Spec.Listeners[0].FilterChains = []string{"chain"}
		createProxy(ctx, proxy)

		expectValidationError(ctx, proxy, "duplicate entry name")

		expectNoProxyConfigMap(ctx, proxy)
	})

	It("reports a render error when inline config sets a reserved key", func(ctx context.Context) {
		proxy := validProxy("reserved-config")
		// The inline Config is copied over the rendered filter entry, so
		// a controller-owned key would override the field rendered from
		// the typed spec; the controller must reject it instead.
		proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Config =
			&runtime.RawExtension{Raw: []byte(`{"filter":"evil","burst":200}`)}
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			accepted := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(accepted.Reason).To(Equal("ConfigRenderError"))
			gom.Expect(accepted.Message).To(ContainSubstring(`reserved keys "filter"`))
			resolved := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(resolved).NotTo(BeNil())
			gom.Expect(resolved.Status).To(Equal(metav1.ConditionFalse))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// The conflicting spec must not publish anything.
		expectNoProxyConfigMap(ctx, proxy)
	})

	It("blocks publication while a referenced secret is missing", func(ctx context.Context) {
		proxy := validProxy("unresolved-refs")
		// The Deployment would mount the certificate Secret, so a
		// missing Secret must be reported as an unresolved reference
		// instead of published as a pod that can never start. The
		// reference is a fixed name: validProxy's name is generated
		// only at creation.
		proxy.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{
			CertificateRef: praxisv1alpha1.LocalReference{Name: "unresolved-refs-cert"},
		}
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			accepted := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(accepted.Reason).To(Equal("Valid"))
			resolved := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(resolved).NotTo(BeNil())
			gom.Expect(resolved.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(resolved.Reason).To(Equal("UnresolvedRefs"))
			gom.Expect(resolved.Message).To(ContainSubstring("not found"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// The unresolved reference must not publish anything.
		expectNoProxyConfigMap(ctx, proxy)

		// Creating the referenced Secret lets the proxy publish. The
		// requeue polls for it; an annotation touch triggers the
		// reconcile within the test's timeout.
		cert := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "unresolved-refs-cert", Namespace: proxy.Namespace},
			Data: map[string][]byte{
				"tls.crt": []byte("cert"),
				"tls.key": []byte("key"),
			},
		}
		Expect(k8sClient.Create(ctx, cert)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, cert))
		})
		got := &praxisv1alpha1.Proxy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
		if got.Annotations == nil {
			got.Annotations = map[string]string{}
		}
		got.Annotations["praxis.io/resolved-touch"] = "true"
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			resolved := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(resolved).NotTo(BeNil())
			gom.Expect(resolved.Status).To(Equal(metav1.ConditionTrue))
			programmed := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("rejects a public admin bind without the opt-in", func(ctx context.Context) {
		proxy := validProxy("admin-public")
		// The Praxis runtime refuses non-loopback admin binds at startup
		// without its allow_public_admin option, so the controller must
		// reject the spec before publishing a crash-looping config.
		proxy.Spec.Admin = &praxisv1alpha1.Admin{Address: "0.0.0.0:19901"}
		createProxy(ctx, proxy)

		expectValidationError(ctx, proxy, "allowPublicAdmin")

		expectNoProxyConfigMap(ctx, proxy)
	})

	It("publishes a public admin bind with the opt-in", func(ctx context.Context) {
		proxy := validProxy("admin-public-optin")
		allowPublic := true
		proxy.Spec.Admin = &praxisv1alpha1.Admin{Address: "0.0.0.0:19901"}
		proxy.Spec.InsecureOptions = &praxisv1alpha1.InsecureOptions{AllowPublicAdmin: &allowPublic}
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			// The opt-in must reach the rendered Praxis config: the
			// runtime only accepts the non-loopback admin bind with its
			// allow_public_admin option present.
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("allow_public_admin: true"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("19901"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("renders allowPrivateUpstreams into the Praxis config", func(ctx context.Context) {
		proxy := validProxy("private-upstreams")
		allowPrivate := true
		proxy.Spec.InsecureOptions = &praxisv1alpha1.InsecureOptions{AllowPrivateUpstreams: &allowPrivate}
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("allow_private_upstreams: true"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("renders the metrics listener and rolls pods when its address changes", func(ctx context.Context) {
		proxy := validProxy("admin-metrics")
		proxy.Spec.Admin = &praxisv1alpha1.Admin{MetricsAddress: "0.0.0.0:19902"}
		createProxy(ctx, proxy)

		var revisionBefore string
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("metrics_address:"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("0.0.0.0:19902"))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(deploy.Spec.Template.Spec.Containers[0].Ports).To(ContainElement(
				corev1.ContainerPort{Name: "metrics", ContainerPort: 19902, Protocol: corev1.ProtocolTCP}))
			revisionBefore = deploy.Spec.Template.Annotations["praxis.io/startup-revision"]
			gom.Expect(revisionBefore).NotTo(BeEmpty())
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.Admin.MetricsAddress = "0.0.0.0:19903"
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			// The metrics listener binds at startup: the edit must roll
			// replacement pods, not hot-reload.
			gom.Expect(deploy.Spec.Template.Annotations["praxis.io/startup-revision"]).
				NotTo(Equal(revisionBefore))
			gom.Expect(deploy.Spec.Template.Spec.Containers[0].Ports).To(ContainElement(
				corev1.ContainerPort{Name: "metrics", ContainerPort: 19903, Protocol: corev1.ProtocolTCP}))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("renders runtime logging and hot-reloads log overrides", func(ctx context.Context) {
		proxy := validProxy("runtime-logging")
		proxy.Spec.Runtime = &praxisv1alpha1.ProxyRuntime{
			Logging:      &praxisv1alpha1.RuntimeLogging{Output: new("stderr"), NonBlocking: new(false)},
			LogOverrides: []praxisv1alpha1.LogOverride{{Module: "praxis", Level: "info"}},
		}
		createProxy(ctx, proxy)

		var revisionBefore string
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("output: stderr"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("non_blocking: false"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("log_overrides:"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("praxis: info"))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			revisionBefore = deploy.Spec.Template.Annotations["praxis.io/startup-revision"]
			gom.Expect(revisionBefore).NotTo(BeEmpty())
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// A log override edit hot-reloads: the config moves, the startup
		// revision does not, so no pod rolls.
		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.Runtime.LogOverrides[0].Level = "debug"
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("praxis: debug"))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(deploy.Spec.Template.Annotations["praxis.io/startup-revision"]).
				To(Equal(revisionBefore))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// A logging edit changes the startup revision and rolls
		// replacement pods: the subscriber initializes once per process.
		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.Runtime.Logging.NonBlocking = new(true)
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("non_blocking: true"))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(deploy.Spec.Template.Annotations["praxis.io/startup-revision"]).
				NotTo(Equal(revisionBefore))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("renders filter duration and hot-reloads the toggle", func(ctx context.Context) {
		proxy := validProxy("filter-duration")
		proxy.Spec.Metrics = &praxisv1alpha1.ProxyMetrics{FilterDuration: new(true)}
		createProxy(ctx, proxy)

		var revisionBefore string
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("filter_duration: true"))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			revisionBefore = deploy.Spec.Template.Annotations["praxis.io/startup-revision"]
			gom.Expect(revisionBefore).NotTo(BeEmpty())
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// The toggle hot-reloads: the config moves, the startup revision
		// does not, so no pod rolls.
		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.Metrics.FilterDuration = new(false)
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("filter_duration: false"))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(deploy.Spec.Template.Annotations["praxis.io/startup-revision"]).
				To(Equal(revisionBefore))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("renders telemetry settings and rolls pods when they change", func(ctx context.Context) {
		proxy := validProxy("telemetry")
		proxy.Spec.Telemetry = &praxisv1alpha1.Telemetry{
			ServiceName:     "praxis-edge",
			OTLPEndpoint:    "http://collector.observability:4317",
			SamplingRatePpm: new(int32(100000)),
		}
		createProxy(ctx, proxy)

		var revisionBefore string
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("service_name: praxis-edge"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("otlp_endpoint: http://collector.observability:4317"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("sampling_rate: 0.1"))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			revisionBefore = deploy.Spec.Template.Annotations["praxis.io/startup-revision"]
			gom.Expect(revisionBefore).NotTo(BeEmpty())
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// A telemetry edit rolls replacement pods: the runtime holds its
		// tracing provider for the process lifetime and silently ignores
		// telemetry changes on reload, so the rollout is the only signal
		// the change took effect.
		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.Telemetry.SamplingRatePpm = new(int32(1000000))
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("sampling_rate: 1"))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(deploy.Spec.Template.Annotations["praxis.io/startup-revision"]).
				NotTo(Equal(revisionBefore))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should not adopt a pre-existing ConfigMap it does not control", func(ctx context.Context) {
		const proxyName = "adopt-guard"
		foreignName := emptyLayoutConfigName(ctx, proxyName)
		// A user-managed ConfigMap already occupies the name the controller
		// would use for this proxy's rendered config.
		foreign := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      foreignName,
				Namespace: "default",
			},
			Data: map[string]string{"config.yaml": "user-managed"},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, foreign))
		})

		proxy := validProxy(proxyName)
		proxy.GenerateName = ""
		proxy.Name = proxyName
		createProxy(ctx, proxy)

		// The controller must never overwrite or adopt the foreign ConfigMap,
		// and reconciliation must not proceed to the Deployment.
		Consistently(func(gom Gomega, ctx context.Context) {
			got := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      foreignName,
				Namespace: "default",
			}, got)).To(Succeed())
			gom.Expect(got.Data["config.yaml"]).To(Equal("user-managed"))
			gom.Expect(metav1.GetControllerOf(got)).To(BeNil())

			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      proxyName,
				Namespace: "default",
			}, deploy)).NotTo(Succeed())
		}).WithContext(ctx).WithTimeout(2 * time.Second).Should(Succeed())
	})

	It("should create a Deployment with correct container spec", func(ctx context.Context) {
		proxy := validProxy("deploy")
		// This control plane bootstraps an IPv4-primary service network,
		// so the default bind's IPv4 wildcard is probe-reachable through
		// the pod's IPv4 address and no dedicated readiness listener is
		// rendered.
		Expect(expectKubernetesServiceFamily(ctx, corev1.IPv4Protocol)).To(Succeed())
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(deploy.OwnerReferences).To(HaveLen(1))
			gom.Expect(deploy.OwnerReferences[0].Name).To(Equal(proxy.Name))
			gom.Expect(*deploy.Spec.Replicas).To(Equal(int32(1)))
			containers := deploy.Spec.Template.Spec.Containers
			gom.Expect(containers).To(HaveLen(1))
			gom.Expect(containers[0].Image).To(Equal(proxy.Spec.Image))
			// Only the listener's own named port: the default bind
			// renders the IPv4 wildcard, which answers the kubelet's
			// dial to the pod's IPv4 address on this IPv4-primary
			// control plane, so the probe targets the spec listener
			// directly.
			gom.Expect(containers[0].Ports).To(HaveLen(1))
			gom.Expect(containers[0].Ports[0].Name).To(Equal("http"))
			gom.Expect(containers[0].Ports[0].ContainerPort).To(Equal(int32(8080)))
			gom.Expect(deploy.Spec.Template.Annotations).To(HaveKey("praxis.io/startup-revision"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("keeps replacement pods unready until the listener readiness probe succeeds", func(ctx context.Context) {
		proxy := validProxy("readiness-probe")
		// This control plane bootstraps an IPv4-primary service network.
		Expect(expectKubernetesServiceFamily(ctx, corev1.IPv4Protocol)).To(Succeed())
		createProxy(ctx, proxy)

		// envtest runs no kubelet, so the observable contract is the probe
		// wiring: the pod template must carry a TCP readiness probe. The
		// default bind renders the IPv4 wildcard, which answers the
		// kubelet's dial to the pod's IPv4 address on this IPv4-primary
		// control plane, so the probe targets the spec listener's named
		// port directly and no dedicated readiness listener is needed.
		// Kubernetes then holds a replacement pod out of the Service
		// endpoints until Praxis has bound the listener and the probe
		// connection succeeds.
		var revisionBefore string
		Eventually(func(gom Gomega, ctx context.Context) {
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			containers := deploy.Spec.Template.Spec.Containers
			gom.Expect(containers).To(HaveLen(1))
			probe := containers[0].ReadinessProbe
			gom.Expect(probe).NotTo(BeNil())
			gom.Expect(probe.TCPSocket).NotTo(BeNil())
			gom.Expect(probe.TCPSocket.Port.StrVal).To(Equal("http"))
			revisionBefore = deploy.Spec.Template.Annotations["praxis.io/startup-revision"]
			gom.Expect(revisionBefore).NotTo(BeEmpty())
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// Listener changes require a new process and must roll a replacement pod.
		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.Listeners[0].Port = 9090
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			// The replacement template carries a new startup revision...
			gom.Expect(deploy.Spec.Template.Annotations["praxis.io/startup-revision"]).
				NotTo(Equal(revisionBefore))
			// ...and its pods stay probe-gated until the listener
			// accepts connections.
			probe := deploy.Spec.Template.Spec.Containers[0].ReadinessProbe
			gom.Expect(probe).NotTo(BeNil())
			gom.Expect(probe.TCPSocket).NotTo(BeNil())
			gom.Expect(probe.TCPSocket.Port.StrVal).To(Equal("http"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should create a Service exposing listener ports", func(ctx context.Context) {
		proxy := validProxy("svc")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			svc := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
			gom.Expect(svc.OwnerReferences).To(HaveLen(1))
			gom.Expect(svc.OwnerReferences[0].Name).To(Equal(proxy.Name))
			gom.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
			gom.Expect(svc.Spec.Ports).To(HaveLen(1))
			gom.Expect(svc.Spec.Ports[0].Port).To(Equal(int32(8080)))
			gom.Expect(svc.Spec.Ports[0].Name).To(Equal("http"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should create a Service for IPv6-wildcard binds on a single-family cluster", func(ctx context.Context) {
		proxy := validProxy("svc-wildcard")
		wildcard := "::"
		proxy.Spec.Listeners[0].BindAddress = &wildcard
		createProxy(ctx, proxy)

		// The API server here allocates a single family, so the Service
		// can only exist if the controller left the families for the API
		// server to choose instead of requesting both explicitly.
		Eventually(func(gom Gomega, ctx context.Context) {
			svc := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
			gom.Expect(svc.Spec.IPFamilies).To(Equal([]corev1.IPFamily{corev1.IPv4Protocol}))
			gom.Expect(svc.Spec.IPFamilyPolicy).NotTo(BeNil())
			gom.Expect(*svc.Spec.IPFamilyPolicy).To(Equal(corev1.IPFamilyPolicyPreferDualStack))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should set Ready=False when deployment has no ready replicas", func(ctx context.Context) {
		proxy := validProxy("ready-false")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(cond.Reason).To(Equal("NoReadyReplicas"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should publish filter changes without changing the pod template", func(ctx context.Context) {
		proxy := validProxy("update-filter")
		createProxy(ctx, proxy)

		var originalTemplate corev1.PodTemplateSpec
		var originalRevision string
		Eventually(func(gom Gomega, ctx context.Context) {
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			originalTemplate = deploy.Spec.Template
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			gom.Expect(got.Status.PublishedRevision).NotTo(BeEmpty())
			originalRevision = got.Status.PublishedRevision
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.FilterChains[0].Filters[0].InlineFilter.Type = "access_log"
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("access_log"))
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			gom.Expect(got.Status.PublishedRevision).NotTo(BeEmpty())
			gom.Expect(got.Status.PublishedRevision).NotTo(Equal(originalRevision))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(deploy.Spec.Template).To(Equal(originalTemplate))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should publish cluster changes without changing the pod template", func(ctx context.Context) {
		proxy := validProxy("update-cluster")
		proxy.Spec.Clusters = []praxisv1alpha1.ProxyCluster{{
			Name:      "summarizer",
			Endpoints: []praxisv1alpha1.ClusterEndpoint{{Address: "first.example:8000"}},
		}}
		createProxy(ctx, proxy)

		var originalTemplate corev1.PodTemplateSpec
		var originalRevision string
		Eventually(func(gom Gomega, ctx context.Context) {
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("first.example:8000"))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			originalTemplate = deploy.Spec.Template
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			gom.Expect(got.Status.PublishedRevision).NotTo(BeEmpty())
			originalRevision = got.Status.PublishedRevision
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.Clusters[0].Endpoints = []praxisv1alpha1.ClusterEndpoint{{Address: "second.example:8000"}}
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("second.example:8000"))
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			gom.Expect(got.Status.PublishedRevision).NotTo(Equal(originalRevision))
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(deploy.Spec.Template).To(Equal(originalTemplate))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should scale replicas without changing the pod template or publication revision", func(ctx context.Context) {
		proxy := validProxy("scale-proxy")
		createProxy(ctx, proxy)
		var originalTemplate corev1.PodTemplateSpec
		var originalRevision string
		Eventually(func(gom Gomega, ctx context.Context) {
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			originalTemplate = deploy.Spec.Template
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			gom.Expect(got.Status.PublishedRevision).NotTo(BeEmpty())
			originalRevision = got.Status.PublishedRevision
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.Replicas = new(int32(3))
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		Eventually(func(gom Gomega, ctx context.Context) {
			deploy := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(deploy.Spec.Replicas).To(HaveValue(Equal(int32(3))))
			gom.Expect(deploy.Spec.Template).To(Equal(originalTemplate))
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			gom.Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
			gom.Expect(got.Status.PublishedRevision).To(Equal(originalRevision))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("keeps the Service families when a bind changes to the IPv6 wildcard", func(ctx context.Context) {
		proxy := validProxy("svc-wildcard-update")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			svc := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
			gom.Expect(svc.Spec.IPFamilies).To(Equal([]corev1.IPFamily{corev1.IPv4Protocol}))
			// Refresh the proxy so the update below is not rejected as
			// a conflict against the reconciler's status writes.
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		wildcard := "::"
		proxy.Spec.Listeners[0].BindAddress = &wildcard
		Expect(k8sClient.Update(ctx, proxy)).To(Succeed())

		// The families are immutable once allocated, so the reconcile
		// must leave them alone rather than fail trying to clear them;
		// only the policy follows the wildcard bind.
		Eventually(func(gom Gomega, ctx context.Context) {
			svc := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
			gom.Expect(svc.Spec.IPFamilies).To(Equal([]corev1.IPFamily{corev1.IPv4Protocol}))
			gom.Expect(svc.Spec.IPFamilyPolicy).NotTo(BeNil())
			gom.Expect(*svc.Spec.IPFamilyPolicy).To(Equal(corev1.IPFamilyPolicyPreferDualStack))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("reports a Service family conflict in status when a bind drops a retained family", func(ctx context.Context) {
		proxy := validProxy("svc-family-conflict")
		createProxy(ctx, proxy)

		// The API server here is single-family and allocates [IPv4].
		var originalRevision string
		Eventually(func(gom Gomega, ctx context.Context) {
			svc := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
			gom.Expect(svc.Spec.IPFamilies).To(Equal([]corev1.IPFamily{corev1.IPv4Protocol}))
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			gom.Expect(got.Status.PublishedRevision).NotTo(BeEmpty())
			originalRevision = got.Status.PublishedRevision
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			v6 := "fd00::1"
			got.Spec.Listeners[0].BindAddress = &v6
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// The retained IPv4 family is immutable on the Service, so the
		// reconcile must say so in status instead of publishing the new
		// configuration and workload first and failing on the Service
		// update afterwards.
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(cond.Reason).To(Equal("ServiceFamilyConflict"))
			gom.Expect(cond.Message).To(ContainSubstring(`listener "http"`))
			gom.Expect(cond.Message).To(ContainSubstring("fd00::1"))
			gom.Expect(cond.Message).To(ContainSubstring("IPv4"))
			gom.Expect(got.Status.PublishedRevision).To(Equal(originalRevision))
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).NotTo(ContainSubstring("fd00::1"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// A bind that accepts the retained family publishes again and
		// clears the conflict.
		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			wildcard := "::"
			got.Spec.Listeners[0].BindAddress = &wildcard
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(got.Status.PublishedRevision).NotTo(Equal(originalRevision))
			svc := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
			gom.Expect(svc.Spec.IPFamilies).To(Equal([]corev1.IPFamily{corev1.IPv4Protocol}))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should update Service type when spec.service.type changes", func(ctx context.Context) {
		proxy := validProxy("update-svc-type")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			svc := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
			gom.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			nodePort := praxisv1alpha1.ServiceType(corev1.ServiceTypeNodePort)
			got.Spec.Service = &praxisv1alpha1.ProxyService{Type: &nodePort}
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			svc := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
			gom.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeNodePort))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// The API server allocated a node port for the listener. A later
		// spec change rebuilds the Service port list; the allocated
		// node port must follow the port by name instead of being
		// dropped for a fresh allocation, or clients of the node port
		// lose their endpoint on every reconcile that touches ports.
		var allocatedNodePort int32
		Eventually(func(gom Gomega, ctx context.Context) {
			svc := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
			gom.Expect(svc.Spec.Ports).To(HaveLen(1))
			gom.Expect(svc.Spec.Ports[0].NodePort).NotTo(Equal(int32(0)))
			allocatedNodePort = svc.Spec.Ports[0].NodePort
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.Listeners[0].Port = got.Spec.Listeners[0].Port + 1
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// The port number moving proves the reconcile ran; the node
		// port staying proves the allocation was carried across it.
		Eventually(func(gom Gomega, ctx context.Context) {
			svc := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
			gom.Expect(svc.Spec.Ports).To(HaveLen(1))
			gom.Expect(svc.Spec.Ports[0].Port).To(Equal(int32(8081)))
			gom.Expect(svc.Spec.Ports[0].NodePort).To(Equal(allocatedNodePort))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should update revision when spec.image changes", func(ctx context.Context) {
		proxy := validProxy("rev-image")
		createProxy(ctx, proxy)

		var origRevision string
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			gom.Expect(got.Status.DesiredRevision).NotTo(BeEmpty())
			origRevision = got.Status.DesiredRevision
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.Image = "ghcr.io/praxis-proxy/praxis:v2"
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			gom.Expect(got.Status.DesiredRevision).NotTo(BeEmpty())
			gom.Expect(got.Status.DesiredRevision).NotTo(Equal(origRevision))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should set Accepted=False and ResolvedRefs=False for unrenderable filter", func(ctx context.Context) {
		proxy := validProxy("render-error")
		proxy.Spec.FilterChains[0].Filters[0] = praxisv1alpha1.FilterEntry{
			Name: "unknown",
			Ref: &praxisv1alpha1.FilterReference{
				Group: "other.io",
				Kind:  "CustomFilter",
				Name:  "my-filter",
			},
		}
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			accepted := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(accepted.Reason).To(Equal("ConfigRenderError"))
			gom.Expect(accepted.Message).To(ContainSubstring("unsupported filter"))
			resolved := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(resolved).NotTo(BeNil())
			gom.Expect(resolved.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(resolved.Reason).To(Equal("ConfigRenderError"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should set Accepted=False and ResolvedRefs=False for an unresolved policy reference", func(ctx context.Context) {
		proxy := validProxy("unresolved-policy")
		proxy.Spec.FilterChains[0].Filters[0] = policyRefEntry("missing")
		createProxy(ctx, proxy)
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			for _, conditionType := range []string{
				praxisv1alpha1.ConditionTypeAccepted, praxisv1alpha1.ConditionTypeResolvedRefs,
			} {
				condition := meta.FindStatusCondition(got.Status.Conditions, conditionType)
				gom.Expect(condition).NotTo(BeNil())
				gom.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				gom.Expect(condition.Reason).To(Equal("ConfigRenderError"))
				gom.Expect(condition.Message).To(ContainSubstring("resolve policy"))
			}
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		expectNoProxyConfigMap(ctx, proxy)
		for _, object := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}} {
			key := client.ObjectKeyFromObject(proxy)
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, object))).To(BeTrue())
		}
	})

	It("should publish policy filter configuration for resolved policy references", func(ctx context.Context) {
		bodyAccess := praxisv1alpha1.BodyAccessReadWrite
		initTimeoutSeconds := int32(45)
		llmProvider := "openai"
		requireModel := true
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Name: "llm-guardrails", Namespace: "default"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "kind: policy-document",
				Filter: &praxisv1alpha1.PolicyFilterConfig{
					BodyAccess:         &bodyAccess,
					InitTimeoutSeconds: &initTimeoutSeconds,
					LLM: &praxisv1alpha1.PolicyLLMOptions{
						Provider:     &llmProvider,
						RequireModel: &requireModel,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, policy))
		})

		proxy := validProxy("resolved-policy")
		proxy.Spec.FilterChains[0].Filters[0] = policyRefEntry("llm-guardrails")
		createProxy(ctx, proxy)
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			for _, conditionType := range []string{
				praxisv1alpha1.ConditionTypeAccepted, praxisv1alpha1.ConditionTypeResolvedRefs,
			} {
				condition := meta.FindStatusCondition(got.Status.Conditions, conditionType)
				gom.Expect(condition).NotTo(BeNil())
				gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			}
			// Resolve the config ConfigMap name from the Deployment volume.
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			cm := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: name, Namespace: proxy.Namespace,
			}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("filter: policy"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring(
				"config_path: /etc/praxis/policies/default_llm-guardrails.yaml"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("body_access: read_write"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("init_timeout_secs: 45"))
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("provider: openai"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should re-render every referencing proxy when a policy's spec changes", func(ctx context.Context) {
		bodyAccess := praxisv1alpha1.BodyAccessReadWrite
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Name: "spec-change-policy", Namespace: "default"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "kind: policy-document",
				Filter:   &praxisv1alpha1.PolicyFilterConfig{BodyAccess: &bodyAccess},
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, policy))
		})

		proxy := validProxy("policy-spec-change")
		proxy.Spec.FilterChains[0].Filters[0] = policyRefEntry(policy.Name)
		createProxy(ctx, proxy)

		// The config ConfigMap name is mount-layout keyed for a policy proxy;
		// resolve it from the Deployment. Policy presence is stable across this
		// test, so the name does not change when the policy's filter config flips.
		var configMapKey types.NamespacedName
		Eventually(func(gom Gomega, ctx context.Context) {
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			configMapKey = types.NamespacedName{Name: name, Namespace: proxy.Namespace}
			cm := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, configMapKey, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("body_access: read_write"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// Flip the policy's filter config without touching the proxy:
		// only the policy watch's spec-change branch can trigger the
		// proxy to pick this up.
		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Policy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), got); err != nil {
				return err
			}
			readOnly := praxisv1alpha1.BodyAccessReadOnly
			got.Spec.Filter.BodyAccess = &readOnly
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			cm := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, configMapKey, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("body_access: read_only"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should re-render referencing proxies when a policy is deleted", func(ctx context.Context) {
		bodyAccess := praxisv1alpha1.BodyAccessReadWrite
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Name: "deleted-policy", Namespace: "default"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "kind: policy-document",
				Filter:   &praxisv1alpha1.PolicyFilterConfig{BodyAccess: &bodyAccess},
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, policy))
		})

		proxy := validProxy("policy-deleted")
		proxy.Spec.FilterChains[0].Filters[0] = policyRefEntry(policy.Name)
		createProxy(ctx, proxy)

		// The config ConfigMap name is mount-layout keyed for a policy proxy;
		// resolve it from the Deployment. A later policy deletion fails the render
		// and publishes nothing, so this keyed ConfigMap persists unchanged.
		var configMapKey types.NamespacedName
		var published string
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			condition := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
			gom.Expect(condition).NotTo(BeNil())
			gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))

			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			configMapKey = types.NamespacedName{Name: name, Namespace: proxy.Namespace}
			cm := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, configMapKey, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring("body_access: read_write"))
			published = cm.Data["config.yaml"]
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// Delete the policy without touching the proxy. Only the policy
		// watch's delete branch can enqueue the proxy: its own status
		// writes no longer re-enter Reconcile, and its owned children
		// are unaffected by the deletion.
		Expect(k8sClient.Delete(ctx, policy)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			for _, conditionType := range []string{
				praxisv1alpha1.ConditionTypeAccepted, praxisv1alpha1.ConditionTypeResolvedRefs,
			} {
				condition := meta.FindStatusCondition(got.Status.Conditions, conditionType)
				gom.Expect(condition).NotTo(BeNil())
				gom.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				gom.Expect(condition.Reason).To(Equal("ConfigRenderError"))
			}
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// The render fails before anything is published, so the last
		// valid configuration is still the one the data plane loads,
		// and Programmed still describes it. The render-error path
		// deliberately leaves Programmed alone — unlike the validation
		// path, which sets every condition False — because the
		// published ConfigMap is untouched and still valid.
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, configMapKey, cm)).To(Succeed())
		Expect(cm.Data["config.yaml"]).To(Equal(published))

		got := &praxisv1alpha1.Proxy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
		programmed := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
		Expect(programmed).NotTo(BeNil())
		Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
		Expect(programmed.Reason).To(Equal("ConfigPublished"))
	})

	It("should retain valid configuration when an unresolved policy reference is introduced", func(ctx context.Context) {
		proxy := validProxy("unresolved-transition")
		createProxy(ctx, proxy)
		var originalConfig string
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			condition := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(condition).NotTo(BeNil())
			gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			originalConfig = cm.Data["config.yaml"]
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		Eventually(func(ctx context.Context) error {
			got := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); err != nil {
				return err
			}
			got.Spec.FilterChains[0].Filters[0] = policyRefEntry("missing")
			return k8sClient.Update(ctx, got)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			for _, conditionType := range []string{
				praxisv1alpha1.ConditionTypeAccepted, praxisv1alpha1.ConditionTypeResolvedRefs,
			} {
				condition := meta.FindStatusCondition(got.Status.Conditions, conditionType)
				gom.Expect(condition).NotTo(BeNil())
				gom.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				gom.Expect(condition.Reason).To(Equal("ConfigRenderError"))
				gom.Expect(condition.ObservedGeneration).To(Equal(got.Generation))
			}
			// The previously valid configuration stays published and
			// programmed at its last valid generation.
			programmed := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(programmed.ObservedGeneration).To(BeNumerically("<", got.Generation))
			cm := &corev1.ConfigMap{}
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: proxy.Namespace}, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(Equal(originalConfig))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should handle deleted proxy gracefully", func(ctx context.Context) {
		proxy := validProxy("deleted")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Expect(k8sClient.Delete(ctx, proxy)).To(Succeed())

		Eventually(func(ctx context.Context) bool {
			err := mgrClient.Get(ctx, client.ObjectKeyFromObject(proxy), &praxisv1alpha1.Proxy{})
			return err != nil
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(BeTrue())

		reconciler := &praxis.ProxyReconciler{
			Client:    mgrClient,
			APIReader: k8sClient,
			Scheme:    mgrClient.Scheme(),
		}
		result, err := reconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(proxy),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{}))
	})
})

var _ = Describe("Proxy owned-child reconciliation", func() {
	// waitForChildren returns the proxy's owned ConfigMap, Deployment and
	// Service once all three exist.
	waitForChildren := func(ctx context.Context, proxy *praxisv1alpha1.Proxy) (
		*corev1.ConfigMap, *appsv1.Deployment, *corev1.Service,
	) {
		cm, deploy, svc := &corev1.ConfigMap{}, &appsv1.Deployment{}, &corev1.Service{}
		Eventually(func(gom Gomega, ctx context.Context) {
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: proxy.Namespace, Name: name,
			}, cm)).To(Succeed())
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), svc)).To(Succeed())
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		return cm, deploy, svc
	}

	It("should recreate a deleted owned ConfigMap", func(ctx context.Context) {
		proxy := validProxy("recreate-cm")
		createProxy(ctx, proxy)
		cm, _, _ := waitForChildren(ctx, proxy)
		originalUID := cm.UID

		Expect(k8sClient.Delete(ctx, cm)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cm), got)).To(Succeed())
			gom.Expect(got.UID).NotTo(Equal(originalUID))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should recreate a deleted owned Deployment", func(ctx context.Context) {
		proxy := validProxy("recreate-deploy")
		createProxy(ctx, proxy)
		_, deploy, _ := waitForChildren(ctx, proxy)
		originalUID := deploy.UID

		Expect(k8sClient.Delete(ctx, deploy)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deploy), got)).To(Succeed())
			gom.Expect(got.UID).NotTo(Equal(originalUID))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should recreate a deleted owned Service", func(ctx context.Context) {
		proxy := validProxy("recreate-svc")
		createProxy(ctx, proxy)
		_, _, svc := waitForChildren(ctx, proxy)
		originalUID := svc.UID

		Expect(k8sClient.Delete(ctx, svc)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &corev1.Service{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(svc), got)).To(Succeed())
			gom.Expect(got.UID).NotTo(Equal(originalUID))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should revert drift in an owned ConfigMap's rendered configuration", func(ctx context.Context) {
		proxy := validProxy("drift-cm")
		createProxy(ctx, proxy)
		cm, _, _ := waitForChildren(ctx, proxy)
		rendered := cm.Data["config.yaml"]
		Expect(rendered).To(ContainSubstring("rate_limit"))

		cm.Data["config.yaml"] = "filter_chains: []\n"
		Expect(k8sClient.Update(ctx, cm)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cm), got)).To(Succeed())
			gom.Expect(got.Data["config.yaml"]).To(Equal(rendered))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should revert drift in an owned Deployment's replica count", func(ctx context.Context) {
		proxy := validProxy("drift-deploy")
		createProxy(ctx, proxy)
		_, deploy, _ := waitForChildren(ctx, proxy)
		Expect(deploy.Spec.Replicas).NotTo(BeNil())
		Expect(*deploy.Spec.Replicas).To(Equal(int32(1)))

		drifted := int32(5)
		deploy.Spec.Replicas = &drifted
		Expect(k8sClient.Update(ctx, deploy)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deploy), got)).To(Succeed())
			gom.Expect(got.Spec.Replicas).NotTo(BeNil())
			gom.Expect(*got.Spec.Replicas).To(Equal(int32(1)))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})
})
