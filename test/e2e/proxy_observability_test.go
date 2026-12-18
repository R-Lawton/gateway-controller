package e2e

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const observabilityMetricsPort = "19902"

var _ = Describe("Proxy observability", func() {
	It("applies metrics and logging changes", SpecTimeout(15*time.Minute), func(ctx context.Context) {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-observability-e2e-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			if CurrentSpecReport().Failed() {
				dumpProxyDiagnostics(ctx, namespace.Name)
			}
			return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
		})

		primary, err := clusterPrimaryIPFamily(ctx)
		Expect(err).NotTo(HaveOccurred())
		bind := "0.0.0.0"
		if primary == corev1.IPv6Protocol {
			bind = "[::]"
		}

		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{Name: "observability", Namespace: namespace.Name},
			Spec: praxisv1alpha1.ProxySpec{
				Image:    praxisImage(),
				Replicas: new(int32(1)),
				Admin:    &praxisv1alpha1.Admin{MetricsAddress: bind + ":" + observabilityMetricsPort},
				Metrics:  &praxisv1alpha1.ProxyMetrics{FilterDuration: new(false)},
				Runtime: &praxisv1alpha1.ProxyRuntime{
					Logging: &praxisv1alpha1.RuntimeLogging{
						Output:      new("stderr"),
						NonBlocking: new(false),
					},
					LogOverrides: []praxisv1alpha1.LogOverride{{Module: "praxis_filter", Level: "warn"}},
				},
				Listeners: []praxisv1alpha1.Listener{{
					Name: "http", Port: proxyInitialPort, BindAddress: new(strings.Trim(bind, "[]")), FilterChains: []string{"main"},
				}},
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "main",
					Filters: []praxisv1alpha1.FilterEntry{
						{Name: "request-id", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "request_id"}},
						{Name: "access-log", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "access_log"}},
						{Name: "response", InlineFilter: staticResponse("observability-ok")},
					},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		key := client.ObjectKeyFromObject(proxy)

		byProxy := client.MatchingLabels{"app.kubernetes.io/instance": proxy.Name}
		readyPod := func() corev1.Pod {
			GinkgoHelper()
			var pod corev1.Pod
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				pods := &corev1.PodList{}
				gom.Expect(k8sClient.List(ctx, pods, client.InNamespace(key.Namespace), byProxy)).To(Succeed())
				gom.Expect(pods.Items).To(HaveLen(1))
				pod = pods.Items[0]
				gom.Expect(pod.Status.ContainerStatuses).To(HaveLen(1))
				gom.Expect(pod.Status.ContainerStatuses[0].Ready).To(BeTrue())
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
			return pod
		}
		request := func(gom Gomega) {
			GinkgoHelper()
			body, err := proxyServiceBody(ctx, key, proxyInitialPort)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(body).To(Equal("observability-ok"))
		}
		logs := func(gom Gomega, pod string) string {
			GinkgoHelper()
			data, err := coreClient.Pods(key.Namespace).GetLogs(pod, &corev1.PodLogOptions{
				Container: "praxis", TailLines: new(int64(500)),
			}).DoRaw(ctx)
			gom.Expect(err).NotTo(HaveOccurred())
			return string(data)
		}

		By("serving metrics separately from the management API")
		original := readyPod()
		scrape := func(gom Gomega) string {
			GinkgoHelper()
			data, err := coreClient.Pods(key.Namespace).
				ProxyGet("http", original.Name, observabilityMetricsPort, "/metrics", nil).DoRaw(ctx)
			gom.Expect(err).NotTo(HaveOccurred())
			return string(data)
		}
		Eventually(func(gom Gomega) {
			request(gom)
			metrics := scrape(gom)
			gom.Expect(metrics).To(ContainSubstring("praxis_http_requests_total{"))
			gom.Expect(metrics).NotTo(ContainSubstring("praxis_filter_duration_seconds_count{"))
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		_, err = coreClient.Pods(key.Namespace).
			ProxyGet("http", original.Name, observabilityMetricsPort, "/api/stats", nil).DoRaw(ctx)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected HTTP 404 from metrics listener, got %v", err)
		initialLogs := logs(Default, original.Name)
		Expect(initialLogs).To(ContainSubstring("metrics endpoints enabled"))
		Expect(initialLogs).NotTo(ContainSubstring("request_body_bytes"))

		By("enabling filter timing and access logs on the running pod")
		updateProxy(ctx, key, func(spec *praxisv1alpha1.ProxySpec) {
			spec.Metrics.FilterDuration = new(true)
			spec.Runtime.LogOverrides[0].Level = "info"
		})
		Eventually(func(gom Gomega) {
			request(gom)
			gom.Expect(scrape(gom)).To(MatchRegexp("praxis_filter_duration_seconds_count[{][^}]+[}] [1-9]"))
			record := logs(gom, original.Name)
			gom.Expect(record).To(ContainSubstring("request_body_bytes"))
			gom.Expect(record).To(ContainSubstring("request_id"))
		}).WithContext(ctx).WithTimeout(proxyReloadTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		reloaded := readyPod()
		Expect(reloaded.UID).To(Equal(original.UID))
		Expect(reloaded.Status.ContainerStatuses[0].RestartCount).To(Equal(original.Status.ContainerStatuses[0].RestartCount))

		By("replacing the pod when switching process log streams")
		updateProxy(ctx, key, func(spec *praxisv1alpha1.ProxySpec) { spec.Runtime.Logging.Output = new("stdout") })
		afterLogging := readyPod()
		Expect(afterLogging.UID).NotTo(Equal(reloaded.UID))
		Expect(logs(Default, afterLogging.Name)).To(ContainSubstring("metrics endpoints enabled"))
	})
})
