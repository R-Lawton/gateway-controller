package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const (
	proxyStartupTimeout = 3 * time.Minute
	// proxyReloadTimeout bounds the runtime half of the reload chain:
	// kubelet ConfigMap volume projection plus the Praxis config
	// watcher applying the new configuration. The measured worst case
	// in isolation is ~80s (issue #115); 4 minutes is 3x that margin
	// for full-suite load on a single-node kind cluster.
	proxyReloadTimeout = 4 * time.Minute
	// proxyPublishTimeout bounds the controller half: rendering the
	// updated configuration into the ConfigMap. It stays well inside
	// proxyReloadTimeout so an unpublished configuration fails fast at
	// the publication assertion, attributed to the controller rather
	// than to runtime propagation (issue #115).
	proxyPublishTimeout = 1 * time.Minute
	// rejectedUpdateHoldDuration bounds how long a rejected update is
	// held under observation. The controller reports the failure within
	// one reconcile, so this does not wait for the rejection; it proves
	// that nothing publishes afterwards — a delayed rollout or a child
	// write that escaped the failed render would land inside it.
	rejectedUpdateHoldDuration = 15 * time.Second
	proxyRequestTimeout        = 10 * time.Second
	proxyPollInterval          = 2 * time.Second
	// probeInterval samples well below proxyPollInterval so an outage
	// shorter than one poll of the surrounding assertions is still seen;
	// probeRequestTimeout keeps a hung request short enough to record as
	// a failure and resume, rather than stalling the probe.
	probeInterval       = 250 * time.Millisecond
	probeRequestTimeout = 5 * time.Second
	// minProbeRequests rejects a probe that died early, whose empty
	// record would otherwise read as uninterrupted traffic.
	minProbeRequests = 10
	proxyInitialPort = int32(18080)
	proxyUpdatedPort = int32(18081)
	adminAPIPort     = 19901
	// missingPolicyName is referenced but never created, so rendering
	// fails on an unresolvable reference.
	missingPolicyName = "missing-guard"
)

