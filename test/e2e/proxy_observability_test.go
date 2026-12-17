package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const (
	observabilityCollectorImage = "otel/opentelemetry-collector-contrib:0.165.0"
	observabilityMetricsPort    = "19902"
)

var _ = Describe("Proxy observability", func() {
	It("serves metrics, writes access logs, and exports traces", SpecTimeout(15*time.Minute), func(ctx context.Context) {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-observability-e2e-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			if CurrentSpecReport().Failed() {
				dumpProxyDiagnostics(ctx, namespace.Name)
				logs, err := coreClient.Pods(namespace.Name).
					GetLogs("otel-collector", &corev1.PodLogOptions{Container: "collector", TailLines: new(int64(80))}).DoRaw(ctx)
				if err != nil {
					GinkgoWriter.Printf("OTel collector logs: %v\n", err)
				} else {
					GinkgoWriter.Printf("OTel collector logs:\n%s\n", logs)
				}
			}
			return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
		})

		primary, err := clusterPrimaryIPFamily(ctx)
		Expect(err).NotTo(HaveOccurred())
		bind := "0.0.0.0"
		if primary == corev1.IPv6Protocol {
			bind = "[::]"
		}
		startTraceCollector(ctx, namespace, bind)
		image := os.Getenv("PRAXIS_OTEL_IMAGE")
		Expect(image).NotTo(BeEmpty(), "run make test-e2e with a pinned Praxis image built with otel")

		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{Name: "observability", Namespace: namespace.Name},
			Spec: praxisv1alpha1.ProxySpec{
				Image: image, Replicas: new(int32(1)),
				Admin:   &praxisv1alpha1.Admin{MetricsAddress: bind + ":" + observabilityMetricsPort},
				Metrics: &praxisv1alpha1.ProxyMetrics{FilterDuration: new(false)},
				Runtime: &praxisv1alpha1.ProxyRuntime{
					Logging: &praxisv1alpha1.RuntimeLogging{
						Output:      new("stderr"),
						NonBlocking: new(false),
					},
					LogOverrides: []praxisv1alpha1.LogOverride{{Module: "praxis_filter", Level: "warn"}},
				},
				Telemetry: &praxisv1alpha1.Telemetry{
					ServiceName:     "observability-before",
					OTLPEndpoint:    "http://otel-collector:4317",
					SamplingRatePpm: new(int32(1000000)),
				},
				Listeners: []praxisv1alpha1.Listener{{
					Name: "http", Port: proxyInitialPort, BindAddress: new(strings.Trim(bind, "[]")), FilterChains: []string{"main"},
				}},
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "main",
					Filters: []praxisv1alpha1.FilterEntry{
						{Name: "request-id", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "request_id"}},
						{Name: "trace-context", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "trace_context"}},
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
		logs := func(gom Gomega, pod, container string) string {
			GinkgoHelper()
			data, err := coreClient.Pods(key.Namespace).GetLogs(pod, &corev1.PodLogOptions{
				Container: container, TailLines: new(int64(500)),
			}).DoRaw(ctx)
			gom.Expect(err).NotTo(HaveOccurred())
			return string(data)
		}
		expectSpan := func(service string) {
			GinkgoHelper()
			Eventually(func(gom Gomega) {
				request(gom)
				received := logs(gom, "otel-collector", "collector")
				gom.Expect(received).To(ContainSubstring("service.name: Str(" + service + ")"))
				gom.Expect(received).To(ContainSubstring("Trace ID"))
				gom.Expect(received).To(ContainSubstring("http.response.status_code: Str(200)"))
			}).WithContext(ctx).WithTimeout(90 * time.Second).WithPolling(proxyPollInterval).Should(Succeed())
		}

		By("serving metrics separately from the management API and exporting a request span")
		original := readyPod()
		expectSpan("observability-before")
		scrape := func(gom Gomega) string {
			GinkgoHelper()
			data, err := coreClient.Pods(key.Namespace).
				ProxyGet("http", original.Name, observabilityMetricsPort, "/metrics", nil).DoRaw(ctx)
			gom.Expect(err).NotTo(HaveOccurred())
			return string(data)
		}
		Eventually(func(gom Gomega) {
			metrics := scrape(gom)
			gom.Expect(metrics).To(ContainSubstring("praxis_http_requests_total{"))
			gom.Expect(metrics).NotTo(ContainSubstring("praxis_filter_duration_seconds_count{"))
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		_, err = coreClient.Pods(key.Namespace).
			ProxyGet("http", original.Name, observabilityMetricsPort, "/api/stats", nil).DoRaw(ctx)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected HTTP 404 from metrics listener, got %v", err)
		initialLogs := logs(Default, original.Name, "praxis")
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
			record := logs(gom, original.Name, "praxis")
			gom.Expect(record).To(ContainSubstring("request_body_bytes"))
			gom.Expect(record).To(ContainSubstring("request_id"))
		}).WithContext(ctx).WithTimeout(proxyReloadTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		reloaded := readyPod()
		Expect(reloaded.UID).To(Equal(original.UID))
		Expect(reloaded.Status.ContainerStatuses[0].RestartCount).To(Equal(original.Status.ContainerStatuses[0].RestartCount))

		By("replacing the pod for a tracing identity change and exporting under the new name")
		updateProxy(ctx, key, func(spec *praxisv1alpha1.ProxySpec) { spec.Telemetry.ServiceName = "observability-after" })
		Expect(readyPod().UID).NotTo(Equal(original.UID))
		expectSpan("observability-after")

		By("replacing the pod when switching process log streams")
		beforeLogging := readyPod()
		updateProxy(ctx, key, func(spec *praxisv1alpha1.ProxySpec) { spec.Runtime.Logging.Output = new("stdout") })
		afterLogging := readyPod()
		Expect(afterLogging.UID).NotTo(Equal(beforeLogging.UID))
		Expect(logs(Default, afterLogging.Name, "praxis")).To(ContainSubstring("metrics endpoints enabled"))
	})
})

