package e2e

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

type filesTokenExpectations struct {
	credentialSource, templateSource, backendAudience string
}

type filesTokenFilter struct {
	name, configSource, configKey, secretSource, secretKey, token string
}

type filesTokenSnapshot struct {
	proxy      *praxisv1alpha1.Proxy
	deployment *appsv1.Deployment
	config     *corev1.ConfigMap
	pod        *corev1.Pod
	allPods    []corev1.Pod
	restarts   map[string]int32
}

func filesTokenCapture(gom Gomega, ctx context.Context, key client.ObjectKey) filesTokenSnapshot {
	GinkgoHelper()
	snapshot := filesTokenSnapshot{
		proxy: &praxisv1alpha1.Proxy{}, deployment: &appsv1.Deployment{}, config: &corev1.ConfigMap{},
	}
	gom.Expect(k8sClient.Get(ctx, key, snapshot.proxy)).To(Succeed())
	gom.Expect(k8sClient.Get(ctx, key, snapshot.deployment)).To(Succeed())
	configName := configVolumeConfigMapName(snapshot.deployment)
	gom.Expect(configName).NotTo(BeEmpty())
	gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: configName},
		snapshot.config)).To(Succeed())
	snapshot.pod, snapshot.allPods = filesTokenPods(gom, ctx, key.Namespace, snapshot.deployment.Spec.Selector.MatchLabels)
	snapshot.restarts = filesTokenRestarts(gom, snapshot.pod)
	gom.Expect(snapshot.pod.Status.Phase).To(Equal(corev1.PodRunning))
	deployment := snapshot.deployment
	gom.Expect(deployment.Status.ObservedGeneration).To(Equal(deployment.Generation))
	gom.Expect(deployment.Status.UpdatedReplicas).To(Equal(int32(1)))
	gom.Expect(deployment.Status.ReadyReplicas).To(Equal(int32(1)))
	return snapshot
}

func (s filesTokenSnapshot) expectUnchangedWorkload(gom Gomega, before filesTokenSnapshot) {
	GinkgoHelper()
	gom.Expect(s.deployment.UID).To(Equal(before.deployment.UID))
	gom.Expect(s.deployment.Generation).To(Equal(before.deployment.Generation))
	gom.Expect(reflect.DeepEqual(s.deployment.Spec.Template, before.deployment.Spec.Template)).To(BeTrue(),
		"Deployment pod template changed")
	gom.Expect(s.config.Name).To(Equal(before.config.Name))
	gom.Expect(s.config.UID).To(Equal(before.config.UID))
	gom.Expect(reflect.DeepEqual(s.config.Data, before.config.Data)).To(BeTrue(), "generated ConfigMap data changed")
	gom.Expect(reflect.DeepEqual(s.config.BinaryData, before.config.BinaryData)).To(BeTrue(),
		"generated ConfigMap binary data changed")
	gom.Expect(s.pod.UID).To(Equal(before.pod.UID))
	gom.Expect(s.restarts).To(Equal(before.restarts))
}

type filesTokenRolloutExpectation struct {
	before  filesTokenSnapshot
	spec    *praxisv1alpha1.ProxySpec
	layout  filesTokenExpectations
	secrets []*corev1.Secret
}

func filesTokenRollout(
	gom Gomega, ctx context.Context, key client.ObjectKey, want filesTokenRolloutExpectation,
) string {
	GinkgoHelper()
	current := filesTokenCapture(gom, ctx, key)
	expectFilesTokenPublication(gom, current.proxy)
	before := want.before
	gom.Expect(current.proxy.Generation).To(Equal(before.proxy.Generation + 1))
	gom.Expect(current.proxy.Spec).To(Equal(*want.spec))
	gom.Expect(current.proxy.Status.PublishedRevision).NotTo(Equal(before.proxy.Status.PublishedRevision))
	gom.Expect(current.deployment.UID).To(Equal(before.deployment.UID))
	gom.Expect(current.deployment.Generation).To(BeNumerically(">", before.deployment.Generation))
	gom.Expect(reflect.DeepEqual(current.deployment.Spec.Template, before.deployment.Spec.Template)).To(BeFalse(),
		"Deployment pod template did not change")
	gom.Expect(current.config.Name).NotTo(Equal(before.config.Name))
	current.expectLayout(gom, want.layout, want.secrets)
	// A terminating Pod still counts until it disappears from the namespace.
	for _, pod := range current.allPods {
		gom.Expect(pod.UID).NotTo(Equal(before.pod.UID), "old Pod %s still exists", pod.Name)
	}
	for name, count := range current.restarts {
		gom.Expect(count).To(BeZero(), "container %s restarts", name)
	}
	return current.config.Name
}

