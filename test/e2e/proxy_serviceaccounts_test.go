package e2e

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	praxis "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Proxy service account token configuration", func() {
	const path = "/var/run/praxis/service-account-tokens/credential/token"
	var ns *corev1.Namespace
	var sa *corev1.ServiceAccount
	var proxy *praxis.Proxy
	var key client.ObjectKey
	var tokenVolumeName string
	BeforeEach(func(ctx context.Context) {
		const audience = "proxy-e2e.example"
		lifetime := int64(1800)
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-token-e2e-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, ns)) })
		sa = &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: ns.Name}}
		Expect(k8sClient.Create(ctx, sa)).To(Succeed())
		proxy = &praxis.Proxy{ObjectMeta: metav1.ObjectMeta{Name: "token", Namespace: ns.Name}, Spec: praxis.ProxySpec{
			Image: praxisImage(), Replicas: new(int32(1)), ServiceAccountName: sa.Name,
			ServiceAccountTokens: []praxis.ServiceAccountToken{{
				Name: "credential", Audience: new(audience), ExpirationSeconds: &lifetime,
			}},
			Listeners: []praxis.Listener{{Name: "http", Port: proxyInitialPort, FilterChains: []string{"main"}}},
			FilterChains: []praxis.ProxyFilterChain{{Name: "main", Filters: []praxis.FilterEntry{
				{Name: "guard", Ref: &praxis.FilterReference{
					Group: praxis.Group, Kind: praxis.PolicyKind, Name: "guard",
				}},
				{Name: "response", InlineFilter: &praxis.InlineFilter{
					Type: "static_response", Config: staticResponseFileConfig(200, "praxis://files/credential"),
					Files: []praxis.FileReference{{
						Name: "credential", ServiceAccountTokenRef: &praxis.ServiceAccountTokenReference{Name: "credential"},
					}},
				}},
			}}},
		}}
		// Use a route selector as an ordinary string to exercise Policy URI
		// rewriting without requiring a token-consuming Policy component.
		policy := &praxis.Policy{
			ObjectMeta: metav1.ObjectMeta{Name: "guard", Namespace: ns.Name},
			Spec: praxis.PolicySpec{
				Document: "engine_settings:\n  dispatch: policy\nroutes:\n" +
					"  - llm: praxis://files/policy-credential\n    authorization:\n" +
					"      pre_invocation:\n        - require(meta.method == 'GET')\n",
				Files: []praxis.FileReference{{
					Name: "policy-credential", ServiceAccountTokenRef: &praxis.ServiceAccountTokenReference{Name: "credential"},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		key = client.ObjectKeyFromObject(proxy)
	})
	It("publishes token settings and resolved alias paths", SpecTimeout(5*time.Minute), func(ctx context.Context) {
		const audience = "proxy-e2e.example"
		const lifetime = int64(1800)
		Eventually(func(gom Gomega, ctx context.Context) {
			dep := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			gom.Expect(metav1.IsControlledBy(dep, proxy)).To(BeTrue())
			gom.Expect(dep.Spec.Template.Spec.ServiceAccountName).To(Equal(sa.Name))
			var mount *corev1.VolumeMount
			for i := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
				m := &dep.Spec.Template.Spec.Containers[0].VolumeMounts[i]
				if m.MountPath == strings.TrimSuffix(path, "/token") {
					mount = m
				}
			}
			gom.Expect(mount).NotTo(BeNil())
			tokenVolumeName = mount.Name
			gom.Expect(mount.ReadOnly).To(BeTrue())
			var projection *corev1.ServiceAccountTokenProjection
			for _, v := range dep.Spec.Template.Spec.Volumes {
				if v.Name == mount.Name && v.Projected != nil {
					for _, s := range v.Projected.Sources {
						if s.ServiceAccountToken != nil {
							projection = s.ServiceAccountToken
						}
					}
				}
			}
			gom.Expect(projection).NotTo(BeNil())
			gom.Expect(projection.Audience).To(Equal(audience))
			gom.Expect(projection.ExpirationSeconds).NotTo(BeNil())
			gom.Expect(*projection.ExpirationSeconds).To(Equal(lifetime))
			gom.Expect(projection.Path).To(Equal("token"))
			cm := &corev1.ConfigMap{}
			cmKey := client.ObjectKey{Namespace: ns.Name, Name: configVolumeConfigMapName(dep)}
			gom.Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring(path))
			gom.Expect(cm.Data["config.yaml"]).NotTo(ContainSubstring("praxis://files/credential"))
			// Inspect the published Policy document through the ConfigMap
			// mounted by the workload; no container filesystem probe is needed.
			var policyConfigName string
			for _, policyMount := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
				if policyMount.MountPath != policyMountDir {
					continue
				}
				for _, volume := range dep.Spec.Template.Spec.Volumes {
					if volume.Name == policyMount.Name && volume.ConfigMap != nil {
						policyConfigName = volume.ConfigMap.Name
					}
				}
			}
			gom.Expect(policyConfigName).NotTo(BeEmpty())
			policyConfig := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name, Name: policyConfigName,
			}, policyConfig)).To(Succeed())
			gom.Expect(metav1.IsControlledBy(policyConfig, proxy)).To(BeTrue())
			gom.Expect(policyConfig.Data).To(HaveLen(1))
			for _, document := range policyConfig.Data {
				gom.Expect(document).To(ContainSubstring(path))
				gom.Expect(document).NotTo(ContainSubstring("praxis://files/"))
			}
			pods := &corev1.PodList{}
			gom.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(Succeed())
			found := false
			var pod corev1.Pod
			for _, candidate := range pods.Items {
				owner := metav1.GetControllerOf(&candidate)
				if owner == nil || owner.Kind != "ReplicaSet" || candidate.DeletionTimestamp != nil {
					continue
				}
				rs := &appsv1.ReplicaSet{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: owner.Name}, rs)).To(Succeed())
				if rs.UID == owner.UID && metav1.IsControlledBy(rs, dep) {
					pod = candidate
					found = true
					break
				}
			}
			gom.Expect(found).To(BeTrue())
			gom.Expect(pod.Spec.ServiceAccountName).To(Equal(sa.Name))
			gom.Expect(pod.Spec.Containers[0].VolumeMounts).To(ContainElement(*mount))
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				if volume.Name == mount.Name {
					gom.Expect(pod.Spec.Volumes).To(ContainElement(volume))
				}
			}
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

	})
	It("withdraws projections and recovers from a stalled rollout", SpecTimeout(5*time.Minute), func(ctx context.Context) {
		// Capture the original volume name from the owned template.
		Eventually(func(gom Gomega, ctx context.Context) {
			dep := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			for _, mount := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
				if mount.MountPath == strings.TrimSuffix(path, "/token") {
					tokenVolumeName = mount.Name
				}
			}
			gom.Expect(tokenVolumeName).NotTo(BeEmpty())
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		// Observe complete rollouts, including Pods, rather than just template changes.
		var baseline types.UID
		Eventually(func(gom Gomega, ctx context.Context) {
			expectRuntimeReady(gom, ctx, key)
			pods := tokenOwnedPods(gom, ctx, key)
			gom.Expect(pods).To(HaveLen(1))
			baseline = pods[0].UID
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		updateProxy(ctx, key, func(spec *praxis.ProxySpec) { spec.ServiceAccountTokens = nil })
		var withdrawn types.UID
		Eventually(func(gom Gomega, ctx context.Context) {
			expectRuntimeReady(gom, ctx, key)
			dep := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			gom.Expect(dep.Status.Replicas).To(Equal(int32(1)))
			gom.Expect(dep.Status.AvailableReplicas).To(Equal(int32(1)))
			expectTokenMount(gom, dep.Spec.Template.Spec, path, false)
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				gom.Expect(volume.Name).NotTo(Equal(tokenVolumeName))
			}
			pods := tokenOwnedPods(gom, ctx, key)
			gom.Expect(pods).To(HaveLen(1))
			gom.Expect(pods[0].UID).NotTo(Equal(baseline))
			expectTokenMount(gom, pods[0].Spec, path, false)
			for _, volume := range pods[0].Spec.Volumes {
				gom.Expect(volume.Name).NotTo(Equal(tokenVolumeName))
			}
			gom.Expect(pods[0].Spec.ServiceAccountName).To(Equal(sa.Name))
			expectTokenMount(gom, pods[0].Spec, "/var/run/secrets/kubernetes.io/serviceaccount/token", true)
			current := &praxis.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			refs := meta.FindStatusCondition(current.Status.Conditions, praxis.ConditionTypeResolvedRefs)
			gom.Expect(refs).NotTo(BeNil())
			gom.Expect(refs.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(refs.Reason).To(Equal("UnresolvedRefs"))
			gom.Expect(refs.ObservedGeneration).To(Equal(current.Generation))
			expectProjectionApplied(gom, current)
			programmed := meta.FindStatusCondition(current.Status.Conditions, praxis.ConditionTypeProgrammed)
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(programmed.Reason).To(Equal("ConfigPublished"))
			gom.Expect(programmed.ObservedGeneration).To(Equal(current.Generation))
			cm := &corev1.ConfigMap{}
			cmKey := client.ObjectKey{Namespace: ns.Name, Name: configVolumeConfigMapName(dep)}
			gom.Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring(path))
			ready := meta.FindStatusCondition(current.Status.Conditions, praxis.ConditionTypeReady)
			gom.Expect(ready.Reason).To(Equal("DeploymentReady"))
			foundPolicy := false
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				if volume.ConfigMap == nil {
					continue
				}
				for _, mount := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
					if mount.Name != volume.Name || mount.MountPath != policyMountDir {
						continue
					}
					foundPolicy = true
					policyMap := &corev1.ConfigMap{}
					policyKey := client.ObjectKey{Namespace: ns.Name, Name: volume.ConfigMap.Name}
					gom.Expect(k8sClient.Get(ctx, policyKey, policyMap)).To(Succeed())
					gom.Expect(policyMap.Data).To(HaveLen(1))
					for _, document := range policyMap.Data {
						gom.Expect(document).To(ContainSubstring(path))
					}
				}
			}
			gom.Expect(foundPolicy).To(BeTrue())
			for _, name := range []string{"main", "response", "credential", ns.Name + "/guard", "policy-credential"} {
				gom.Expect(refs.Message).To(ContainSubstring(name))
			}
			withdrawn = pods[0].UID
			GinkgoWriter.Printf("withdrawal: baseline=%s replacement=%s deploymentGeneration=%d status=%+v\n",
				baseline, withdrawn, dep.Generation, current.Status)
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

		updateProxy(ctx, key, func(spec *praxis.ProxySpec) {
			spec.ServiceAccountTokens = []praxis.ServiceAccountToken{{Name: "credential"}}
		})
		var restored types.UID
		Eventually(func(gom Gomega, ctx context.Context) {
			expectRuntimeReady(gom, ctx, key)
			pods := tokenOwnedPods(gom, ctx, key)
			gom.Expect(pods).To(HaveLen(1))
			gom.Expect(pods[0].UID).NotTo(Equal(withdrawn))
			expectTokenMount(gom, pods[0].Spec, path, true)
			foundDefaultAudience := false
			var tokenVolume string
			for _, mount := range pods[0].Spec.Containers[0].VolumeMounts {
				if mount.MountPath == strings.TrimSuffix(path, "/token") {
					tokenVolume = mount.Name
				}
			}
			for _, volume := range pods[0].Spec.Volumes {
				if volume.Name != tokenVolume || volume.Projected == nil {
					continue
				}
				for _, source := range volume.Projected.Sources {
					if source.ServiceAccountToken != nil && source.ServiceAccountToken.Path == "token" &&
						source.ServiceAccountToken.Audience == "" {
						foundDefaultAudience = true
					}
				}
			}
			gom.Expect(foundDefaultAudience).To(BeTrue())
			restored = pods[0].UID
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

		// Test-only deadline: greater than the default minReadySeconds (zero).
		// Reconciliation preserves this field and the normal rolling strategy.
		Eventually(func(ctx context.Context) error {
			dep := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, key, dep); err != nil {
				return err
			}
			before := dep.DeepCopy()
			dep.Spec.ProgressDeadlineSeconds = new(int32(15))
			return k8sClient.Patch(ctx, dep, client.MergeFrom(before))
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).Should(Succeed())
		// A deliberately nonexistent image prevents the replacement from starting.
		updateProxy(ctx, key, func(spec *praxis.ProxySpec) {
			spec.ServiceAccountTokens = nil
			spec.Image = "invalid.invalid/gateway-2d3/unavailable:never"
		})
		Eventually(func(gom Gomega, ctx context.Context) {
			dep := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			gom.Expect(dep.Status.ObservedGeneration).To(Equal(dep.Generation))
			progress := false
			for _, condition := range dep.Status.Conditions {
				if condition.Type == appsv1.DeploymentProgressing && condition.Status == corev1.ConditionFalse &&
					condition.Reason == "ProgressDeadlineExceeded" {
					progress = true
				}
			}
			gom.Expect(progress).To(BeTrue(), "Deployment progress deadline must be exceeded")
			expectTokenMount(gom, dep.Spec.Template.Spec, path, false)
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				gom.Expect(volume.Name).NotTo(Equal(tokenVolumeName))
			}
			pods := tokenOwnedPods(gom, ctx, key)
			var old, replacement *corev1.Pod
			for i := range pods {
				if pods[i].UID == restored {
					old = &pods[i]
				} else {
					replacement = &pods[i]
				}
			}
			gom.Expect(old).NotTo(BeNil())
			gom.Expect(old.DeletionTimestamp).To(BeNil())
			gom.Expect(old.Status.Conditions).To(ContainElement(HaveField("Type", corev1.PodReady)))
			var oldReady bool
			for _, condition := range old.Status.Conditions {
				if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
					oldReady = true
				}
			}
			gom.Expect(oldReady).To(BeTrue())
			gom.Expect(replacement).NotTo(BeNil())
			expectTokenMount(gom, replacement.Spec, path, false)
			for _, volume := range replacement.Spec.Volumes {
				gom.Expect(volume.Name).NotTo(Equal(tokenVolumeName))
			}
			gom.Expect(replacement.Spec.Containers[0].Image).To(Equal("invalid.invalid/gateway-2d3/unavailable:never"))
			pullFailed := false
			for _, status := range replacement.Status.ContainerStatuses {
				if status.State.Waiting != nil && (status.State.Waiting.Reason == "ErrImagePull" ||
					status.State.Waiting.Reason == "ImagePullBackOff") {
					pullFailed = true
				}
			}
			gom.Expect(pullFailed).To(BeTrue())
			current := &praxis.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			ready := meta.FindStatusCondition(current.Status.Conditions, praxis.ConditionTypeReady)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(ready.Reason).To(Equal("RollingOut"))
			gom.Expect(strings.ToLower(ready.Message)).To(ContainSubstring("progress deadline"))
			gom.Expect(ready.ObservedGeneration).To(Equal(current.Generation))
			gom.Expect(current.Status.ServingReplicas).To(Equal(int32(1)))
			expectProjectionApplied(gom, current)
			GinkgoWriter.Printf("stalled: retained=%s replacement=%s deploymentGeneration=%d status=%+v\n",
				restored, replacement.UID, dep.Generation, current.Status)
			GinkgoWriter.Printf("deployment conditions: %+v\n", dep.Status.Conditions)
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		Consistently(func(gom Gomega, ctx context.Context) {
			pods := tokenOwnedPods(gom, ctx, key)
			gom.Expect(pods).To(HaveLen(2))
			var retained bool
			for _, pod := range pods {
				if pod.UID == restored && pod.DeletionTimestamp == nil {
					for _, c := range pod.Status.Conditions {
						if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
							retained = true
						}
					}
				} else {
					expectTokenMount(gom, pod.Spec, path, false)
					for _, volume := range pod.Spec.Volumes {
						gom.Expect(volume.Name).NotTo(Equal(tokenVolumeName))
					}
				}
			}
			gom.Expect(retained).To(BeTrue())
			dep := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			expectTokenMount(gom, dep.Spec.Template.Spec, path, false)
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				gom.Expect(volume.Name).NotTo(Equal(tokenVolumeName))
			}
			current := &praxis.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			ready := meta.FindStatusCondition(current.Status.Conditions, praxis.ConditionTypeReady)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(ready.Reason).To(Equal("RollingOut"))
			gom.Expect(strings.ToLower(ready.Message)).To(ContainSubstring("progress deadline"))
			gom.Expect(ready.ObservedGeneration).To(Equal(current.Generation))
			gom.Expect(current.Status.ServingReplicas).To(Equal(int32(1)))
			expectProjectionApplied(gom, current)
		}).WithContext(ctx).WithTimeout(10 * time.Second).WithPolling(proxyPollInterval).Should(Succeed())
		updateProxy(ctx, key, func(spec *praxis.ProxySpec) {
			spec.Image = praxisImage()
			spec.ServiceAccountTokens = []praxis.ServiceAccountToken{{Name: "credential"}}
		})
		Eventually(func(gom Gomega, ctx context.Context) {
			expectRuntimeReady(gom, ctx, key)
			pods := tokenOwnedPods(gom, ctx, key)
			gom.Expect(pods).To(HaveLen(1))
			expectTokenMount(gom, pods[0].Spec, path, true)
			current := &praxis.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			refs := meta.FindStatusCondition(current.Status.Conditions, praxis.ConditionTypeResolvedRefs)
			gom.Expect(refs).NotTo(BeNil())
			gom.Expect(refs.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(refs.Reason).To(Equal("ResolvedRefs"))
			gom.Expect(refs.ObservedGeneration).To(Equal(current.Generation))
			expectProjectionApplied(gom, current)
			GinkgoWriter.Printf("recovery: pod=%s\n", pods[0].UID)
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
	})
})

func expectTokenMount(gom Gomega, pod corev1.PodSpec, path string, want bool) {
	GinkgoHelper()
	found := false
	for _, mount := range pod.Containers[0].VolumeMounts {
		if strings.TrimSuffix(path, "/token") == mount.MountPath {
			found = true
		}
	}
	gom.Expect(found).To(Equal(want), "mount for %s", path)
}

func expectProjectionApplied(gom Gomega, proxy *praxis.Proxy) {
	GinkgoHelper()
	condition := meta.FindStatusCondition(proxy.Status.Conditions, praxis.ConditionTypeTokenProjectionsApplied)
	gom.Expect(condition).NotTo(BeNil())
	gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
	gom.Expect(condition.Reason).To(Equal(praxis.TokenProjectionsReasonApplied))
	gom.Expect(condition.ObservedGeneration).To(Equal(proxy.Generation))
}

var _ = Describe("Proxy service account automount", func() {
	It("retains explicit projections when automount is disabled", SpecTimeout(5*time.Minute), func(ctx context.Context) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-no-automount-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, ns)) })
		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: ns.Name},
			AutomountServiceAccountToken: new(false)}
		Expect(k8sClient.Create(ctx, sa)).To(Succeed())
		proxy := &praxis.Proxy{ObjectMeta: metav1.ObjectMeta{Name: "token", Namespace: ns.Name}, Spec: praxis.ProxySpec{
			Image: praxisImage(), Replicas: new(int32(1)), ServiceAccountName: sa.Name,
			ServiceAccountTokens: []praxis.ServiceAccountToken{{Name: "credential"}},
			Listeners:            []praxis.Listener{{Name: "http", Port: proxyInitialPort, FilterChains: []string{"main"}}},
			FilterChains: []praxis.ProxyFilterChain{{Name: "main", Filters: []praxis.FilterEntry{
				{Name: "response", InlineFilter: staticResponse("ok")},
			}}},
		}}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		key := client.ObjectKeyFromObject(proxy)
		Eventually(func(gom Gomega, ctx context.Context) {
			expectRuntimeReady(gom, ctx, key)
			pods := tokenOwnedPods(gom, ctx, key)
			gom.Expect(pods).To(HaveLen(1))
			gom.Expect(pods[0].Spec.ServiceAccountName).To(Equal(sa.Name))
			expectTokenMount(gom, pods[0].Spec, "/var/run/secrets/kubernetes.io/serviceaccount/token", false)
			expectTokenMount(gom, pods[0].Spec, "/var/run/praxis/service-account-tokens/credential/token", true)
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
	})
})

func tokenOwnedPods(gom Gomega, ctx context.Context, key client.ObjectKey) []corev1.Pod {
	GinkgoHelper()
	dep := &appsv1.Deployment{}
	gom.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
	pods := &corev1.PodList{}
	gom.Expect(k8sClient.List(ctx, pods, client.InNamespace(key.Namespace))).To(Succeed())
	var owned []corev1.Pod
	for _, pod := range pods.Items {
		owner := metav1.GetControllerOf(&pod)
		if owner == nil || owner.Kind != "ReplicaSet" || pod.DeletionTimestamp != nil {
			continue
		}
		rs := &appsv1.ReplicaSet{}
		gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: owner.Name}, rs)).To(Succeed())
		if rs.UID == owner.UID && metav1.IsControlledBy(rs, dep) {
			owned = append(owned, pod)
		}
	}
	return owned
}
