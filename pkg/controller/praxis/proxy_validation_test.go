package praxis

import (
	"strings"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestValidateProxySpec(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		spec     praxisv1alpha1.ProxySpec
		wantErrs int
		wantMsg  string
	}{
		{
			name: "valid spec passes",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain-a",
					Filters: []praxisv1alpha1.FilterEntry{{
						Name:         "inline",
						InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"},
					}},
				}},
				Listeners: []praxisv1alpha1.Listener{{
					Name:         "http",
					Port:         8080,
					FilterChains: []string{"chain-a"},
				}},
			},
			wantErrs: 0,
		},
		{
			name: "duplicate entry names within a chain",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{
						{Name: "dup", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
						{Name: "dup", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
					},
				}},
				Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"chain"}}},
			},
			wantErrs: 1,
			wantMsg:  "duplicate entry name",
		},
		{
			name: "listener with no filter chains",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				Listeners: []praxisv1alpha1.Listener{{
					Name: "http",
					Port: 8080,
				}},
			},
			wantErrs: 1,
			wantMsg:  "must reference at least one filter chain",
		},
		{
			name: "non-terminal filter type not last is valid",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{
						{Name: "sr", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "static_response"}},
						{Name: "after", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
					},
				}},
				Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"chain"}}},
			},
			wantErrs: 0,
		},
		{
			name: "terminal iterative_request_router not last",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{
						{Name: "router", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "iterative_request_router"}},
						{Name: "after", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
					},
				}},
				Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"chain"}}},
			},
			wantErrs: 1,
			wantMsg:  "terminal filter \"iterative_request_router\"",
		},
		{
			name: "terminal filter last is valid",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{
						{Name: "first", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
						{Name: "term", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "iterative_request_router"}},
					},
				}},
				Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"chain"}}},
			},
			wantErrs: 0,
		},
		{
			name: "listener references undefined chain",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "real",
					Filters: []praxisv1alpha1.FilterEntry{{
						Name: "f", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"},
					}},
				}},
				Listeners: []praxisv1alpha1.Listener{{
					Name:         "http",
					Port:         8080,
					FilterChains: []string{"real", "ghost"},
				}},
			},
			wantErrs: 1,
			wantMsg:  "undefined chain",
		},
		{
			name: "terminal chain followed by another chain in listener",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{
					{Name: "auth", Filters: []praxisv1alpha1.FilterEntry{
						{Name: "router", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "iterative_request_router"}},
					}},
					{Name: "app", Filters: []praxisv1alpha1.FilterEntry{
						{Name: "rl", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
					}},
				},
				Listeners: []praxisv1alpha1.Listener{{
					Name:         "http",
					Port:         8080,
					FilterChains: []string{"auth", "app"},
				}},
			},
			wantErrs: 1,
			wantMsg:  "ends with terminal filter",
		},
		{
			name: "terminal chain last in listener is valid",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{
					{Name: "app", Filters: []praxisv1alpha1.FilterEntry{
						{Name: "rl", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
					}},
					{Name: "fallback", Filters: []praxisv1alpha1.FilterEntry{
						{Name: "router", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "iterative_request_router"}},
					}},
				},
				Listeners: []praxisv1alpha1.Listener{{
					Name:         "http",
					Port:         8080,
					FilterChains: []string{"app", "fallback"},
				}},
			},
			wantErrs: 0,
		},
		{
			name: "multiple errors reported together",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{
						{Name: "dup", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
						{Name: "dup", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
					},
				}},
				Listeners: []praxisv1alpha1.Listener{{
					Name:         "http",
					Port:         8080,
					FilterChains: []string{"missing"},
				}},
			},
			wantErrs: 2,
		},
		{
			name: "listener pipeline repeats an entry name across chains",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{
					{Name: "chain-a", Filters: []praxisv1alpha1.FilterEntry{
						{Name: "shared", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
					}},
					{Name: "chain-b", Filters: []praxisv1alpha1.FilterEntry{
						{Name: "shared", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "access_log"}},
					}},
				},
				Listeners: []praxisv1alpha1.Listener{{
					Name:         "http",
					Port:         8080,
					FilterChains: []string{"chain-a", "chain-b"},
				}},
			},
			wantErrs: 1,
			wantMsg:  `duplicate entry name "shared" in listener "http" pipeline`,
		},
		{
			name: "chains may reuse entry names when no listener references both",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{
					{Name: "chain-a", Filters: []praxisv1alpha1.FilterEntry{
						{Name: "shared", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
					}},
					{Name: "chain-b", Filters: []praxisv1alpha1.FilterEntry{
						{Name: "shared", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "access_log"}},
					}},
				},
				Listeners: []praxisv1alpha1.Listener{
					{Name: "http", Port: 8080, FilterChains: []string{"chain-a"}},
					{Name: "admin", Port: 9090, FilterChains: []string{"chain-b"}},
				},
			},
			wantErrs: 0,
		},
		{
			name: "listener with empty filter chains and undefined chain ref",
			spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{
						{Name: "f", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"}},
					},
				}},
				Listeners: []praxisv1alpha1.Listener{
					{Name: "no-chains", Port: 8080},
					{Name: "bad-ref", Port: 9090, FilterChains: []string{"ghost"}},
				},
			},
			wantErrs: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			errs := validateProxySpec(&tt.spec)
			if len(errs) != tt.wantErrs {
				t.Fatalf("expected %d errors, got %d: %v", tt.wantErrs, len(errs), errs)
			}
			if tt.wantMsg != "" {
				joined := joinValidationErrors(errs)
				if !strings.Contains(joined, tt.wantMsg) {
					t.Errorf("expected error containing %q, got %q", tt.wantMsg, joined)
				}
			}
		})
	}
}