func (s filesTokenSnapshot) expectLayout(gom Gomega, layout filesTokenExpectations, secrets []*corev1.Secret) {
	GinkgoHelper()
	namespace := s.proxy.Namespace
	template := s.deployment.Spec.Template.Spec
	filesTokenTemplateLayout(gom, template, namespace, layout)
	filesTokenLayout(gom, s.pod.Spec, namespace, layout)
	filesTokenPodMountNames(gom, template, s.pod.Spec)
	filesTokenStatusNoSecrets(gom, s.proxy, secrets)
	filesTokenRenderedData(gom, s.config, secrets)
	filesTokenConfig(gom, s.config.Data["config.yaml"], namespace, layout)
}

func expectFilesTokenConfigPruned(gom Gomega, ctx context.Context, old *corev1.ConfigMap, current string) {
	GinkgoHelper()
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(old), &corev1.ConfigMap{})
	gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "old generated ConfigMap: %v", err)
	key := client.ObjectKey{Namespace: old.Namespace, Name: current}
	gom.Expect(k8sClient.Get(ctx, key, &corev1.ConfigMap{})).To(Succeed())
}

func filesTokenBlockedStatus(
	gom Gomega, proxy, baseline *praxisv1alpha1.Proxy, expectedSpec *praxisv1alpha1.ProxySpec,
) {
	GinkgoHelper()
	gom.Expect(proxy.Generation).To(Equal(baseline.Generation + 1))
	gom.Expect(proxy.Spec).To(Equal(*expectedSpec))
	gom.Expect(proxy.Status.ObservedGeneration).To(Equal(proxy.Generation))
	gom.Expect(proxy.Status.DesiredRevision).To(Equal(baseline.Status.DesiredRevision))
	gom.Expect(proxy.Status.PublishedRevision).To(Equal(baseline.Status.PublishedRevision))
	for _, want := range []struct {
		kind, reason string
		status       metav1.ConditionStatus
		generation   int64
	}{
		{praxisv1alpha1.ConditionTypeAccepted, "Valid", metav1.ConditionTrue, proxy.Generation},
		{praxisv1alpha1.ConditionTypeResolvedRefs, "UnresolvedRefs", metav1.ConditionFalse, proxy.Generation},
		{praxisv1alpha1.ConditionTypeProgrammed, "ConfigPublished", metav1.ConditionTrue, baseline.Generation},
		{praxisv1alpha1.ConditionTypeReady, "DeploymentReady", metav1.ConditionTrue, proxy.Generation},
	} {
		condition := meta.FindStatusCondition(proxy.Status.Conditions, want.kind)
		gom.Expect(condition).NotTo(BeNil(), want.kind)
		gom.Expect(condition.Status).To(Equal(want.status), want.kind)
		gom.Expect(condition.Reason).To(Equal(want.reason), want.kind)
		gom.Expect(condition.ObservedGeneration).To(Equal(want.generation), want.kind)
	}
	resolved := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	for _, part := range []string{`filter chain "a"`, "file secret", "credentials-final", "primary"} {
		gom.Expect(strings.Contains(resolved.Message, part)).To(BeTrue(), "missing reference diagnostic %s", part)
	}
	ready := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	for _, part := range []string{"publication is blocked", "ResolvedRefs=False", "UnresolvedRefs"} {
		gom.Expect(strings.Contains(ready.Message, part)).To(BeTrue(), "missing readiness diagnostic %s", part)
	}
}

func filesTokenOwnedConfigMaps(
	gom Gomega, ctx context.Context, namespace string, proxy *praxisv1alpha1.Proxy,
) map[string]types.UID {
	GinkgoHelper()
	configs := &corev1.ConfigMapList{}
	gom.Expect(k8sClient.List(ctx, configs, client.InNamespace(namespace))).To(Succeed())
	owned := map[string]types.UID{}
	for i := range configs.Items {
		config := &configs.Items[i]
		if metav1.IsControlledBy(config, proxy) {
			owned[config.Name] = config.UID
		}
	}
	return owned
}

