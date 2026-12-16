package praxis

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"unicode/utf8"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const (
	maxConditionMessageLen           = 32768
	iterativeRequestRouterFilterType = "iterative_request_router"
)

var terminalFilterTypes = map[string]bool{
	iterativeRequestRouterFilterType: true,
}

func validateProxySpec(spec *praxisv1alpha1.ProxySpec) []string {
	var errs []string

	chainsByName := make(map[string]*praxisv1alpha1.ProxyFilterChain, len(spec.FilterChains))
	for chainIdx, chain := range spec.FilterChains {
		chainsByName[chain.Name] = &spec.FilterChains[chainIdx]

		entryNames := make(map[string]bool, len(chain.Filters))
		for filterIdx, entry := range chain.Filters {
			if entryNames[entry.Name] {
				errs = append(errs, fmt.Sprintf("spec.filterChains[%d].filters[%d]: duplicate entry name %q in chain %q", chainIdx, filterIdx, entry.Name, chain.Name))
			}
			entryNames[entry.Name] = true

			if entry.InlineFilter != nil && terminalFilterTypes[entry.InlineFilter.Type] && filterIdx != len(chain.Filters)-1 {
				errs = append(errs, fmt.Sprintf("spec.filterChains[%d].filters[%d]: terminal filter %q must be last in chain %q", chainIdx, filterIdx, entry.InlineFilter.Type, chain.Name))
			}
		}
	}

	for listenerIdx, listener := range spec.Listeners {
		if len(listener.FilterChains) == 0 {
			errs = append(errs, fmt.Sprintf("spec.listeners[%d]: listener %q must reference at least one filter chain", listenerIdx, listener.Name))
		}
		// A listener executes its referenced chains as one flattened
		// pipeline, so an entry name contributed by one chain may not
		// reappear in another chain of the same listener. The set is
		// scoped per listener: chains that no single listener references
		// together may reuse names, and a duplicate confined to one
		// chain is already reported by the per-chain check above.
		pipelineEntryNames := make(map[string]string)
		for refIdx, ref := range listener.FilterChains {
			chain, ok := chainsByName[ref]
			if !ok {
				errs = append(errs, fmt.Sprintf("spec.listeners[%d]: listener %q references undefined chain %q", listenerIdx, listener.Name, ref))
				continue
			}
			for _, entry := range chain.Filters {
				if first, ok := pipelineEntryNames[entry.Name]; ok {
					if first != chain.Name {
						errs = append(errs, fmt.Sprintf("spec.listeners[%d]: duplicate entry name %q in listener %q pipeline (chains %q and %q)", listenerIdx, entry.Name, listener.Name, first, chain.Name))
					}
					continue
				}
				pipelineEntryNames[entry.Name] = chain.Name
			}
			if refIdx < len(listener.FilterChains)-1 && len(chain.Filters) > 0 {
				last := chain.Filters[len(chain.Filters)-1]
				if last.InlineFilter != nil && terminalFilterTypes[last.InlineFilter.Type] {
					errs = append(errs, fmt.Sprintf("spec.listeners[%d]: listener %q chain %q ends with terminal filter %q but is followed by another chain", listenerIdx, listener.Name, ref, last.InlineFilter.Type))
				}
			}
		}
	}

	if spec.Admin != nil {
		// Both admin listeners bind a socket at startup, so an address the
		// controller cannot parse into an IP literal and port would publish
		// a crash-looping pod; the controller's own consumers (the readiness
		// listener's port reservation, the container-port declaration) also
		// need a parsed address to reason about.
		//
		// Port overlaps with each other or with listeners are deliberately
		// not validated: the runtime rejects them at startup, and the
		// failure is demonstrated rather than pre-empted.
		if spec.Admin.Address != "" {
			errs = append(errs, validateManagementBind(spec.Admin.Address, spec.InsecureOptions)...)
		}
		if spec.Admin.MetricsAddress != "" {
			errs = append(errs, validateMetricsBind(spec.Admin.MetricsAddress)...)
		}
	}

	return errs
}

