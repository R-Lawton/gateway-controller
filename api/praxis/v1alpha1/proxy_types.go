/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ProxySpec defines the runtime image, listeners, filter chains, and service for a Praxis proxy.
// +kubebuilder:validation:XValidation:rule="!has(self.serviceAccountTokens) || size(self.serviceAccountTokens) == 0 || has(self.serviceAccountName)",message="serviceAccountName is required when serviceAccountTokens is non-empty"
type ProxySpec struct {
	// image is the Praxis runtime image, subject to the operator's approved runtime policy.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// replicas is the desired replica count.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	Replicas *int32 `json:"replicas,omitempty"`

	// service configures the Service exposing listener ports.
	// +optional
	Service *ProxyService `json:"service,omitempty"`

	// secretEnv projects authorized same-namespace Secret keys as environment variables.
	// +optional
	SecretEnv []SecretEnv `json:"secretEnv,omitempty"`

	// serviceAccountName identifies an existing ServiceAccount in the Proxy's namespace.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// serviceAccountTokens declares up to 64 additional projected service account tokens.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=name
	ServiceAccountTokens []ServiceAccountToken `json:"serviceAccountTokens,omitempty"`

	// filterChains defines reusable filter chains, referenced by name from listeners.
	// +optional
	// +listType=map
	// +listMapKey=name
	FilterChains []ProxyFilterChain `json:"filterChains,omitempty"`

	// clusters defines named upstream clusters, rendered as top-level Praxis
	// clusters and referenced by name from filter configuration.
	// +optional
	// +listType=map
	// +listMapKey=name
	Clusters []ProxyCluster `json:"clusters,omitempty"`

	// listeners is a non-empty list of listeners, keyed by unique name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=name
	Listeners []Listener `json:"listeners"`

	// admin configures the Praxis admin listeners: the management API and the
	// health and metrics endpoint.
	// +optional
	Admin *Admin `json:"admin,omitempty"`

	// insecureOptions configures insecure runtime options that relax safety defaults.
	// +optional
	InsecureOptions *InsecureOptions `json:"insecureOptions,omitempty"`

	// runtime configures process-wide runtime settings such as logging.
	// +optional
	Runtime *ProxyRuntime `json:"runtime,omitempty"`

	// metrics configures Prometheus metric collection.
	// +optional
	Metrics *ProxyMetrics `json:"metrics,omitempty"`

	// telemetry configures OTLP span export. It requires a runtime image
	// built with the otel feature; without it these settings have no effect.
	// +optional
	Telemetry *Telemetry `json:"telemetry,omitempty"`
}

// ServiceAccountToken declares a projected token for the Proxy's ServiceAccount.
type ServiceAccountToken struct {
	// name identifies the token projection.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// audience is the intended audience of the token. When omitted, the API server's default audience is used.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Audience *string `json:"audience,omitempty"`

	// expirationSeconds is the requested token lifetime in seconds. The issued lifetime is determined by cluster configuration.
	// +optional
	// +kubebuilder:default=3600
	// +kubebuilder:validation:Minimum=600
	// +kubebuilder:validation:Maximum=4294967296
	ExpirationSeconds *int64 `json:"expirationSeconds,omitempty"`
}

// ProxyFilterChain defines an ordered list of filter and policy uses within a proxy.
type ProxyFilterChain struct {
	// name is the unique chain name within this proxy. It is a DNS-1123 label
	// because the controller interpolates it into per-chain mount paths.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// conditions are chain-level request gates inherited by every filter in this chain.
	// Each filter's effective conditions are the chain conditions followed by its own (AND-composed).
	// +optional
	Conditions []RequestCondition `json:"conditions,omitempty"`

	// filters is a non-empty ordered list of filter/policy entries.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +listType=atomic
	Filters []FilterEntry `json:"filters"`
}