func expectFilesTokenPublication(gom Gomega, proxy *praxisv1alpha1.Proxy) {
	GinkgoHelper()
	gom.Expect(proxy.Status.PublishedRevision).NotTo(BeEmpty())
	gom.Expect(proxy.Status.DesiredRevision).To(Equal(proxy.Status.PublishedRevision))
	gom.Expect(proxy.Status.ObservedGeneration).To(Equal(proxy.Generation))
	for kind, reason := range map[string]string{
		praxisv1alpha1.ConditionTypeAccepted: "Valid", praxisv1alpha1.ConditionTypeResolvedRefs: "ResolvedRefs",
		praxisv1alpha1.ConditionTypeProgrammed: "ConfigPublished", praxisv1alpha1.ConditionTypeReady: "DeploymentReady",
	} {
		condition := meta.FindStatusCondition(proxy.Status.Conditions, kind)
		gom.Expect(condition).NotTo(BeNil(), kind)
		gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue), kind)
		gom.Expect(condition.Reason).To(Equal(reason), kind)
		gom.Expect(condition.ObservedGeneration).To(Equal(proxy.Generation), kind)
	}
}

// Keep the expected contents separate from objects populated by the API client.
type filesTokenSources struct {
	namespace     string
	configMaps    []*corev1.ConfigMap
	secrets       []*corev1.Secret
	secretHistory []*corev1.Secret // Every version must stay out of the published config and status.
}

func (s *filesTokenSources) createConfigMap(
	ctx context.Context, name string, data map[string]string,
) *corev1.ConfigMap {
	GinkgoHelper()
	source := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: name}, Data: data}
	createFilesTokenSource(ctx, source, source.DeepCopy())
	s.configMaps = append(s.configMaps, source)
	return source
}

func (s *filesTokenSources) createSecret(ctx context.Context, name string, data map[string][]byte) *corev1.Secret {
	GinkgoHelper()
	source := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: name}, Data: data}
	createFilesTokenSource(ctx, source, source.DeepCopy())
	s.secrets = append(s.secrets, source)
	s.secretHistory = append(s.secretHistory, source.DeepCopy())
	return source
}

func createFilesTokenSource(ctx context.Context, expected, stored client.Object) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, stored)).To(Succeed())
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(expected), stored)).To(Succeed())
	Expect(stored.GetUID()).NotTo(BeEmpty())
	expected.SetUID(stored.GetUID())
}

func readFilesTokenSource(gom Gomega, ctx context.Context, expected, stored client.Object) {
	GinkgoHelper()
	gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(expected), stored)).To(Succeed())
	gom.Expect(stored.GetUID()).To(Equal(expected.GetUID()), expected.GetName())
}

func (s *filesTokenSources) updateConfigMap(ctx context.Context, source *corev1.ConfigMap, data map[string]string) {
	GinkgoHelper()
	stored := &corev1.ConfigMap{}
	readFilesTokenSource(Default, ctx, source, stored)
	stored.Data = maps.Clone(data)
	Expect(k8sClient.Update(ctx, stored)).To(Succeed())
	source.Data = data
}

func (s *filesTokenSources) updateSecret(ctx context.Context, source *corev1.Secret, data map[string][]byte) {
	GinkgoHelper()
	stored := &corev1.Secret{}
	readFilesTokenSource(Default, ctx, source, stored)
	Expect(reflect.DeepEqual(stored.Data, source.Data)).To(BeTrue(), "Secret %s changed before update", source.Name)
	stored.Data = (&corev1.Secret{Data: data}).DeepCopy().Data
	Expect(k8sClient.Update(ctx, stored)).To(Succeed())
	source.Data = data
	s.secretHistory = append(s.secretHistory, source.DeepCopy())
}

