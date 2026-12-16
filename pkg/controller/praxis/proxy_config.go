package praxis

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"sigs.k8s.io/yaml"
)

const (
	configVolumeName   = "praxis-config"
	configMountPath    = "/etc/praxis/config"
	configFileName     = "config.yaml"
	defaultBindAddress = "0.0.0.0"
	policyFilterType   = "policy"
	policyMountPath    = "/etc/praxis/policies"
	policyVolumeName   = "policies"
	tlsMountPrefix     = "/etc/praxis/tls"
)

const (
	readinessListenerBase = "readiness"
	defaultReadinessPort  = 19902
	metricsPortBase       = "metrics"
	// samplingRatePpmDenominator converts parts per million to the 0..1
	// ratio the runtime's telemetry section expects: 1000000 is 100%.
	samplingRatePpmDenominator = 1_000_000
	// readinessFilterType is the single filter of the readiness
	// listener's health-only chain. The Praxis configuration reference
	// documents static_response for exactly this use — "useful for
	// health checks" — answering with a fixed response without
	// contacting any upstream, so the chain cannot route application
	// traffic.
	readinessFilterType = "static_response"
	// readinessResponseStatus is the fixed status the health-only chain
	// answers with.
	readinessResponseStatus = 200
	// dualStackWildcard is the IPv6 wildcard "::". Linux dual-stack sockets
	// accept IPv4 through IPv4-mapped addresses, so it answers the kubelet's
	// probe dial on either family — used for IPv6-primary and unknown-family
	// pod networks. Binding it needs IPv6 in the pod netns (an IPv6-disabled
	// netns or net.ipv6.bindv6only cannot serve it), so IPv4-primary networks
	// bind the IPv4 wildcard instead (readinessWildcard).
	dualStackWildcard = "::"
)

// clusterPrimaryIPFamily returns the pod network's primary IP family — the
// family of the pod IP the kubelet dials for probes — inferred from the
// default/kubernetes Service, allocated in the cluster's primary family. Empty
// means unknown (Service absent or no families). A non-absence error is
// returned so a transient read fails the reconcile rather than silently
// flipping the rendered config.
func clusterPrimaryIPFamily(ctx context.Context, reader client.Reader) (corev1.IPFamily, error) {
	kubernetes := &corev1.Service{}
	err := reader.Get(ctx, types.NamespacedName{Namespace: "default", Name: "kubernetes"}, kubernetes)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get default/kubernetes service: %w", err)
	}
	if len(kubernetes.Spec.IPFamilies) == 0 {
		return "", nil
	}
	return kubernetes.Spec.IPFamilies[0], nil
}

// podIPBind reports whether a listener bound to bindAddress accepts
// connections on the pod IP the kubelet dials, whose family is the pod
// network's primary family. The wildcard of that family answers, and
// so does the IPv6 wildcard on an IPv4-primary network, through the
// IPv4-mapped addresses Linux dual-stack sockets accept. When the
// family is unknown only the IPv6 wildcard qualifies: it answers dials
// of either family, while the IPv4 wildcard would never answer a dial
// to an IPv6 pod IP. A nil bind renders as the IPv4 wildcard.
func podIPBind(bindAddress *string, primary corev1.IPFamily) bool {
	if bindAddress == nil {
		return primary == corev1.IPv4Protocol
	}
	ip := net.ParseIP(*bindAddress)
	if ip == nil || !ip.IsUnspecified() {
		return false
	}
	if ip.To4() != nil {
		return primary == corev1.IPv4Protocol
	}
	return true
}

// podIPListener returns the first spec listener the readiness probe can
// reach through the pod IP, or nil when none can: only wildcard binds
// answer the kubelet's dial on the pod network's primary family (see
// podIPBind).
func podIPListener(spec *praxisv1alpha1.ProxySpec, primary corev1.IPFamily) *praxisv1alpha1.Listener {
	for i := range spec.Listeners {
		if podIPBind(spec.Listeners[i].BindAddress, primary) {
			return &spec.Listeners[i]
		}
	}
	return nil
}

// readinessListenerName returns the name of the controller-rendered
// readiness listener, avoiding the spec listener names so the rendered
// config keeps unique listener names.
func readinessListenerName(spec *praxisv1alpha1.ProxySpec) string {
	taken := make(map[string]bool, len(spec.Listeners))
	for _, listener := range spec.Listeners {
		taken[listener.Name] = true
	}
	return uniqueName(readinessListenerBase, taken)
}

// readinessChainName returns the name of the readiness listener's
// health-only filter chain, avoiding the spec chain names so the chain
// reference resolves to the controller-rendered chain alone.
func readinessChainName(spec *praxisv1alpha1.ProxySpec) string {
	taken := make(map[string]bool, len(spec.FilterChains))
	for _, chain := range spec.FilterChains {
		taken[chain.Name] = true
	}
	return uniqueName(readinessListenerBase, taken)
}

// uniqueName returns base, or base-<n> for the smallest suffix not
// already taken.
func uniqueName(base string, taken map[string]bool) string {
	name := base
	for suffix := 0; taken[name]; suffix++ {
		name = fmt.Sprintf("%s-%d", base, suffix)
	}
	return name
}

// metricsPortName is the container-port name declared for the admin metrics
// listener when its bind is reachable through the pod IP. It stays distinct
// from every listener name so the pod spec's port names never collide.
func metricsPortName(spec *praxisv1alpha1.ProxySpec) string {
	taken := make(map[string]bool, len(spec.Listeners))
	for _, listener := range spec.Listeners {
		taken[listener.Name] = true
	}
	return uniqueName(metricsPortBase, taken)
}

// readinessPort returns the port of the controller-rendered readiness
// listener: the default readiness port, or the next free port when a spec
// listener or an admin interface already binds it. Both admin addresses
// count: the metrics listener binds at startup like the management API, so
// an unreserved collision would render two listeners onto one port and
// crash-loop the pod. Validation rejects unparseable addresses before the
// render, so a parse failure here is skipped defensively rather than
// blocking the reservation.
func readinessPort(spec *praxisv1alpha1.ProxySpec) int32 {
	used := make(map[int32]bool, len(spec.Listeners))
	for _, listener := range spec.Listeners {
		used[listener.Port] = true
	}
	if spec.Admin != nil {
		for _, addr := range []string{spec.Admin.Address, spec.Admin.MetricsAddress} {
			if addr == "" {
				continue
			}
			if parsed, err := parseAdminAddress(addr); err == nil {
				used[parsed.Port] = true
			}
		}
	}
	port := int32(defaultReadinessPort)
	for used[port] {
		port++
	}
	return port
}

