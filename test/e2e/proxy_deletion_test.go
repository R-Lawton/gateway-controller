package e2e

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const (
	deletionTimeout = 2 * time.Minute
	deletionPoll    = 2 * time.Second
	publishTimeout  = 2 * time.Minute
	deletionPort    = int32(18080)
)

var _ = Describe("Proxy deletion", func() {
	It("prunes policy tracking and garbage-collects the owned children and their workload",
		SpecTimeout(12*time.Minute), func(ctx context.Context) {
			By("creating a Proxy with a referenced Policy in its own namespace")
			namespace := newDeletionTestNamespace(ctx)
			proxy, policy := createProxyWithPolicy(ctx, namespace)
			key := client.ObjectKeyFromObject(proxy)

			By("recording the resources the Proxy owns")
			children := waitForOwnedChildren(ctx, proxy)

			By("waiting for the Policy to record the Proxy")
			Eventually(func(gom Gomega, ctx context.Context) {
				current := readPolicy(gom, ctx, policy)
				expectProgrammedCondition(gom, current, metav1.ConditionTrue, "Rendered")
				gom.Expect(current.Status.ProgrammedBy).To(ConsistOf(key.String()))
			}).WithContext(ctx).WithTimeout(publishTimeout).WithPolling(deletionPoll).Should(Succeed())

			By("observing a running workload before deletion")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				replicaSets, pods := namespaceWorkload(gom, ctx, namespace)
				// Deployment revision history can retain more than one ReplicaSet.
				gom.Expect(replicaSets).NotTo(BeEmpty())
				gom.Expect(pods).To(HaveLen(1))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(deletionPoll).Should(Succeed())

			By("deleting only the Proxy")
			Expect(k8sClient.Delete(ctx, proxy)).To(Succeed())

			By("waiting for the children and their workload to disappear")
			Eventually(func(gom Gomega, ctx context.Context) {
				for _, child := range children {
					err := k8sClient.Get(ctx, client.ObjectKeyFromObject(child), child)
					gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
						"%T %s: expected NotFound, got %v", child, child.GetName(), err)
				}
				replicaSets, pods := namespaceWorkload(gom, ctx, namespace)
				gom.Expect(replicaSets).To(BeEmpty(), "surviving ReplicaSets")
				gom.Expect(pods).To(BeEmpty(), "surviving Pods")
			}).WithContext(ctx).WithTimeout(deletionTimeout).WithPolling(deletionPoll).Should(Succeed())

			By("waiting for the surviving Policy to drop the Proxy")
			Eventually(func(gom Gomega, ctx context.Context) {
				current := readPolicy(gom, ctx, policy)
				expectProgrammedCondition(gom, current, metav1.ConditionFalse, "NotRendered")
				gom.Expect(current.Status.ProgrammedBy).To(BeEmpty())
				gom.Expect(current.Status.UsedBy).To(BeEmpty())
			}).WithContext(ctx).WithTimeout(deletionTimeout).WithPolling(deletionPoll).Should(Succeed())

			// Namespace teardown would also remove the workload.
			live := &corev1.Namespace{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: namespace}, live)).To(Succeed())
			Expect(live.DeletionTimestamp).To(BeNil(), "namespace must still be active after collection")
		})
})

func newDeletionTestNamespace(ctx context.Context) string {
	GinkgoHelper()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-deletion-"}}
	Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
	DeferCleanup(func(ctx context.Context) error {
		if CurrentSpecReport().Failed() {
			dumpProxyDiagnostics(ctx, namespace.Name)
		}
		return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
	})

	return namespace.Name
}

func createProxyWithPolicy(ctx context.Context, namespace string) (*praxisv1alpha1.Proxy, *praxisv1alpha1.Policy) {
	GinkgoHelper()
	policy := &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: "tracked", Namespace: namespace},
		Spec: praxisv1alpha1.PolicySpec{
			Document: "engine_settings:\n  dispatch: policy\n",
		},
	}
	Expect(k8sClient.Create(ctx, policy)).To(Succeed())

	proxy := &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: namespace},
		Spec: praxisv1alpha1.ProxySpec{
			Image: praxisImage(), Replicas: new(int32(1)),
			Listeners: []praxisv1alpha1.Listener{{
				Name: "http", Port: deletionPort, FilterChains: []string{"main"},
			}},
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "main",
				Filters: []praxisv1alpha1.FilterEntry{
					{
						Name: "policy",
						Ref: &praxisv1alpha1.FilterReference{
							Group: praxisv1alpha1.Group,
							Kind:  praxisv1alpha1.PolicyKind,
							Name:  policy.Name,
						},
					},
					{Name: "response", InlineFilter: staticResponse(policyResponseBody)},
				},
			}},
		},
	}
	Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
	return proxy, policy
}

