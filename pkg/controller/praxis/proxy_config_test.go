package praxis

import (
	"context"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"

	yamlv3 "go.yaml.in/yaml/v3"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// newRenderReader returns a client.Reader over the objects the render
// path resolves policy filter references against.
func newRenderReader(t *testing.T, objects ...client.Object) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := praxisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("build scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func TestRenderProxyConfig_Minimal(t *testing.T) {
	t.Parallel()
	spec := &praxisv1alpha1.ProxySpec{
		Image:     "ghcr.io/praxis-proxy/praxis:latest",
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed nativeConfig
	if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	// The default bind renders the IPv4 wildcard, which never answers the
	// kubelet's dial to an IPv6 pod IP, so the controller appends the
	// dual-stack readiness listener next to it.
	if len(parsed.Listeners) != 2 {
		t.Fatalf("expected the spec listener plus the readiness listener, got %d", len(parsed.Listeners))
	}
	if parsed.Listeners[0].Address != "0.0.0.0:8080" {
		t.Errorf("expected address 0.0.0.0:8080, got %s", parsed.Listeners[0].Address)
	}
	if parsed.Listeners[1].Name != "readiness" || parsed.Listeners[1].Address != "[::]:19902" {
		t.Errorf("expected the dual-stack readiness listener, got %+v", parsed.Listeners[1])
	}
	if parsed.InsecureOptions != nil {
		t.Error("expected no insecure_options block without the spec opting in")
	}
}

func TestRenderProxyConfig_AdminAndInsecure(t *testing.T) {
	t.Parallel()
	allowPriv := true
	denyUnbounded := false
	allowPublic := true
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		Admin: &praxisv1alpha1.Admin{Address: "127.0.0.1:19901"},
		InsecureOptions: &praxisv1alpha1.InsecureOptions{
			AllowPrivateEndpoints: &allowPriv,
			AllowPrivateUpstreams: &allowPriv,
			AllowUnboundedBody:    &denyUnbounded,
			AllowPublicAdmin:      &allowPublic,
		},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed nativeConfig
	if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	if parsed.Admin == nil || parsed.Admin.Address != "127.0.0.1:19901" {
		t.Errorf("admin address mismatch: %+v", parsed.Admin)
	}
	if parsed.InsecureOptions == nil {
		t.Fatal("expected insecure_options")
	}
	if parsed.InsecureOptions.AllowPrivateEndpoints == nil || !*parsed.InsecureOptions.AllowPrivateEndpoints {
		t.Error("expected allow_private_endpoints=true")
	}
	if parsed.InsecureOptions.AllowPrivateUpstreams == nil || !*parsed.InsecureOptions.AllowPrivateUpstreams {
		t.Error("expected allow_private_upstreams=true")
	}
	if parsed.InsecureOptions.AllowUnboundedBody == nil || *parsed.InsecureOptions.AllowUnboundedBody {
		t.Error("expected allow_unbounded_body=false")
	}
	if parsed.InsecureOptions.AllowPublicAdmin == nil || !*parsed.InsecureOptions.AllowPublicAdmin {
		t.Error("expected allow_public_admin=true")
	}
}

// TestRenderProxyConfig_AdminMetricsAddress verifies the metrics listener
// rendering: a metrics-only admin must not emit an address key (the runtime
// rejects address: "" at startup), and each set field renders its native key.
func TestRenderProxyConfig_AdminMetricsAddress(t *testing.T) {
	t.Parallel()

	renderAdmin := func(t *testing.T, admin *praxisv1alpha1.Admin) map[string]any {
		t.Helper()
		spec := &praxisv1alpha1.ProxySpec{
			Image:     "ghcr.io/praxis-proxy/praxis:latest",
			Admin:     admin,
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var raw map[string]any
		if err := yaml.Unmarshal([]byte(got.Config), &raw); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		adminMap, ok := raw["admin"].(map[string]any)
		if !ok {
			t.Fatalf("expected an admin section, got %v", raw["admin"])
		}
		return adminMap
	}

	t.Run("metrics-only admin renders no address key", func(t *testing.T) {
		t.Parallel()
		admin := renderAdmin(t, &praxisv1alpha1.Admin{MetricsAddress: "127.0.0.1:19902"})
		if _, ok := admin["address"]; ok {
			t.Error("an unset address must not render an address key; the runtime rejects address: \"\"")
		}
		if got := admin["metrics_address"]; got != "127.0.0.1:19902" {
			t.Errorf("expected metrics_address 127.0.0.1:19902, got %v", got)
		}
	})

	t.Run("both addresses render their native keys", func(t *testing.T) {
		t.Parallel()
		admin := renderAdmin(t, &praxisv1alpha1.Admin{Address: "127.0.0.1:19901", MetricsAddress: "0.0.0.0:19902"})
		if got := admin["address"]; got != "127.0.0.1:19901" {
			t.Errorf("expected address 127.0.0.1:19901, got %v", got)
		}
		if got := admin["metrics_address"]; got != "0.0.0.0:19902" {
			t.Errorf("expected metrics_address 0.0.0.0:19902, got %v", got)
		}
	})

	t.Run("address-only admin renders no metrics_address key", func(t *testing.T) {
		t.Parallel()
		admin := renderAdmin(t, &praxisv1alpha1.Admin{Address: "127.0.0.1:19901"})
		if _, ok := admin["metrics_address"]; ok {
			t.Error("an unset metricsAddress must not render a metrics_address key")
		}
		if got := admin["address"]; got != "127.0.0.1:19901" {
			t.Errorf("expected address 127.0.0.1:19901, got %v", got)
		}
	})
}

// TestRenderProxyConfig_RuntimeLogging verifies the runtime logging and
// log-override rendering: explicit false renders, omitted fields render
// nothing (native defaults), overrides render as the native map, and a pure
// reorder of the spec list renders identical YAML so the revision stays
// stable.
func TestRenderProxyConfig_RuntimeLogging(t *testing.T) {
	t.Parallel()

	renderRaw := func(t *testing.T, proxyRuntime *praxisv1alpha1.ProxyRuntime) (map[string]any, string) {
		t.Helper()
		spec := &praxisv1alpha1.ProxySpec{
			Image:     "ghcr.io/praxis-proxy/praxis:latest",
			Runtime:   proxyRuntime,
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var raw map[string]any
		if err := yaml.Unmarshal([]byte(got.Config), &raw); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		return raw, got.Config
	}

	t.Run("explicit false non_blocking renders", func(t *testing.T) {
		t.Parallel()
		raw, _ := renderRaw(t, &praxisv1alpha1.ProxyRuntime{
			Logging: &praxisv1alpha1.RuntimeLogging{Output: new("stderr"), NonBlocking: new(false)},
		})
		logging := raw["runtime"].(map[string]any)["logging"].(map[string]any)
		if got := logging["output"]; got != "stderr" {
			t.Errorf("expected output stderr, got %v", got)
		}
		if got := logging["non_blocking"]; got != false {
			t.Errorf("explicit non_blocking false must render false, got %v", got)
		}
	})

	t.Run("omitted non_blocking renders no key", func(t *testing.T) {
		t.Parallel()
		raw, _ := renderRaw(t, &praxisv1alpha1.ProxyRuntime{
			Logging: &praxisv1alpha1.RuntimeLogging{Output: new("stdout")},
		})
		logging := raw["runtime"].(map[string]any)["logging"].(map[string]any)
		if _, ok := logging["non_blocking"]; ok {
			t.Error("an omitted non_blocking must not render a key: the native default applies")
		}
	})

	t.Run("overrides render as the native map", func(t *testing.T) {
		t.Parallel()
		raw, _ := renderRaw(t, &praxisv1alpha1.ProxyRuntime{
			LogOverrides: []praxisv1alpha1.LogOverride{
				{Module: "praxis_filter::pipeline", Level: "debug"},
				{Module: "praxis", Level: "info"},
			},
		})
		runtime := raw["runtime"].(map[string]any)
		if _, ok := runtime["logging"]; ok {
			t.Error("no logging block in the spec means no logging key in the render")
		}
		overrides := runtime["log_overrides"].(map[string]any)
		if got := overrides["praxis"]; got != "info" {
			t.Errorf("expected praxis: info, got %v", got)
		}
		if got := overrides["praxis_filter::pipeline"]; got != "debug" {
			t.Errorf("expected praxis_filter::pipeline: debug, got %v", got)
		}
	})

	t.Run("reordered overrides render identical YAML", func(t *testing.T) {
		t.Parallel()
		first := &praxisv1alpha1.ProxyRuntime{
			LogOverrides: []praxisv1alpha1.LogOverride{
				{Module: "praxis", Level: "info"},
				{Module: "praxis_filter::pipeline", Level: "debug"},
				{Module: "praxis_protocol", Level: "trace"},
			},
		}
		second := &praxisv1alpha1.ProxyRuntime{
			LogOverrides: []praxisv1alpha1.LogOverride{
				{Module: "praxis_protocol", Level: "trace"},
				{Module: "praxis_filter::pipeline", Level: "debug"},
				{Module: "praxis", Level: "info"},
			},
		}
		_, configA := renderRaw(t, first)
		_, configB := renderRaw(t, second)
		if configA != configB {
			t.Errorf("a pure reorder must render identical YAML:\nfirst:\n%s\nsecond:\n%s", configA, configB)
		}
	})

	t.Run("empty runtime renders no section", func(t *testing.T) {
		t.Parallel()
		raw, _ := renderRaw(t, &praxisv1alpha1.ProxyRuntime{})
		if _, ok := raw["runtime"]; ok {
			t.Error("an empty runtime block must not render a runtime section")
		}
	})

	t.Run("logging without overrides renders no log_overrides key", func(t *testing.T) {
		t.Parallel()
		raw, _ := renderRaw(t, &praxisv1alpha1.ProxyRuntime{
			Logging: &praxisv1alpha1.RuntimeLogging{Output: new("stderr")},
		})
		runtime := raw["runtime"].(map[string]any)
		if _, ok := runtime["log_overrides"]; ok {
			t.Error("no overrides in the spec means no log_overrides key in the render")
		}
	})
}

// TestRenderProxyConfig_FilterDuration verifies the per-filter timing toggle
// rendering: explicit false renders (the issue requires explicit false and
// zero values to be honored), an omitted field renders no metrics section,
// and the setting hot-reloads so it never reaches the startup revision.
func TestRenderProxyConfig_FilterDuration(t *testing.T) {
	t.Parallel()

	renderRaw := func(t *testing.T, metrics *praxisv1alpha1.ProxyMetrics) map[string]any {
		t.Helper()
		spec := &praxisv1alpha1.ProxySpec{
			Image:     "ghcr.io/praxis-proxy/praxis:latest",
			Metrics:   metrics,
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var raw map[string]any
		if err := yaml.Unmarshal([]byte(got.Config), &raw); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		return raw
	}

	t.Run("explicit false renders", func(t *testing.T) {
		t.Parallel()
		raw := renderRaw(t, &praxisv1alpha1.ProxyMetrics{FilterDuration: new(false)})
		metrics := raw["metrics"].(map[string]any)
		if got := metrics["filter_duration"]; got != false {
			t.Errorf("explicit filter_duration false must render false, got %v", got)
		}
	})

	t.Run("true renders", func(t *testing.T) {
		t.Parallel()
		raw := renderRaw(t, &praxisv1alpha1.ProxyMetrics{FilterDuration: new(true)})
		metrics := raw["metrics"].(map[string]any)
		if got := metrics["filter_duration"]; got != true {
			t.Errorf("expected filter_duration true, got %v", got)
		}
	})

	t.Run("empty metrics block renders no section", func(t *testing.T) {
		t.Parallel()
		raw := renderRaw(t, &praxisv1alpha1.ProxyMetrics{})
		if _, ok := raw["metrics"]; ok {
			t.Error("an empty metrics block must not render a metrics section")
		}
	})

	t.Run("omitted field renders no section", func(t *testing.T) {
		t.Parallel()
		raw := renderRaw(t, nil)
		if _, ok := raw["metrics"]; ok {
			t.Error("no metrics block in the spec means no metrics section in the render")
		}
	})
}

// TestRenderProxyConfig_Telemetry verifies the OTLP export rendering: every
// set field renders its native key, an explicit sampling rate of 0 renders
// (it is a valid config — new roots unsampled, sampled parents still
// honored), and an empty telemetry block renders nothing.
func TestRenderProxyConfig_Telemetry(t *testing.T) {
	t.Parallel()

	renderRaw := func(t *testing.T, telemetry *praxisv1alpha1.Telemetry) map[string]any {
		t.Helper()
		spec := &praxisv1alpha1.ProxySpec{
			Image:     "ghcr.io/praxis-proxy/praxis:latest",
			Telemetry: telemetry,
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var raw map[string]any
		if err := yaml.Unmarshal([]byte(got.Config), &raw); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		return raw
	}

	t.Run("all fields render their native keys", func(t *testing.T) {
		t.Parallel()
		raw := renderRaw(t, &praxisv1alpha1.Telemetry{
			ServiceName:     "praxis-edge",
			OTLPEndpoint:    "http://collector.observability:4317",
			SamplingRatePpm: new(int32(500000)),
		})
		telemetry := raw["telemetry"].(map[string]any)
		if got := telemetry["service_name"]; got != "praxis-edge" {
			t.Errorf("expected service_name praxis-edge, got %v", got)
		}
		if got := telemetry["otlp_endpoint"]; got != "http://collector.observability:4317" {
			t.Errorf("expected otlp_endpoint collector destination, got %v", got)
		}
		if got := telemetry["sampling_rate"]; got != 0.5 {
			t.Errorf("expected sampling_rate 0.5 (500000 ppm), got %v", got)
		}
	})

	t.Run("explicit sampling rate zero renders", func(t *testing.T) {
		t.Parallel()
		raw := renderRaw(t, &praxisv1alpha1.Telemetry{SamplingRatePpm: new(int32(0))})
		telemetry := raw["telemetry"].(map[string]any)
		if got, ok := telemetry["sampling_rate"]; !ok {
			t.Error("an explicit sampling rate of 0 must render; it is a valid config, not an off switch")
		} else if got != 0.0 {
			t.Errorf("expected sampling_rate 0, got %v", got)
		}
	})

	t.Run("partial telemetry renders only the set keys", func(t *testing.T) {
		t.Parallel()
		raw := renderRaw(t, &praxisv1alpha1.Telemetry{OTLPEndpoint: "http://collector:4317"})
		telemetry := raw["telemetry"].(map[string]any)
		if got := telemetry["otlp_endpoint"]; got != "http://collector:4317" {
			t.Errorf("expected the rendered endpoint, got %v", got)
		}
		if _, ok := telemetry["service_name"]; ok {
			t.Error("an unset service name must not render a key")
		}
		if _, ok := telemetry["sampling_rate"]; ok {
			t.Error("an unset sampling rate must not render a key")
		}
	})

	t.Run("empty telemetry renders no section", func(t *testing.T) {
		t.Parallel()
		raw := renderRaw(t, &praxisv1alpha1.Telemetry{})
		if _, ok := raw["telemetry"]; ok {
			t.Error("an empty telemetry block must not render a telemetry section")
		}
	})
}

// TestReadinessPortReservesBothAdminAddresses verifies the readiness
// listener's port reservation: the metrics listener binds at startup like
// the management API, so an unreserved collision would render two listeners
// onto one port and crash-loop the pod.
func TestReadinessPortReservesBothAdminAddresses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		listeners []praxisv1alpha1.Listener
		admin     *praxisv1alpha1.Admin
		want      int32
	}{
		{
			name:      "no admin keeps the default readiness port",
			listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
			want:      defaultReadinessPort,
		},
		{
			name:      "management address on the default shifts it",
			listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
			admin:     &praxisv1alpha1.Admin{Address: "127.0.0.1:19902"},
			want:      defaultReadinessPort + 1,
		},
		{
			name:      "metrics address on the default shifts it",
			listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
			admin:     &praxisv1alpha1.Admin{MetricsAddress: "127.0.0.1:19902"},
			want:      defaultReadinessPort + 1,
		},
		{
			name:      "both admin addresses elsewhere leave the default",
			listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
			admin:     &praxisv1alpha1.Admin{Address: "127.0.0.1:19901", MetricsAddress: "0.0.0.0:19903"},
			want:      defaultReadinessPort,
		},
		{
			name: "metrics address colliding with a listener still shifts the default",
			listeners: []praxisv1alpha1.Listener{
				{Name: "http", Port: 8080},
				{Name: "https", Port: 19902},
			},
			admin: &praxisv1alpha1.Admin{MetricsAddress: "127.0.0.1:19902"},
			want:  defaultReadinessPort + 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spec := &praxisv1alpha1.ProxySpec{Listeners: tt.listeners, Admin: tt.admin}
			if got := readinessPort(spec); got != tt.want {
				t.Errorf("expected readiness port %d, got %d", tt.want, got)
			}
		})
	}
}

func TestRenderProxyConfig_IPv6BindAddress(t *testing.T) {
	t.Parallel()
	bindAddr := "::1"
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		Listeners: []praxisv1alpha1.Listener{{
			Name:         "http",
			Port:         8080,
			BindAddress:  &bindAddr,
			FilterChains: []string{},
		}},
	}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed nativeConfig
	if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	if parsed.Listeners[0].Address != "[::1]:8080" {
		t.Errorf("expected [::1]:8080, got %s", parsed.Listeners[0].Address)
	}
}

func TestRenderProxyConfig_ListenerTLS(t *testing.T) {
	t.Parallel()
	bindAddr := "10.0.0.1"
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		Listeners: []praxisv1alpha1.Listener{{
			Name:        "https",
			Port:        8443,
			BindAddress: &bindAddr,
			TLS:         &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: "gw-tls"}},
		}},
	}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed nativeConfig
	if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	listener := parsed.Listeners[0]
	if listener.Address != "10.0.0.1:8443" {
		t.Errorf("expected 10.0.0.1:8443, got %s", listener.Address)
	}
	if listener.TLS == nil {
		t.Fatal("expected TLS config")
	}
	// Pin the TLS wire format: the Praxis release pinned in
	// config/samples/proxy/proxy.yaml rejects a flat cert_path/key_path
	// pair on the listener's tls block ("unknown field `cert_path`,
	// expected one of `certificates`, ...") and crashes at startup, so
	// the certificate must render as the certificates list the runtime
	// loads. Verified against that release with a live, CA-verified
	// TLS request through a listener configured with this form.
	var raw map[string]any
	if err := yaml.Unmarshal([]byte(got.Config), &raw); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	rawListeners, ok := raw["listeners"].([]any)
	if !ok || len(rawListeners) < 1 {
		t.Fatalf("listeners = %#v, want at least one", raw["listeners"])
	}
	var https map[string]any
	for _, l := range rawListeners {
		listener, ok := l.(map[string]any)
		if !ok {
			continue
		}
		if listener["name"] == "https" {
			https = listener
		}
	}
	if https == nil {
		t.Fatalf("listeners = %#v, want one named https", raw["listeners"])
	}
	tlsBlock, ok := https["tls"].(map[string]any)
	if !ok {
		t.Fatalf("listener tls block = %#v, want an object", rawListeners[0])
	}
	certificates, ok := tlsBlock["certificates"].([]any)
	if !ok || len(certificates) != 1 {
		t.Fatalf("tls.certificates = %#v, want one entry", tlsBlock["certificates"])
	}
	certificate, ok := certificates[0].(map[string]any)
	if !ok {
		t.Fatalf("tls.certificates[0] = %#v, want an object", certificates[0])
	}
	if certificate["cert_path"] != "/etc/praxis/tls/https/tls.crt" {
		t.Errorf("tls.certificates[0].cert_path = %v, want /etc/praxis/tls/https/tls.crt", certificate["cert_path"])
	}
	if certificate["key_path"] != "/etc/praxis/tls/https/tls.key" {
		t.Errorf("tls.certificates[0].key_path = %v, want /etc/praxis/tls/https/tls.key", certificate["key_path"])
	}
}