// renderListenerTLS returns the native TLS config for a listener's certificate,
// mounted by the controller's Deployment under the listener's TLS directory. The
// pinned Praxis release (config/samples/proxy/proxy.yaml) loads certificates as
// a list and rejects a flat cert_path/key_path pair on the tls block at startup
// ("unknown field `cert_path`"), so the mounted pair renders as the single entry
// of the certificates list. Verified against that release with a live
// CA-verified TLS request.
func renderListenerTLS(listener *praxisv1alpha1.Listener) *nativeTLS {
	if listener.TLS == nil {
		return nil
	}
	return &nativeTLS{
		Certificates: []nativeTLSCertificate{{
			CertPath: fmt.Sprintf("%s/%s/tls.crt", tlsMountPrefix, listener.Name),
			KeyPath:  fmt.Sprintf("%s/%s/tls.key", tlsMountPrefix, listener.Name),
		}},
	}
}

// readinessFilterChain returns the health-only filter chain the readiness
// listener executes. The Praxis validator rejects chainless HTTP listeners
// (filter_chains may be omitted only on protocol: tcp listeners), so the
// readiness listener carries this chain. Its single static_response filter —
// the form the Praxis reference documents for health checks — answers a fixed
// response without contacting any upstream, so no application traffic routes
// through it. Verified against the pinned release (config/samples/proxy/proxy.yaml).
func readinessFilterChain(spec *praxisv1alpha1.ProxySpec) nativeChain {
	return nativeChain{
		Name: readinessChainName(spec),
		Filters: []map[string]any{{
			"filter": readinessFilterType,
			"status": readinessResponseStatus,
		}},
	}
}

// readinessWildcard is the address the controller-rendered readiness
// listener binds: the wildcard of the pod network's primary family,
// which the kubelet's dial to the pod IP always reaches. The IPv6
// wildcard also answers IPv4 dials through IPv4-mapped addresses, so it
// is kept when the family is unknown — but binding it needs IPv6
// available in the pod netns, which an IPv4-primary network cannot
// promise, so that network binds the IPv4 wildcard instead.
func readinessWildcard(primary corev1.IPFamily) string {
	if primary == corev1.IPv4Protocol {
		return defaultBindAddress
	}
	return dualStackWildcard
}

// renderReadinessListener returns the wildcard-bound listener the controller
// appends when no spec listener is reachable through the pod IP. It executes
// only the health-only static_response chain and mirrors the first listener's
// (already-mounted) TLS material, so a TLS-enabled proxy keeps no plaintext
// port — a TCP probe still succeeds against a TLS listener, which accepts the
// connection before any handshake.
func renderReadinessListener(spec *praxisv1alpha1.ProxySpec, primary corev1.IPFamily) nativeListener {
	var listenerTLS *nativeTLS
	if len(spec.Listeners) > 0 {
		listenerTLS = renderListenerTLS(&spec.Listeners[0])
	}
	return nativeListener{
		Name:         readinessListenerName(spec),
		Address:      net.JoinHostPort(readinessWildcard(primary), strconv.FormatInt(int64(readinessPort(spec)), 10)),
		FilterChains: []string{readinessChainName(spec)},
		TLS:          listenerTLS,
	}
}

type nativeConfig struct {
	Admin           *nativeAdmin     `json:"admin,omitempty"`
	Runtime         *nativeRuntime   `json:"runtime,omitempty"`
	Metrics         *nativeMetrics   `json:"metrics,omitempty"`
	Telemetry       *nativeTelemetry `json:"telemetry,omitempty"`
	InsecureOptions *nativeInsecure  `json:"insecure_options,omitempty"`
	Clusters        []map[string]any `json:"clusters,omitempty"`
	Listeners       []nativeListener `json:"listeners"`
	FilterChains    []nativeChain    `json:"filter_chains,omitempty"`
}

type nativeAdmin struct {
	Address        string `json:"address,omitempty"`
	MetricsAddress string `json:"metrics_address,omitempty"`
}

// nativeRuntime mirrors the process-wide runtime section. Only the logging
// block and per-module log levels are exposed; writing logs to a file is
// deliberately not supported in a container, where the platform captures
// and rotates stdout/stderr.
type nativeRuntime struct {
	Logging      *nativeLogging    `json:"logging,omitempty"`
	LogOverrides map[string]string `json:"log_overrides,omitempty"`
}

// nativeLogging is the log destination and write mechanics the tracing
// subscriber reads once per process; module levels live in log_overrides.
type nativeLogging struct {
	Output      *string `json:"output,omitempty"`
	NonBlocking *bool   `json:"non_blocking,omitempty"`
}

// nativeMetrics mirrors the Prometheus metric collection toggles. Only the
// per-filter timing summary is exposed; the label-dimension settings are
// startup-only in the runtime and stay out of the API.
type nativeMetrics struct {
	FilterDuration *bool `json:"filter_duration,omitempty"`
}

// nativeTelemetry mirrors the OTLP export section. It only takes effect in
// a runtime built with the otel feature; exporter credentials travel
// through secretEnv, never through the rendered config. The runtime holds
// its tracing provider for the process lifetime: a config reload ignores
// telemetry changes, so the controller's rollout is the only signal an edit
// took effect.
type nativeTelemetry struct {
	ServiceName  string   `json:"service_name,omitempty"`
	OTLPEndpoint string   `json:"otlp_endpoint,omitempty"`
	SamplingRate *float64 `json:"sampling_rate,omitempty"`
}

type nativeInsecure struct {
	AllowPrivateEndpoints *bool `json:"allow_private_endpoints,omitempty"`
	AllowPrivateUpstreams *bool `json:"allow_private_upstreams,omitempty"`
	AllowUnboundedBody    *bool `json:"allow_unbounded_body,omitempty"`
	AllowPublicAdmin      *bool `json:"allow_public_admin,omitempty"`
}

type nativeListener struct {
	Name         string     `json:"name"`
	Address      string     `json:"address"`
	TLS          *nativeTLS `json:"tls,omitempty"`
	FilterChains []string   `json:"filter_chains,omitempty"`
}

type nativeTLS struct {
	Certificates []nativeTLSCertificate `json:"certificates"`
}

// nativeTLSCertificate is one entry of a listener's certificates list:
// the certificate chain and private key the runtime loads, mounted by
// the controller's Deployment from the referenced Secret.
type nativeTLSCertificate struct {
	CertPath string `json:"cert_path"`
	KeyPath  string `json:"key_path"`
}

type nativeChain struct {
	Name       string           `json:"name"`
	Conditions []map[string]any `json:"conditions,omitempty"`
	Filters    []map[string]any `json:"filters"`
}

