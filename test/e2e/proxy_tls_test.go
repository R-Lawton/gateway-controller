package e2e

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const proxyTLSPort = int32(18443)

var _ = Describe("TLS-enabled Proxy", func() {
	It("serves HTTPS validated against the referenced certificate and refuses plaintext", SpecTimeout(7*time.Minute),
		func(ctx context.Context) {
			image := praxisImage()
			clientImage := os.Getenv("E2E_CLIENT_IMAGE")
			Expect(clientImage).NotTo(BeEmpty(), "set E2E_CLIENT_IMAGE to an HTTP client image available to the cluster")

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-tls-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			// The client validates the served certificate against the
			// CA that signed it, so a green request proves the listener
			// terminated TLS with the referenced Secret's material
			// rather than any certificate the runtime may have found.
			serviceDNS := fmt.Sprintf("tls-gateway.%s.svc", namespace.Name)
			caPEM, certPEM, keyPEM := makeServerCertificate([]string{
				serviceDNS,
				fmt.Sprintf("tls-gateway.%s", namespace.Name),
				"tls-gateway",
			})

			certSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "tls-gateway-cert", Namespace: namespace.Name},
				Type:       corev1.SecretTypeTLS,
				Data: map[string][]byte{
					corev1.TLSCertKey:       certPEM,
					corev1.TLSPrivateKeyKey: keyPEM,
				},
			}
			Expect(k8sClient.Create(ctx, certSecret)).To(Succeed())

			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "tls-gateway", Namespace: namespace.Name},
				Spec: praxisv1alpha1.ProxySpec{
					Image: image, Replicas: new(int32(1)),
					Listeners: []praxisv1alpha1.Listener{{
						Name: "https", Port: proxyTLSPort, FilterChains: []string{"main"},
						TLS: &praxisv1alpha1.ListenerTLS{
							CertificateRef: praxisv1alpha1.LocalReference{Name: certSecret.Name},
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

			By("waiting for a running TLS-enabled Proxy")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				service := &corev1.Service{}
				gom.Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
				var exposesTLSPort bool
				for _, port := range service.Spec.Ports {
					if port.Name == "https" && port.Port == proxyTLSPort {
						exposesTLSPort = true
					}
				}
				gom.Expect(exposesTLSPort).To(BeTrue(),
					"the Service must expose the TLS listener port, got: %+v", service.Spec.Ports)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("serving HTTPS the client validates against the referenced certificate")
			httpsURL := "https://" + serviceDNS + ":" + strconv.FormatInt(int64(proxyTLSPort), 10) + "/"
			// Deployment readiness can precede EndpointSlice and Service routing
			// convergence. Wait for validated traffic through the Service too.
			Eventually(func(gom Gomega, ctx context.Context) {
				phase, logs := runCurlPod(ctx, namespace.Name, clientImage, caPEM,
					"curl", "-fsS", "--max-time", "10", "--connect-timeout", "5",
					"--cacert", curlCAPath, httpsURL)
				gom.Expect(phase).To(Equal(corev1.PodSucceeded),
					"validated HTTPS request through the Service must succeed, curl output: %s", logs)
				gom.Expect(logs).To(Equal("v1"))
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(proxyPollInterval).Should(Succeed())

			By("refusing plaintext HTTP on the TLS listener")
			httpURL := "http://" + serviceDNS + ":" + strconv.FormatInt(int64(proxyTLSPort), 10) + "/"
			phase, logs := runCurlPod(ctx, namespace.Name, clientImage, nil,
				"curl", "-fsS", "--max-time", "10", "--connect-timeout", "5", httpURL)
			Expect(phase).To(Equal(corev1.PodFailed),
				"a plaintext request must not be served on the TLS listener, curl output: %s", logs)
		})

	// This is a no-rollout non-regression test, not coverage of the
	// Secret watch: a content-only rotation changes nothing the
	// controller renders or reports, and the material reaches the
	// listener through the kubelet. What it pins is that the runtime
	// applies it in place. The integration suite covers the watch.
	//
	// The rotated certificate comes from a separate CA, so the trust
	// anchor the client passes decides whether the request validates and
	// the assertion is a plain curl exit code.
	It("serves the rotated certificate after the referenced Secret is updated", SpecTimeout(12*time.Minute),
		func(ctx context.Context) {
			image := praxisImage()
			clientImage := os.Getenv("E2E_CLIENT_IMAGE")
			Expect(clientImage).NotTo(BeEmpty(), "set E2E_CLIENT_IMAGE to an HTTP client image available to the cluster")

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-tls-rotate-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			serviceDNS := fmt.Sprintf("tls-rotate.%s.svc", namespace.Name)
			dnsNames := []string{
				serviceDNS,
				fmt.Sprintf("tls-rotate.%s", namespace.Name),
				"tls-rotate",
			}
			originalCAPEM, originalCertPEM, originalKeyPEM := makeServerCertificate(dnsNames)
			rotatedCAPEM, rotatedCertPEM, rotatedKeyPEM := makeServerCertificate(dnsNames)

			certSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "tls-rotate-cert", Namespace: namespace.Name},
				Type:       corev1.SecretTypeTLS,
				Data: map[string][]byte{
					corev1.TLSCertKey:       originalCertPEM,
					corev1.TLSPrivateKeyKey: originalKeyPEM,
				},
			}
			Expect(k8sClient.Create(ctx, certSecret)).To(Succeed())

			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "tls-rotate", Namespace: namespace.Name},
				Spec: praxisv1alpha1.ProxySpec{
					Image: image, Replicas: new(int32(1)),
					Listeners: []praxisv1alpha1.Listener{{
						Name: "https", Port: proxyTLSPort, FilterChains: []string{"main"},
						TLS: &praxisv1alpha1.ListenerTLS{
							CertificateRef: praxisv1alpha1.LocalReference{Name: certSecret.Name},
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

			By("waiting for a running TLS-enabled Proxy")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			httpsURL := "https://" + serviceDNS + ":" + strconv.FormatInt(int64(proxyTLSPort), 10) + "/"

			By("serving the original certificate")
			Eventually(func(gom Gomega, ctx context.Context) {
				phase, logs := runCurlPod(ctx, namespace.Name, clientImage, originalCAPEM,
					"curl", "-fsS", "--max-time", "10", "--connect-timeout", "5",
					"--cacert", curlCAPath, httpsURL)
				gom.Expect(phase).To(Equal(corev1.PodSucceeded),
					"the original certificate must validate through the Service before rotation, curl output: %s", logs)
				gom.Expect(logs).To(Equal("v1"))
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(proxyPollInterval).Should(Succeed())

			// Captured before the rotation to compare against afterwards.
			// The selector excludes this spec's own curl pods, which share
			// the namespace.
			deploymentBefore := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, deploymentBefore)).To(Succeed())
			proxyPods := client.MatchingLabels(deploymentBefore.Spec.Selector.MatchLabels)
			podsBefore, err := proxyPodRestarts(ctx, namespace.Name, proxyPods)
			Expect(err).NotTo(HaveOccurred())
			Expect(podsBefore).To(HaveLen(1), "the proxy must run a single replica before rotation")

			By("rotating the referenced Secret to material from a different CA")
			Eventually(func(ctx context.Context) error {
				current := &corev1.Secret{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(certSecret), current); err != nil {
					return err
				}
				current.Data = map[string][]byte{
					corev1.TLSCertKey:       rotatedCertPEM,
					corev1.TLSPrivateKeyKey: rotatedKeyPEM,
				}
				return k8sClient.Update(ctx, current)
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(proxyPollInterval).Should(Succeed())

			// Each attempt is a fresh client pod, so poll slower than those
			// pods take to terminate.
			By("serving the rotated certificate without an edit to the Proxy or a manual restart")
			Eventually(func(gom Gomega, ctx context.Context) {
				phase, logs := runCurlPod(ctx, namespace.Name, clientImage, rotatedCAPEM,
					"curl", "-fsS", "--max-time", "10", "--connect-timeout", "5",
					"--cacert", curlCAPath, httpsURL)
				gom.Expect(phase).To(Equal(corev1.PodSucceeded),
					"the rotated certificate must be served, curl output: %s", logs)
				gom.Expect(logs).To(Equal("v1"))
			}).WithContext(ctx).WithTimeout(proxyReloadTimeout).WithPolling(15 * time.Second).Should(Succeed())

			By("no longer serving the superseded certificate")
			phase, logs := runCurlPod(ctx, namespace.Name, clientImage, originalCAPEM,
				"curl", "-fsS", "--max-time", "10", "--connect-timeout", "5",
				"--cacert", curlCAPath, httpsURL)
			Expect(phase).To(Equal(corev1.PodFailed),
				"the superseded certificate must stop validating, curl output: %s", logs)

			// A regression that rolled the Deployment would serve the new
			// material and pass the assertions above, so pin the mechanism:
			// the runtime rereads the kubelet-refreshed volume in place.
			deploymentAfter := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, deploymentAfter)).To(Succeed())
			Expect(deploymentAfter.Spec.Template.Annotations[startupRevisionAnnotation]).
				To(Equal(deploymentBefore.Spec.Template.Annotations[startupRevisionAnnotation]),
					"a certificate rotation must not change the startup revision")
			podsAfter, err := proxyPodRestarts(ctx, namespace.Name, proxyPods)
			Expect(err).NotTo(HaveOccurred())
			Expect(podsAfter).To(Equal(podsBefore),
				"the serving pod must reread the certificate in place, neither replaced nor restarted")
		})
})

// startupRevisionAnnotation is the pod-template annotation the controller
// changes only for settings the runtime cannot apply without a restart.
const startupRevisionAnnotation = "praxis.io/startup-revision"

const curlCAPath = "/etc/ca/ca.pem"

// makeServerCertificate generates a private CA and a server certificate
// valid for dnsNames, returning the CA certificate, the server certificate,
// and the server private key, all PEM-encoded.
func makeServerCertificate(dnsNames []string) (caPEM, certPEM, keyPEM []byte) {
	GinkgoHelper()

	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "proxy-e2e-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	caCert, err := x509.ParseCertificate(caDER)
	Expect(err).NotTo(HaveOccurred())

	serverKey, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caCert, &serverKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())

	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(serverKey)})
	return caPEM, certPEM, keyPEM
}

// runCurlPod runs a client Pod executing command in the pinned client
// image and returns the Pod's terminal phase and container logs. A non-nil
// caPEM is mounted at curlCAPath for the command to validate TLS with.
func runCurlPod(
	ctx context.Context, namespace, image string, caPEM []byte, command ...string,
) (corev1.PodPhase, string) {
	GinkgoHelper()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "curl-", Namespace: namespace},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:    "curl",
				Image:   image,
				Command: command,
			}},
		},
	}
	if caPEM != nil {
		caConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "curl-ca-", Namespace: namespace},
			Data:       map[string]string{"ca.pem": string(caPEM)},
		}
		Expect(k8sClient.Create(ctx, caConfigMap)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, caConfigMap))
		})
		pod.Spec.Volumes = []corev1.Volume{{
			Name: "ca",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: caConfigMap.Name},
				},
			},
		}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
			Name:      "ca",
			MountPath: "/etc/ca",
			ReadOnly:  true,
		}}
	}

	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	// A polling caller runs this repeatedly, so each pod is cleaned up
	// rather than left to the namespace.
	DeferCleanup(func(ctx context.Context) error {
		return client.IgnoreNotFound(k8sClient.Delete(ctx, pod))
	})
	Eventually(func(gom Gomega, ctx context.Context) {
		got := &corev1.Pod{}
		gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), got)).To(Succeed())
		gom.Expect(got.Status.Phase).To(SatisfyAny(Equal(corev1.PodSucceeded), Equal(corev1.PodFailed)),
			"client pod must reach a terminal phase, pod: %s", podSummary(got))
	}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(proxyPollInterval).Should(Succeed())

	got := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), got)).To(Succeed())
	logs, err := coreClient.Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: "curl"}).DoRaw(ctx)
	Expect(err).NotTo(HaveOccurred(), "read client pod logs")
	return got.Status.Phase, string(logs)
}