// ProxyCluster defines a named upstream cluster.
// +kubebuilder:validation:XValidation:rule="!has(self.connectionTimeoutMs) || !has(self.totalConnectionTimeoutMs) || self.connectionTimeoutMs <= self.totalConnectionTimeoutMs",message="connectionTimeoutMs must not exceed totalConnectionTimeoutMs"
type ProxyCluster struct {
	// name is the unique cluster name that filter configuration references.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9_-]+$`
	Name string `json:"name"`

	// endpoints are the upstream endpoints, keyed by unique address.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=address
	Endpoints []ClusterEndpoint `json:"endpoints"`

	// http configures HTTP-specific upstream options.
	// +optional
	HTTP *ClusterHTTP `json:"http,omitempty"`

	// tls enables upstream TLS when set, even when empty.
	// +optional
	TLS *ClusterTLS `json:"tls,omitempty"`

	// connectionTimeoutMs is the TCP connect timeout in milliseconds.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600000
	ConnectionTimeoutMs *int32 `json:"connectionTimeoutMs,omitempty"`

	// totalConnectionTimeoutMs is the connect timeout including the TLS
	// handshake, in milliseconds.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600000
	TotalConnectionTimeoutMs *int32 `json:"totalConnectionTimeoutMs,omitempty"`

	// idleTimeoutMs is the idle timeout for pooled upstream connections in milliseconds.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600000
	IdleTimeoutMs *int32 `json:"idleTimeoutMs,omitempty"`

	// readTimeoutMs is the upstream read timeout in milliseconds.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600000
	ReadTimeoutMs *int32 `json:"readTimeoutMs,omitempty"`

	// writeTimeoutMs is the upstream write timeout in milliseconds.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600000
	WriteTimeoutMs *int32 `json:"writeTimeoutMs,omitempty"`

	// maxConnections is the maximum number of concurrent in-flight requests
	// to this cluster.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000000
	MaxConnections *int32 `json:"maxConnections,omitempty"`

	// trustedPrivateEndpoints lists endpoint hosts allowed to resolve to
	// private addresses.
	// +optional
	TrustedPrivateEndpoints []string `json:"trustedPrivateEndpoints,omitempty"`

	// config is additional Praxis cluster configuration (for example
	// load_balancer_strategy, health_check, retry_policy and slow_start),
	// flattened beside the typed fields in native config. It may not set
	// keys rendered from typed fields.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Type=object
	Config *runtime.RawExtension `json:"config,omitempty"`
}

// ClusterEndpoint is an upstream endpoint.
type ClusterEndpoint struct {
	// address is the endpoint as host:port.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^.+:[0-9]{1,5}$`
	Address string `json:"address"`

	// weight is the relative forwarding weight. Defaults to 1 in Praxis.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	Weight *int32 `json:"weight,omitempty"`

	// metadata is key-value metadata used by subset load balancing.
	// +optional
	Metadata map[string]string `json:"metadata,omitempty"`

	// priority is the failover tier; 0 is primary.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Priority *int32 `json:"priority,omitempty"`

	// zone is the locality zone used by zone-aware load balancing.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Zone *string `json:"zone,omitempty"`
}

// ClusterHTTP configures HTTP-specific upstream options.
type ClusterHTTP struct {
	// authority overrides the upstream Host header.
	// +optional
	Authority *ClusterAuthority `json:"authority,omitempty"`

	// applicationProtocol is the opaque application protocol the upstream
	// expects, for example openai_chat_completions.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9._-]*[a-z0-9])?$`
	ApplicationProtocol *string `json:"applicationProtocol,omitempty"`

	// applicationProvider is the opaque application provider refining
	// applicationProtocol, for example openai or vllm.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9._-]*[a-z0-9])?$`
	ApplicationProvider *string `json:"applicationProvider,omitempty"`

	// inputModalities declares the request content the upstream accepts.
	// +optional
	// +listType=set
	InputModalities []InputModality `json:"inputModalities,omitempty"`

	// version is the upstream HTTP version. Defaults to h1 in Praxis.
	// +optional
	Version *HTTPVersion `json:"version,omitempty"`

	// basePath is an absolute path prepended to the upstream request path.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:Pattern=`^/`
	BasePath *string `json:"basePath,omitempty"`
}

// ClusterAuthority sets the upstream Host header.
// +kubebuilder:validation:XValidation:rule="has(self.value) != has(self.from)",message="exactly one of value or from must be set"
type ClusterAuthority struct {
	// value is a fixed host[:port] sent on every request.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Value *string `json:"value,omitempty"`

	// from derives the authority per request attempt; endpoint sends the
	// selected endpoint's address.
	// +optional
	From *AuthoritySource `json:"from,omitempty"`
}

// AuthoritySource selects where a derived upstream authority comes from.
// +kubebuilder:validation:Enum=endpoint
type AuthoritySource string

const (
	AuthoritySourceEndpoint AuthoritySource = "endpoint"
)

// InputModality is a kind of request content an upstream accepts.
// +kubebuilder:validation:Enum=text;image
type InputModality string