// renderedConfig is the result of rendering a Proxy spec into the
// Praxis-native configuration.
type renderedConfig struct {
	// Config is the rendered Praxis configuration YAML.
	Config string

	// PolicyDocuments holds the document of every Policy the rendered
	// configuration references, keyed by the file path the rendered policy
	// filter reads it from. The controller publishes these next to the proxy
	// and mounts them into the Praxis container.
	PolicyDocuments map[string]string

	// RenderedPolicies records, per Policy identity, the generation whose
	// document the rendered configuration contains and the UID it was read
	// from. ProgrammedBy bookkeeping reports these generations (not the
	// policy's current generation), so status never claims a generation the
	// published config did not render, and detects a policy replaced between
	// render and bookkeeping by its UID.
	RenderedPolicies map[types.NamespacedName]renderedPolicy

	// Projections holds the file projections planned from every inline
	// filter's and same-namespace Policy's declared files, one per distinct
	// source per chain. The controller publishes and mounts them.
	Projections []sourceProjection

	// TokenProjections are Proxy-scoped and shared by all chains.
	TokenProjections []serviceAccountTokenPlan

	MissingTokenProjections missingTokenProjections

	// Missing aliases are resolved once per immutable Policy snapshot, including
	// healthy Policies, rather than rescanned for every consuming filter.
	policyMissingTokens map[types.NamespacedName]missingTokenProjections

	// UnresolvedRefs holds references the render itself determined cannot
	// resolve (as opposed to a missing object, which resolveReferences reports).
	// The only case today is a cross-namespace Policy declaring Secret or ConfigMap files:
	// resolving them would require copying the sources into the proxy namespace,
	// which the controller does not yet do, so reconcile folds this into
	// ResolvedRefs=false rather than mounting a file that does not exist.
	UnresolvedRefs []string

	// policySnapshots retains one immutable source object per Policy identity
	// for this render. Every consuming chain uses the same generation and UID;
	// a later render reads a fresh snapshot.
	policySnapshots map[types.NamespacedName]*praxisv1alpha1.Policy

	// policyDocs caches each Policy document, keyed by identity AND
	// consuming chain, so a Policy used by several filter entries in one chain is
	// rewritten and projected once. The chain is part of the key
	// because a file-referencing Policy's document and projections are
	// chain-specific (its URIs resolve under the chain's own root), so a shared
	// Policy renders once per chain rather than reusing the first chain's paths.
	// Internal render bookkeeping, not consumed downstream.
	policyDocs map[policyRenderKey]policyRender

	// chainPolicyFiles accumulates the file references each same-namespace
	// Policy contributes to a chain, keyed by chain, so one planProjections call
	// merges a chain's policy and inline file requirements. Merging is what makes
	// dedup and the Secret/ConfigMap collision check span the whole chain,
	// instead of projecting a shared source twice into duplicate volumes.
	// Internal render bookkeeping.
	chainPolicyFiles map[string][]praxisv1alpha1.FileReference
}

// policyRenderKey identifies a cached policyRender by the Policy's identity and
// the chain consuming it. File-referencing Policies render per chain, so the
// chain is part of the identity; file-less Policies render identically for every
// chain and simply reuse the same document under their flat path.
type policyRenderKey struct {
	nn    types.NamespacedName
	chain string
}

// policyRender is one Policy as a render resolved it: the document the
// controller publishes (file URIs rewritten when the Policy declares files),
// the path the policy filter reads it from (flat per-proxy for a file-less
// Policy, per-chain for a file-referencing one), and the source object for its
// filter options and ProgrammedBy bookkeeping.
type policyRender struct {
	policy   *praxisv1alpha1.Policy
	path     string
	document string
}

// renderedPolicy is the state of one Policy as a render consumed it.
type renderedPolicy struct {
	// Generation is the policy generation whose document the render
	// embedded in the configuration.
	Generation int64

	// UID identifies the object the document was read from; a
	// different UID at bookkeeping time means the policy was replaced.
	UID types.UID
}