func (s *filesTokenSources) expectIntact(gom Gomega, ctx context.Context) {
	GinkgoHelper()
	for _, source := range s.configMaps {
		got := &corev1.ConfigMap{}
		readFilesTokenSource(gom, ctx, source, got)
		gom.Expect(got.Data).To(Equal(source.Data), source.Name)
		gom.Expect(got.BinaryData).To(BeEmpty(), source.Name)
		gom.Expect(got.OwnerReferences).To(BeEmpty(), source.Name)
	}
	for _, source := range s.secrets {
		got := &corev1.Secret{}
		readFilesTokenSource(gom, ctx, source, got)
		gom.Expect(reflect.DeepEqual(got.Data, source.Data)).To(BeTrue(), "Secret %s data changed", source.Name)
		gom.Expect(got.OwnerReferences).To(BeEmpty(), source.Name)
	}
}

// Include terminating Pods so rollout assertions can detect the previous Pod until deletion completes.
func filesTokenPods(
	gom Gomega, ctx context.Context, namespace string, matchLabels map[string]string,
) (*corev1.Pod, []corev1.Pod) {
	GinkgoHelper()
	list := &corev1.PodList{}
	gom.Expect(k8sClient.List(ctx, list, client.InNamespace(namespace))).To(Succeed())
	selector := labels.SelectorFromSet(matchLabels)
	active := []*corev1.Pod{}
	for i := range list.Items {
		pod := &list.Items[i]
		if pod.DeletionTimestamp != nil || !selector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		active = append(active, pod)
	}
	gom.Expect(active).To(HaveLen(1))
	filesTokenPodReady(gom, active[0])
	return active[0], list.Items
}

func filesTokenRestarts(gom Gomega, pod *corev1.Pod) map[string]int32 {
	GinkgoHelper()
	counts := map[string]int32{}
	for _, container := range pod.Status.ContainerStatuses {
		counts[container.Name] = container.RestartCount
	}
	gom.Expect(counts).NotTo(BeEmpty(), "Pod %s has no container status", pod.Name)
	return counts
}

func filesTokenPodReady(gom Gomega, pod *corev1.Pod) {
	GinkgoHelper()
	ready := false
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	gom.Expect(ready).To(BeTrue(), "Pod %s is not Ready", pod.Name)
}

func filesTokenEntry(filter filesTokenFilter) praxisv1alpha1.FilterEntry {
	GinkgoHelper()
	config, err := json.Marshal(map[string]any{
		"status": 200, "body": "praxis://files/config",
		"headers": []map[string]string{
			{"name": "x-credential-file", "value": "praxis://files/credential"},
			{"name": "x-token-file", "value": "praxis://files/identity"},
		},
	})
	Expect(err).NotTo(HaveOccurred())
	var configKey *string
	if filter.configKey != "" {
		configKey = &filter.configKey
	}
	entry := praxisv1alpha1.FilterEntry{Name: filter.name, InlineFilter: &praxisv1alpha1.InlineFilter{
		Type: "static_response", Config: &runtime.RawExtension{Raw: config},
		Files: []praxisv1alpha1.FileReference{
			{Name: "config", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: filter.configSource, Key: configKey}},
			{Name: "credential", SecretRef: &praxisv1alpha1.FileSourceRef{Name: filter.secretSource, Key: &filter.secretKey}},
			{Name: "identity", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: filter.token}},
		},
	}}
	if filter.name == "first" {
		entry.Conditions = []praxisv1alpha1.RequestCondition{{
			When: &praxisv1alpha1.RequestMatch{Path: new("/first")},
		}}
	}
	return entry
}

func filesTokenNoSecrets(gom Gomega, text string, secrets []*corev1.Secret, where string) {
	GinkgoHelper()
	for _, secret := range secrets {
		for key, value := range secret.Data {
			gom.Expect(strings.Contains(text, string(value))).To(BeFalse(),
				"%s contains Secret %s key %s", where, secret.Name, key)
		}
	}
}

func filesTokenStatusNoSecrets(gom Gomega, proxy *praxisv1alpha1.Proxy, secrets []*corev1.Secret) {
	GinkgoHelper()
	status, err := json.Marshal(proxy.Status)
	gom.Expect(err).NotTo(HaveOccurred())
	filesTokenNoSecrets(gom, string(status), secrets, "Proxy status")
}