const (
	InputModalityText  InputModality = "text"
	InputModalityImage InputModality = "image"
)

// HTTPVersion is the HTTP version used for upstream connections.
// +kubebuilder:validation:Enum=h1;h2;auto
type HTTPVersion string

const (
	HTTPVersionH1   HTTPVersion = "h1"
	HTTPVersionH2   HTTPVersion = "h2"
	HTTPVersionAuto HTTPVersion = "auto"
)

// ClusterTLS configures upstream TLS.
type ClusterTLS struct {
	// sni is the hostname sent in the TLS SNI extension.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SNI *string `json:"sni,omitempty"`

	// verify controls upstream certificate verification. Defaults to true in Praxis.
	// +optional
	Verify *bool `json:"verify,omitempty"`
}

// ProxyService configures the Service for the proxy.
type ProxyService struct {
	// type is the Kubernetes Service type. Ports derive from listeners.
	// +optional
	// +kubebuilder:default="ClusterIP"
	Type *ServiceType `json:"type,omitempty"`
}

// SecretEnv projects a Secret key as an environment variable.
type SecretEnv struct {
	// name is the environment variable name used by a native filter.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// secretRef identifies the same-namespace Secret and key.
	// +kubebuilder:validation:Required
	SecretRef SecretKeyRef `json:"secretRef"`
}