func TestRenderProxyConfig_ReservedConfigKeys(t *testing.T) {
	t.Parallel()

	// inlineSpec returns a minimal valid spec whose single inline filter
	// carries the given raw JSON configuration.
	inlineSpec := func(config string) *praxisv1alpha1.ProxySpec {
		return &praxisv1alpha1.ProxySpec{
			Image: "ghcr.io/praxis-proxy/praxis:latest",
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "main",
				Filters: []praxisv1alpha1.FilterEntry{{
					Name: "rl",
					InlineFilter: &praxisv1alpha1.InlineFilter{
						Type:   "rate_limiter",
						Config: &runtime.RawExtension{Raw: []byte(config)},
					},
				}},
			}},
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"main"}}},
		}
	}

	// The inline Config is copied over the rendered filter entry, so
	// these keys would override or impersonate the fields the controller
	// renders from the typed spec — every controller-owned key must be
	// rejected, not just the ones the entry happens to set.
	for _, key := range []string{
		"name", "filter", "failure_mode", "conditions", "response_conditions", "config_path",
	} {
		t.Run("rejects inline config setting "+key, func(t *testing.T) {
			t.Parallel()
			config := fmt.Sprintf(`{%q:"evil"}`, key)
			_, err := renderProxyConfig(t.Context(), newRenderReader(t), inlineSpec(config), "default", "")
			if err == nil {
				t.Fatalf("inline config setting %q must be rejected", key)
			}
			if !strings.Contains(err.Error(), key) {
				t.Errorf("error must name the reserved key %q, got: %v", key, err)
			}
			if !strings.Contains(err.Error(), `"rl"`) {
				t.Errorf("error must name the filter entry, got: %v", err)
			}
		})
	}

	t.Run("names every offending key", func(t *testing.T) {
		t.Parallel()
		_, err := renderProxyConfig(t.Context(), newRenderReader(t),
			inlineSpec(`{"name":"evil","filter":"evil"}`), "default", "")
		if err == nil {
			t.Fatal("inline config setting reserved keys must be rejected")
		}
		for _, key := range []string{`"name"`, `"filter"`} {
			if !strings.Contains(err.Error(), key) {
				t.Errorf("error must name reserved key %s, got: %v", key, err)
			}
		}
	})

	t.Run("keeps flattening ordinary filter configuration keys", func(t *testing.T) {
		t.Parallel()
		got, err := renderProxyConfig(t.Context(), newRenderReader(t),
			inlineSpec(`{"requests_per_second":100,"burst":200}`), "default", "")
		if err != nil {
			t.Fatalf("ordinary configuration keys must keep flattening: %v", err)
		}
		var parsed nativeConfig
		if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		filter := parsed.FilterChains[0].Filters[0]
		if filter["name"] != "rl" || filter["filter"] != "rate_limiter" {
			t.Errorf("controller-rendered keys must stay authoritative, got: %v", filter)
		}
		if v, ok := filter["burst"]; !ok || v != float64(200) {
			t.Errorf("ordinary key must still be flattened, burst: %v", v)
		}
		if v, ok := filter["requests_per_second"]; !ok || v != float64(100) {
			t.Errorf("ordinary key must still be flattened, requests_per_second: %v", v)
		}
	})
}

func TestRenderProxyConfig_InlineFilter(t *testing.T) {
	t.Parallel()
	fmOpen := praxisv1alpha1.FailureModeOpen
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name: "main",
			Filters: []praxisv1alpha1.FilterEntry{{
				Name: "rl",
				InlineFilter: &praxisv1alpha1.InlineFilter{
					Type:   "rate_limiter",
					Config: &runtime.RawExtension{Raw: []byte(`{"requests_per_second":100,"burst":200}`)},
				},
				FailureMode: &fmOpen,
			}},
		}},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"main"}}},
	}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed nativeConfig
	if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	filter := parsed.FilterChains[0].Filters[0]
	if filter["filter"] != "rate_limiter" {
		t.Errorf("filter type: %v", filter["filter"])
	}
	if filter["failure_mode"] != "open" {
		t.Errorf("failure_mode: %v", filter["failure_mode"])
	}
	if v, ok := filter["requests_per_second"]; !ok || v != float64(100) {
		t.Errorf("requests_per_second: %v", v)
	}
	if v, ok := filter["burst"]; !ok || v != float64(200) {
		t.Errorf("burst: %v", v)
	}
}