func filesTokenRenderedData(gom Gomega, config *corev1.ConfigMap, secrets []*corev1.Secret) {
	GinkgoHelper()
	for _, value := range config.Data {
		gom.Expect(strings.Contains(value, "praxis://files")).To(BeFalse(), "unresolved URI in generated config")
	}
	for _, value := range config.BinaryData {
		gom.Expect(strings.Contains(string(value), "praxis://files")).To(BeFalse(), "unresolved URI in binary data")
	}
	filesTokenConfigNoSecrets(gom, config, secrets)
}

func filesTokenConfigNoSecrets(gom Gomega, config *corev1.ConfigMap, secrets []*corev1.Secret) {
	GinkgoHelper()
	for _, value := range config.Data {
		filesTokenNoSecrets(gom, value, secrets, "generated config")
	}
	for _, value := range config.BinaryData {
		filesTokenNoSecrets(gom, string(value), secrets, "generated binary data")
	}
}

func filesTokenConfig(gom Gomega, document, namespace string, expectedLayout filesTokenExpectations) {
	GinkgoHelper()
	var config struct {
		FilterChains []struct {
			Name    string `json:"name"`
			Filters []struct {
				Name       string                         `json:"name"`
				Filter     string                         `json:"filter"`
				Status     int                            `json:"status"`
				Body       string                         `json:"body"`
				Conditions []map[string]map[string]string `json:"conditions"`
				Headers    []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"headers"`
			} `json:"filters"`
		} `json:"filter_chains"`
	}
	gom.Expect(yaml.Unmarshal([]byte(document), &config)).To(Succeed())
	dirA := "/var/run/praxis/filter-chains/a/files/" + namespace + "/"
	dirB := "/var/run/praxis/filter-chains/b/files/" + namespace + "/"
	backend := "/var/run/praxis/service-account-tokens/backend/token"
	audit := "/var/run/praxis/service-account-tokens/audit/token"
	want := map[string]struct{ config, credential, token string }{
		"a/first":  {dirA + "settings/routes", dirA + expectedLayout.credentialSource + "/primary", backend},
		"a/second": {dirA + "settings/limits", dirA + "signing/key", audit},
		"b/first":  {dirB + expectedLayout.templateSource, dirB + "credentials/secondary", backend},
		"b/second": {dirB + "settings/routes", dirB + "signing/key", audit},
	}
	chains := map[string]int{}
	for _, chain := range config.FilterChains {
		// IPv6-primary clusters need a dedicated readiness chain because this
		// fixture's listeners bind IPv4. Its health response has no file references.
		if chain.Name == "readiness" {
			continue
		}
		chains[chain.Name]++
		gom.Expect(chain.Filters).To(HaveLen(2), chain.Name)
		gom.Expect(chain.Filters[0].Name).To(Equal("first"), chain.Name)
		gom.Expect(chain.Filters[1].Name).To(Equal("second"), chain.Name)
		for _, got := range chain.Filters {
			filter := chain.Name + "/" + got.Name
			expected, found := want[filter]
			gom.Expect(found).To(BeTrue(), filter)
			gom.Expect(got.Filter).To(Equal("static_response"), filter)
			gom.Expect(got.Status).To(Equal(200), filter)
			if got.Name == "first" {
				gom.Expect(got.Conditions).To(Equal([]map[string]map[string]string{
					{"when": {"path": "/first"}},
				}), "%s conditions", filter)
			} else {
				gom.Expect(got.Conditions).To(BeEmpty(), "%s conditions", filter)
			}
			gom.Expect(got.Body).To(Equal(expected.config), "%s body", filter)
			gom.Expect(got.Headers).To(HaveLen(2), filter)
			headers := map[string]string{}
			for _, header := range got.Headers {
				headers[header.Name] = header.Value
			}
			gom.Expect(headers).To(Equal(map[string]string{
				"x-credential-file": expected.credential,
				"x-token-file":      expected.token,
			}), "%s headers", filter)
		}
	}
	gom.Expect(chains).To(Equal(map[string]int{"a": 1, "b": 1}))
}

type filesTokenProjection struct {
	audience string
	seconds  int64
}

type filesTokenSource struct {
	kind string
	name string
	keys []string
}

func filesTokenLayout(
	gom Gomega, pod corev1.PodSpec, namespace string, expectedLayout filesTokenExpectations,
) {
	GinkgoHelper()
	gom.Expect(pod.ServiceAccountName).To(Equal("runtime"))
	var runtimeContainer *corev1.Container
	for i := range pod.Containers {
		if pod.Containers[i].Name == "praxis" {
			runtimeContainer = &pod.Containers[i]
		}
	}
	gom.Expect(runtimeContainer).NotTo(BeNil())
	root := "/var/run/praxis/filter-chains/"
	projectionRoot := "/var/run/praxis/service-account-tokens/"
	path := func(chain, name string) string { return root + chain + "/files/" + namespace + "/" + name }
	files := map[string]filesTokenSource{
		path("a", "settings"): {kind: "configmap", name: "settings", keys: []string{"routes", "limits"}},
		path("a", expectedLayout.credentialSource): {
			kind: "secret", name: expectedLayout.credentialSource, keys: []string{"primary"},
		},
		path("a", "signing"):                     {kind: "secret", name: "signing", keys: []string{"key"}},
		path("b", expectedLayout.templateSource): {kind: "configmap", name: expectedLayout.templateSource},
		path("b", "credentials"):                 {kind: "secret", name: "credentials", keys: []string{"secondary"}},
		path("b", "settings"):                    {kind: "configmap", name: "settings", keys: []string{"routes"}},
		path("b", "signing"):                     {kind: "secret", name: "signing", keys: []string{"key"}},
	}
	tokens := map[string]filesTokenProjection{
		projectionRoot + "backend": {audience: expectedLayout.backendAudience, seconds: 3600},
		projectionRoot + "audit":   {audience: "audit.example.test", seconds: 1200},
	}
	volumes := map[string]corev1.Volume{}
	for _, volume := range pod.Volumes {
		gom.Expect(volumes).NotTo(HaveKey(volume.Name), "duplicate volume %s", volume.Name)
		volumes[volume.Name] = volume
	}
	usedVolumes := map[string]bool{}
	for _, mount := range runtimeContainer.VolumeMounts {
		isFile := strings.HasPrefix(mount.MountPath, root)
		isToken := strings.HasPrefix(mount.MountPath, projectionRoot)
		if !isFile && !isToken {
			continue
		}
		gom.Expect(usedVolumes).NotTo(HaveKey(mount.Name), "volume reused at %s", mount.MountPath)
		usedVolumes[mount.Name] = true
		gom.Expect(mount.ReadOnly).To(BeTrue(), mount.MountPath)
		gom.Expect(mount.SubPath).To(BeEmpty(), mount.MountPath)
		gom.Expect(mount.SubPathExpr).To(BeEmpty(), mount.MountPath)
		volume, found := volumes[mount.Name]
		gom.Expect(found).To(BeTrue(), mount.MountPath)
		if isFile {
			want, ok := files[mount.MountPath]
			gom.Expect(ok).To(BeTrue(), "unexpected or duplicate file mount %s", mount.MountPath)
			want.expectVolume(gom, volume, mount.MountPath)
			delete(files, mount.MountPath)
		} else {
			want, ok := tokens[mount.MountPath]
			gom.Expect(ok).To(BeTrue(), "unexpected or duplicate token mount %s", mount.MountPath)
			want.expectVolume(gom, volume, mount.MountPath)
			delete(tokens, mount.MountPath)
		}
	}
	gom.Expect(files).To(BeEmpty(), "missing file mounts")
	gom.Expect(tokens).To(BeEmpty(), "missing token mounts")
}

func (want filesTokenSource) expectVolume(gom Gomega, volume corev1.Volume, path string) {
	GinkgoHelper()
	var items []corev1.KeyToPath
	if want.kind == "secret" {
		gom.Expect(volume.Secret).NotTo(BeNil(), path)
		gom.Expect(volume.Secret.SecretName).To(Equal(want.name), path)
		gom.Expect(volume.Secret.Optional == nil || !*volume.Secret.Optional).To(BeTrue(), path)
		items = volume.Secret.Items
	} else {
		gom.Expect(volume.ConfigMap).NotTo(BeNil(), path)
		gom.Expect(volume.ConfigMap.Name).To(Equal(want.name), path)
		gom.Expect(volume.ConfigMap.Optional == nil || !*volume.ConfigMap.Optional).To(BeTrue(), path)
		items = volume.ConfigMap.Items
	}
	keys := make([]corev1.KeyToPath, 0, len(want.keys))
	for _, key := range want.keys {
		keys = append(keys, corev1.KeyToPath{Key: key, Path: key})
	}
	gom.Expect(items).To(ConsistOf(keys), path)
}

func (want filesTokenProjection) expectVolume(gom Gomega, volume corev1.Volume, path string) {
	GinkgoHelper()
	gom.Expect(volume.Projected).NotTo(BeNil(), path)
	gom.Expect(volume.Projected.DefaultMode).To(HaveValue(Equal(int32(0644))), path)
	gom.Expect(volume.Projected.Sources).To(HaveLen(1), path)
	projection := volume.Projected.Sources[0].ServiceAccountToken
	gom.Expect(projection).NotTo(BeNil(), path)
	gom.Expect(projection.Audience).To(Equal(want.audience), path)
	gom.Expect(projection.ExpirationSeconds).To(HaveValue(Equal(want.seconds)), path)
	gom.Expect(projection.Path).To(Equal("token"), path)
}

func filesTokenTemplateLayout(gom Gomega, pod corev1.PodSpec, namespace string, expected filesTokenExpectations) {
	GinkgoHelper()
	filesTokenLayout(gom, pod, namespace, expected)
	// The fixture has only the main config volume beyond the nine projections.
	gom.Expect(pod.Volumes).To(HaveLen(10))
	for _, container := range pod.Containers {
		if container.Name == "praxis" {
			gom.Expect(container.VolumeMounts).To(HaveLen(10))
		}
	}
}

// Admission may add mounts; each controller-defined mount must still name the
// same volume in the admitted Pod as it does in the Deployment template.
func filesTokenPodMountNames(gom Gomega, template, pod corev1.PodSpec) {
	GinkgoHelper()
	mounts := func(spec corev1.PodSpec) map[string]string {
		result := map[string]string{}
		for _, container := range spec.Containers {
			if container.Name != "praxis" {
				continue
			}
			for _, mount := range container.VolumeMounts {
				result[mount.MountPath] = mount.Name
			}
		}
		return result
	}
	actual := mounts(pod)
	for path, name := range mounts(template) {
		gom.Expect(actual).To(HaveKeyWithValue(path, name), "Pod mount %s", path)
	}
}

// Diagnostics deliberately omit object data and logs, which could contain Secret values.
func filesTokensDiagnostics(ctx context.Context, namespace string) {
	diagnosticCtx, cancel := context.WithTimeout(ctx, proxyRequestTimeout)
	defer cancel()
	proxies := &praxisv1alpha1.ProxyList{}
	if err := k8sClient.List(diagnosticCtx, proxies, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("list proxies: %v\n", err)
	} else {
		for _, proxy := range proxies.Items {
			GinkgoWriter.Printf("Proxy %s generation %d observed %d desired %s published %s\n", proxy.Name,
				proxy.Generation, proxy.Status.ObservedGeneration, proxy.Status.DesiredRevision, proxy.Status.PublishedRevision)
			for _, condition := range proxy.Status.Conditions {
				GinkgoWriter.Printf("  condition %s=%s reason=%s generation=%d\n",
					condition.Type, condition.Status, condition.Reason, condition.ObservedGeneration)
			}
		}
	}
	deployments := &appsv1.DeploymentList{}
	if err := k8sClient.List(diagnosticCtx, deployments, client.InNamespace(namespace)); err == nil {
		for _, deployment := range deployments.Items {
			GinkgoWriter.Printf("Deployment %s generation %d observed %d updated %d ready %d\n", deployment.Name,
				deployment.Generation, deployment.Status.ObservedGeneration,
				deployment.Status.UpdatedReplicas, deployment.Status.ReadyReplicas)
		}
	}
	pods := &corev1.PodList{}
	if err := k8sClient.List(diagnosticCtx, pods, client.InNamespace(namespace)); err == nil {
		for _, pod := range pods.Items {
			GinkgoWriter.Printf("Pod %s phase %s\n", pod.Name, pod.Status.Phase)
		}
	}
}