var _ = Describe("Proxy runtime", func() {
	// The spec timeout must exceed the sum of the per-phase budgets —
	// 3m startup, 1m publication, 4m reload, 1m baseline, 1m rejection,
	// 15s hold, 4m restore reload, 3m rollout, plus update round-trips —
	// so an expired wait reports its own phase timeout and names the
	// phase that blocked, not the spec timeout.
	It("hot reloads filters, preserves traffic across a rejected update, and rolls out listener changes",
		SpecTimeout(19*time.Minute),
		func(ctx context.Context) {
			image := praxisImage()

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-e2e-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: namespace.Name},
				Spec: praxisv1alpha1.ProxySpec{
					Image: image, Replicas: new(int32(1)),
					Listeners: []praxisv1alpha1.Listener{{
						Name: "http", Port: proxyInitialPort, FilterChains: []string{"main"},
					}},
					FilterChains: []praxisv1alpha1.ProxyFilterChain{{
						Name: "main",
						Filters: []praxisv1alpha1.FilterEntry{{
							Name: "response", InlineFilter: staticResponse("v1"),
						}},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			key := client.ObjectKeyFromObject(proxy)

			By("waiting for a running Proxy that serves the first configuration")
			var originalTemplate corev1.PodTemplateSpec
			var originalPods map[types.UID]map[string]int32
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				originalTemplate = deployment.Spec.Template
				configName := configVolumeConfigMapName(deployment)
				gom.Expect(configName).NotTo(BeEmpty())
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: key.Namespace, Name: configName,
				}, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring("v1"))
				var err error
				originalPods, err = proxyPodRestarts(ctx, key.Namespace)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(originalPods).To(HaveLen(1))
				body, err := proxyServiceBody(ctx, key, proxyInitialPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal("v1"))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("updating only the filter response")
			updateProxy(ctx, key, func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains[0].Filters[0].InlineFilter = staticResponse("v2")
			})

			// The reload chain has two halves with different owners: the
			// controller renders the updated configuration into the
			// ConfigMap, then kubelet volume projection and the Praxis
			// config watcher propagate it into the running pod. Waiting
			// on them separately makes a timeout name the half that
			// blocked (issues #115, #119): a configuration that never
			// reaches the ConfigMap fails fast at the publication
			// assertion below, and only genuine propagation waits out
			// the reload budget.
			By("waiting for the controller to publish the updated filter configuration")
			Eventually(func(gom Gomega, ctx context.Context) {
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				configName := configVolumeConfigMapName(deployment)
				gom.Expect(configName).NotTo(BeEmpty())
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: key.Namespace, Name: configName,
				}, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring("v2"),
					"the controller did not publish the v2 filter configuration to the ConfigMap: "+
						"a controller-side publication failure, not a runtime reload delay")
			}).WithContext(ctx).WithTimeout(proxyPublishTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("observing the reloaded filter response on live traffic without a pod restart")
			Eventually(func(gom Gomega, ctx context.Context) {
				// Request the Service first: reading the Deployment
				// template and pod state afterwards means an unwanted
				// rollout that starts during the reload window is
				// still caught by the assertions below, rather than
				// the reads racing ahead of a rollout the response
				// has not yet reflected.
				body, err := proxyServiceBody(ctx, key, proxyInitialPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal("v2"),
					"the ConfigMap holds the v2 configuration (publication confirmed above), "+
						"kubelet volume projection or the Praxis config watcher did not propagate it to the running pod")
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.Spec.Template).To(Equal(originalTemplate))
				pods, err := proxyPodRestarts(ctx, key.Namespace)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(Equal(originalPods), "filter changes must preserve pod UIDs and container restart counts")
			}).WithContext(ctx).WithTimeout(proxyReloadTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			// A rejected update must leave the running configuration
			// untouched. Reference resolution completes before anything is
			// published, so a render that cannot resolve its Policy writes
			// no child at all. Programmed retains the published generation;
			// Ready is refreshed against the current generation and stays
			// True because the startup configuration is unchanged. Accepted
			// and ResolvedRefs report the failure for the new generation
			// (docs/status-reference.md, blocked publication). The same
			// edit also changes the response body, so a render that leaked
			// past the failure would be visible on live traffic rather
			// than only in the ConfigMap.
			By("rejecting an update that references a Policy that does not exist")
			// Probing starts before the update, so the transition is
			// under test and not just the states either side of it: a
			// check begun after the rejection was reported would accept
			// an outage that recovered before its first request.
			probe := startTrafficProbe(ctx, key, proxyInitialPort, "v2")
			// Stop the probe on the failure paths, where the drain below
			// is skipped, and summarise the record there — only the
			// assertions below read it, so a spec failing on anything
			// else discards what the probe saw. One line, not the
			// entries: enough to say whether traffic broke and to
			// justify a re-run, without repeating a rendered record.
			DeferCleanup(func() {
				probe.stop()
				failures := probe.failures()
				if !CurrentSpecReport().Failed() || len(failures) == 0 {
					return
				}
				GinkgoWriter.Printf("traffic probe: %d failures, %d successes, first %s, last %s\n",
					len(failures), probe.successCount(), failures[0], failures[len(failures)-1])
			})
			// Confirm the probe is live and already serving v2, or the
			// window it exists to cover starts unprobed. Failures count
			// from here: the wait above proved the Service serves v2, so
			// one failing now is a regression, not a converging cluster.
			//
			// The record is asserted before the success count. Both a
			// wrong body and an unreachable Service leave the count at
			// zero, and only the record tells them apart.
			Eventually(func(gom Gomega) {
				gom.Expect(probe.failures()).To(BeEmpty(),
					"live traffic was already failing before the rejected update was submitted")
				gom.Expect(probe.successCount()).To(BeNumerically(">", 0),
					"the traffic probe completed no request against the Service")
			}).WithContext(ctx).
				WithTimeout(proxyRequestTimeout).WithPolling(probeInterval).Should(Succeed())

			// Guard the test, not the controller: the baseline must be the
			// settled status of the generation now serving. The waits above
			// observe the ConfigMap and live traffic, never the status, so
			// nothing yet orders the publication patch before this read — and
			// a revision captured while that patch is in flight would pin a
			// value the controller has already superseded, failing the
			// retention assertions below for a reason that has nothing to do
			// with the rejected update.
			var publishedGeneration int64
			var publishedRevision string
			Eventually(func(gom Gomega, ctx context.Context) {
				published := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, published)).To(Succeed())
				for _, conditionType := range []string{
					praxisv1alpha1.ConditionTypeAccepted,
					praxisv1alpha1.ConditionTypeResolvedRefs,
					praxisv1alpha1.ConditionTypeProgrammed,
					praxisv1alpha1.ConditionTypeReady,
				} {
					condition := meta.FindStatusCondition(published.Status.Conditions, conditionType)
					gom.Expect(condition).NotTo(BeNil(), "%s is missing", conditionType)
					gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "%s", conditionType)
					gom.Expect(condition.ObservedGeneration).To(Equal(published.Generation), "%s", conditionType)
				}
				gom.Expect(published.Status.PublishedRevision).NotTo(BeEmpty())
				gom.Expect(published.Status.DesiredRevision).To(Equal(published.Status.PublishedRevision))
				publishedGeneration = published.Generation
				publishedRevision = published.Status.PublishedRevision
			}).WithContext(ctx).WithTimeout(proxyPublishTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			updateProxy(ctx, key, func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains[0].Filters = []praxisv1alpha1.FilterEntry{
					{
						Name: "guard",
						Ref: &praxisv1alpha1.FilterReference{
							Group: praxisv1alpha1.Group,
							Kind:  praxisv1alpha1.PolicyKind,
							Name:  missingPolicyName,
						},
					},
					{Name: "response", InlineFilter: staticResponse("v3")},
				}
			})

			Eventually(func(gom Gomega, ctx context.Context) {
				expectRejectedUpdateStatus(gom, ctx, key, publishedGeneration, publishedRevision)
			}).WithContext(ctx).WithTimeout(proxyPublishTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("serving the previously published response throughout the rejected update")
			Consistently(func(gom Gomega, ctx context.Context) {
				// Re-checked for the whole window, not only at the moment it
				// first held: a reconcile that restamped Programmed with the
				// generation it never published, a second or two after the
				// wait above succeeded, would otherwise go unnoticed.
				expectRejectedUpdateStatus(gom, ctx, key, publishedGeneration, publishedRevision)

				// Live traffic is not sampled here: the probe covers
				// this window continuously, and a body assertion every
				// poll would repeat a subset of what it records.
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.Spec.Template).To(Equal(originalTemplate))
				configName := configVolumeConfigMapName(deployment)
				gom.Expect(configName).NotTo(BeEmpty())
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: key.Namespace, Name: configName,
				}, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring("v2"),
					"the previously published configuration must be retained")
				gom.Expect(config.Data["config.yaml"]).NotTo(ContainSubstring("v3"),
					"the rejected render must not be published")

				pods, err := proxyPodRestarts(ctx, key.Namespace)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(Equal(originalPods),
					"a rejected update must not replace the pod or restart its containers")
			}).WithContext(ctx).WithTimeout(rejectedUpdateHoldDuration).
				WithPolling(proxyPollInterval).Should(Succeed())

			// Stop before the spec is restored: from there the Service
			// is meant to serve v3, and a probe still expecting v2 would
			// record the intended change as an outage.
			By("confirming no request was lost from before the update until the end of the observation window")
			probe.stop()
			// The whole record is asserted at once, so recovery later in
			// the window cannot hide an interruption earlier in it.
			Expect(probe.failures()).To(BeEmpty(),
				"a rejected update must not interrupt traffic: every failed, timed out, "+
					"or unexpected response observed across the rejection is listed above")
			Expect(probe.successCount()).To(BeNumerically(">=", minProbeRequests),
				"the traffic probe stopped early, so an uninterrupted record proves nothing")

			// Nothing requeues a render failure: the reconcile returns
			// neither an error nor a RequeueAfter, so recovery is driven by
			// the next event the Proxy receives — this update, or the
			// creation of the missing Policy. A spec that only waited here
			// would wait forever.
			By("restoring a valid spec and observing the rejected change reach live traffic")
			updateProxy(ctx, key, func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains[0].Filters = []praxisv1alpha1.FilterEntry{
					{Name: "response", InlineFilter: staticResponse("v3")},
				}
			})
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)

				proxy := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, proxy)).To(Succeed())
				for _, conditionType := range []string{
					praxisv1alpha1.ConditionTypeAccepted,
					praxisv1alpha1.ConditionTypeResolvedRefs,
					praxisv1alpha1.ConditionTypeProgrammed,
					praxisv1alpha1.ConditionTypeReady,
				} {
					condition := meta.FindStatusCondition(proxy.Status.Conditions, conditionType)
					gom.Expect(condition).NotTo(BeNil(), "%s is missing", conditionType)
					gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "%s", conditionType)
					// Every stage now describes the restored generation,
					// including Programmed, which the rejection retained.
					gom.Expect(condition.ObservedGeneration).To(Equal(proxy.Generation), "%s", conditionType)
				}
				gom.Expect(proxy.Status.PublishedRevision).To(Equal(proxy.Status.DesiredRevision))
				gom.Expect(proxy.Status.PublishedRevision).NotTo(Equal(publishedRevision))

				body, err := proxyServiceBody(ctx, key, proxyInitialPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal("v3"))

				// Recovery is an ordinary filter reload: the mount layout
				// never changed, so the pod the rejection preserved is the
				// pod that serves the restored configuration.
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.Spec.Template).To(Equal(originalTemplate))
				pods, err := proxyPodRestarts(ctx, key.Namespace)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(Equal(originalPods),
					"recovering from a rejected update must not roll the workload")
			}).WithContext(ctx).WithTimeout(proxyReloadTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("changing the listener port and waiting for replacement pods serving the new Service port")
			updateProxy(ctx, key, func(spec *praxisv1alpha1.ProxySpec) {
				spec.Listeners[0].Port = proxyUpdatedPort
			})
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.Spec.Template).NotTo(Equal(originalTemplate))
				pods, err := proxyPodRestarts(ctx, key.Namespace)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(HaveLen(1))
				for uid := range originalPods {
					gom.Expect(pods).NotTo(HaveKey(uid), "listener changes must replace the original pod")
				}
				service := &corev1.Service{}
				gom.Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
				gom.Expect(service.Spec.Ports).To(HaveLen(1))
				gom.Expect(service.Spec.Ports[0].Port).To(Equal(proxyUpdatedPort))
				body, err := proxyServiceBody(ctx, key, proxyUpdatedPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal("v3"))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		})

	It("serves the admin interface beyond loopback when opted in", SpecTimeout(5*time.Minute), func(ctx context.Context) {
		image := praxisImage()

		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-e2e-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			if CurrentSpecReport().Failed() {
				dumpProxyDiagnostics(ctx, namespace.Name)
			}
			return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
		})

		// The runtime refuses non-loopback admin binds at startup without
		// its allow_public_admin option, so a Ready proxy proves the
		// controller rendered the opt-in. The dual-stack wildcard keeps
		// the interface reachable on both cluster families: the API
		// server's pod proxy dials the pod's primary-family IP.
		allowPublic := true
		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{Name: "admin-public", Namespace: namespace.Name},
			Spec: praxisv1alpha1.ProxySpec{
				Image: image, Replicas: new(int32(1)),
				Admin: &praxisv1alpha1.Admin{
					Address: "[::]:" + strconv.Itoa(adminAPIPort),
				},
				InsecureOptions: &praxisv1alpha1.InsecureOptions{AllowPublicAdmin: &allowPublic},
				Listeners: []praxisv1alpha1.Listener{{
					Name: "http", Port: proxyInitialPort, FilterChains: []string{"main"},
				}},
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "main",
					Filters: []praxisv1alpha1.FilterEntry{{
						Name: "response", InlineFilter: staticResponse("v1"),
					}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		key := client.ObjectKeyFromObject(proxy)

		By("waiting for a running Proxy with the public admin interface")
		Eventually(func(gom Gomega, ctx context.Context) {
			expectRuntimeReady(gom, ctx, key)
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

		By("reaching the admin API through the pod IP")
		Eventually(func(gom Gomega, ctx context.Context) {
			pods := &corev1.PodList{}
			gom.Expect(k8sClient.List(ctx, pods, client.InNamespace(key.Namespace))).To(Succeed())
			var adminPod *corev1.Pod
			for i := range pods.Items {
				if pods.Items[i].Status.Phase == corev1.PodRunning && pods.Items[i].Status.PodIP != "" {
					adminPod = &pods.Items[i]
				}
			}
			gom.Expect(adminPod).NotTo(BeNil(), "the proxy pod must run with a pod IP")
			_, err := coreClient.Pods(key.Namespace).
				ProxyGet("http", adminPod.Name, strconv.Itoa(adminAPIPort), "/api/stats", nil).DoRaw(ctx)
			if err != nil {
				// Any HTTP answer — including a 404 for an unmounted
				// stats registry — proves the admin listener accepts
				// connections on the pod IP; only a refused dial means
				// the public bind did not take effect.
				gom.Expect(err.Error()).NotTo(ContainSubstring("connection refused"),
					"the admin API must answer beyond loopback: %v", err)
			}
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
	})

	It("blocks publication until a referenced TLS secret resolves", SpecTimeout(5*time.Minute), func(ctx context.Context) {
		image := praxisImage()

		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-e2e-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			if CurrentSpecReport().Failed() {
				dumpProxyDiagnostics(ctx, namespace.Name)
			}
			return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
		})

		// The certificate Secret does not exist yet. The proxy must
		// report the unresolved reference and publish nothing: the
		// Deployment would mount the missing Secret volume and never
		// start. The report saying "not found" also proves the manager
		// may read Secrets, so the RBAC for the reference check works.
		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{Name: "tls-unresolved", Namespace: namespace.Name},
			Spec: praxisv1alpha1.ProxySpec{
				Image: image, Replicas: new(int32(1)),
				Listeners: []praxisv1alpha1.Listener{{
					Name: "https", Port: proxyInitialPort, FilterChains: []string{"main"},
					TLS: &praxisv1alpha1.ListenerTLS{
						CertificateRef: praxisv1alpha1.LocalReference{Name: "tls-unresolved-cert"},
					},
				}},
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "main",
					Filters: []praxisv1alpha1.FilterEntry{{
						Name: "response", InlineFilter: staticResponse("v1"),
					}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		key := client.ObjectKeyFromObject(proxy)

		By("reporting the unresolved reference without publishing")
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			resolved := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(resolved).NotTo(BeNil())
			gom.Expect(resolved.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(resolved.Reason).To(Equal("UnresolvedRefs"))
			gom.Expect(resolved.Message).To(ContainSubstring(`secret "tls-unresolved-cert" not found`),
				"a Forbidden message would mean the manager lacks Secret read RBAC: %+v", resolved)
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		Expect(k8sClient.Get(ctx, key, &appsv1.Deployment{})).NotTo(Succeed(),
			"the Deployment must not exist while the reference is unresolved")

		By("publishing once the referenced secret appears")
		cert := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "tls-unresolved-cert", Namespace: namespace.Name},
			Data: map[string][]byte{
				"tls.crt": []byte("cert"),
				"tls.key": []byte("key"),
			},
		}
		Expect(k8sClient.Create(ctx, cert)).To(Succeed())
		// Referenced Secrets are not owned by the proxy, so the
		// controller polls for them; the bogus certificate material is
		// enough for the reference check — runtime readiness is not
		// this spec's concern.
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			resolved := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(resolved).NotTo(BeNil())
			gom.Expect(resolved.Status).To(Equal(metav1.ConditionTrue))
			programmed := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		Expect(k8sClient.Get(ctx, key, &appsv1.Deployment{})).To(Succeed())
	})
})

func staticResponse(body string) *praxisv1alpha1.InlineFilter {
	config, err := json.Marshal(map[string]any{"status": 200, "body": body})
	Expect(err).NotTo(HaveOccurred())
	return &praxisv1alpha1.InlineFilter{Type: "static_response", Config: &runtime.RawExtension{Raw: config}}
}

func updateProxy(ctx context.Context, key client.ObjectKey, mutate func(*praxisv1alpha1.ProxySpec)) {
	GinkgoHelper()
	Eventually(func(ctx context.Context) error {
		proxy := &praxisv1alpha1.Proxy{}
		if err := k8sClient.Get(ctx, key, proxy); err != nil {
			return err
		}
		mutate(&proxy.Spec)
		return k8sClient.Update(ctx, proxy)
	}).WithContext(ctx).WithTimeout(proxyRequestTimeout).WithPolling(proxyPollInterval).Should(Succeed())
}

func expectRuntimeReady(gom Gomega, ctx context.Context, key client.ObjectKey) {
	GinkgoHelper()
	proxy := &praxisv1alpha1.Proxy{}
	gom.Expect(k8sClient.Get(ctx, key, proxy)).To(Succeed())
	ready := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	gom.Expect(ready).NotTo(BeNil())
	gom.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
	gom.Expect(ready.Reason).To(Equal("DeploymentReady"))
	gom.Expect(ready.ObservedGeneration).To(Equal(proxy.Generation))
	deployment := &appsv1.Deployment{}
	gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
	gom.Expect(deployment.Status.ObservedGeneration).To(Equal(deployment.Generation))
	gom.Expect(deployment.Status.UpdatedReplicas).To(Equal(int32(1)))
	gom.Expect(deployment.Status.ReadyReplicas).To(Equal(int32(1)))
}

// expectRejectedUpdateStatus asserts the condition split a rejected update
// must produce: failure and refreshed readiness for the current generation,
// retained publication for the previously published generation, and neither
// revision moved. Rendering fails before a revision is computed, so the
// recorded intent cannot advance either —
// unlike the oversized-output path, where desiredRevision advances to the
// render that was rejected at publication.
func expectRejectedUpdateStatus(
	gom Gomega, ctx context.Context, key client.ObjectKey,
	publishedGeneration int64, publishedRevision string,
) {
	GinkgoHelper()
	proxy := &praxisv1alpha1.Proxy{}
	gom.Expect(k8sClient.Get(ctx, key, proxy)).To(Succeed())
	gom.Expect(proxy.Generation).To(BeNumerically(">", publishedGeneration),
		"the rejected update did not reach the API server")

	for _, conditionType := range []string{
		praxisv1alpha1.ConditionTypeAccepted,
		praxisv1alpha1.ConditionTypeResolvedRefs,
	} {
		condition := meta.FindStatusCondition(proxy.Status.Conditions, conditionType)
		gom.Expect(condition).NotTo(BeNil(), "%s is missing", conditionType)
		gom.Expect(condition.Status).To(Equal(metav1.ConditionFalse), "%s", conditionType)
		// False for the wrong reason is a different defect: an absent Policy
		// is a render failure, not a schema one, and ValidationError resets
		// all four conditions instead of retaining publication and refreshing
		// readiness.
		gom.Expect(condition.Reason).To(Equal("ConfigRenderError"), "%s", conditionType)
		gom.Expect(condition.ObservedGeneration).To(Equal(proxy.Generation),
			"%s must report the rejected generation", conditionType)
		gom.Expect(condition.Message).To(ContainSubstring(missingPolicyName),
			"%s must name the unresolved reference", conditionType)
	}

	programmed := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	gom.Expect(programmed).NotTo(BeNil(), "Programmed is missing")
	gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
	gom.Expect(programmed.Reason).To(Equal("ConfigPublished"))
	// Only publication retains its generation: this render never published.
	gom.Expect(programmed.ObservedGeneration).To(Equal(publishedGeneration),
		"Programmed must still describe the published generation")

	ready := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	gom.Expect(ready).NotTo(BeNil(), "Ready is missing")
	gom.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
	gom.Expect(ready.Reason).To(Equal("DeploymentReady"))
	// The blocked-render path refreshes readiness. This filter-only change
	// leaves the desired startup configuration and its ready workload intact.
	gom.Expect(ready.ObservedGeneration).To(Equal(proxy.Generation),
		"Ready must describe the current generation's workload observation")

	gom.Expect(proxy.Status.PublishedRevision).To(Equal(publishedRevision))
	gom.Expect(proxy.Status.DesiredRevision).To(Equal(publishedRevision))
}

// proxyServiceBody uses the API server's Service proxy to reach a selected
// backend. It tests Service routing and the runtime without another client image;
// it does not exercise kube-proxy's ClusterIP packet forwarding.
func proxyServiceBody(ctx context.Context, key client.ObjectKey, port int32) (string, error) {
	requestCtx, cancel := context.WithTimeout(ctx, proxyRequestTimeout)
	defer cancel()
	body, err := coreClient.Services(key.Namespace).
		ProxyGet("http", key.Name, strconv.FormatInt(int64(port), 10), "/", nil).DoRaw(requestCtx)
	if err != nil {
		return "", fmt.Errorf("request Service %s:%d: %w", key, port, err)
	}
	return string(body), nil
}

// trafficProbe requests a Proxy Service back to back in the background,
// recording every outcome that is not the expected body: a transport
// error, a timed out request, or a response the runtime should not serve.
//
// It asserts nothing itself — a Gomega failure raised from a goroutine
// Ginkgo did not start is attributed to whichever spec is running — so it
// accumulates and the spec fails on the record. Nothing clears that
// record: a later success cannot erase an earlier failure, which is the
// point of probing continuously rather than sampling after the fact.
type trafficProbe struct {
	mu        sync.Mutex
	succeeded int
	recorded  []string

	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// startTrafficProbe begins probing key's Service on port and returns
// immediately. The caller must stop the probe before want stops being
// the expected body, and through DeferCleanup as well so the goroutine
// does not outlive a failing spec.
func startTrafficProbe(
	ctx context.Context, key client.ObjectKey, port int32, want string,
) *trafficProbe {
	probeCtx, cancel := context.WithCancel(ctx)
	probe := &trafficProbe{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(probe.done)
		for {
			started := time.Now()
			requestCtx, requestCancel := context.WithTimeout(probeCtx, probeRequestTimeout)
			body, err := proxyServiceBody(requestCtx, key, port)
			requestCancel()
			switch {
			case probeCtx.Err() != nil:
				// Stopped by the spec. A request cancelled by that stop
				// reports an error like any other; it is not an outage.
				return
			case err != nil:
				probe.record(fmt.Sprintf("%s: request failed after %s: %v",
					started.Format(time.RFC3339Nano),
					time.Since(started).Round(time.Millisecond), err))
			case body != want:
				// Bounded: an unexpected body is whatever the runtime
				// returned, perhaps an error page far longer than the
				// static response expected here.
				probe.record(fmt.Sprintf("%s: served %.200q, want %q",
					started.Format(time.RFC3339Nano), body, want))
			default:
				probe.succeed()
			}
			select {
			case <-probeCtx.Done():
				return
			case <-time.After(probeInterval):
			}
		}
	}()
	return probe
}

func (p *trafficProbe) record(failure string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recorded = append(p.recorded, failure)
}

func (p *trafficProbe) succeed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.succeeded++
}

// failures returns the outcomes recorded so far, oldest first.
func (p *trafficProbe) failures() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.recorded...)
}