func TestJoinValidationErrors(t *testing.T) {
	t.Parallel()

	t.Run("short message preserved fully", func(t *testing.T) {
		t.Parallel()
		errs := []string{"error one"}
		got := joinValidationErrors(errs)
		if got != "error one" {
			t.Errorf("unexpected result: %q", got)
		}
	})

	t.Run("short messages joined fully", func(t *testing.T) {
		t.Parallel()
		errs := []string{"error one", "error two"}
		got := joinValidationErrors(errs)
		if got != "error one; error two" {
			t.Errorf("unexpected result: %q", got)
		}
	})

	t.Run("long messages truncated with count", func(t *testing.T) {
		t.Parallel()
		longErr := strings.Repeat("x", maxConditionMessageLen)
		errs := []string{longErr, "second", "third"}
		got := joinValidationErrors(errs)
		if len(got) > maxConditionMessageLen {
			t.Errorf("message length %d exceeds limit %d", len(got), maxConditionMessageLen)
		}
		if !strings.Contains(got, "(and 2 more)") {
			t.Errorf("expected omission suffix, got %q", got[len(got)-50:])
		}
	})

	t.Run("single error exceeding limit is truncated", func(t *testing.T) {
		t.Parallel()
		longErr := strings.Repeat("y", maxConditionMessageLen+100)
		errs := []string{longErr}
		got := joinValidationErrors(errs)
		if len(got) != maxConditionMessageLen {
			t.Errorf("expected length %d, got %d", maxConditionMessageLen, len(got))
		}
	})

	t.Run("first large error with second error preserves content and indicates remainder", func(t *testing.T) {
		t.Parallel()
		// Create a first error that's 32,755 bytes (exceeds threshold when combined with suffix)
		firstErr := "spec.filterChains[0].filters[2]: " + strings.Repeat("x", 32755-33)
		secondErr := "spec.listeners[0]: references undefined chain"
		errs := []string{firstErr, secondErr}
		got := joinValidationErrors(errs)

		// 1. Result must not exceed the limit
		if len(got) > maxConditionMessageLen {
			t.Fatalf("message length %d exceeds limit %d", len(got), maxConditionMessageLen)
		}

		// 2. Must contain content from the first error (shows what failed)
		if !strings.HasPrefix(got, "spec.filterChains") {
			t.Fatalf("result must start with first error content, got: %q", got)
		}

		// 3. Must indicate that there are more errors
		if !strings.Contains(got, "(and 1 more)") {
			t.Fatalf("result must indicate remaining errors, got: %q", got)
		}
	})

	t.Run("three errors with large first truncates and counts all omitted", func(t *testing.T) {
		t.Parallel()
		firstErr := strings.Repeat("a", 32754)
		errs := []string{firstErr, "b", "c"}
		got := joinValidationErrors(errs)

		if len(got) > maxConditionMessageLen {
			t.Fatalf("message length %d exceeds limit %d", len(got), maxConditionMessageLen)
		}
		if !strings.HasSuffix(got, "; (and 2 more)") {
			start := max(len(got)-20, 0)
			t.Fatalf("expected suffix '; (and 2 more)', got tail: %q", got[start:])
		}
	})

	t.Run("partial second error is not counted as omitted", func(t *testing.T) {
		t.Parallel()
		firstErr := strings.Repeat("a", 32750)
		errs := []string{firstErr, "abc", "c"}
		got := joinValidationErrors(errs)

		if len(got) > maxConditionMessageLen {
			t.Fatalf("message length %d exceeds limit %d", len(got), maxConditionMessageLen)
		}
		wantSuffix := "; ab; (and 1 more)"
		if !strings.HasSuffix(got, wantSuffix) {
			start := max(len(got)-30, 0)
			t.Fatalf("expected suffix %q, got tail: %q", wantSuffix, got[start:])
		}
	})
}