func renderProxyConfig(ctx context.Context, reader client.Reader, spec *praxisv1alpha1.ProxySpec, namespace string, primary corev1.IPFamily) (*renderedConfig, error) {
	tokens, err := planServiceAccountTokens(spec.ServiceAccountTokens)
	if err != nil {
		return nil, fmt.Errorf("plan service account tokens: %w", err)
	}
	cfg := nativeConfig{}
	rendered := &renderedConfig{
		TokenProjections: tokens,
		PolicyDocuments:  map[string]string{},
		RenderedPolicies: map[types.NamespacedName]renderedPolicy{},
		policySnapshots:  map[types.NamespacedName]*praxisv1alpha1.Policy{},
		policyDocs:       map[policyRenderKey]policyRender{},
		chainPolicyFiles: map[string][]praxisv1alpha1.FileReference{},
	}

	if spec.Admin != nil {
		// Both fields are optional (the Admin CEL rule requires at least
		// one); omitempty keeps a metrics-only admin from rendering an
		// empty address key, which the runtime rejects at startup.
		cfg.Admin = &nativeAdmin{
			Address:        spec.Admin.Address,
			MetricsAddress: spec.Admin.MetricsAddress,
		}
	}

	if spec.Runtime != nil {
		runtime := &nativeRuntime{}
		if spec.Runtime.Logging != nil {
			runtime.Logging = &nativeLogging{
				Output:      spec.Runtime.Logging.Output,
				NonBlocking: spec.Runtime.Logging.NonBlocking,
			}
		}
		for _, override := range spec.Runtime.LogOverrides {
			if runtime.LogOverrides == nil {
				runtime.LogOverrides = make(map[string]string, len(spec.Runtime.LogOverrides))
			}
			// Duplicate modules cannot reach the render: the schema's
			// listType=map rejects them at admission.
			runtime.LogOverrides[override.Module] = override.Level
		}
		// An empty runtime section renders nothing: every omitted field
		// means the native default. The map's keys are marshalled in
		// sorted order, so a pure reorder of the spec list renders
		// identical YAML and keeps the revision stable.
		if runtime.Logging != nil || len(runtime.LogOverrides) > 0 {
			cfg.Runtime = runtime
		}
	}

	if spec.Metrics != nil && spec.Metrics.FilterDuration != nil {
		// The runtime re-applies metric collection settings on config
		// reload, so an explicit false is honored and the setting never
		// reaches the startup revision.
		cfg.Metrics = &nativeMetrics{FilterDuration: spec.Metrics.FilterDuration}
	}

	if spec.Telemetry != nil {
		telemetry := &nativeTelemetry{
			ServiceName:  spec.Telemetry.ServiceName,
			OTLPEndpoint: spec.Telemetry.OTLPEndpoint,
		}
		// The API expresses the sampling rate in parts per million so the
		// schema stays an integer; the runtime receives a 0..1 ratio.
		if spec.Telemetry.SamplingRatePpm != nil {
			rate := float64(*spec.Telemetry.SamplingRatePpm) / samplingRatePpmDenominator
			telemetry.SamplingRate = &rate
		}
		// An empty telemetry section renders nothing: every omitted field
		// means the native default, and explicit zero values (a sampling
		// rate of 0 still honors sampled inbound parents) render as 0.
		if telemetry.ServiceName != "" || telemetry.OTLPEndpoint != "" || telemetry.SamplingRate != nil {
			cfg.Telemetry = telemetry
		}
	}

	if spec.InsecureOptions != nil {
		cfg.InsecureOptions = &nativeInsecure{
			AllowPrivateEndpoints: spec.InsecureOptions.AllowPrivateEndpoints,
			AllowPrivateUpstreams: spec.InsecureOptions.AllowPrivateUpstreams,
			AllowUnboundedBody:    spec.InsecureOptions.AllowUnboundedBody,
			AllowPublicAdmin:      spec.InsecureOptions.AllowPublicAdmin,
		}
	}

	if len(spec.Clusters) > 0 {
		cfg.Clusters = make([]map[string]any, 0, len(spec.Clusters))
		for i := range spec.Clusters {
			c, err := renderCluster(&spec.Clusters[i])
			if err != nil {
				return nil, fmt.Errorf("cluster %q: %w", spec.Clusters[i].Name, err)
			}
			cfg.Clusters = append(cfg.Clusters, c)
		}
	}

	cfg.Listeners = make([]nativeListener, 0, len(spec.Listeners))
	for _, listener := range spec.Listeners {
		bindAddr := defaultBindAddress
		if listener.BindAddress != nil {
			bindAddr = *listener.BindAddress
		}
		native := nativeListener{
			Name:         listener.Name,
			Address:      net.JoinHostPort(bindAddr, strconv.FormatInt(int64(listener.Port), 10)),
			FilterChains: listener.FilterChains,
			TLS:          renderListenerTLS(&listener),
		}
		cfg.Listeners = append(cfg.Listeners, native)
	}

	// No spec listener accepts connections on the pod IP — every
	// listener binds a specific address or a wildcard of a family the
	// pod IP does not have — so the readiness probe needs the dedicated
	// wildcard listener to target. It executes only the health-only
	// static_response chain, so it accepts connections purely for the
	// probe and cannot route application traffic.
	renderReadiness := podIPListener(spec, primary) == nil
	if renderReadiness {
		cfg.Listeners = append(cfg.Listeners, renderReadinessListener(spec, primary))
	}

	if len(spec.FilterChains) > 0 {
		cfg.FilterChains = make([]nativeChain, 0, len(spec.FilterChains))
		for _, chain := range spec.FilterChains {
			nc := nativeChain{
				Name:       chain.Name,
				Conditions: renderRequestConditions(chain.Conditions),
			}
			nc.Filters = make([]map[string]any, 0, len(chain.Filters))
			for _, entry := range chain.Filters {
				f, err := renderFilterEntry(ctx, reader, &entry, namespace, chain.Name, rendered)
				if err != nil {
					return nil, fmt.Errorf("chain %q filter %q: %w", chain.Name, entry.Name, err)
				}
				nc.Filters = append(nc.Filters, f)
			}
			// Plan file projections once per chain, after its filters rendered:
			// the chain's inline files and the same-namespace Policy files its
			// filters accumulated are planned together, so dedup and the
			// Secret/ConfigMap collision check span the whole chain.
			if err := planChainProjections(&chain, namespace, rendered); err != nil {
				return nil, fmt.Errorf("chain %q: %w", chain.Name, err)
			}
			cfg.FilterChains = append(cfg.FilterChains, nc)
		}
	}

	// The readiness listener's chain is rendered next to the spec chains
	// so its named reference resolves.
	if renderReadiness {
		cfg.FilterChains = append(cfg.FilterChains, readinessFilterChain(spec))
	}

	out, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	rendered.Config = string(out)
	return rendered, nil
}

const nativeNameKey = "name"

// reservedClusterConfigKeys are the native cluster keys rendered from
// typed ProxyCluster fields, so cluster config may not set them.
var reservedClusterConfigKeys = []string{
	"connection_timeout_ms",
	"endpoints",
	"http",
	"idle_timeout_ms",
	"max_connections",
	nativeNameKey,
	"read_timeout_ms",
	"tls",
	"total_connection_timeout_ms",
	"trusted_private_endpoints",
	"write_timeout_ms",
}