// successCount returns how many requests have returned the expected body.
func (p *trafficProbe) successCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.succeeded
}

// stop ends the probe and waits for the in-flight request to return, so
// the record is final when it returns. Calling it more than once is
// safe: the drain stops the probe, and DeferCleanup stops it again.
func (p *trafficProbe) stop() {
	p.once.Do(func() {
		p.cancel()
		<-p.done
	})
}

// proxyPodRestarts returns the per-container restart counts of the pods in
// namespace, keyed by pod UID, narrowed by any opts the caller adds. An
// identical map across two snapshots rules out both a rollout (new UIDs) and
// a restart in place (higher counts). Pass a label selector when the
// namespace also holds pods the test creates itself, such as curl clients.
func proxyPodRestarts(
	ctx context.Context, namespace string, opts ...client.ListOption,
) (map[types.UID]map[string]int32, error) {
	pods := &corev1.PodList{}
	listOpts := append([]client.ListOption{client.InNamespace(namespace)}, opts...)
	if err := k8sClient.List(ctx, pods, listOpts...); err != nil {
		return nil, fmt.Errorf("list Proxy pods: %w", err)
	}
	restarts := make(map[types.UID]map[string]int32)
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		containers := make(map[string]int32)
		for _, container := range pod.Status.ContainerStatuses {
			containers[container.Name] = container.RestartCount
		}
		if len(containers) == 0 {
			return nil, fmt.Errorf("pod %s has no container status", pod.Name)
		}
		restarts[pod.UID] = containers
	}
	return restarts, nil
}