// TestValidateProxySpec_AdminBind verifies the admin interface stays
// loopback-only unless the spec explicitly opts in: the Praxis runtime
// rejects non-loopback admin binds at startup without its
// allow_public_admin option, so the controller must refuse to publish
// them before the runtime crash-loops.
func TestValidateProxySpec_AdminBind(t *testing.T) {
	t.Parallel()

	adminSpec := func(admin *praxisv1alpha1.Admin, options *praxisv1alpha1.InsecureOptions) praxisv1alpha1.ProxySpec {
		return praxisv1alpha1.ProxySpec{
			Image:           "ghcr.io/praxis-proxy/praxis:latest",
			Admin:           admin,
			InsecureOptions: options,
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "main",
				Filters: []praxisv1alpha1.FilterEntry{{
					Name:         "rl",
					InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"},
				}},
			}},
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"main"}}},
		}
	}
	admin := func(address string) *praxisv1alpha1.Admin {
		return &praxisv1alpha1.Admin{Address: address}
	}
	optIn := func(value bool) *praxisv1alpha1.InsecureOptions {
		return &praxisv1alpha1.InsecureOptions{AllowPublicAdmin: &value}
	}

	tests := []struct {
		name     string
		spec     praxisv1alpha1.ProxySpec
		wantErrs int
		wantMsg  string
	}{
		{name: "no admin interface", spec: adminSpec(nil, nil), wantErrs: 0},
		{name: "IPv4 loopback admin bind", spec: adminSpec(admin("127.0.0.1:19901"), nil), wantErrs: 0},
		{name: "any 127/8 address is loopback", spec: adminSpec(admin("127.8.9.9:19901"), nil), wantErrs: 0},
		{name: "IPv6 loopback admin bind", spec: adminSpec(admin("[::1]:19901"), nil), wantErrs: 0},
		{name: "IPv4-mapped loopback admin bind", spec: adminSpec(admin("[::ffff:127.0.0.1]:19901"), nil), wantErrs: 0},
		{
			name:     "IPv4 wildcard admin bind requires the opt-in",
			spec:     adminSpec(admin("0.0.0.0:19901"), nil),
			wantErrs: 1,
			wantMsg:  "allowPublicAdmin",
		},
		{
			name:     "IPv6 wildcard admin bind requires the opt-in",
			spec:     adminSpec(admin("[::]:19901"), nil),
			wantErrs: 1,
			wantMsg:  "allowPublicAdmin",
		},
		{
			name:     "pod IP admin bind requires the opt-in",
			spec:     adminSpec(admin("10.0.0.5:19901"), nil),
			wantErrs: 1,
			wantMsg:  "10.0.0.5:19901",
		},
		{
			// Hostnames stopped being a loopback question when the parse gate
			// landed: a non-IP-literal host can never bind, so it is rejected
			// regardless of the opt-in. Previously the opt-in let it through
			// and the runtime crash-looped.
			name:     "hostname admin bind is not an IP literal",
			spec:     adminSpec(admin("localhost:19901"), nil),
			wantErrs: 1,
			wantMsg:  "not a valid bind address",
		},
		{name: "public admin bind with the opt-in", spec: adminSpec(admin("0.0.0.0:19901"), optIn(true)), wantErrs: 0},
		{
			name:     "explicitly false does not opt in",
			spec:     adminSpec(admin("0.0.0.0:19901"), optIn(false)),
			wantErrs: 1,
			wantMsg:  "allowPublicAdmin",
		},
		{
			name: "other insecure options do not opt in",
			spec: adminSpec(admin("0.0.0.0:19901"), &praxisv1alpha1.InsecureOptions{
				AllowPrivateEndpoints: new(bool),
			}),
			wantErrs: 1,
			wantMsg:  "allowPublicAdmin",
		},
		{name: "loopback admin bind with the opt-in stays valid", spec: adminSpec(admin("127.0.0.1:19901"), optIn(true)), wantErrs: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			errs := validateProxySpec(&tt.spec)
			if len(errs) != tt.wantErrs {
				t.Fatalf("expected %d errors, got %d: %v", tt.wantErrs, len(errs), errs)
			}
			if tt.wantMsg != "" {
				joined := joinValidationErrors(errs)
				if !strings.Contains(joined, tt.wantMsg) {
					t.Errorf("expected error containing %q, got %q", tt.wantMsg, joined)
				}
			}
		})
	}
}