func readPolicy(gom Gomega, ctx context.Context, policy *praxisv1alpha1.Policy) *praxisv1alpha1.Policy {
	GinkgoHelper()
	current := &praxisv1alpha1.Policy{}
	gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), current)).To(Succeed())
	return current
}

func expectProgrammedCondition(
	gom Gomega, policy *praxisv1alpha1.Policy, status metav1.ConditionStatus, reason string,
) {
	GinkgoHelper()
	cond := meta.FindStatusCondition(policy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	gom.Expect(cond).NotTo(BeNil(), "Policy %s has no Programmed condition", policy.Name)
	gom.Expect(cond.Status).To(Equal(status), "%s", cond.Message)
	gom.Expect(cond.Reason).To(Equal(reason), "%s", cond.Message)
}

func waitForOwnedChildren(ctx context.Context, proxy *praxisv1alpha1.Proxy) []client.Object {
	GinkgoHelper()
	key := client.ObjectKeyFromObject(proxy)
	var children []client.Object
	Eventually(func(gom Gomega, ctx context.Context) {
		deployment := &appsv1.Deployment{}
		gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
		configName := configVolumeConfigMapName(deployment)
		policiesName := mountedPolicyConfigMap(deployment)
		gom.Expect(configName).NotTo(BeEmpty(), "runtime config volume")
		gom.Expect(policiesName).NotTo(BeEmpty(), "policy document volume")
		gom.Expect(policiesName).NotTo(Equal(configName))

		service := &corev1.Service{}
		gom.Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
		readConfigMap := func(name string) *corev1.ConfigMap {
			config := &corev1.ConfigMap{}
			configKey := client.ObjectKey{Namespace: key.Namespace, Name: name}
			gom.Expect(k8sClient.Get(ctx, configKey, config)).To(Succeed())
			return config
		}
		children = []client.Object{deployment, service, readConfigMap(configName), readConfigMap(policiesName)}
		for _, child := range children {
			gom.Expect(metav1.IsControlledBy(child, proxy)).To(BeTrue(),
				"%T %s must be owned by the Proxy", child, child.GetName())
		}
	}).WithContext(ctx).WithTimeout(publishTimeout).WithPolling(deletionPoll).Should(Succeed())
	return children
}

// Read the mounted name from the Deployment because publication can add a revision suffix.
func mountedPolicyConfigMap(deployment *appsv1.Deployment) string {
	pod := deployment.Spec.Template.Spec
	if len(pod.Containers) == 0 {
		return ""
	}
	for _, mount := range pod.Containers[0].VolumeMounts {
		if mount.MountPath != policyMountDir {
			continue
		}
		for _, volume := range pod.Volumes {
			if volume.Name == mount.Name && volume.ConfigMap != nil {
				return volume.ConfigMap.Name
			}
		}
	}
	return ""
}

// The test namespace contains one workload. Listing it also catches terminating or relabelled Pods and ReplicaSets.
func namespaceWorkload(gom Gomega, ctx context.Context, namespace string) (replicaSets, pods []string) {
	GinkgoHelper()
	rsList := &appsv1.ReplicaSetList{}
	gom.Expect(k8sClient.List(ctx, rsList, client.InNamespace(namespace))).To(Succeed())
	for _, rs := range rsList.Items {
		replicaSets = append(replicaSets, rs.Name)
	}
	podList := &corev1.PodList{}
	gom.Expect(k8sClient.List(ctx, podList, client.InNamespace(namespace))).To(Succeed())
	for _, pod := range podList.Items {
		pods = append(pods, pod.Name)
	}
	return replicaSets, pods
}