// dumpProxyDiagnostics runs before namespace cleanup without adding assertions
// that could replace the original test failure. It captures the reload chain
// in order — Proxy status, published ConfigMap, then pods — because the
// namespace deletion in the same cleanup destroys the evidence: the Proxy
// status records whether the controller published and at which generation,
// and the ConfigMap content is the handoff the runtime chain consumes, so
// together they separate a controller-side publication failure from a
// kubelet-projection or config-watcher delay (issues #115, #119).
func dumpProxyDiagnostics(ctx context.Context, namespace string) {
	const (
		maxObjects     = 3
		maxStatusBytes = 4096
		maxConfigBytes = 16384
		maxLogBytes    = int64(16384)
		tailLines      = int64(50)
	)
	diagnosticCtx, cancel := context.WithTimeout(ctx, proxyRequestTimeout)
	defer cancel()

	proxies := &praxisv1alpha1.ProxyList{}
	if err := k8sClient.List(diagnosticCtx, proxies, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("Proxy diagnostics: list proxies: %v\n", err)
	} else {
		for _, proxy := range proxies.Items[:min(len(proxies.Items), maxObjects)] {
			status, err := json.Marshal(proxy.Status)
			if err != nil {
				GinkgoWriter.Printf("Proxy %s: encode status: %v\n", proxy.Name, err)
				continue
			}
			GinkgoWriter.Printf("Proxy %s status: %s\n", proxy.Name, status[:min(len(status), maxStatusBytes)])
		}
	}

	configs := &corev1.ConfigMapList{}
	if err := k8sClient.List(diagnosticCtx, configs, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("Proxy diagnostics: list configmaps: %v\n", err)
	} else {
		for _, config := range configs.Items[:min(len(configs.Items), maxObjects)] {
			// kube-root-ca.crt is injected into every namespace; it is
			// not part of the reload chain.
			if config.Name == "kube-root-ca.crt" {
				continue
			}
			for name, data := range config.Data {
				if len(data) > maxConfigBytes {
					data = data[:maxConfigBytes] + "\n... truncated"
				}
				GinkgoWriter.Printf("ConfigMap %s key %s:\n%s\n", config.Name, name, data)
			}
		}
	}

	pods := &corev1.PodList{}
	if err := k8sClient.List(diagnosticCtx, pods, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("Proxy diagnostics: list pods: %v\n", err)
		return
	}
	for _, pod := range pods.Items[:min(len(pods.Items), maxObjects)] {
		status, err := json.Marshal(pod.Status)
		if err != nil {
			GinkgoWriter.Printf("Pod %s: encode status: %v\n", pod.Name, err)
		} else {
			GinkgoWriter.Printf("Pod %s status: %s\n", pod.Name, status[:min(len(status), maxStatusBytes)])
		}
		// The startup lines carry watcher and configuration errors that
		// ongoing request logging pushes out of the tail: a Praxis
		// config watcher that failed to start at boot is exactly the
		// hot-reload failure mode (issues #115, #119), so capture the
		// head of the log as well. LimitBytes truncates from the end,
		// so stream since the pod was created and read only the first
		// maxLogBytes — the discarded remainder is never transferred
		// or buffered.
		startup, err := coreClient.Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
			Container: "praxis", SinceTime: &pod.CreationTimestamp,
		}).Stream(diagnosticCtx)
		if err != nil {
			GinkgoWriter.Printf("Pod %s: stream Praxis startup logs: %v\n", pod.Name, err)
		} else {
			head, readErr := io.ReadAll(io.LimitReader(startup, maxLogBytes))
			if closeErr := startup.Close(); closeErr != nil {
				GinkgoWriter.Printf("Pod %s: close Praxis startup log stream: %v\n", pod.Name, closeErr)
			}
			if readErr != nil {
				GinkgoWriter.Printf("Pod %s: read Praxis startup logs: %v\n", pod.Name, readErr)
			} else {
				GinkgoWriter.Printf("Pod %s Praxis startup logs (first %d bytes since creation):\n%s\n",
					pod.Name, maxLogBytes, head)
			}
		}
		logs, err := coreClient.Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
			Container: "praxis", TailLines: new(tailLines), LimitBytes: new(maxLogBytes),
		}).DoRaw(diagnosticCtx)
		if err != nil {
			GinkgoWriter.Printf("Pod %s: read Praxis logs: %v\n", pod.Name, err)
			continue
		}
		GinkgoWriter.Printf("Pod %s Praxis logs (last %d lines):\n%s\n", pod.Name, tailLines, logs)
	}
}