// TestParseAdminAddress verifies the single parse site for admin bind
// addresses. The IP-literal requirement is the actual gate: net.SplitHostPort
// accepts "https://127.0.0.1:9901" as host "https://127.0.0.1" and port
// "9901", so a numeric-port suffix alone would let a pasted URL through to a
// runtime that rejects it at startup.
func TestParseAdminAddress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		addr     string
		wantIP   string // empty means an error is expected
		wantPort int32
		wantErr  string
	}{
		{name: "IPv4 loopback", addr: "127.0.0.1:19901", wantIP: "127.0.0.1", wantPort: 19901},
		{name: "IPv4 wildcard", addr: "0.0.0.0:9902", wantIP: "0.0.0.0", wantPort: 9902},
		{name: "IPv6 loopback bracketed", addr: "[::1]:9902", wantIP: "::1", wantPort: 9902},
		{name: "IPv6 wildcard bracketed", addr: "[::]:9902", wantIP: "::", wantPort: 9902},
		{name: "IPv4-mapped loopback", addr: "[::ffff:127.0.0.1]:9902", wantIP: "127.0.0.1", wantPort: 9902},
		{name: "missing port", addr: "127.0.0.1", wantErr: "missing host or port"},
		{name: "port zero", addr: "127.0.0.1:0", wantErr: "outside 1-65535"},
		{name: "port above range", addr: "127.0.0.1:70000", wantErr: "outside 1-65535"},
		{name: "non-numeric port", addr: "127.0.0.1:http", wantErr: "not numeric"},
		{name: "hostname host", addr: "localhost:9901", wantErr: "not an IP literal"},
		{name: "scheme-ful paste", addr: "https://127.0.0.1:9901", wantErr: "missing host or port"},
		{name: "empty host", addr: ":9901", wantErr: "not an IP literal"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := parseAdminAddress(tt.addr)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got %+v", tt.wantErr, parsed)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("expected error containing %q, got %q", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := parsed.IP.String(); got != tt.wantIP {
				t.Errorf("expected ip %q, got %q", tt.wantIP, got)
			}
			if parsed.Port != tt.wantPort {
				t.Errorf("expected port %d, got %d", tt.wantPort, parsed.Port)
			}
		})
	}
}