type nativeEndpoint struct {
	Address  string            `json:"address"`
	Weight   *int32            `json:"weight,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	Priority *int32            `json:"priority,omitempty"`
	Zone     *string           `json:"zone,omitempty"`
}

type nativeClusterHTTP struct {
	Authority           any      `json:"authority,omitempty"`
	ApplicationProtocol *string  `json:"application_protocol,omitempty"`
	ApplicationProvider *string  `json:"application_provider,omitempty"`
	InputModalities     []string `json:"input_modalities,omitempty"`
	Version             *string  `json:"version,omitempty"`
	BasePath            *string  `json:"base_path,omitempty"`
}

type nativeClusterTLS struct {
	SNI    *string `json:"sni,omitempty"`
	Verify *bool   `json:"verify,omitempty"`
}

// renderCluster renders a spec cluster as a native top-level cluster: the
// typed fields plus the remaining config keys. No files are projected for
// clusters, so praxis://files URIs in their config are rejected rather than
// published unresolved.
func renderCluster(cluster *praxisv1alpha1.ProxyCluster) (map[string]any, error) {
	var native map[string]any
	if cluster.Config != nil && cluster.Config.Raw != nil {
		if err := json.Unmarshal(cluster.Config.Raw, &native); err != nil {
			return nil, fmt.Errorf("unmarshal config: %w", err)
		}
	}
	if native == nil {
		native = map[string]any{}
	}
	var reserved []string
	for _, key := range reservedClusterConfigKeys {
		if _, ok := native[key]; ok {
			reserved = append(reserved, strconv.Quote(key))
		}
	}
	if len(reserved) > 0 {
		return nil, fmt.Errorf("config sets reserved keys %s, which the controller renders from the cluster's fields",
			strings.Join(reserved, ", "))
	}
	if err := rewriteFileURIs(native, func(string, bool) (string, error) {
		return "", fmt.Errorf("file references are not supported in cluster config")
	}); err != nil {
		return nil, err
	}

	native[nativeNameKey] = cluster.Name
	endpoints := make([]any, 0, len(cluster.Endpoints))
	for _, ep := range cluster.Endpoints {
		// The plain host:port form is equivalent when only the address is set.
		if ep.Weight == nil && len(ep.Metadata) == 0 && ep.Priority == nil && ep.Zone == nil {
			endpoints = append(endpoints, ep.Address)
			continue
		}
		endpoints = append(endpoints, nativeEndpoint{
			Address:  ep.Address,
			Weight:   ep.Weight,
			Metadata: ep.Metadata,
			Priority: ep.Priority,
			Zone:     ep.Zone,
		})
	}
	native["endpoints"] = endpoints
	if cluster.HTTP != nil {
		native["http"] = renderClusterHTTP(cluster.HTTP)
	}
	if cluster.TLS != nil {
		native["tls"] = nativeClusterTLS{SNI: cluster.TLS.SNI, Verify: cluster.TLS.Verify}
	}
	for key, value := range map[string]*int32{
		"connection_timeout_ms":       cluster.ConnectionTimeoutMs,
		"total_connection_timeout_ms": cluster.TotalConnectionTimeoutMs,
		"idle_timeout_ms":             cluster.IdleTimeoutMs,
		"read_timeout_ms":             cluster.ReadTimeoutMs,
		"write_timeout_ms":            cluster.WriteTimeoutMs,
		"max_connections":             cluster.MaxConnections,
	} {
		if value != nil {
			native[key] = *value
		}
	}
	if len(cluster.TrustedPrivateEndpoints) > 0 {
		native["trusted_private_endpoints"] = cluster.TrustedPrivateEndpoints
	}
	return native, nil
}

func renderClusterHTTP(spec *praxisv1alpha1.ClusterHTTP) nativeClusterHTTP {
	out := nativeClusterHTTP{
		ApplicationProtocol: spec.ApplicationProtocol,
		ApplicationProvider: spec.ApplicationProvider,
		BasePath:            spec.BasePath,
	}
	if a := spec.Authority; a != nil {
		if a.Value != nil {
			out.Authority = *a.Value
		} else if a.From != nil {
			out.Authority = map[string]string{"from": string(*a.From)}
		}
	}
	for _, m := range spec.InputModalities {
		out.InputModalities = append(out.InputModalities, string(m))
	}
	if spec.Version != nil {
		v := string(*spec.Version)
		out.Version = &v
	}
	return out
}

// reservedFilterConfigKeys are the rendered filter entry keys the
// controller owns: the entry's identity and wiring, set from the typed
// API fields (name, filter, failure_mode, conditions,
// response_conditions) or the policy reference (config_path). The
// inline Config is copied over the rendered entry, so a key set there
// would override or impersonate the controller-rendered field; inline
// configs setting one are rejected, while ordinary filter
// configuration keys keep flattening.
var reservedFilterConfigKeys = []string{
	"conditions",
	"config_path",
	"failure_mode",
	"filter",
	"name",
	"response_conditions",
}

// rejectReservedFilterConfigKeys returns an error naming every
// controller-owned key the inline filter configuration sets.
func rejectReservedFilterConfigKeys(entry *praxisv1alpha1.FilterEntry, config map[string]any) error {
	var reserved []string
	for _, key := range reservedFilterConfigKeys {
		if _, ok := config[key]; ok {
			reserved = append(reserved, strconv.Quote(key))
		}
	}
	if len(reserved) == 0 {
		return nil
	}
	return fmt.Errorf("filter %q: inline config sets reserved keys %s, which the controller renders from the filter entry's fields",
		entry.Name, strings.Join(reserved, ", "))
}

// planChainProjections plans the file projections for one chain from the
// declared files of every inline filter in it, appending the result to
// rendered.Projections. Planning across the whole chain (rather than per
// filter) is what makes the Secret/ConfigMap collision check and key-union
// hold per distinct source per chain, matching renderedConfig.Projections'
// contract. Files declared but never referenced by a URI are still projected.
func planChainProjections(chain *praxisv1alpha1.ProxyFilterChain, namespace string, rendered *renderedConfig) error {
	var files []praxisv1alpha1.FileReference
	for i := range chain.Filters {
		if inline := chain.Filters[i].InlineFilter; inline != nil {
			files = append(files, inline.Files...)
		}
	}
	// Same-namespace Policy files renderFilterEntry accumulated for this chain
	// join the inline files so one planProjections call merges every source
	// requirement the chain mounts.
	files = append(files, rendered.chainPolicyFiles[chain.Name]...)
	if len(files) == 0 {
		return nil
	}
	projections, err := planProjections(chain.Name, namespace, files)
	if err != nil {
		return err
	}
	delete(rendered.chainPolicyFiles, chain.Name)
	rendered.Projections = append(rendered.Projections, projections...)
	return nil
}

func renderFilterEntry(ctx context.Context, reader client.Reader, entry *praxisv1alpha1.FilterEntry, namespace, chain string, rendered *renderedConfig) (map[string]any, error) {
	filter := map[string]any{"name": entry.Name}

	switch {
	case entry.InlineFilter != nil:
		recordMissingTokenUses(rendered, entry.InlineFilter.Files, chain, entry.Name, types.NamespacedName{})
		filter["filter"] = entry.InlineFilter.Type
		// File projections are planned once per chain (planChainProjections),
		// so here we only rewrite this filter's praxis://files URIs against its
		// own declared files.
		if entry.InlineFilter.Config != nil && entry.InlineFilter.Config.Raw != nil {
			var configMap map[string]any
			if err := json.Unmarshal(entry.InlineFilter.Config.Raw, &configMap); err != nil {
				return nil, fmt.Errorf("unmarshal inline config: %w", err)
			}
			if err := rejectReservedFilterConfigKeys(entry, configMap); err != nil {
				return nil, err
			}
			if configMap != nil {
				resolve := inlineFileResolver(chain, namespace, entry.InlineFilter.Files)
				if err := rewriteFileURIs(configMap, resolve); err != nil {
					return nil, fmt.Errorf("filter %q: %w", entry.Name, err)
				}
			}
			maps.Copy(filter, configMap)
		}
	case isPolicyRef(entry.Ref):
		pr, err := renderPolicy(ctx, reader, entry.Ref, namespace, chain, rendered)
		if err != nil {
			return nil, err
		}
		recordMissingTokenUses(rendered, pr.policy.Spec.Files, chain, entry.Name, types.NamespacedName{Namespace: pr.policy.Namespace, Name: pr.policy.Name})
		filter["filter"] = policyFilterType
		filter["config_path"] = pr.path
		applyPolicyFilterConfig(filter, pr.policy.Spec.Filter)
		rendered.PolicyDocuments[pr.path] = pr.document
		rendered.RenderedPolicies[types.NamespacedName{
			Namespace: refNamespace(entry.Ref, namespace),
			Name:      entry.Ref.Name,
		}] = renderedPolicy{Generation: pr.policy.Generation, UID: pr.policy.UID}
	default:
		return nil, fmt.Errorf("unsupported filter: neither inline nor policy reference")
	}

	if entry.FailureMode != nil {
		filter["failure_mode"] = string(*entry.FailureMode)
	}
	if conds := renderRequestConditions(entry.Conditions); len(conds) > 0 {
		filter["conditions"] = conds
	}
	if conds := renderResponseConditions(entry.ResponseConditions); len(conds) > 0 {
		filter["response_conditions"] = conds
	}
	return filter, nil
}

func recordMissingTokenUses(rendered *renderedConfig, files []praxisv1alpha1.FileReference, chain, filter string, policy types.NamespacedName) {
	missing, cached := rendered.policyMissingTokens[policy]
	if policy.Name == "" || !cached {
		missing = findMissingTokenProjections(files, rendered.TokenProjections)
		if policy.Name != "" {
			if rendered.policyMissingTokens == nil {
				rendered.policyMissingTokens = make(map[types.NamespacedName]missingTokenProjections)
			}
			rendered.policyMissingTokens[policy] = missing
		}
	}
	rendered.MissingTokenProjections.Total += missing.Total
	for _, alias := range missing.Samples {
		rendered.MissingTokenProjections.addSample(missingTokenProjectionUse{
			Chain: chain, Filter: filter, Alias: alias.Alias, Projection: alias.Projection, Policy: policy,
		})
	}
}

func hasSourceFiles(files []praxisv1alpha1.FileReference) bool {
	return slices.ContainsFunc(files, func(ref praxisv1alpha1.FileReference) bool {
		return ref.SecretRef != nil || ref.ConfigMapRef != nil
	})
}

// inlineFileResolver returns the resolve function rewriteFileURIs calls for
// every praxis:// URI found in an inline filter's config: the chain-root form
// resolves to the chain's files directory, and a named form resolves through
// the matching declared file reference to its source's path.
func inlineFileResolver(chain, namespace string, files []praxisv1alpha1.FileReference) func(name string, isRoot bool) (string, error) {
	byName := make(map[string]praxisv1alpha1.FileReference, len(files))
	hasSource := hasSourceFiles(files)
	for _, ref := range files {
		byName[ref.Name] = ref
	}
	return func(name string, isRoot bool) (string, error) {
		if isRoot {
			// The chain-root form is only meaningful as the ancestor of the
			// per-source mounts. With no declared files nothing is mounted
			// beneath it, so resolving it to a path would publish a config
			// pointing at an unmounted directory that reference resolution
			// has no projection to gate on. Fail instead, surfacing a render
			// error in status rather than a pod that cannot start.
			if !hasSource {
				return "", fmt.Errorf("config references the chain files root %q but this filter or policy declares no files", "praxis://files")
			}
			return chainFilesRoot(chain), nil
		}
		ref, ok := byName[name]
		if !ok {
			return "", fmt.Errorf("config references undeclared file %q", name)
		}
		var source string
		var key *string
		switch {
		case ref.SecretRef != nil:
			source, key = ref.SecretRef.Name, ref.SecretRef.Key
		case ref.ConfigMapRef != nil:
			source, key = ref.ConfigMapRef.Name, ref.ConfigMapRef.Key
		case ref.ServiceAccountTokenRef != nil:
			return serviceAccountTokenPath(ref.ServiceAccountTokenRef.Name)
		default:
			return "", fmt.Errorf("file reference %q sets neither secretRef nor configMapRef", name)
		}
		return filePath(chain, namespace, source, key)
	}
}

// rewriteFileURIs walks config in place, replacing every string value that
// addresses the praxis file-reference scheme (see parseFileURI) with the path
// resolve returns for it. Strings that are not praxis file references are
// left untouched, as are non-string scalar values. resolve is called with the
// referenced name ("" for the chain-root form) and whether it is the
// chain-root form.
func rewriteFileURIs(config map[string]any, resolve func(name string, isRoot bool) (string, error)) error {
	for key, value := range config {
		rewritten, err := rewriteFileURIValue(value, resolve)
		if err != nil {
			return fmt.Errorf("key %q: %w", key, err)
		}
		config[key] = rewritten
	}
	return nil
}

// rewriteFileURIValue applies the rewriteFileURIs transform to a single
// decoded JSON value: recursing into maps and slices, resolving a praxis file
// URI string, and leaving every other value unchanged.
func rewriteFileURIValue(value any, resolve func(name string, isRoot bool) (string, error)) (any, error) {
	switch decoded := value.(type) {
	case map[string]any:
		if err := rewriteFileURIs(decoded, resolve); err != nil {
			return nil, err
		}
		return decoded, nil
	case []any:
		for i, elem := range decoded {
			rewritten, err := rewriteFileURIValue(elem, resolve)
			if err != nil {
				return nil, fmt.Errorf("index %d: %w", i, err)
			}
			decoded[i] = rewritten
		}
		return decoded, nil
	case string:
		name, isRoot, handled, err := parseFileURI(decoded)
		if err != nil {
			return nil, fmt.Errorf("invalid file reference: %w", err)
		}
		if !handled {
			return decoded, nil
		}
		resolved, err := resolve(name, isRoot)
		if err != nil {
			return nil, err
		}
		return resolved, nil
	default:
		return value, nil
	}
}

// renderPolicy resolves, rewrites, and projects the Policy a filter entry
// references. Source snapshots are shared per Policy for this render; rendered
// documents are cached per (Policy, chain) so repeated entries within a chain
// are handled once. The returned policyRender carries the document to publish,
// the path the filter reads it from, and the immutable source Policy.
//
// Document handling depends on the Policy's declared files:
//
//   - No files: the document must not reference the praxis file scheme (such a
//     URI cannot resolve to a mounted path), so it is validated and published
//     verbatim under the flat per-proxy path. The check holds even for empty
//     spec.files, so dropping declarations while leaving a URI is a render error.
//   - Same-namespace files or cross-namespace token-only files: the
//     document is rewritten and keyed/pathed per chain. A Policy shared by two
//     chains publishes one document per chain and projects its sources into each.
//   - Cross-namespace Secret/ConfigMap files: not yet supported (would require copying the
//     sources into the proxy namespace), so the render records an unresolved
//     reference and leaves the document unrewritten.
func renderPolicy(
	ctx context.Context,
	reader client.Reader,
	ref *praxisv1alpha1.FilterReference,
	namespace, chain string,
	rendered *renderedConfig,
) (policyRender, error) {
	policyNS := refNamespace(ref, namespace)
	cacheKey := policyRenderKey{nn: types.NamespacedName{Namespace: policyNS, Name: ref.Name}, chain: chain}
	if pr, ok := rendered.policyDocs[cacheKey]; ok {
		return pr, nil
	}

	policy := rendered.policySnapshots[cacheKey.nn]
	var err error
	if policy == nil {
		policy, err = resolvePolicy(ctx, reader, ref, namespace)
		if err != nil {
			return policyRender{}, err
		}
		if rendered.policySnapshots == nil {
			rendered.policySnapshots = map[types.NamespacedName]*praxisv1alpha1.Policy{}
		}
		rendered.policySnapshots[cacheKey.nn] = policy
	}
	pr := policyRender{
		policy:   policy,
		path:     policyConfigPath(policyNS, ref.Name),
		document: policy.Spec.Document,
	}

	switch {
	case len(policy.Spec.Files) == 0:
		if err := validatePolicyDocumentFileURIs(policy, chain); err != nil {
			return policyRender{}, err
		}
	case policyNS != namespace && hasSourceFiles(policy.Spec.Files):
		rendered.UnresolvedRefs = append(rendered.UnresolvedRefs, fmt.Sprintf(
			"filter chain %q: policy %s/%s declares files but is cross-namespace; "+
				"cross-namespace policy Secret/ConfigMap files are not yet supported", chain, policyNS, ref.Name))
	default:
		// URIs resolve against this chain's mount root, so the document is
		// keyed and pathed per chain. Sources are accumulated for the chain
		// (not projected here) so planChainProjections merges them with the
		// chain's inline files in one pass.
		pr.path = policyConfigPathForChain(chain, policyNS, ref.Name)
		if rendered.chainPolicyFiles == nil {
			rendered.chainPolicyFiles = map[string][]praxisv1alpha1.FileReference{}
		}
		rendered.chainPolicyFiles[chain] = append(rendered.chainPolicyFiles[chain], policy.Spec.Files...)
		pr.document, err = rewritePolicyDocument(policy, chain)
		if err != nil {
			return policyRender{}, err
		}
	}

	if rendered.policyDocs == nil {
		rendered.policyDocs = map[policyRenderKey]policyRender{}
	}
	rendered.policyDocs[cacheKey] = pr
	return pr, nil
}

// validatePolicyDocumentFileURIs fails when a Policy that declares no files still
// references the praxis file scheme: with no declarations such a URI cannot
// resolve, so it must surface as a render error rather than be published
// verbatim. A document with no file URIs validates cleanly.
func validatePolicyDocumentFileURIs(policy *praxisv1alpha1.Policy, chain string) error {
	// With no declared files, any URI value returns an error. The renderer
	// validates the YAML and returns its original bytes when no values resolve.
	_, err := rewritePolicyDocument(policy, chain)
	return err
}

// resolvePolicy fetches the Policy a filter entry references. The
// reference's namespace defaults to the proxy's own namespace.
func resolvePolicy(ctx context.Context, reader client.Reader, ref *praxisv1alpha1.FilterReference, namespace string) (*praxisv1alpha1.Policy, error) {
	policyNS := refNamespace(ref, namespace)
	policy := &praxisv1alpha1.Policy{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: policyNS, Name: ref.Name}, policy); err != nil {
		return nil, fmt.Errorf("resolve policy %s/%s: %w", policyNS, ref.Name, err)
	}
	return policy, nil
}

// policyConfigPath returns the file path the rendered policy filter reads
// its document from, and the key rendered.PolicyDocuments stores the
// collected document under. The path is flat — policyMountPath joined with
// policyDocumentKey — because the policy documents are whole-mounted from a
// single ConfigMap and ConfigMap keys cannot contain "/", so the mounted
// filename is path.Base(config_path) == policyDocumentKey(namespace, name).
func policyConfigPath(namespace, name string) string {
	return policyMountPath + "/" + policyDocumentKey(namespace, name)
}

// policyDocumentKey returns the ConfigMap key (and mounted filename) a
// policy's document is published under. ConfigMap keys cannot contain "/",
// so namespace and name are joined with "_". Namespaces are DNS labels;
// Policy names are DNS subdomains up to 253 characters. Neither contains
// "_", so the separator is unambiguous. Oversized keys receive a hash suffix.
func policyDocumentKey(namespace, name string) string {
	return boundedPolicyDocumentKey(fmt.Sprintf("%s_%s.yaml", namespace, name))
}

// policyConfigPathForChain is policyConfigPath for a file-referencing Policy:
// its document resolves against the consuming chain's mount root, so the path
// (and thus the document key and the config_path the filter reads) includes the
// chain. A Policy shared by two chains publishes a distinct document per chain.
func policyConfigPathForChain(chain, namespace, name string) string {
	return policyMountPath + "/" + policyDocumentKeyForChain(chain, namespace, name)
}

// policyDocumentKeyForChain returns the per-chain ConfigMap key (and mounted
// filename) a file-referencing Policy's document is published under. Chain,
// namespace and name are joined with "_". Chain and namespace are DNS labels;
// Policy names are DNS subdomains. None contains "_", so the separator is
// unambiguous. Oversized keys receive a hash suffix.
func policyDocumentKeyForChain(chain, namespace, name string) string {
	return boundedPolicyDocumentKey(fmt.Sprintf("%s_%s_%s.yaml", chain, namespace, name))
}

// boundedPolicyDocumentKey preserves short filenames and bounds longer ones to
// Kubernetes' 253-byte ConfigMap key limit. The full key is hashed so names
// differing beyond the retained prefix still produce distinct filenames.
func boundedPolicyDocumentKey(key string) string {
	const maxKeyLength = 253
	if len(key) <= maxKeyLength {
		return key
	}
	suffix := fmt.Sprintf("_%x.yaml", sha256.Sum256([]byte(key)))
	return key[:maxKeyLength-len(suffix)] + suffix
}

// applyPolicyFilterConfig copies the Policy's typed filter options into
// the rendered filter entry. Praxis filter configs are flat: the filter's
// typed fields sit directly under the filter entry alongside the
// structural keys (name, config_path), so each set field is copied under
// its native name and unset fields are omitted.
func applyPolicyFilterConfig(filter map[string]any, config *praxisv1alpha1.PolicyFilterConfig) {
	if config == nil {
		return
	}
	if config.BodyAccess != nil {
		filter["body_access"] = string(*config.BodyAccess)
	}
	if config.InitTimeoutSeconds != nil {
		filter["init_timeout_secs"] = *config.InitTimeoutSeconds
	}
	if config.MaxBufferBytes != nil {
		filter["max_buffer_bytes"] = *config.MaxBufferBytes
	}
	if config.AllowPrivateIdp != nil {
		filter["allow_private_idp"] = *config.AllowPrivateIdp
	}
	if len(config.TrustedPrivateEndpoints) > 0 {
		filter["trusted_private_endpoints"] = config.TrustedPrivateEndpoints
	}
	if config.RequireProtocolMetadata != nil {
		filter["require_protocol_metadata"] = *config.RequireProtocolMetadata
	}
	if config.LLM != nil {
		llm := map[string]any{}
		if config.LLM.MaxRequestBytes != nil {
			llm["max_request_bytes"] = *config.LLM.MaxRequestBytes
		}
		if config.LLM.PromoteParams != nil {
			llm["promote_params"] = config.LLM.PromoteParams
		}
		if config.LLM.Provider != nil {
			llm["provider"] = *config.LLM.Provider
		}
		if config.LLM.RequireModel != nil {
			llm["require_model"] = *config.LLM.RequireModel
		}
		if config.LLM.RequireRoute != nil {
			llm["require_route"] = *config.LLM.RequireRoute
		}
		filter["llm"] = llm
	}
	if len(config.ContextHeaders) > 0 {
		filter["context_headers"] = config.ContextHeaders
	}
	if config.ContextMeta != nil {
		meta := map[string]any{}
		if len(config.ContextMeta.Tags) > 0 {
			meta["tags"] = config.ContextMeta.Tags
		}
		if config.ContextMeta.Scope != nil {
			meta["scope"] = *config.ContextMeta.Scope
		}
		if len(config.ContextMeta.Properties) > 0 {
			meta["properties"] = config.ContextMeta.Properties
		}
		filter["context_meta"] = meta
	}
}

func renderRequestConditions(conds []praxisv1alpha1.RequestCondition) []map[string]any {
	if len(conds) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(conds))
	for _, cond := range conds {
		entry := map[string]any{}
		if cond.When != nil {
			entry["when"] = renderRequestMatch(cond.When)
		}
		if cond.Unless != nil {
			entry["unless"] = renderRequestMatch(cond.Unless)
		}
		out = append(out, entry)
	}
	return out
}

func renderRequestMatch(match *praxisv1alpha1.RequestMatch) map[string]any {
	out := map[string]any{}
	if match.GRPC != nil {
		out["grpc"] = *match.GRPC
	}
	if match.Path != nil {
		out["path"] = *match.Path
	}
	if match.PathPrefix != nil {
		out["path_prefix"] = *match.PathPrefix
	}
	if len(match.Methods) > 0 {
		out["methods"] = match.Methods
	}
	if len(match.Headers) > 0 {
		out["headers"] = match.Headers
	}
	if len(match.HeadersPresent) > 0 {
		out["headers_present"] = match.HeadersPresent
	}
	if match.BoundUpstream != nil {
		out["bound_upstream"] = renderUpstreamMatch(match.BoundUpstream)
	}
	if match.SelectedUpstream != nil {
		out["selected_upstream"] = renderUpstreamMatch(match.SelectedUpstream)
	}
	return out
}

func renderUpstreamMatch(match *praxisv1alpha1.SelectedUpstreamMatch) map[string]any {
	out := map[string]any{}
	if match.ApplicationProtocol != nil {
		out["application_protocol"] = *match.ApplicationProtocol
	}
	if match.ApplicationProvider != nil {
		out["application_provider"] = *match.ApplicationProvider
	}
	return out
}

func renderResponseConditions(conds []praxisv1alpha1.ResponseCondition) []map[string]any {
	if len(conds) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(conds))
	for _, cond := range conds {
		entry := map[string]any{}
		if cond.When != nil {
			entry["when"] = renderResponseMatch(cond.When)
		}
		if cond.Unless != nil {
			entry["unless"] = renderResponseMatch(cond.Unless)
		}
		out = append(out, entry)
	}
	return out
}

func renderResponseMatch(match *praxisv1alpha1.ResponseMatch) map[string]any {
	out := map[string]any{}
	if len(match.Status) > 0 {
		out["status"] = match.Status
	}
	if len(match.Headers) > 0 {
		out["headers"] = match.Headers
	}
	if len(match.HeadersPresent) > 0 {
		out["headers_present"] = match.HeadersPresent
	}
	return out
}

func desiredRevision(spec *praxisv1alpha1.ProxySpec, config string, tokens []serviceAccountTokenPlan) (string, error) {
	return computeRevision(config, spec.Image, spec.SecretEnv, spec.ServiceAccountName, tokens)
}

// computeStartupRevision hashes the settings that require a Praxis restart.
// Filter contents reload from the live ConfigMap; scaling and Service settings
// do not affect the running process configuration.
func computeStartupRevision(spec *praxisv1alpha1.ProxySpec) (string, error) {
	tokens, err := planServiceAccountTokens(spec.ServiceAccountTokens)
	if err != nil {
		return "", err
	}
	return startupRevisionWithTokens(spec, tokens)
}

func startupRevisionWithTokens(spec *praxisv1alpha1.ProxySpec, tokens []serviceAccountTokenPlan) (string, error) {
	// Only the logging block of runtime is startup-revision input: the
	// tracing subscriber is initialized once per process, so its destination
	// and buffering changes require a restart. logOverrides hot-reload —
	// hashing the whole ProxyRuntime here would roll pods on every level
	// edit. Telemetry is startup-bound as a whole: the runtime holds its
	// tracing provider for the process lifetime and silently ignores
	// telemetry changes on reload, so the rollout this hash triggers is the
	// only signal an edit took effect.
	var logging *praxisv1alpha1.RuntimeLogging
	if spec.Runtime != nil {
		logging = spec.Runtime.Logging
	}
	// The restart-requiring observability inputs participate only when
	// set: an unset field must contribute no bytes to the hash, so
	// upgrading the controller does not roll proxies that use none of
	// these fields — the input list is byte-identical to what a controller
	// without them computed. Setting or clearing a field changes the input
	// list, so those transitions still roll.
	inputs := []any{spec.Listeners, spec.Admin, spec.InsecureOptions, spec.Image,
		spec.SecretEnv, spec.ServiceAccountName, tokens}
	if logging != nil {
		inputs = append(inputs, logging)
	}
	if spec.Telemetry != nil {
		inputs = append(inputs, spec.Telemetry)
	}
	return computeRevision(inputs...)
}