// validateManagementBind reports the management API bind address problems:
// an address the controller cannot parse would publish a pod the runtime
// refuses to start (the listener binds at startup), and so would a
// non-loopback bind without allowPublicAdmin — the management API performs
// no authentication, and the runtime rejects non-loopback binds at startup
// without its allow_public_admin option. Loopback follows the runtime's
// rule — 127.0.0.0/8, ::1, and IPv4-mapped loopback addresses.
func validateManagementBind(address string, options *praxisv1alpha1.InsecureOptions) []string {
	parsed, err := parseAdminAddress(address)
	if err != nil {
		return []string{fmt.Sprintf("spec.admin.address: %q is not a valid bind address: %v", address, err)}
	}
	if parsed.IP.IsLoopback() || allowPublicAdmin(options) {
		return nil
	}
	return []string{fmt.Sprintf(
		"spec.admin.address: %q binds the admin interface, which performs no authentication, beyond loopback; set spec.insecureOptions.allowPublicAdmin or bind a loopback address",
		address)}
}

// validateMetricsBind reports the metrics listener bind address problems.
// Only parseability is checked: the metrics listener has no loopback rule —
// the runtime does not gate it on allow_public_admin, and Prometheus
// pod-scraping requires non-loopback binds.
func validateMetricsBind(address string) []string {
	if _, err := parseAdminAddress(address); err != nil {
		return []string{fmt.Sprintf("spec.admin.metricsAddress: %q is not a valid bind address: %v", address, err)}
	}
	return nil
}

// allowPublicAdmin reports whether the spec explicitly opts in to a
// non-loopback admin bind.
func allowPublicAdmin(options *praxisv1alpha1.InsecureOptions) bool {
	return options != nil && options.AllowPublicAdmin != nil && *options.AllowPublicAdmin
}

// adminAddress is a parsed admin bind address: the IP literal the listener
// binds and the TCP port it binds on.
type adminAddress struct {
	IP   net.IP
	Port int32
}

// parseAdminAddress parses a host:port admin bind address. Both admin
// listeners bind a socket at startup, so the host must be an IPv4 or IPv6
// literal — a hostname cannot be resolved at render time (the same rule
// Listener.BindAddress carries) — and the port must lie in 1–65535; IPv6
// literals use the bracketed form (e.g. "[::1]:9902").
//
// The IP-literal requirement is the actual gate: net.SplitHostPort accepts
// a non-IP host like "localhost:9901" without complaint, so a port-only
// parse would let a hostname through to a runtime that rejects it at
// startup. Scheme-ful pastes such as "https://127.0.0.1:9901" fail the
// split itself (too many colons), which the loose admission pattern
// deliberately lets through so the controller can report it here.
func parseAdminAddress(addr string) (adminAddress, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return adminAddress{}, fmt.Errorf("missing host or port: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return adminAddress{}, fmt.Errorf("host %q is not an IP literal", host)
	}
	port, err := strconv.ParseInt(portStr, 10, 32)
	if err != nil {
		return adminAddress{}, fmt.Errorf("port %q is not numeric", portStr)
	}
	if port < 1 || port > 65535 {
		return adminAddress{}, fmt.Errorf("port %d outside 1-65535", port)
	}
	return adminAddress{IP: ip, Port: int32(port)}, nil
}

func joinValidationErrors(errs []string) string {
	const sep = "; "
	total := len(errs)
	var builder strings.Builder
	for idx, err := range errs {
		needed := len(err)
		if idx > 0 {
			needed += len(sep)
		}
		remaining := total - idx - 1
		if remaining > 0 {
			suffix := fmt.Sprintf("%s(and %d more)", sep, remaining)
			if builder.Len()+needed+len(suffix) > maxConditionMessageLen {
				avail := maxConditionMessageLen - builder.Len() - len(suffix)
				if idx > 0 {
					avail -= len(sep)
				}
				if avail <= 0 {
					remaining++
					suffix = fmt.Sprintf("%s(and %d more)", sep, remaining)
					avail = maxConditionMessageLen - builder.Len() - len(suffix)
					if idx > 0 {
						avail -= len(sep)
					}
				}
				if avail > 0 {
					if idx > 0 {
						builder.WriteString(sep)
					}
					builder.WriteString(truncateToRuneBoundary(err, avail))
				}
				builder.WriteString(suffix)
				return builder.String()
			}
		} else if builder.Len()+needed > maxConditionMessageLen {
			if builder.Len() > 0 {
				fmt.Fprintf(&builder, "%s(and 1 more)", sep)
			} else {
				builder.WriteString(truncateToRuneBoundary(err, maxConditionMessageLen))
			}
			return builder.String()
		}
		if idx > 0 {
			builder.WriteString(sep)
		}
		builder.WriteString(err)
	}
	return builder.String()
}

func truncateToRuneBoundary(s string, maxBytes int) string {
	if maxBytes >= len(s) {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}