func TestRenderProxyConfig_Clusters(t *testing.T) {
	t.Parallel()

	clusterSpec := func(clusters ...praxisv1alpha1.ProxyCluster) *praxisv1alpha1.ProxySpec {
		return &praxisv1alpha1.ProxySpec{
			Image:     "ghcr.io/praxis-proxy/praxis:latest",
			Clusters:  clusters,
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
		}
	}
	endpoints := func(addresses ...string) []praxisv1alpha1.ClusterEndpoint {
		out := make([]praxisv1alpha1.ClusterEndpoint, 0, len(addresses))
		for _, a := range addresses {
			out = append(out, praxisv1alpha1.ClusterEndpoint{Address: a})
		}
		return out
	}
	raw := func(config string) *runtime.RawExtension {
		return &runtime.RawExtension{Raw: []byte(config)}
	}
	renderClusters := func(t *testing.T, spec *praxisv1alpha1.ProxySpec) []map[string]any {
		t.Helper()
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var parsed nativeConfig
		if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		return parsed.Clusters
	}

	t.Run("renders typed fields and config in spec order", func(t *testing.T) {
		t.Parallel()
		spec := clusterSpec(
			praxisv1alpha1.ProxyCluster{
				Name: "summarizer",
				Endpoints: []praxisv1alpha1.ClusterEndpoint{
					{Address: "sim.poc.svc:8000"},
					{Address: "sim2.poc.svc:8000", Weight: new(int32(3)), Metadata: map[string]string{"tier": "b"},
						Priority: new(int32(1)), Zone: new("z1")},
				},
				HTTP: &praxisv1alpha1.ClusterHTTP{
					Authority:           &praxisv1alpha1.ClusterAuthority{Value: new("api.example.com")},
					ApplicationProtocol: new("openai_chat_completions"),
					ApplicationProvider: new("vllm"),
					InputModalities:     []praxisv1alpha1.InputModality{praxisv1alpha1.InputModalityText},
					Version:             new(praxisv1alpha1.HTTPVersionH2),
					BasePath:            new("/v1"),
				},
				TLS:                      &praxisv1alpha1.ClusterTLS{SNI: new("api.example.com"), Verify: new(false)},
				ConnectionTimeoutMs:      new(int32(1000)),
				TotalConnectionTimeoutMs: new(int32(2000)),
				IdleTimeoutMs:            new(int32(3000)),
				ReadTimeoutMs:            new(int32(300000)),
				WriteTimeoutMs:           new(int32(4000)),
				MaxConnections:           new(int32(100)),
				TrustedPrivateEndpoints:  []string{"sim.poc.svc"},
				Config:                   raw(`{"load_balancer_strategy":"least_connections"}`),
			},
			praxisv1alpha1.ProxyCluster{
				Name:      "bare",
				Endpoints: endpoints("bare:80"),
				HTTP:      &praxisv1alpha1.ClusterHTTP{Authority: &praxisv1alpha1.ClusterAuthority{From: new(praxisv1alpha1.AuthoritySourceEndpoint)}},
				TLS:       &praxisv1alpha1.ClusterTLS{},
			},
		)
		want := []map[string]any{
			{
				"name": "summarizer",
				"endpoints": []any{
					"sim.poc.svc:8000",
					map[string]any{"address": "sim2.poc.svc:8000", "weight": float64(3),
						"metadata": map[string]any{"tier": "b"}, "priority": float64(1), "zone": "z1"},
				},
				"http": map[string]any{
					"authority":            "api.example.com",
					"application_protocol": "openai_chat_completions",
					"application_provider": "vllm",
					"input_modalities":     []any{"text"},
					"version":              "h2",
					"base_path":            "/v1",
				},
				"tls":                         map[string]any{"sni": "api.example.com", "verify": false},
				"connection_timeout_ms":       float64(1000),
				"total_connection_timeout_ms": float64(2000),
				"idle_timeout_ms":             float64(3000),
				"read_timeout_ms":             float64(300000),
				"write_timeout_ms":            float64(4000),
				"max_connections":             float64(100),
				"trusted_private_endpoints":   []any{"sim.poc.svc"},
				"load_balancer_strategy":      "least_connections",
			},
			{
				"name":      "bare",
				"endpoints": []any{"bare:80"},
				"http":      map[string]any{"authority": map[string]any{"from": "endpoint"}},
				"tls":       map[string]any{},
			},
		}
		if got := renderClusters(t, spec); !reflect.DeepEqual(got, want) {
			t.Errorf("clusters = %#v, want %#v", got, want)
		}
	})

	t.Run("omits clusters when none are declared", func(t *testing.T) {
		t.Parallel()
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), clusterSpec(), "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(got.Config, "clusters:") {
			t.Errorf("config must not render a clusters key without spec clusters:\n%s", got.Config)
		}
	})

	t.Run("rejects config setting reserved keys", func(t *testing.T) {
		t.Parallel()
		spec := clusterSpec(praxisv1alpha1.ProxyCluster{
			Name:      "a",
			Endpoints: endpoints("a:80"),
			Config:    raw(`{"name":"b","endpoints":["b:80"],"read_timeout_ms":5,"health_check":{}}`),
		})
		_, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err == nil {
			t.Fatal("expected a reserved-key error")
		}
		for _, want := range []string{`cluster "a"`, `"name"`, `"endpoints"`, `"read_timeout_ms"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %s", err, want)
			}
		}
		if strings.Contains(err.Error(), "health_check") {
			t.Errorf("error %q must not reject the unreserved health_check key", err)
		}
	})

	t.Run("rejects file references", func(t *testing.T) {
		t.Parallel()
		spec := clusterSpec(praxisv1alpha1.ProxyCluster{
			Name:      "s3",
			Endpoints: endpoints("s3:443"),
			Config:    raw(`{"health_check":{"path":"praxis://files/ca"}}`),
		})
		_, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err == nil || !strings.Contains(err.Error(), `cluster "s3"`) || !strings.Contains(err.Error(), "not supported") {
			t.Fatalf("expected a file-reference error naming the cluster, got: %v", err)
		}
	})

	t.Run("cluster edits change the desired revision but not the startup revision", func(t *testing.T) {
		t.Parallel()
		before := clusterSpec(praxisv1alpha1.ProxyCluster{Name: "a", Endpoints: endpoints("a:80")})
		after := clusterSpec(praxisv1alpha1.ProxyCluster{Name: "a", Endpoints: endpoints("b:80")})

		revisions := func(spec *praxisv1alpha1.ProxySpec) (string, string) {
			rendered, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			desired, err := desiredRevision(spec, rendered.Config, rendered.TokenProjections)
			if err != nil {
				t.Fatalf("desired revision: %v", err)
			}
			startup, err := computeStartupRevision(spec)
			if err != nil {
				t.Fatalf("startup revision: %v", err)
			}
			return desired, startup
		}
		desiredBefore, startupBefore := revisions(before)
		desiredAfter, startupAfter := revisions(after)
		if desiredBefore == desiredAfter {
			t.Error("a cluster edit must change the desired revision")
		}
		if startupBefore != startupAfter {
			t.Error("a cluster edit must not change the startup revision (it hot reloads)")
		}
	})
}

func TestRewriteFileURIs(t *testing.T) {
	t.Parallel()

	t.Run("replaces a named reference", func(t *testing.T) {
		t.Parallel()
		config := map[string]any{"overlay_file": "praxis://files/routing-overlay"}
		resolve := func(name string, isRoot bool) (string, error) {
			if isRoot || name != "routing-overlay" {
				t.Fatalf("unexpected resolve call: name=%q isRoot=%v", name, isRoot)
			}
			return "/resolved/routing-overlay", nil
		}
		if err := rewriteFileURIs(config, resolve); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if config["overlay_file"] != "/resolved/routing-overlay" {
			t.Errorf("overlay_file = %v, want /resolved/routing-overlay", config["overlay_file"])
		}
	})

	t.Run("leaves a non-URI string untouched", func(t *testing.T) {
		t.Parallel()
		config := map[string]any{"upstream": "http://upstream:8080"}
		resolve := func(name string, isRoot bool) (string, error) {
			t.Fatalf("resolve should not be called for a non-praxis URI")
			return "", nil
		}
		if err := rewriteFileURIs(config, resolve); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if config["upstream"] != "http://upstream:8080" {
			t.Errorf("upstream = %v, want unchanged", config["upstream"])
		}
	})

	t.Run("resolves the bare root", func(t *testing.T) {
		t.Parallel()
		config := map[string]any{"dir": "praxis://files"}
		resolve := func(name string, isRoot bool) (string, error) {
			if !isRoot || name != "" {
				t.Fatalf("unexpected resolve call: name=%q isRoot=%v", name, isRoot)
			}
			return "/resolved/root", nil
		}
		if err := rewriteFileURIs(config, resolve); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if config["dir"] != "/resolved/root" {
			t.Errorf("dir = %v, want /resolved/root", config["dir"])
		}
	})

	t.Run("recurses into nested maps and slices", func(t *testing.T) {
		t.Parallel()
		config := map[string]any{
			"nested": map[string]any{
				"overlay_file": "praxis://files/nested-ref",
			},
			"list": []any{
				"praxis://files/list-ref",
				"http://upstream:8080",
			},
		}
		resolve := func(name string, isRoot bool) (string, error) {
			return "/resolved/" + name, nil
		}
		if err := rewriteFileURIs(config, resolve); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		nested, ok := config["nested"].(map[string]any)
		if !ok || nested["overlay_file"] != "/resolved/nested-ref" {
			t.Errorf("nested overlay_file = %v, want /resolved/nested-ref", config["nested"])
		}
		list, ok := config["list"].([]any)
		if !ok || list[0] != "/resolved/list-ref" || list[1] != "http://upstream:8080" {
			t.Errorf("list = %v, want resolved first element and unchanged second", config["list"])
		}
	})

	t.Run("returns an error for a malformed handled URI", func(t *testing.T) {
		t.Parallel()
		config := map[string]any{"overlay_file": "praxis://files/a/b"}
		resolve := func(name string, isRoot bool) (string, error) {
			t.Fatalf("resolve should not be called for a malformed URI")
			return "", nil
		}
		err := rewriteFileURIs(config, resolve)
		if err == nil {
			t.Fatal("expected an error for a malformed praxis file reference")
		}
	})
}

func TestRenderFilterEntry_InlineFiles(t *testing.T) {
	t.Parallel()

	t.Run("rewrites a keyed reference to its resolved path", func(t *testing.T) {
		t.Parallel()
		key := "overlay.yaml"
		entry := &praxisv1alpha1.FilterEntry{
			Name: "rl",
			InlineFilter: &praxisv1alpha1.InlineFilter{
				Type:   "rate_limiter",
				Config: &runtime.RawExtension{Raw: []byte(`{"overlay_file":"praxis://files/overlay"}`)},
				Files: []praxisv1alpha1.FileReference{{
					Name:      "overlay",
					SecretRef: &praxisv1alpha1.FileSourceRef{Name: "overlay-secret", Key: &key},
				}},
			},
		}
		rendered := &renderedConfig{PolicyDocuments: map[string]string{}, RenderedPolicies: map[types.NamespacedName]renderedPolicy{}}
		filter, err := renderFilterEntry(t.Context(), newRenderReader(t), entry, "default", "main", rendered)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want, err := filePath("main", "default", "overlay-secret", &key)
		if err != nil {
			t.Fatalf("filePath: %v", err)
		}
		if filter["overlay_file"] != want {
			t.Errorf("overlay_file = %v, want %v", filter["overlay_file"], want)
		}
	})

	t.Run("resolves a whole-source reference to the source directory", func(t *testing.T) {
		t.Parallel()
		entry := &praxisv1alpha1.FilterEntry{
			Name: "rl",
			InlineFilter: &praxisv1alpha1.InlineFilter{
				Type:   "rate_limiter",
				Config: &runtime.RawExtension{Raw: []byte(`{"overlay_dir":"praxis://files/overlay"}`)},
				Files: []praxisv1alpha1.FileReference{{
					Name:         "overlay",
					ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "overlay-cm"},
				}},
			},
		}
		rendered := &renderedConfig{PolicyDocuments: map[string]string{}, RenderedPolicies: map[types.NamespacedName]renderedPolicy{}}
		filter, err := renderFilterEntry(t.Context(), newRenderReader(t), entry, "default", "main", rendered)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want, err := filePath("main", "default", "overlay-cm", nil)
		if err != nil {
			t.Fatalf("filePath: %v", err)
		}
		if filter["overlay_dir"] != want {
			t.Errorf("overlay_dir = %v, want %v", filter["overlay_dir"], want)
		}
	})

	t.Run("errors when config references an undeclared file", func(t *testing.T) {
		t.Parallel()
		entry := &praxisv1alpha1.FilterEntry{
			Name: "rl",
			InlineFilter: &praxisv1alpha1.InlineFilter{
				Type:   "rate_limiter",
				Config: &runtime.RawExtension{Raw: []byte(`{"overlay_file":"praxis://files/missing"}`)},
			},
		}
		rendered := &renderedConfig{PolicyDocuments: map[string]string{}, RenderedPolicies: map[types.NamespacedName]renderedPolicy{}}
		_, err := renderFilterEntry(t.Context(), newRenderReader(t), entry, "default", "main", rendered)
		if err == nil {
			t.Fatal("expected error for undeclared file reference")
		}
		if !strings.Contains(err.Error(), "missing") {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("errors when config references the chain root but no files are declared", func(t *testing.T) {
		t.Parallel()
		entry := &praxisv1alpha1.FilterEntry{
			Name: "rl",
			InlineFilter: &praxisv1alpha1.InlineFilter{
				Type:   "rate_limiter",
				Config: &runtime.RawExtension{Raw: []byte(`{"dir":"praxis://files"}`)},
				// No Files declared: the chain-root form has nothing mounted
				// beneath it, so resolution must fail rather than publish a
				// config pointing at an unmounted directory (PR #137 item B).
			},
		}
		rendered := &renderedConfig{PolicyDocuments: map[string]string{}, RenderedPolicies: map[types.NamespacedName]renderedPolicy{}}
		_, err := renderFilterEntry(t.Context(), newRenderReader(t), entry, "default", "main", rendered)
		if err == nil {
			t.Fatal("expected error for chain-root reference with no declared files")
		}
		if !strings.Contains(err.Error(), "no files") {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("resolves the chain root when at least one file is declared", func(t *testing.T) {
		t.Parallel()
		entry := &praxisv1alpha1.FilterEntry{
			Name: "rl",
			InlineFilter: &praxisv1alpha1.InlineFilter{
				Type:   "rate_limiter",
				Config: &runtime.RawExtension{Raw: []byte(`{"dir":"praxis://files"}`)},
				Files: []praxisv1alpha1.FileReference{{
					Name:         "overlay",
					ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "overlay-cm"},
				}},
			},
		}
		rendered := &renderedConfig{PolicyDocuments: map[string]string{}, RenderedPolicies: map[types.NamespacedName]renderedPolicy{}}
		filter, err := renderFilterEntry(t.Context(), newRenderReader(t), entry, "default", "main", rendered)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := chainFilesRoot("main"); filter["dir"] != want {
			t.Errorf("dir = %v, want the chain files root %v", filter["dir"], want)
		}
	})

}

// projectionFor returns the projection with the given source, for assertion.
func projectionFor(projs []sourceProjection, source string) (sourceProjection, bool) {
	for _, p := range projs {
		if p.Source == source {
			return p, true
		}
	}
	return sourceProjection{}, false
}

func inlineFilesSpec(filters ...praxisv1alpha1.FilterEntry) *praxisv1alpha1.ProxySpec {
	return &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name:    "main",
			Filters: filters,
		}},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
}

// TestRenderProxyConfig_ChainProjections exercises the per-chain projection
// contract: dedup and the Secret/ConfigMap collision check span the whole chain,
// not a single filter's files list.
func TestRenderProxyConfig_ChainProjections(t *testing.T) {
	t.Parallel()

	inline := func(name, filterType, config string, files ...praxisv1alpha1.FileReference) praxisv1alpha1.FilterEntry {
		f := &praxisv1alpha1.InlineFilter{Type: filterType, Files: files}
		if config != "" {
			f.Config = &runtime.RawExtension{Raw: []byte(config)}
		}
		return praxisv1alpha1.FilterEntry{Name: name, InlineFilter: f}
	}

	t.Run("merges two filters referencing one configmap into a single projection", func(t *testing.T) {
		t.Parallel()
		spec := inlineFilesSpec(
			inline("a", "auth", "", praxisv1alpha1.FileReference{Name: "a", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "shared"}}),
			inline("b", "auth", "", praxisv1alpha1.FileReference{Name: "b", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "shared"}}),
		)
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got.Projections) != 1 {
			t.Fatalf("expected one projection for the shared source, got %d: %+v", len(got.Projections), got.Projections)
		}
		if got.Projections[0].Source != "shared" || got.Projections[0].Kind != sourceKindConfigMap {
			t.Errorf("unexpected projection: %+v", got.Projections[0])
		}
	})

	t.Run("rejects a cross-filter Secret and ConfigMap name collision", func(t *testing.T) {
		t.Parallel()
		spec := inlineFilesSpec(
			inline("a", "auth", "", praxisv1alpha1.FileReference{Name: "a", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "shared"}}),
			inline("b", "auth", "", praxisv1alpha1.FileReference{Name: "b", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "shared"}}),
		)
		_, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err == nil {
			t.Fatal("expected a collision error for a Secret and ConfigMap sharing a name in one chain")
		}
		if !strings.Contains(err.Error(), "collides") {
			t.Errorf("error does not describe the collision: %v", err)
		}
	})

	t.Run("merges multiple keyed refs to one source with sorted deduped keys", func(t *testing.T) {
		t.Parallel()
		kb, ka := "b", "a"
		spec := inlineFilesSpec(
			inline("f", "auth", "",
				praxisv1alpha1.FileReference{Name: "kb", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "creds", Key: &kb}},
				praxisv1alpha1.FileReference{Name: "ka", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "creds", Key: &ka}},
			),
		)
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		proj, ok := projectionFor(got.Projections, "creds")
		if !ok || len(got.Projections) != 1 {
			t.Fatalf("expected one projection for creds, got %+v", got.Projections)
		}
		if proj.WholeSource || !slices.Equal(proj.Keys, []string{"a", "b"}) {
			t.Errorf("expected sorted deduped keys [a b], got %+v", proj)
		}
	})

	t.Run("whole-source plus keyed ref to one source yields a single whole-source projection", func(t *testing.T) {
		t.Parallel()
		kx := "x"
		spec := inlineFilesSpec(
			inline("f", "auth", `{"dir":"praxis://files/w","file":"praxis://files/k"}`,
				praxisv1alpha1.FileReference{Name: "k", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "creds", Key: &kx}},
				praxisv1alpha1.FileReference{Name: "w", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "creds"}},
			),
		)
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		proj, ok := projectionFor(got.Projections, "creds")
		if !ok || len(got.Projections) != 1 || !proj.WholeSource {
			t.Fatalf("expected one whole-source projection for creds, got %+v", got.Projections)
		}
		var parsed nativeConfig
		if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		filter := parsed.FilterChains[0].Filters[0]
		wantDir, err := filePath("main", "default", "creds", nil)
		if err != nil {
			t.Fatalf("filePath dir: %v", err)
		}
		wantFile, err := filePath("main", "default", "creds", &kx)
		if err != nil {
			t.Fatalf("filePath file: %v", err)
		}
		if filter["dir"] != wantDir || filter["file"] != wantFile {
			t.Errorf("rewrite mismatch: dir=%v file=%v", filter["dir"], filter["file"])
		}
	})

	t.Run("wraps a malformed file URI error from a filter", func(t *testing.T) {
		t.Parallel()
		spec := inlineFilesSpec(
			inline("bad", "auth", `{"overlay_file":"praxis://files/a/b"}`),
		)
		_, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err == nil {
			t.Fatal("expected an error for a malformed file URI")
		}
		if !strings.Contains(err.Error(), "bad") {
			t.Errorf("error should name the offending filter: %v", err)
		}
	})

	t.Run("projects a declared file never referenced in config", func(t *testing.T) {
		t.Parallel()
		spec := inlineFilesSpec(
			inline("f", "auth", "", praxisv1alpha1.FileReference{Name: "unused", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "unused-cm"}}),
		)
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, ok := projectionFor(got.Projections, "unused-cm"); !ok || len(got.Projections) != 1 {
			t.Fatalf("expected the unreferenced declared file projected, got %+v", got.Projections)
		}
	})
}

func TestRenderProxyConfig_PolicyRef(t *testing.T) {
	t.Parallel()

	policyDocument := "apiVersion: policy.praxis.io/v1\nkind: PolicyEngine\ndocument: minimal"

	t.Run("explicit namespace", func(t *testing.T) {
		t.Parallel()
		fmClosed := praxisv1alpha1.FailureModeClosed
		spec := &praxisv1alpha1.ProxySpec{
			Image: "ghcr.io/praxis-proxy/praxis:latest",
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "policy-chain",
				Filters: []praxisv1alpha1.FilterEntry{{
					Name: "guardrails",
					Ref: &praxisv1alpha1.FilterReference{
						Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind,
						Namespace: "other-ns", Name: "my-policy",
					},
					FailureMode: &fmClosed,
				}},
			}},
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
		}
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "other-ns", Name: "my-policy"},
			Spec:       praxisv1alpha1.PolicySpec{Document: policyDocument},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var parsed nativeConfig
		if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		filter := parsed.FilterChains[0].Filters[0]
		if filter["filter"] != "policy" {
			t.Errorf("filter: %v", filter["filter"])
		}
		if filter["config_path"] != "/etc/praxis/policies/other-ns_my-policy.yaml" {
			t.Errorf("config_path: %v", filter["config_path"])
		}
		if got.PolicyDocuments["/etc/praxis/policies/other-ns_my-policy.yaml"] != policyDocument {
			t.Errorf("policy document collection: %v", got.PolicyDocuments)
		}
	})

	t.Run("defaults to proxy namespace", func(t *testing.T) {
		t.Parallel()
		spec := &praxisv1alpha1.ProxySpec{
			Image: "ghcr.io/praxis-proxy/praxis:latest",
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "chain",
				Filters: []praxisv1alpha1.FilterEntry{{
					Name: "p",
					Ref: &praxisv1alpha1.FilterReference{
						Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind,
						Name: "local-policy",
					},
				}},
			}},
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
		}
		// No filter config: only the structural keys render.
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "my-ns", Name: "local-policy"},
			Spec:       praxisv1alpha1.PolicySpec{Document: policyDocument},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), spec, "my-ns", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var parsed nativeConfig
		if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		filter := parsed.FilterChains[0].Filters[0]
		if filter["config_path"] != "/etc/praxis/policies/my-ns_local-policy.yaml" {
			t.Errorf("config_path: %v", filter["config_path"])
		}
		for _, key := range []string{"body_access", "llm", "context_meta"} {
			if _, ok := filter[key]; ok {
				t.Errorf("unset policy filter option %q must not render", key)
			}
		}
		if got.PolicyDocuments["/etc/praxis/policies/my-ns_local-policy.yaml"] != policyDocument {
			t.Errorf("policy document collection: %v", got.PolicyDocuments)
		}
	})
}

func TestRenderProxyConfig_PolicyFilterConfig(t *testing.T) {
	t.Parallel()

	readWrite := praxisv1alpha1.BodyAccessReadWrite
	initTimeout := int32(45)
	maxBuffer := int64(2097152)
	allowPrivateIdp := true
	requireProtocolMetadata := false
	maxRequestBytes := int64(1048576)
	provider := "openai"
	requireModel := true
	scope := "tenant-acme"
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name: "policy-chain",
			Filters: []praxisv1alpha1.FilterEntry{{
				Name: "guardrails",
				Ref: &praxisv1alpha1.FilterReference{
					Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind,
					Namespace: "other-ns", Name: "my-policy",
				},
			}},
		}},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	policy := &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "other-ns", Name: "my-policy"},
		Spec: praxisv1alpha1.PolicySpec{
			Document: "kind: policy-document",
			Filter: &praxisv1alpha1.PolicyFilterConfig{
				BodyAccess:              &readWrite,
				InitTimeoutSeconds:      &initTimeout,
				MaxBufferBytes:          &maxBuffer,
				AllowPrivateIdp:         &allowPrivateIdp,
				TrustedPrivateEndpoints: []string{"internal.example.com"},
				RequireProtocolMetadata: &requireProtocolMetadata,
				LLM: &praxisv1alpha1.PolicyLLMOptions{
					MaxRequestBytes: &maxRequestBytes,
					PromoteParams:   []string{"model", "route"},
					Provider:        &provider,
					RequireModel:    &requireModel,
				},
				ContextHeaders: map[string]string{"agent.conversation_id": "x-praxis-conversation"},
				ContextMeta: &praxisv1alpha1.PolicyContextMeta{
					Tags:       []string{"production"},
					Scope:      &scope,
					Properties: map[string]string{"tier": "gold"},
				},
			},
		},
	}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed nativeConfig
	if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	filter := parsed.FilterChains[0].Filters[0]
	if filter["body_access"] != "read_write" {
		t.Errorf("body_access: %v", filter["body_access"])
	}
	if filter["init_timeout_secs"] != float64(45) {
		t.Errorf("init_timeout_secs: %v", filter["init_timeout_secs"])
	}
	if filter["max_buffer_bytes"] != float64(2097152) {
		t.Errorf("max_buffer_bytes: %v", filter["max_buffer_bytes"])
	}
	if filter["allow_private_idp"] != true {
		t.Errorf("allow_private_idp: %v", filter["allow_private_idp"])
	}
	if filter["require_protocol_metadata"] != false {
		t.Errorf("require_protocol_metadata: %v", filter["require_protocol_metadata"])
	}
	if v, ok := filter["trusted_private_endpoints"]; !ok || fmt.Sprint(v) != "[internal.example.com]" {
		t.Errorf("trusted_private_endpoints: %v", v)
	}
	llm, ok := filter["llm"].(map[string]any)
	if !ok {
		t.Fatalf("llm: %v", filter["llm"])
	}
	if llm["max_request_bytes"] != float64(1048576) {
		t.Errorf("llm.max_request_bytes: %v", llm["max_request_bytes"])
	}
	if llm["provider"] != "openai" {
		t.Errorf("llm.provider: %v", llm["provider"])
	}
	if llm["require_model"] != true {
		t.Errorf("llm.require_model: %v", llm["require_model"])
	}
	if v, ok := llm["promote_params"]; !ok || fmt.Sprint(v) != "[model route]" {
		t.Errorf("llm.promote_params: %v", v)
	}
	if v, ok := filter["context_headers"].(map[string]any); !ok || v["agent.conversation_id"] != "x-praxis-conversation" {
		t.Errorf("context_headers: %v", filter["context_headers"])
	}
	meta, ok := filter["context_meta"].(map[string]any)
	if !ok {
		t.Fatalf("context_meta: %v", filter["context_meta"])
	}
	if meta["scope"] != "tenant-acme" {
		t.Errorf("context_meta.scope: %v", meta["scope"])
	}
	if v, ok := meta["tags"].([]any); !ok || len(v) != 1 || v[0] != "production" {
		t.Errorf("context_meta.tags: %v", meta["tags"])
	}
	if v, ok := meta["properties"].(map[string]any); !ok || v["tier"] != "gold" {
		t.Errorf("context_meta.properties: %v", meta["properties"])
	}
	// The filter config sits flat under the filter entry, not nested
	// under a config wrapper.
	if _, ok := filter["config"]; ok {
		t.Errorf("policy filter config must be flat, found config wrapper: %v", filter["config"])
	}
}

func TestRenderProxyConfig_PolicyDocumentCollection(t *testing.T) {
	t.Parallel()
	firstDocument := "kind: first"
	secondDocument := "kind: second"
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name: "shared",
			// The same policy referenced twice collects one document;
			// a second policy from another namespace collects its own.
			Filters: []praxisv1alpha1.FilterEntry{
				{Name: "guardrails-a", Ref: &praxisv1alpha1.FilterReference{
					Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "shared-policy",
				}},
				{Name: "guardrails-b", Ref: &praxisv1alpha1.FilterReference{
					Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "shared-policy",
				}},
			},
		}, {
			Name: "cross-ns",
			Filters: []praxisv1alpha1.FilterEntry{
				{Name: "guardrails-c", Ref: &praxisv1alpha1.FilterReference{
					Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind,
					Namespace: "other-ns", Name: "remote-policy",
				}},
			},
		}},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	reader := newRenderReader(t,
		&praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "shared-policy"},
			Spec:       praxisv1alpha1.PolicySpec{Document: firstDocument},
		},
		&praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "other-ns", Name: "remote-policy"},
			Spec:       praxisv1alpha1.PolicySpec{Document: secondDocument},
		},
	)
	got, err := renderProxyConfig(t.Context(), reader, spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := map[string]string{
		"/etc/praxis/policies/default_shared-policy.yaml":  firstDocument,
		"/etc/praxis/policies/other-ns_remote-policy.yaml": secondDocument,
	}
	if len(got.PolicyDocuments) != len(want) {
		t.Fatalf("policy documents = %v, want exactly %v", got.PolicyDocuments, want)
	}
	for docPath, document := range want {
		if got.PolicyDocuments[docPath] != document {
			t.Errorf("policy document %q = %q, want %q", docPath, got.PolicyDocuments[docPath], document)
		}
	}
}

func TestPolicyDocumentKey(t *testing.T) {
	t.Parallel()

	got := policyDocumentKey("other-ns", "my-policy")
	if want := "other-ns_my-policy.yaml"; got != want {
		t.Errorf("policyDocumentKey() = %q, want %q", got, want)
	}
	if strings.Contains(got, "/") {
		t.Errorf("policyDocumentKey() = %q must be a valid ConfigMap key (no %q)", got, "/")
	}
	// The key is path.Base of the rendered config_path, so a mounted
	// ConfigMap under policyMountPath presents the file the filter reads.
	if base := path.Base(policyConfigPath("other-ns", "my-policy")); base != got {
		t.Errorf("path.Base(config_path) = %q, want the document key %q", base, got)
	}
}

func TestPolicyDocumentKeys_LengthBound(t *testing.T) {
	t.Parallel()
	namespace, chain := strings.Repeat("n", 63), strings.Repeat("c", 63)
	for _, tc := range []struct {
		name   string
		prefix string
		key    func(string) string
	}{
		{"shared", namespace + "_", func(name string) string { return policyDocumentKey(namespace, name) }},
		{"per-chain", chain + "_" + namespace + "_", func(name string) string { return policyDocumentKeyForChain(chain, namespace, name) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, length := range []int{10, 253 - len(tc.prefix) - len(".yaml"), 254 - len(tc.prefix) - len(".yaml"), 253} {
				name := strings.Repeat("p", length-1) + "a"
				got := tc.key(name)
				if errs := validation.IsConfigMapKey(got); len(errs) != 0 {
					t.Errorf("name length %d: invalid ConfigMap key of length %d: %v", length, len(got), errs)
				}
				if want := tc.prefix + name + ".yaml"; len(want) <= 253 && got != want {
					t.Errorf("short key changed: got %q, want %q", got, want)
				}
				if got != tc.key(name) {
					t.Error("key is not deterministic")
				}
				if other := tc.key(strings.Repeat("p", length-1) + "b"); got == other {
					t.Error("names differing at the last character share a key")
				}
			}
		})
	}
}

func TestRenderProxyConfig_LongPolicyName(t *testing.T) {
	t.Parallel()
	namespace, chain := strings.Repeat("n", 63), strings.Repeat("c", 63)
	name := strings.Repeat("p", 253)
	for _, withFiles := range []bool{false, true} {
		t.Run(fmt.Sprintf("files=%t", withFiles), func(t *testing.T) {
			policy := &praxisv1alpha1.Policy{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
				Spec:       praxisv1alpha1.PolicySpec{Document: "kind: plain\n"},
			}
			key := policyDocumentKey(namespace, name)
			if withFiles {
				policy.Spec.Document = "file: praxis://files/keys\n"
				policy.Spec.Files = []praxisv1alpha1.FileReference{{Name: "keys", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "source"}}}
				key = policyDocumentKeyForChain(chain, namespace, name)
			}
			spec := &praxisv1alpha1.ProxySpec{
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{Name: chain, Filters: []praxisv1alpha1.FilterEntry{{
					Name: "guard", Ref: &praxisv1alpha1.FilterReference{Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: name},
				}}}},
				Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
			}
			got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), spec, namespace, "")
			if err != nil {
				t.Fatal(err)
			}
			var config nativeConfig
			if err := yaml.Unmarshal([]byte(got.Config), &config); err != nil {
				t.Fatal(err)
			}
			wantPath := "/etc/praxis/policies/" + key
			if config.FilterChains[0].Filters[0]["config_path"] != wantPath {
				t.Errorf("config_path = %v, want %q", config.FilterChains[0].Filters[0]["config_path"], wantPath)
			}
			if _, ok := got.PolicyDocuments[wantPath]; !ok || len(got.PolicyDocuments) != 1 {
				t.Errorf("policy documents must contain exactly %q: %v", wantPath, got.PolicyDocuments)
			}
			if errs := validation.IsConfigMapKey(path.Base(wantPath)); len(errs) != 0 {
				t.Errorf("invalid mounted document filename: %v", errs)
			}
		})
	}
}

func TestRenderProxyConfig_CrossNamespacePolicyDocumentErrors(t *testing.T) {
	t.Parallel()
	for _, document := range []string{"invalid: [", "file: praxis://files/missing", "root: praxis://files"} {
		t.Run(document, func(t *testing.T) {
			policy := &praxisv1alpha1.Policy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "shared-policies", Name: "guard"},
				Spec:       praxisv1alpha1.PolicySpec{Document: document},
			}
			spec := &praxisv1alpha1.ProxySpec{
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{Name: "main", Filters: []praxisv1alpha1.FilterEntry{
					{Name: "inline", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "auth", Files: []praxisv1alpha1.FileReference{{
						Name: "keys", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "source"},
					}}}},
					{Name: "guard", Ref: &praxisv1alpha1.FilterReference{Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Namespace: policy.Namespace, Name: policy.Name}},
				}}},
				Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
			}
			_, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), spec, "default", "")
			if err == nil {
				t.Fatal("expected an invalid policy document error")
			}
			if !strings.Contains(err.Error(), "shared-policies/guard") || strings.Contains(err.Error(), "default/guard") {
				t.Errorf("error must identify the Policy's namespace: %v", err)
			}
			if strings.Contains(err.Error(), `filter chain "main" declares no files`) {
				t.Errorf("error incorrectly claims the entire chain has no files: %v", err)
			}
		})
	}
}

// TestRenderProxyConfig_PolicyAcrossChainsSingleKey pins that one policy
// referenced from two different chains collects a single document key —
// documents are per-proxy, not per-chain (Task 1E-i).
func TestRenderProxyConfig_PolicyAcrossChainsSingleKey(t *testing.T) {
	t.Parallel()
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{
			{Name: "a", Filters: []praxisv1alpha1.FilterEntry{{
				Name: "p", Ref: &praxisv1alpha1.FilterReference{
					Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "shared-policy",
				},
			}}},
			{Name: "b", Filters: []praxisv1alpha1.FilterEntry{{
				Name: "p", Ref: &praxisv1alpha1.FilterReference{
					Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "shared-policy",
				},
			}}},
		},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	reader := newRenderReader(t, &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "shared-policy"},
		Spec:       praxisv1alpha1.PolicySpec{Document: "kind: shared"},
	})
	got, err := renderProxyConfig(t.Context(), reader, spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got.PolicyDocuments) != 1 {
		t.Fatalf("policy documents = %v, want exactly one key for the shared policy", got.PolicyDocuments)
	}
	if _, ok := got.PolicyDocuments["/etc/praxis/policies/default_shared-policy.yaml"]; !ok {
		t.Errorf("policy documents = %v, want the flat-keyed shared policy path", got.PolicyDocuments)
	}
}

func TestRenderProxyConfig_PolicyLookupError(t *testing.T) {
	t.Parallel()
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name: "chain",
			Filters: []praxisv1alpha1.FilterEntry{{
				Name: "guardrails",
				Ref: &praxisv1alpha1.FilterReference{
					Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind,
					Namespace: "other-ns", Name: "missing-policy",
				},
			}},
		}},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	// The referenced Policy is absent from the reader, so the render
	// fails with the lookup error.
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err == nil {
		t.Fatalf("expected a policy lookup error, got config %q", got.Config)
	}
	if !strings.Contains(err.Error(), "resolve policy other-ns/missing-policy") {
		t.Errorf("error should name the unresolved policy: %v", err)
	}
	if !apierrors.IsNotFound(err) {
		t.Errorf("lookup error should preserve the not-found cause: %v", err)
	}
	if !strings.Contains(err.Error(), "chain \"chain\" filter \"guardrails\"") {
		t.Errorf("error should name the referencing filter entry: %v", err)
	}
}

func policyFileRefSpec(policyNS string) *praxisv1alpha1.ProxySpec {
	ref := &praxisv1alpha1.FilterReference{
		Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "guard",
	}
	if policyNS != "" {
		ref.Namespace = policyNS
	}
	return &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name:    "main",
			Filters: []praxisv1alpha1.FilterEntry{{Name: "guard", Ref: ref}},
		}},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
}

func TestRenderProxyConfig_PolicyFiles(t *testing.T) {
	t.Parallel()

	t.Run("rewrites a document file URI and projects the source", func(t *testing.T) {
		t.Parallel()
		key := "api-keys.json"
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "engine_settings:\n  key_file: praxis://files/keys\n",
				Files: []praxisv1alpha1.FileReference{{
					Name: "keys", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys", Key: &key},
				}},
			},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec(""), "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		wantPath, err := filePath("main", "default", "api-keys", &key)
		if err != nil {
			t.Fatalf("filePath: %v", err)
		}
		doc := got.PolicyDocuments["/etc/praxis/policies/main_default_guard.yaml"]
		if !strings.Contains(doc, wantPath) {
			t.Errorf("published document should contain the resolved path %q; got %q", wantPath, doc)
		}
		if strings.Contains(doc, "praxis://files") {
			t.Errorf("published document still contains an unresolved URI: %q", doc)
		}
		// The stored Policy spec.document is untouched; only the published copy
		// is rewritten.
		if !strings.Contains(policy.Spec.Document, "praxis://files/keys") {
			t.Errorf("stored policy document must not be mutated: %q", policy.Spec.Document)
		}
		proj, ok := projectionFor(got.Projections, "api-keys")
		if !ok || len(got.Projections) != 1 {
			t.Fatalf("expected one projection for the policy source, got %+v", got.Projections)
		}
		if proj.Kind != sourceKindSecret || !slices.Equal(proj.RequiredKeys, []string{key}) {
			t.Errorf("unexpected projection: %+v", proj)
		}
	})

	t.Run("cross-namespace policy declaring files is unresolved", func(t *testing.T) {
		t.Parallel()
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "other-ns", Name: "guard"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "engine_settings:\n  key_file: praxis://files/keys\n",
				Files: []praxisv1alpha1.FileReference{{
					Name: "keys", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys"},
				}},
			},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec("other-ns"), "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got.UnresolvedRefs) != 1 {
			t.Fatalf("expected one unresolved ref for the cross-namespace policy, got %+v", got.UnresolvedRefs)
		}
		if !strings.Contains(got.UnresolvedRefs[0], "other-ns/guard") {
			t.Errorf("unresolved message should name the policy ns/name: %q", got.UnresolvedRefs[0])
		}
		if len(got.Projections) != 0 {
			t.Errorf("cross-namespace policy files must not be projected: %+v", got.Projections)
		}
	})

	t.Run("cross-namespace policy without files renders unchanged", func(t *testing.T) {
		t.Parallel()
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "other-ns", Name: "guard"},
			Spec:       praxisv1alpha1.PolicySpec{Document: "kind: plain"},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec("other-ns"), "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got.UnresolvedRefs) != 0 || len(got.Projections) != 0 {
			t.Errorf("no-files cross-namespace policy must not regress: unresolved=%+v projections=%+v",
				got.UnresolvedRefs, got.Projections)
		}
		if got.PolicyDocuments["/etc/praxis/policies/other-ns_guard.yaml"] != "kind: plain" {
			t.Errorf("document should be stored unchanged: %q",
				got.PolicyDocuments["/etc/praxis/policies/other-ns_guard.yaml"])
		}
	})

	t.Run("undeclared file URI in the document is a render error", func(t *testing.T) {
		t.Parallel()
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "engine_settings:\n  key_file: praxis://files/missing\n",
				Files: []praxisv1alpha1.FileReference{{
					Name: "keys", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys"},
				}},
			},
		}
		_, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec(""), "default", "")
		if err == nil {
			t.Fatal("expected a render error for an undeclared file URI in the policy document")
		}
		if !strings.Contains(err.Error(), "missing") {
			t.Errorf("error should name the undeclared file: %v", err)
		}
	})

	t.Run("an inline filter and a policy sharing one source yield a single projection", func(t *testing.T) {
		t.Parallel()
		// Both the inline filter and the same-namespace policy reference Secret
		// "shared" in chain "main". Projecting them independently would emit two
		// projections for one source and build a Deployment with duplicate
		// volume names and mount paths, which Kubernetes rejects.
		spec := &praxisv1alpha1.ProxySpec{
			Image: "ghcr.io/praxis-proxy/praxis:latest",
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "main",
				Filters: []praxisv1alpha1.FilterEntry{
					{Name: "inline", InlineFilter: &praxisv1alpha1.InlineFilter{
						Type: "auth",
						Files: []praxisv1alpha1.FileReference{{
							Name: "a", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "shared"},
						}},
					}},
					{Name: "guard", Ref: &praxisv1alpha1.FilterReference{
						Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "guard",
					}},
				},
			}},
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
		}
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "engine_settings:\n  f: praxis://files/keys\n",
				Files: []praxisv1alpha1.FileReference{{
					Name: "keys", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "shared"},
				}},
			},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got.Projections) != 1 {
			t.Fatalf("inline and policy share one source but got %d projections: %+v", len(got.Projections), got.Projections)
		}
		if got.Projections[0].Source != "shared" || got.Projections[0].Kind != sourceKindSecret {
			t.Errorf("unexpected merged projection: %+v", got.Projections[0])
		}
	})

	t.Run("a policy referenced twice in one chain shares one copy", func(t *testing.T) {
		t.Parallel()
		spec := policyFileRefSpec("")
		spec.FilterChains[0].Filters = append(spec.FilterChains[0].Filters, praxisv1alpha1.FilterEntry{
			Name: "guard-2",
			Ref: &praxisv1alpha1.FilterReference{
				Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "guard",
			},
		})
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "engine_settings:\n  key_file: praxis://files/keys\n",
				Files: []praxisv1alpha1.FileReference{{
					Name: "keys", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys"},
				}},
			},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got.PolicyDocuments) != 1 {
			t.Errorf("expected one shared policy document, got %+v", got.PolicyDocuments)
		}
		if len(got.Projections) != 1 {
			t.Errorf("expected one shared projection, got %+v", got.Projections)
		}
	})
}

func TestRenderProxyConfig_PolicyDocumentScalars(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, scalar, tag, value string
	}{
		{name: "boolean-like string", scalar: "on", tag: "!!str", value: "on"},
		{name: "large integer", scalar: "9007199254740993", tag: "!!int", value: "9007199254740993"},
		{name: "quoted number", scalar: `"9007199254740993"`, tag: "!!str", value: "9007199254740993"},
		{name: "boolean", scalar: "true", tag: "!!bool", value: "true"},
		{name: "null", scalar: "null", tag: "!!null", value: "null"},
		{name: "precise decimal", scalar: "0.1234567890123456789", tag: "!!float", value: "0.1234567890123456789"},
		{name: "timestamp", scalar: "2026-12-07T09:10:11Z", tag: "!!timestamp", value: "2026-12-07T09:10:11Z"},
		{name: "explicit string", scalar: "!!str on", tag: "!!str", value: "on"},
	} {
		t.Run("preserves "+tc.name+" while rewriting files", func(t *testing.T) {
			t.Parallel()
			document := "name: " + tc.scalar + "\nfile: praxis://files/keys\n"
			policy := &praxisv1alpha1.Policy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
				Spec: praxisv1alpha1.PolicySpec{
					Document: document,
					Files: []praxisv1alpha1.FileReference{{
						Name: "keys", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys"},
					}},
				},
			}
			got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec(""), "default", "")
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			published := got.PolicyDocuments["/etc/praxis/policies/main_default_guard.yaml"]
			var doc yamlv3.Node
			if err := yamlv3.Unmarshal([]byte(published), &doc); err != nil {
				t.Fatalf("parse published document: %v", err)
			}
			if len(doc.Content) != 1 || doc.Content[0].Kind != yamlv3.MappingNode {
				t.Fatalf("expected a mapping, got %q", published)
			}
			values := map[string]*yamlv3.Node{}
			for i := 0; i < len(doc.Content[0].Content); i += 2 {
				values[doc.Content[0].Content[i].Value] = doc.Content[0].Content[i+1]
			}
			name := values["name"]
			if name == nil || name.Tag != tc.tag || name.Value != tc.value {
				t.Errorf("unrelated scalar changed: want %s %q; published %q", tc.tag, tc.value, published)
			}
			file := values["file"]
			wantPath := "/var/run/praxis/filter-chains/main/files/default/api-keys"
			if file == nil || file.Tag != "!!str" || file.Value != wantPath {
				t.Errorf("file URI was not resolved to %q: %q", wantPath, published)
			}
			if policy.Spec.Document != document {
				t.Errorf("stored policy document changed: %q", policy.Spec.Document)
			}
		})
	}

	t.Run("rewrites nested string values and scalar aliases but preserves keys", func(t *testing.T) {
		t.Parallel()
		document := `&key praxis://files/keys: unchanged
nested:
  - *key
  - source: &root praxis://files
? *root
: root-key
alias: *root
literal: prefix praxis://files/keys
`
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: document,
				Files: []praxisv1alpha1.FileReference{{
					Name: "keys", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys"},
				}},
			},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec(""), "default", "")
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		published := got.PolicyDocuments["/etc/praxis/policies/main_default_guard.yaml"]
		var decoded map[string]any
		if err := yamlv3.Unmarshal([]byte(published), &decoded); err != nil {
			t.Fatalf("parse published document: %v", err)
		}
		root := "/var/run/praxis/filter-chains/main/files"
		want := map[string]any{
			"praxis://files/keys": "unchanged",
			"nested":              []any{root + "/default/api-keys", map[string]any{"source": root}},
			"praxis://files":      "root-key",
			"alias":               root,
			"literal":             "prefix praxis://files/keys",
		}
		if !reflect.DeepEqual(decoded, want) {
			t.Errorf("unexpected rewritten document: got %#v; want %#v", decoded, want)
		}
		if policy.Spec.Document != document {
			t.Errorf("stored policy document changed: %q", policy.Spec.Document)
		}
	})

}

// TestRenderProxyConfig_PolicyFileURIValidation covers two Task 1E-ii review
// findings: a policy that declares no files must still have its document's file
// URIs validated (removing the declarations is a render error, not a silent
// unresolved publication), and a file-referencing policy shared by two chains
// must render per chain rather than reuse the first chain's file root.
func TestRenderProxyConfig_PolicyFileURIValidation(t *testing.T) {
	t.Parallel()

	policyRef := func() *praxisv1alpha1.FilterReference {
		return &praxisv1alpha1.FilterReference{
			Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "guard",
		}
	}

	t.Run("a file URI in a document without declared files is a render error", func(t *testing.T) {
		t.Parallel()
		// Removing spec.files while leaving a praxis://files URI in the document
		// must not publish the unresolved URI with ResolvedRefs=True: the URI
		// cannot resolve to a mount, so it is a render error.
		spec := &praxisv1alpha1.ProxySpec{
			Image: "ghcr.io/praxis-proxy/praxis:latest",
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "main", Filters: []praxisv1alpha1.FilterEntry{{Name: "guard", Ref: policyRef()}},
			}},
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
		}
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
			Spec:       praxisv1alpha1.PolicySpec{Document: "engine_settings:\n  key_file: praxis://files/keys\n"},
		}
		_, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), spec, "default", "")
		if err == nil {
			t.Fatal("expected a render error for a file URI in a policy that declares no files")
		}
		if !strings.Contains(err.Error(), "keys") {
			t.Errorf("error should name the undeclared file: %v", err)
		}
	})

	t.Run("a file-referencing policy shared by two chains renders per chain", func(t *testing.T) {
		t.Parallel()
		// Both chains reference the same policy, whose document uses the bare
		// chain-root URI. Each chain must publish its own document resolving to
		// its own root and project the source into its own chain — not reuse the
		// first chain's root for the second.
		spec := &praxisv1alpha1.ProxySpec{
			Image: "ghcr.io/praxis-proxy/praxis:latest",
			FilterChains: []praxisv1alpha1.ProxyFilterChain{
				{Name: "a", Filters: []praxisv1alpha1.FilterEntry{{Name: "guard", Ref: policyRef()}}},
				{Name: "b", Filters: []praxisv1alpha1.FilterEntry{{Name: "guard", Ref: policyRef()}}},
			},
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
		}
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "engine_settings:\n  dir: praxis://files\n",
				Files: []praxisv1alpha1.FileReference{{
					Name: "keys", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys"},
				}},
			},
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		docA := got.PolicyDocuments["/etc/praxis/policies/a_default_guard.yaml"]
		docB := got.PolicyDocuments["/etc/praxis/policies/b_default_guard.yaml"]
		if docA == "" || docB == "" {
			t.Fatalf("expected a per-chain document for each chain, got %v", got.PolicyDocuments)
		}
		if !strings.Contains(docA, chainFilesRoot("a")) || strings.Contains(docA, chainFilesRoot("b")) {
			t.Errorf("chain a's document must point at chain a's root only: %q", docA)
		}
		if !strings.Contains(docB, chainFilesRoot("b")) || strings.Contains(docB, chainFilesRoot("a")) {
			t.Errorf("chain b's document must point at chain b's root only: %q", docB)
		}
		var chains []string
		for _, p := range got.Projections {
			if p.Source == "api-keys" {
				chains = append(chains, p.Chain)
			}
		}
		slices.Sort(chains)
		if !slices.Equal(chains, []string{"a", "b"}) {
			t.Errorf("source must project into both chains, got projections for %v", chains)
		}
	})
}

func TestRenderProxyConfig_Conditions(t *testing.T) {
	t.Parallel()
	apiPrefix := "/api"
	healthPath := "/healthz"
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name: "conditioned",
			Conditions: []praxisv1alpha1.RequestCondition{{
				When: &praxisv1alpha1.RequestMatch{
					PathPrefix: &apiPrefix,
					Methods:    []string{"POST"},
					Headers:    map[string]string{"x-tenant": "acme"},
				},
			}},
			Filters: []praxisv1alpha1.FilterEntry{{
				Name:         "f",
				InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"},
				Conditions: []praxisv1alpha1.RequestCondition{{
					Unless: &praxisv1alpha1.RequestMatch{
						Path:           &healthPath,
						HeadersPresent: []string{"x-bypass"},
					},
				}},
				ResponseConditions: []praxisv1alpha1.ResponseCondition{{
					When: &praxisv1alpha1.ResponseMatch{
						Status:  []int32{200, 201},
						Headers: map[string]string{"content-type": "application/json"},
					},
				}},
			}},
		}},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed nativeConfig
	if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	chain := parsed.FilterChains[0]
	if len(chain.Conditions) != 1 {
		t.Fatalf("expected 1 chain condition, got %d", len(chain.Conditions))
	}
	when := chain.Conditions[0]["when"].(map[string]any)
	if when["path_prefix"] != "/api" {
		t.Errorf("path_prefix: %v", when["path_prefix"])
	}

	filter := chain.Filters[0]
	filterConds := filter["conditions"].([]any)
	if len(filterConds) != 1 {
		t.Fatalf("expected 1 filter condition, got %d", len(filterConds))
	}
	respConds := filter["response_conditions"].([]any)
	if len(respConds) != 1 {
		t.Fatalf("expected 1 response condition, got %d", len(respConds))
	}
}

func TestRenderProxyConfig_UpstreamMatch(t *testing.T) {
	t.Parallel()
	appProto := "openai_chat_completions"
	appProvider := "openai"
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name: "chain",
			Conditions: []praxisv1alpha1.RequestCondition{{
				When: &praxisv1alpha1.RequestMatch{
					BoundUpstream: &praxisv1alpha1.SelectedUpstreamMatch{
						ApplicationProtocol: &appProto,
						ApplicationProvider: &appProvider,
					},
				},
			}},
			Filters: []praxisv1alpha1.FilterEntry{{
				Name:         "f",
				InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"},
			}},
		}},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed nativeConfig
	if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	when := parsed.FilterChains[0].Conditions[0]["when"].(map[string]any)
	upstream := when["bound_upstream"].(map[string]any)
	if upstream["application_protocol"] != "openai_chat_completions" {
		t.Errorf("application_protocol: %v", upstream["application_protocol"])
	}
	if upstream["application_provider"] != "openai" {
		t.Errorf("application_provider: %v", upstream["application_provider"])
	}
}

func TestRenderProxyConfig_FilterChainRefs(t *testing.T) {
	t.Parallel()
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{
			{Name: "a", Filters: []praxisv1alpha1.FilterEntry{{Name: "f", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}}}},
			{Name: "b", Filters: []praxisv1alpha1.FilterEntry{{Name: "g", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "access_log"}}}},
		},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"a", "b"}}},
	}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed nativeConfig
	if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	listener := parsed.Listeners[0]
	if len(listener.FilterChains) != 2 || listener.FilterChains[0] != "a" || listener.FilterChains[1] != "b" {
		t.Errorf("filter_chains: %v", listener.FilterChains)
	}
}

func TestRenderProxyConfig_UnsupportedFilterRef(t *testing.T) {
	t.Parallel()
	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name: "chain",
			Filters: []praxisv1alpha1.FilterEntry{{
				Name: "unknown",
				Ref: &praxisv1alpha1.FilterReference{
					Group: "other.io",
					Kind:  "CustomFilter",
					Name:  "my-filter",
				},
			}},
		}},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
	}
	_, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err == nil {
		t.Fatal("expected error for unsupported filter reference")
	}
	if !strings.Contains(err.Error(), "unsupported filter") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestClusterPrimaryIPFamily verifies the controller reads the pod
// network's primary family from the default/kubernetes Service — the
// same signal the kubelet and cluster tooling rely on. A missing
// Service or missing families must yield the unknown family rather
// than an error, so environments without the Service (some API
// servers) keep the family-agnostic readiness behavior.
func TestClusterPrimaryIPFamily(t *testing.T) {
	t.Parallel()

	newServiceReader := func(t *testing.T, objects ...client.Object) client.Reader {
		t.Helper()
		scheme := runtime.NewScheme()
		if err := corev1.AddToScheme(scheme); err != nil {
			t.Fatalf("build scheme: %v", err)
		}
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	}
	kubernetesService := func(families ...corev1.IPFamily) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"},
			Spec:       corev1.ServiceSpec{IPFamilies: families},
		}
	}

	t.Run("reads the first family of default/kubernetes", func(t *testing.T) {
		t.Parallel()
		reader := newServiceReader(t, kubernetesService(corev1.IPv4Protocol, corev1.IPv6Protocol))
		got, err := clusterPrimaryIPFamily(t.Context(), reader)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != corev1.IPv4Protocol {
			t.Errorf("expected the first family IPv4, got %q", got)
		}
	})

	t.Run("reports IPv6 for IPv6-primary clusters", func(t *testing.T) {
		t.Parallel()
		reader := newServiceReader(t, kubernetesService(corev1.IPv6Protocol))
		got, err := clusterPrimaryIPFamily(t.Context(), reader)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != corev1.IPv6Protocol {
			t.Errorf("expected IPv6, got %q", got)
		}
	})

	t.Run("reports the unknown family without the Service", func(t *testing.T) {
		t.Parallel()
		got, err := clusterPrimaryIPFamily(t.Context(), newServiceReader(t))
		if err != nil {
			t.Fatalf("a missing Service must not fail the reconcile: %v", err)
		}
		if got != "" {
			t.Errorf("expected the unknown family, got %q", got)
		}
	})

	t.Run("reports the unknown family without reported families", func(t *testing.T) {
		t.Parallel()
		reader := newServiceReader(t, kubernetesService())
		got, err := clusterPrimaryIPFamily(t.Context(), reader)
		if err != nil {
			t.Fatalf("missing families must not fail the reconcile: %v", err)
		}
		if got != "" {
			t.Errorf("expected the unknown family, got %q", got)
		}
	})

	t.Run("fails the reconcile on reader errors", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		if err := corev1.AddToScheme(scheme); err != nil {
			t.Fatalf("build scheme: %v", err)
		}
		reader := fake.NewClientBuilder().WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return fmt.Errorf("apiserver unreachable")
				},
			}).Build()
		if _, err := clusterPrimaryIPFamily(t.Context(), reader); err == nil {
			t.Fatal("expected an error for reader failures")
		}
	})
}

// TestPodIPBind verifies which listener binds the kubelet's dial to the
// pod IP can reach: the wildcard of the pod network's primary family,
// with :: staying reachable on IPv4 through v4-mapped addresses.
func TestPodIPBind(t *testing.T) {
	t.Parallel()
	bind := func(addr string) *string { return &addr }
	cases := []struct {
		name    string
		bind    *string
		primary corev1.IPFamily
		want    bool
	}{
		{
			name:    "default bind reaches an IPv4 pod IP",
			bind:    nil,
			primary: corev1.IPv4Protocol,
			want:    true,
		},
		{
			name:    "default bind cannot reach an IPv6 pod IP",
			bind:    nil,
			primary: corev1.IPv6Protocol,
			want:    false,
		},
		{
			name:    "default bind stays unreachable while the family is unknown",
			bind:    nil,
			primary: "",
			want:    false,
		},
		{
			name:    "IPv4 wildcard reaches an IPv4 pod IP",
			bind:    bind("0.0.0.0"),
			primary: corev1.IPv4Protocol,
			want:    true,
		},
		{
			name:    "IPv4 wildcard cannot reach an IPv6 pod IP",
			bind:    bind("0.0.0.0"),
			primary: corev1.IPv6Protocol,
			want:    false,
		},
		{
			name:    "dual-stack wildcard reaches an IPv4 pod IP via v4-mapped addresses",
			bind:    bind("::"),
			primary: corev1.IPv4Protocol,
			want:    true,
		},
		{
			name:    "dual-stack wildcard reaches an IPv6 pod IP",
			bind:    bind("::"),
			primary: corev1.IPv6Protocol,
			want:    true,
		},
		{
			name:    "dual-stack wildcard stays reachable while the family is unknown",
			bind:    bind("::"),
			primary: "",
			want:    true,
		},
		{
			name:    "IPv4 loopback binds are not pod-IP-reachable",
			bind:    bind("127.0.0.1"),
			primary: corev1.IPv4Protocol,
			want:    false,
		},
		{
			name:    "IPv6 loopback binds are not pod-IP-reachable",
			bind:    bind("::1"),
			primary: corev1.IPv6Protocol,
			want:    false,
		},
		{
			name:    "specific IPv4 binds are not pod-IP-reachable",
			bind:    bind("10.1.2.3"),
			primary: corev1.IPv4Protocol,
			want:    false,
		},
		{
			name:    "specific IPv6 binds are not pod-IP-reachable",
			bind:    bind("fd00::1"),
			primary: corev1.IPv6Protocol,
			want:    false,
		},
		{
			name:    "invalid bind addresses are not pod-IP-reachable",
			bind:    bind("not-an-ip"),
			primary: corev1.IPv4Protocol,
			want:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := podIPBind(tc.bind, tc.primary); got != tc.want {
				t.Errorf("podIPBind(%v, %q) = %v, want %v", tc.bind, tc.primary, got, tc.want)
			}
		})
	}
}

// TestReadinessWildcard verifies the dedicated readiness listener binds
// the wildcard of the pod network's primary family, falling back to the
// dual-stack wildcard while the family is unknown.
func TestReadinessWildcard(t *testing.T) {
	t.Parallel()
	cases := []struct {
		primary corev1.IPFamily
		want    string
	}{
		{primary: corev1.IPv4Protocol, want: "0.0.0.0"},
		{primary: corev1.IPv6Protocol, want: "::"},
		{primary: "", want: "::"},
	}
	for _, tc := range cases {
		if got := readinessWildcard(tc.primary); got != tc.want {
			t.Errorf("readinessWildcard(%q) = %q, want %q", tc.primary, got, tc.want)
		}
	}
}

func TestRenderProxyConfig_ReadinessListener(t *testing.T) {
	t.Parallel()

	render := func(t *testing.T, spec *praxisv1alpha1.ProxySpec) nativeConfig {
		t.Helper()
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var parsed nativeConfig
		if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		return parsed
	}

	t.Run("renders no readiness listener for dual-stack-bound listeners", func(t *testing.T) {
		t.Parallel()
		// Only the IPv6 wildcard accepts the kubelet's dial on either
		// pod IP family, so a listener bound to it is probed directly.
		dualStack := "::"
		parsed := render(t, readinessRenderSpec(&dualStack))
		if len(parsed.Listeners) != 1 {
			t.Fatalf("expected only the spec listener, got %d", len(parsed.Listeners))
		}
	})

	t.Run("renders a dedicated readiness listener for IPv4-wildcard binds", func(t *testing.T) {
		t.Parallel()
		// The IPv4 wildcard is the API default and never answers a dial
		// to an IPv6 pod IP, so it needs the dedicated listener.
		ipv4Wildcard := "0.0.0.0"
		parsed := render(t, readinessRenderSpec(&ipv4Wildcard))
		if len(parsed.Listeners) != 2 {
			t.Fatalf("expected the spec listener plus the readiness listener, got %d", len(parsed.Listeners))
		}
		readiness := parsed.Listeners[1]
		if readiness.Name != "readiness" {
			t.Errorf("readiness listener name: %q", readiness.Name)
		}
		if readiness.Address != "[::]:19902" {
			t.Errorf("readiness listener must bind the dual-stack wildcard, got: %q", readiness.Address)
		}
		if len(readiness.FilterChains) != 1 || readiness.FilterChains[0] != "readiness" {
			t.Errorf("readiness listener must reference its dedicated health-only chain, got: %v", readiness.FilterChains)
		}
		assertReadinessHealthChain(t, parsed, "readiness")
	})

	t.Run("renders a dedicated readiness listener for specific binds", func(t *testing.T) {
		t.Parallel()
		loopback := "127.0.0.1"
		parsed := render(t, readinessRenderSpec(&loopback))
		if len(parsed.Listeners) != 2 {
			t.Fatalf("expected the spec listener plus the readiness listener, got %d", len(parsed.Listeners))
		}
		readiness := parsed.Listeners[1]
		if readiness.Name != "readiness" {
			t.Errorf("readiness listener name: %q", readiness.Name)
		}
		if readiness.Address != "[::]:19902" {
			t.Errorf("readiness listener must bind the dual-stack wildcard, got: %q", readiness.Address)
		}
		if len(readiness.FilterChains) != 1 || readiness.FilterChains[0] != "readiness" {
			t.Errorf("readiness listener must reference its dedicated health-only chain, got: %v", readiness.FilterChains)
		}
		assertReadinessHealthChain(t, parsed, "readiness")
		if readiness.TLS != nil {
			t.Errorf("readiness listener must not add TLS when the spec has none, got: %+v", readiness.TLS)
		}
	})

	t.Run("mirrors the first listener's TLS for TLS-enabled proxies", func(t *testing.T) {
		t.Parallel()
		loopback := "127.0.0.1"
		spec := readinessRenderSpec(&loopback)
		spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{
			CertificateRef: praxisv1alpha1.LocalReference{Name: "gw-tls"},
		}
		parsed := render(t, spec)
		if len(parsed.Listeners) != 2 {
			t.Fatalf("expected the spec listener plus the readiness listener, got %d", len(parsed.Listeners))
		}
		readiness := parsed.Listeners[1]
		if readiness.TLS == nil {
			t.Fatal("readiness listener must preserve the first listener's TLS")
		}
		if len(readiness.TLS.Certificates) != 1 {
			t.Fatalf("readiness listener certificates = %+v, want one", readiness.TLS.Certificates)
		}
		if readiness.TLS.Certificates[0].CertPath != "/etc/praxis/tls/http/tls.crt" {
			t.Errorf("readiness listener cert_path: %s", readiness.TLS.Certificates[0].CertPath)
		}
		if readiness.TLS.Certificates[0].KeyPath != "/etc/praxis/tls/http/tls.key" {
			t.Errorf("readiness listener key_path: %s", readiness.TLS.Certificates[0].KeyPath)
		}
		if len(readiness.FilterChains) != 1 || readiness.FilterChains[0] != "readiness" {
			t.Errorf("readiness listener must reference its dedicated health-only chain, got: %v", readiness.FilterChains)
		}
		assertReadinessHealthChain(t, parsed, "readiness")
	})

	t.Run("binds the dual-stack wildcard for IPv6-specific binds", func(t *testing.T) {
		t.Parallel()
		loopback := "::1"
		parsed := render(t, readinessRenderSpec(&loopback))
		if len(parsed.Listeners) != 2 {
			t.Fatalf("expected the spec listener plus the readiness listener, got %d", len(parsed.Listeners))
		}
		readiness := parsed.Listeners[1]
		if readiness.Address != "[::]:19902" {
			t.Errorf("readiness listener must bind the dual-stack wildcard for IPv6-specific binds, got: %q", readiness.Address)
		}
	})

	t.Run("avoids spec listener names, chain names, and occupied ports", func(t *testing.T) {
		t.Parallel()
		loopback := "127.0.0.1"
		spec := readinessRenderSpec(&loopback)
		spec.Listeners[0].Name = "readiness"
		spec.Listeners[0].Port = 19902
		spec.Listeners[0].FilterChains = []string{"readiness"}
		spec.FilterChains[0].Name = "readiness"
		spec.Admin = &praxisv1alpha1.Admin{Address: "127.0.0.1:19903"}
		parsed := render(t, spec)
		if len(parsed.Listeners) != 2 {
			t.Fatalf("expected the spec listener plus the readiness listener, got %d", len(parsed.Listeners))
		}
		readiness := parsed.Listeners[1]
		if readiness.Name != "readiness-0" {
			t.Errorf("readiness listener must avoid the spec listener name, got: %q", readiness.Name)
		}
		if readiness.Address != "[::]:19904" {
			t.Errorf("readiness listener must avoid occupied ports, got: %q", readiness.Address)
		}
		if len(readiness.FilterChains) != 1 || readiness.FilterChains[0] != "readiness-0" {
			t.Errorf("readiness chain must avoid the spec chain name, got: %v", readiness.FilterChains)
		}
		assertReadinessHealthChain(t, parsed, "readiness-0")
	})
}

// TestRenderProxyConfig_ReadinessListenerFamily verifies the readiness
// path follows the pod network's primary family instead of always
// relying on a :: bind, which an IPv6-less or IPv6-only pod network
// cannot serve: on IPv4-primary clusters the default bind is probed
// directly and the dedicated readiness listener binds the IPv4
// wildcard, while IPv6-primary clusters keep the dual-stack behavior.
func TestRenderProxyConfig_ReadinessListenerFamily(t *testing.T) {
	t.Parallel()

	render := func(t *testing.T, spec *praxisv1alpha1.ProxySpec, primary corev1.IPFamily) nativeConfig {
		t.Helper()
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", primary)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var parsed nativeConfig
		if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		return parsed
	}

	t.Run("probes the default bind directly on IPv4-primary clusters", func(t *testing.T) {
		t.Parallel()
		// The default bind renders the IPv4 wildcard, which answers the
		// kubelet's dial to an IPv4 pod IP: no dedicated readiness
		// listener and no :: bind the pod network may not support.
		parsed := render(t, readinessRenderSpec(nil), corev1.IPv4Protocol)
		if len(parsed.Listeners) != 1 {
			t.Fatalf("expected only the spec listener, got %d", len(parsed.Listeners))
		}
		if parsed.Listeners[0].Address != "0.0.0.0:8080" {
			t.Errorf("spec listener must stay bound per the spec, got: %q", parsed.Listeners[0].Address)
		}
	})

	t.Run("binds the IPv4 wildcard readiness listener on IPv4-primary clusters", func(t *testing.T) {
		t.Parallel()
		// Loopback binds are unreachable through the pod IP on any
		// family, so the dedicated listener still renders — bound to
		// the primary family's wildcard, which an IPv6-less pod network
		// can always bind.
		loopback := "127.0.0.1"
		parsed := render(t, readinessRenderSpec(&loopback), corev1.IPv4Protocol)
		if len(parsed.Listeners) != 2 {
			t.Fatalf("expected the spec listener plus the readiness listener, got %d", len(parsed.Listeners))
		}
		readiness := parsed.Listeners[1]
		if readiness.Address != "0.0.0.0:19902" {
			t.Errorf("readiness listener must bind the primary family's wildcard, got: %q", readiness.Address)
		}
		assertReadinessHealthChain(t, parsed, "readiness")
	})

	t.Run("binds the dual-stack readiness listener on IPv6-primary clusters", func(t *testing.T) {
		t.Parallel()
		// The default bind renders the IPv4 wildcard, which never
		// answers a dial to an IPv6 pod IP: the dedicated listener
		// renders bound to the dual-stack wildcard.
		parsed := render(t, readinessRenderSpec(nil), corev1.IPv6Protocol)
		if len(parsed.Listeners) != 2 {
			t.Fatalf("expected the spec listener plus the readiness listener, got %d", len(parsed.Listeners))
		}
		readiness := parsed.Listeners[1]
		if readiness.Address != "[::]:19902" {
			t.Errorf("readiness listener must bind the dual-stack wildcard, got: %q", readiness.Address)
		}
		assertReadinessHealthChain(t, parsed, "readiness")
	})
}

// assertReadinessHealthChain verifies the named chain is the readiness
// listener's health-only pipeline: a single static_response filter that
// answers with a fixed response without contacting any upstream — the
// form the Praxis configuration reference documents for health checks.
// The runtime rejects chainless HTTP listeners, so the chain is what
// keeps the rendered config valid.
func assertReadinessHealthChain(t *testing.T, parsed nativeConfig, name string) {
	t.Helper()
	var chain *nativeChain
	for i := range parsed.FilterChains {
		if parsed.FilterChains[i].Name == name {
			chain = &parsed.FilterChains[i]
		}
	}
	if chain == nil {
		t.Fatalf("rendered config must define the %q health-only chain", name)
	}
	if len(chain.Filters) != 1 {
		t.Fatalf("health-only chain must carry a single filter, got: %v", chain.Filters)
	}
	filter := chain.Filters[0]
	if filter["filter"] != "static_response" {
		t.Errorf("health-only chain must use the static_response filter, got: %v", filter["filter"])
	}
	status, ok := filter["status"].(float64)
	if !ok || status != 200 {
		t.Errorf("health-only chain must answer with a fixed 200 response, got: %v", filter["status"])
	}
}

// readinessRenderSpec returns a minimal valid spec whose single listener
// binds bindAddress (nil meaning the wildcard default).
func readinessRenderSpec(bindAddress *string) *praxisv1alpha1.ProxySpec {
	return &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		Listeners: []praxisv1alpha1.Listener{{
			Name:         "http",
			Port:         8080,
			BindAddress:  bindAddress,
			FilterChains: []string{"main"},
		}},
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name: "main",
			Filters: []praxisv1alpha1.FilterEntry{{
				Name:         "rl",
				InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"},
			}},
		}},
	}
}