// TestValidateProxySpec_AdminAddressParsing verifies the parse gate for both
// admin listeners: an address the controller cannot turn into an IP literal
// and port would publish a pod the runtime refuses to start (both listeners
// bind at startup), and the controller's own consumers — the readiness
// listener's port reservation and the container-port declaration — need a
// parsed address to reason about. Port overlaps are deliberately NOT
// validated: the runtime rejects them at startup, and the failure is
// demonstrated rather than pre-empted.
func TestValidateProxySpec_AdminAddressParsing(t *testing.T) {
	t.Parallel()

	baseSpec := func(admin *praxisv1alpha1.Admin, options *praxisv1alpha1.InsecureOptions) praxisv1alpha1.ProxySpec {
		return praxisv1alpha1.ProxySpec{
			Image:           "ghcr.io/praxis-proxy/praxis:latest",
			Admin:           admin,
			InsecureOptions: options,
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "main",
				Filters: []praxisv1alpha1.FilterEntry{{
					Name:         "sr",
					InlineFilter: &praxisv1alpha1.InlineFilter{Type: "static_response"},
				}},
			}},
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"main"}}},
		}
	}

	tests := []struct {
		name     string
		spec     praxisv1alpha1.ProxySpec
		wantErrs int
		wantMsg  string
	}{
		{
			name: "scheme-ful address is rejected even with the opt-in",
			spec: baseSpec(
				&praxisv1alpha1.Admin{Address: "https://127.0.0.1:19901"},
				&praxisv1alpha1.InsecureOptions{AllowPublicAdmin: new(true)},
			),
			wantErrs: 1,
			wantMsg:  "not a valid bind address",
		},
		{
			name: "hostname address is rejected even with the opt-in",
			spec: baseSpec(
				&praxisv1alpha1.Admin{Address: "localhost:19901"},
				&praxisv1alpha1.InsecureOptions{AllowPublicAdmin: new(true)},
			),
			wantErrs: 1,
			wantMsg:  "not a valid bind address",
		},
		{
			name:     "port zero address",
			spec:     baseSpec(&praxisv1alpha1.Admin{Address: "127.0.0.1:0"}, nil),
			wantErrs: 1,
			wantMsg:  "outside 1-65535",
		},
		{
			name:     "out-of-range port address",
			spec:     baseSpec(&praxisv1alpha1.Admin{Address: "127.0.0.1:70000"}, nil),
			wantErrs: 1,
			wantMsg:  "outside 1-65535",
		},
		{
			name:     "unparseable metrics address",
			spec:     baseSpec(&praxisv1alpha1.Admin{Address: "127.0.0.1:19901", MetricsAddress: "localhost:19902"}, nil),
			wantErrs: 1,
			wantMsg:  "spec.admin.metricsAddress",
		},
		{
			name:     "metrics-only non-loopback without the opt-in passes: the metrics listener has no loopback rule",
			spec:     baseSpec(&praxisv1alpha1.Admin{MetricsAddress: "0.0.0.0:19902"}, nil),
			wantErrs: 0,
		},
		{
			name:     "both listeners on the same port pass: overlaps are demonstrated, not pre-validated",
			spec:     baseSpec(&praxisv1alpha1.Admin{Address: "127.0.0.1:8080", MetricsAddress: "127.0.0.1:8080"}, nil),
			wantErrs: 0,
		},
		{
			name:     "metrics on a listener port passes",
			spec:     baseSpec(&praxisv1alpha1.Admin{Address: "127.0.0.1:19901", MetricsAddress: "0.0.0.0:8080"}, nil),
			wantErrs: 0,
		},
		{
			name:     "valid addresses pass",
			spec:     baseSpec(&praxisv1alpha1.Admin{Address: "127.0.0.1:19901", MetricsAddress: "0.0.0.0:19902"}, nil),
			wantErrs: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			errs := validateProxySpec(&tt.spec)
			if len(errs) != tt.wantErrs {
				t.Fatalf("expected %d errors, got %d: %v", tt.wantErrs, len(errs), errs)
			}
			if tt.wantMsg != "" {
				joined := joinValidationErrors(errs)
				if !strings.Contains(joined, tt.wantMsg) {
					t.Errorf("expected error containing %q, got %q", tt.wantMsg, joined)
				}
			}
		})
	}
}
