package e2e

import (
	"context"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const filesTokenStabilityWindow = 30 * time.Second

var _ = Describe("Proxy files and service account tokens", func() {
	It("publishes file and token projections, rejects incomplete updates, and recovers after repair",
		SpecTimeout(25*time.Minute), func(ctx context.Context) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-files-tokens-"}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					filesTokensDiagnostics(ctx, ns.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, ns))
			})

			By("creating the service account and independent file sources")
			sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: ns.Name}}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			sources := filesTokenSources{namespace: ns.Name}
			settings := sources.createConfigMap(ctx, "settings", map[string]string{
				"routes": "routes-content", "limits": "limits-content", "sentinel": "settings-unused",
			})
			templates := sources.createConfigMap(ctx, "templates", map[string]string{
				"one": "template-one", "two": "template-two", "sentinel": "templates-unused",
			})
			credentials := sources.createSecret(ctx, "credentials", map[string][]byte{
				"primary": []byte("credential-primary-value"), "secondary": []byte("credential-secondary-value"),
				"sentinel": []byte("credential-unused-value"),
			})
			signing := sources.createSecret(ctx, "signing", map[string][]byte{
				"key": []byte("signing-key-value"), "sentinel": []byte("signing-unused-value"),
			})

			initial := filesTokenExpectations{
				credentialSource: "credentials", templateSource: "templates", backendAudience: "backend.example.test",
			}
			By("publishing the Proxy and waiting for a completed rollout")
			proxy := filesTokenProxy(ns.Name, sa.Name)
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			key := client.ObjectKeyFromObject(proxy)
			var published filesTokenSnapshot
			Eventually(func(gom Gomega, ctx context.Context) {
				published = filesTokenCapture(gom, ctx, key)
				expectFilesTokenPublication(gom, published.proxy)
				published.expectLayout(gom, initial, sources.secretHistory)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("checking that the source objects retain their data and ownership")
			sources.expectIntact(Default, ctx)

			By("updating the four source contents without changing their keys")
			sources.updateConfigMap(ctx, settings, map[string]string{
				"routes": "routes-content-v2", "limits": "limits-content-v2", "sentinel": "settings-unused",
			})
			sources.updateConfigMap(ctx, templates, map[string]string{
				"one": "template-one-v2", "two": "template-two-v2", "sentinel": "templates-unused",
			})
			sources.updateSecret(ctx, credentials, map[string][]byte{
				"primary": []byte("credential-primary-v2"), "secondary": []byte("credential-secondary-v2"),
				"sentinel": []byte("credential-unused-value"),
			})
			sources.updateSecret(ctx, signing, map[string][]byte{
				"key": []byte("signing-key-v2"), "sentinel": []byte("signing-unused-value"),
			})
			sources.expectIntact(Default, ctx)

			By("observing unchanged publication and workload after the content edits")
			// Unchanged output cannot prove source-watch delivery or a completed reconcile;
			// source-watch integration tests cover event delivery.
			Consistently(func(gom Gomega, ctx context.Context) {
				current := filesTokenCapture(gom, ctx, key)
				expectFilesTokenPublication(gom, current.proxy)
				gom.Expect(current.proxy.Generation).To(Equal(published.proxy.Generation))
				gom.Expect(current.proxy.Status.PublishedRevision).To(Equal(published.proxy.Status.PublishedRevision))
				current.expectUnchangedWorkload(gom, published)
				filesTokenStatusNoSecrets(gom, current.proxy, sources.secretHistory)
				filesTokenConfigNoSecrets(gom, current.config, sources.secretHistory)
				sources.expectIntact(gom, ctx)
			}).WithContext(ctx).WithTimeout(filesTokenStabilityWindow).WithPolling(proxyPollInterval).Should(Succeed())

			By("creating replacement sources and checking their identities")
			sources.createConfigMap(ctx, "templates-next", map[string]string{
				"one": "template-next-one", "two": "template-next-two", "sentinel": "template-next-unused",
			})
			sources.createSecret(ctx, "credentials-next", map[string][]byte{
				"primary": []byte("credential-next-primary"), "sentinel": []byte("credential-next-unused"),
			})
			sources.expectIntact(Default, ctx)

			By("updating both references and the backend token audience together")
			updated := filesTokenExpectations{
				credentialSource: "credentials-next", templateSource: "templates-next",
				backendAudience: "backend-v2.example.test",
			}
			expectedSpec := updateFilesTokenProxy(ctx, published.proxy, func(spec *praxisv1alpha1.ProxySpec) {
				setFilesTokenReferences(spec, updated)
				spec.ServiceAccountTokens[0].Audience = new(updated.backendAudience)
			})

			By("waiting for the updated publication and replacement Pod")
			var updatedConfigName string
			Eventually(func(gom Gomega, ctx context.Context) {
				updatedConfigName = filesTokenRollout(gom, ctx, key, filesTokenRolloutExpectation{
					before: published, spec: expectedSpec, layout: updated,
					secrets: sources.secretHistory,
				})
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("waiting for the old generated ConfigMap to be pruned and preserving all sources")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectFilesTokenConfigPruned(gom, ctx, published.config, updatedConfigName)
				sources.expectIntact(gom, ctx)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("creating the final sources with a missing Secret key")
			sources.createConfigMap(ctx, "templates-final", map[string]string{
				"one": "final-template-one", "two": "final-template-two", "sentinel": "final-template-unused",
			})
			finalCredentials := sources.createSecret(ctx, "credentials-final", map[string][]byte{
				"sentinel": []byte("final-credential-unused"),
			})
			sources.expectIntact(Default, ctx)
			repaired := finalCredentials.DeepCopy()
			repaired.Data["primary"] = []byte("final-credential-primary")
			allSecrets := append(slices.Clone(sources.secretHistory), repaired)

			By("capturing the current publication and workload before the rejected update")
			beforeRejection := filesTokenCapture(Default, ctx, key)
			expectFilesTokenPublication(Default, beforeRejection.proxy)
			Expect(beforeRejection.config.Name).To(Equal(updatedConfigName))
			ownedConfigMaps := filesTokenOwnedConfigMaps(Default, ctx, ns.Name, beforeRejection.proxy)
			Expect(ownedConfigMaps).To(Equal(map[string]types.UID{beforeRejection.config.Name: beforeRejection.config.UID}))

			By("submitting a valid ConfigMap reference with an unresolved Secret key")
			finalLayout := filesTokenExpectations{
				credentialSource: "credentials-final", templateSource: "templates-final",
				backendAudience: updated.backendAudience,
			}
			pendingSpec := updateFilesTokenProxy(ctx, beforeRejection.proxy, func(spec *praxisv1alpha1.ProxySpec) {
				setFilesTokenReferences(spec, finalLayout)
			})

			By("observing reference rejection for the new generation")
			Eventually(func(gom Gomega, ctx context.Context) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				filesTokenBlockedStatus(gom, current, beforeRejection.proxy, pendingSpec)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("holding the last publication and workload while the reference remains unresolved")
			Consistently(func(gom Gomega, ctx context.Context) {
				current := filesTokenCapture(gom, ctx, key)
				filesTokenBlockedStatus(gom, current.proxy, beforeRejection.proxy, pendingSpec)
				current.expectUnchangedWorkload(gom, beforeRejection)
				current.expectLayout(gom, updated, allSecrets)
				gom.Expect(filesTokenOwnedConfigMaps(gom, ctx, ns.Name, beforeRejection.proxy)).To(Equal(ownedConfigMaps))
				sources.expectIntact(gom, ctx)
			}).WithContext(ctx).WithTimeout(rejectedUpdateHoldDuration).WithPolling(proxyPollInterval).Should(Succeed())

			By("repairing only the missing Secret key")
			sources.updateSecret(ctx, finalCredentials, repaired.Data)

			By("waiting for recovery and a replacement Pod without another Proxy update")
			var finalConfigName string
			Eventually(func(gom Gomega, ctx context.Context) {
				finalConfigName = filesTokenRollout(gom, ctx, key, filesTokenRolloutExpectation{
					before: beforeRejection, spec: pendingSpec, layout: finalLayout, secrets: allSecrets,
				})
				sources.expectIntact(gom, ctx)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("waiting for the previous generated ConfigMap to be pruned")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectFilesTokenConfigPruned(gom, ctx, beforeRejection.config, finalConfigName)
				sources.expectIntact(gom, ctx)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		})
})

func updateFilesTokenProxy(
	ctx context.Context, before *praxisv1alpha1.Proxy, edit func(*praxisv1alpha1.ProxySpec),
) *praxisv1alpha1.ProxySpec {
	GinkgoHelper()
	expected := before.Spec.DeepCopy()
	edit(expected)
	updateProxy(ctx, client.ObjectKeyFromObject(before), edit)
	return expected
}

func setFilesTokenReferences(spec *praxisv1alpha1.ProxySpec, layout filesTokenExpectations) {
	// The first filter in chain a reads the credential key. In chain b it mounts all templates.
	spec.FilterChains[0].Filters[0].InlineFilter.Files[1].SecretRef.Name = layout.credentialSource
	spec.FilterChains[1].Filters[0].InlineFilter.Files[0].ConfigMapRef.Name = layout.templateSource
}

func filesTokenProxy(namespace, serviceAccount string) *praxisv1alpha1.Proxy {
	return &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "files", Namespace: namespace},
		Spec: praxisv1alpha1.ProxySpec{
			Image: praxisImage(), Replicas: new(int32(1)), ServiceAccountName: serviceAccount,
			ServiceAccountTokens: []praxisv1alpha1.ServiceAccountToken{
				{Name: "backend", Audience: new("backend.example.test"), ExpirationSeconds: new(int64(3600))},
				{Name: "audit", Audience: new("audit.example.test"), ExpirationSeconds: new(int64(1200))},
			},
			Listeners: []praxisv1alpha1.Listener{
				{Name: "a", Port: proxyInitialPort, FilterChains: []string{"a"}},
				{Name: "b", Port: proxyUpdatedPort, FilterChains: []string{"b"}},
			},
			FilterChains: []praxisv1alpha1.ProxyFilterChain{
				{Name: "a", Filters: []praxisv1alpha1.FilterEntry{
					filesTokenEntry(filesTokenFilter{
						name: "first", configSource: "settings", configKey: "routes",
						secretSource: "credentials", secretKey: "primary", token: "backend",
					}),
					filesTokenEntry(filesTokenFilter{
						name: "second", configSource: "settings", configKey: "limits",
						secretSource: "signing", secretKey: "key", token: "audit",
					}),
				}},
				{Name: "b", Filters: []praxisv1alpha1.FilterEntry{
					filesTokenEntry(filesTokenFilter{
						name: "first", configSource: "templates",
						secretSource: "credentials", secretKey: "secondary", token: "backend",
					}),
					filesTokenEntry(filesTokenFilter{
						name: "second", configSource: "settings", configKey: "routes",
						secretSource: "signing", secretKey: "key", token: "audit",
					}),
				}},
			},
		},
	}
}