func startTraceCollector(ctx context.Context, namespace *corev1.Namespace, bind string) {
	GinkgoHelper()
	collectorConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "otel-collector-config", Namespace: namespace.Name},
		Data: map[string]string{"config.yaml": fmt.Sprintf(`receivers:
  otlp:
    protocols:
      grpc:
        endpoint: "%s:4317"
exporters:
  debug:
    verbosity: detailed
service:
  pipelines:
    traces:
      receivers: [otlp]
      exporters: [debug]
`, bind)},
	}
	Expect(k8sClient.Create(ctx, collectorConfig)).To(Succeed())

	collectorLabels := map[string]string{"app": "otel-collector"}
	collector := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "otel-collector", Namespace: namespace.Name, Labels: collectorLabels},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:            "collector",
				Image:           observabilityCollectorImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--config=/etc/otelcol-contrib/config.yaml"},
				Ports:           []corev1.ContainerPort{{Name: "otlp-grpc", ContainerPort: 4317}},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("otlp-grpc")},
					},
					PeriodSeconds: 2,
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("50m"),
						corev1.ResourceMemory: resource.MustParse("64Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
				},
				VolumeMounts: []corev1.VolumeMount{{Name: "config", MountPath: "/etc/otelcol-contrib", ReadOnly: true}},
			}},
			Volumes: []corev1.Volume{{
				Name: "config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: collectorConfig.Name},
				}},
			}},
		},
	}
	Expect(k8sClient.Create(ctx, collector)).To(Succeed())
	collectorService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "otel-collector", Namespace: namespace.Name},
		Spec: corev1.ServiceSpec{
			Selector: collectorLabels,
			Ports: []corev1.ServicePort{{
				Name: "otlp-grpc", Port: 4317, TargetPort: intstr.FromInt32(4317),
			}},
		},
	}
	Expect(k8sClient.Create(ctx, collectorService)).To(Succeed())

	By("waiting for the test collector to be ready")
	Eventually(func(gom Gomega) {
		got := &corev1.Pod{}
		gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(collector), got)).To(Succeed())
		gom.Expect(got.Status.Phase).To(Equal(corev1.PodRunning))
		gom.Expect(got.Status.ContainerStatuses).To(HaveLen(1))
		gom.Expect(got.Status.ContainerStatuses[0].Ready).To(BeTrue())
	}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(proxyPollInterval).Should(Succeed())
}