// SecretKeyRef references a key within a same-namespace Secret.
type SecretKeyRef struct {
	// name is the Secret name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// key is the key within the Secret.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// Listener defines a single listener on the proxy.
type Listener struct {
	// name is the unique listener and generated container and Service
	// port name, so it must satisfy Kubernetes port-name validation (an
	// IANA service name, RFC 6335): lowercase letters, digits, and
	// hyphens, with at least one letter and no leading, trailing, or
	// consecutive hyphens. Names like "123" or "http--api" would make
	// the generated Deployment fail container-port validation.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^([a-z0-9]+-)*[a-z0-9]*[a-z][a-z0-9]*(-[a-z0-9]+)*$`
	Name string `json:"name"`

	// port is the container and Service port.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// bindAddress is the IP the listener binds to in the native config.
	// Defaults to "0.0.0.0". Must be an IPv4 or IPv6 address literal; a
	// hostname cannot be resolved at render time and the Service family
	// selection could not account for it.
	// +optional
	// +kubebuilder:default="0.0.0.0"
	// +kubebuilder:validation:Pattern="^((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])([.](25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])){3}|([0-9A-Fa-f]{1,4}:){7}[0-9A-Fa-f]{1,4}|([0-9A-Fa-f]{1,4}:){1,7}:|([0-9A-Fa-f]{1,4}:){1,6}:[0-9A-Fa-f]{1,4}|([0-9A-Fa-f]{1,4}:){1,5}(:[0-9A-Fa-f]{1,4}){1,2}|([0-9A-Fa-f]{1,4}:){1,4}(:[0-9A-Fa-f]{1,4}){1,3}|([0-9A-Fa-f]{1,4}:){1,3}(:[0-9A-Fa-f]{1,4}){1,4}|([0-9A-Fa-f]{1,4}:){1,2}(:[0-9A-Fa-f]{1,4}){1,5}|[0-9A-Fa-f]{1,4}:((:[0-9A-Fa-f]{1,4}){1,6})|:((:[0-9A-Fa-f]{1,4}){1,7}|:))$"
	BindAddress *string `json:"bindAddress,omitempty"`

	// tls configures downstream TLS material.
	// +optional
	TLS *ListenerTLS `json:"tls,omitempty"`

	// filterChains references chains from spec.filterChains by name.
	// +optional
	FilterChains []string `json:"filterChains,omitempty"`
}

// ListenerTLS configures downstream TLS for a listener.
type ListenerTLS struct {
	// certificateRef is a same-namespace kubernetes.io/tls Secret.
	// +kubebuilder:validation:Required
	CertificateRef LocalReference `json:"certificateRef"`
}

// Admin configures the Praxis admin listeners: the management API and the
// health and metrics endpoint. Either address may be set without the other;
// at least one must be set.
// +kubebuilder:validation:XValidation:rule="has(self.address) || has(self.metricsAddress)",message="at least one of address or metricsAddress must be set"
type Admin struct {
	// address is the management API bind address and port (e.g. "127.0.0.1:19901"),
	// serving the /api/* endpoints. It binds only a loopback address unless
	// insecureOptions.allowPublicAdmin is set.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Address string `json:"address,omitempty"`

	// metricsAddress is the health and metrics bind address and port
	// (e.g. "127.0.0.1:19902"), serving /healthy, /ready and /metrics. It is
	// an independent listener: setting it does not expose the management API,
	// and it has no loopback restriction.
	// +optional
	// +kubebuilder:validation:MinLength=1
	MetricsAddress string `json:"metricsAddress,omitempty"`
}

// InsecureOptions relaxes safety defaults in the Praxis runtime.
type InsecureOptions struct {
	// allowPrivateEndpoints permits routing to RFC 1918 addresses.
	// +optional
	AllowPrivateEndpoints *bool `json:"allowPrivateEndpoints,omitempty"`

	// allowPrivateUpstreams permits all upstream hostnames and filter callouts (such as
	// MCP and Files servers) that resolve to private, loopback, or other reserved addresses.
	// For upstream hostnames, prefer the narrower load_balancer cluster setting
	// trusted_private_endpoints.
	// +optional
	AllowPrivateUpstreams *bool `json:"allowPrivateUpstreams,omitempty"`

	// allowUnboundedBody disables body size limits.
	// +optional
	AllowUnboundedBody *bool `json:"allowUnboundedBody,omitempty"`

	// allowPublicAdmin permits the admin interface to bind non-loopback
	// addresses, rendered as the Praxis allow_public_admin option. The
	// admin interface performs no authentication, so the controller only
	// publishes non-loopback admin binds when this is set.
	// +optional
	AllowPublicAdmin *bool `json:"allowPublicAdmin,omitempty"`
}

// TokenReferenceStatus describes whether a declared token has known file references.
// +kubebuilder:validation:Enum=Referenced;Unreferenced;Unknown
type TokenReferenceStatus string

const (
	TokenReferenced       TokenReferenceStatus = "Referenced"
	TokenUnreferenced     TokenReferenceStatus = "Unreferenced"
	TokenReferenceUnknown TokenReferenceStatus = "Unknown"

	ConditionTypeTokenProjectionsApplied     = "TokenProjectionsApplied"
	TokenProjectionsReasonApplied            = "Applied"
	TokenProjectionsReasonDeploymentNotFound = "DeploymentNotFound"
	TokenProjectionsReasonNotApplied         = "NotApplied"
	TokenProjectionsReasonApplyFailed        = "ApplyFailed"
	TokenProjectionsReasonReadFailed         = "ReadFailed"
)

// ServiceAccountTokenStatus describes references to one declared token projection.
type ServiceAccountTokenStatus struct {
	// name identifies the token projection declaration.
	Name string `json:"name"`
	// referenceStatus reports whether declared file aliases reference this token.
	ReferenceStatus TokenReferenceStatus `json:"referenceStatus"`
	// referenceCount is the exact number of declared aliases when discovery is complete.
	// +optional
	ReferenceCount *int32 `json:"referenceCount,omitempty"`
	// observedGeneration is the Proxy generation evaluated.
	ObservedGeneration int64 `json:"observedGeneration"`
}

// ProxyRuntime configures process-wide runtime settings.
type ProxyRuntime struct {
	// logging configures where process logs are written and how they are
	// buffered. Changing logging requires a pod restart; logOverrides
	// hot-reload.
	// +optional
	Logging *RuntimeLogging `json:"logging,omitempty"`

	// logOverrides sets per-module log levels on top of the base level
	// (RUST_LOG, default info). Valid levels are error, warn, info, debug
	// and trace. Module names are runtime implementation details; an
	// override for a module that never logs has no effect. Changes
	// hot-reload without a pod restart.
	// +optional
	// +listType=map
	// +listMapKey=module
	// +kubebuilder:validation:MaxItems=64
	LogOverrides []LogOverride `json:"logOverrides,omitempty"`
}

// RuntimeLogging configures the process log destination and write mechanics.
type RuntimeLogging struct {
	// output is the stream process logs are written to. Writing to a file is
	// deliberately not supported: containers should log to stdout or stderr,
	// which the platform captures and rotates.
	// +optional
	// +kubebuilder:validation:Enum=stdout;stderr
	Output *string `json:"output,omitempty"`

	// nonBlocking buffers log writes on a background thread so logging never
	// stalls request handling; a full buffer drops lines. When false,
	// logging is synchronous.
	// +optional
	NonBlocking *bool `json:"nonBlocking,omitempty"`
}

// LogOverride sets the log level of one runtime module.
type LogOverride struct {
	// module is the runtime module path the level applies to
	// (e.g. "praxis_filter::pipeline"). A module prefix applies to every
	// module below it. Use identifiers separated by double colons.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*(::[A-Za-z_][A-Za-z0-9_]*)*$`
	Module string `json:"module"`

	// level is the log level for the module.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=error;warn;info;debug;trace
	Level string `json:"level"`
}

// ProxyMetrics configures Prometheus metric collection.
type ProxyMetrics struct {
	// filterDuration enables per-filter hook timing, recorded as the
	// praxis_filter_duration_seconds summary labeled by filter, phase and
	// stream. Explicit false is honored. Changes hot-reload.
	// +optional
	FilterDuration *bool `json:"filterDuration,omitempty"`
}

// Telemetry configures OTLP trace export. It requires a runtime image built
// with the otel feature; without it these settings have no effect. Exporter
// credentials must be supplied through secretEnv (for example
// OTEL_EXPORTER_OTLP_HEADERS), never through this spec.
type Telemetry struct {
	// serviceName identifies this proxy in exported spans.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`[^\s\p{Z}\x{0085}\x{000B}]`
	ServiceName string `json:"serviceName,omitempty"`

	// otlpEndpoint is the OTLP collector destination
	// (e.g. "http://otel-collector.observability:4317"). Use an HTTP or HTTPS
	// URL without userinfo, query or fragment. Use HTTPS and secretEnv
	// for authenticated collectors. The URL is stored in a ConfigMap.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^/@?#\s\p{Z}\p{Cc}]+(/[^\s?#\p{Z}\p{Cc}]*)?$`
	OTLPEndpoint string `json:"otlpEndpoint,omitempty"`

	// samplingRatePpm is the fraction of new root spans that are sampled,
	// in parts per million: 1000000 samples every new root span, 1 samples
	// one in a million, and 0 samples no new roots. A sampled inbound
	// parent is always honored, so 0 still follows propagated trace
	// context. The runtime receives the rate as a 0..1 ratio.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000
	SamplingRatePpm *int32 `json:"samplingRatePpm,omitempty"`
}

// ProxyStatus reports published and serving revision state. Every field
// is written by the proxy controller alone.
type ProxyStatus struct {
	// observedGeneration is the latest proxy generation this controller inspected,
	// set at the start of every reconcile on every path. Each condition additionally
	// carries the generation its own stage last computed, which can be older than
	// this value when a later stage failed and the condition was retained.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// desiredRevision identifies the rendered config and runtime image/environment inputs.
	// It is set once rendering and reference resolution succeed, before children are
	// written: it records intent, so it can differ from publishedRevision while a
	// publish is failing or in flight.
	// +optional
	DesiredRevision string `json:"desiredRevision,omitempty"`

	// publishedRevision identifies the config and workload successfully written for this proxy.
	// It is assigned only after the ConfigMap, Deployment, and Service writes all succeed.
	// It does not acknowledge that running processes have reloaded the config.
	// +optional
	PublishedRevision string `json:"publishedRevision,omitempty"`

	// servingReplicas is the number of ready replicas reported by the Deployment,
	// the machine-readable counterpart of the Ready condition. It does not confirm
	// that those replicas have loaded desiredRevision.
	// +optional
	ServingReplicas int32 `json:"servingReplicas,omitempty"`

	// serviceAccountTokens reports declared file references to every token projection, sorted by name.
	// +optional
	// +listType=map
	// +listMapKey=name
	ServiceAccountTokens []ServiceAccountTokenStatus `json:"serviceAccountTokens,omitempty"`

	// conditions report Accepted, ResolvedRefs, Programmed, Ready, and token projection application.
	// Ready reports desired workload readiness, not acknowledgement of a config reload.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.image`
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.spec.replicas`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="proxy name must not exceed 63 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="proxy name must be a lowercase DNS label (alphanumerics and hyphens, starting and ending with an alphanumeric) because the controller names the generated Service after the proxy"

// Proxy owns the Praxis Deployment, Service, config, assets, and listeners.
type Proxy struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec ProxySpec `json:"spec"`

	// +optional
	Status ProxyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ProxyList contains a list of Proxy.
type ProxyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Proxy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &Proxy{}, &ProxyList{})
		return nil
	})
}
