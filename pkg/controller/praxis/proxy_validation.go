package praxis

import (
	"fmt"
	"net/netip"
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
		errs = append(errs, validateAdminBinds(spec)...)
	}
	return errs
}

// Validate both sockets before publishing a configuration Praxis would refuse.
func validateAdminBinds(spec *praxisv1alpha1.ProxySpec) []string {
	var errs []string
	var management netip.AddrPort
	binds := []struct{ field, address string }{
		{"address", spec.Admin.Address},
		{"metricsAddress", spec.Admin.MetricsAddress},
	}
	for _, bind := range binds {
		if bind.address == "" {
			continue
		}
		addr, err := parseAdminAddress(bind.address)
		if err != nil {
			errs = append(errs, fmt.Sprintf("spec.admin.%s: %q is not a valid bind address: %v", bind.field, bind.address, err))
			continue
		}
		if bind.field == "address" {
			management = addr
			if !addr.Addr().IsLoopback() && !allowPublicAdmin(spec.InsecureOptions) {
				errs = append(errs, fmt.Sprintf("spec.admin.address: %q binds the admin interface, which performs no authentication, beyond loopback; set spec.insecureOptions.allowPublicAdmin or bind a loopback address", bind.address))
			}
		} else if addr.Port() == 0 {
			errs = append(errs, "spec.admin.metricsAddress: port 0 outside 1-65535")
		} else if management.IsValid() && addressesOverlap(addr, management) {
			errs = append(errs, "spec.admin.address and spec.admin.metricsAddress overlap")
		}
		for index, listener := range spec.Listeners {
			if listener.Port != int32(addr.Port()) {
				continue
			}
			ip, err := netip.ParseAddr(listenerBindAddress(listener))
			if err == nil && addressesOverlap(addr, netip.AddrPortFrom(ip.Unmap(), addr.Port())) {
				errs = append(errs, fmt.Sprintf("spec.admin.%s overlaps spec.listeners[%d] (%q)", bind.field, index, listener.Name))
			}
		}
	}
	return errs
}

func allowPublicAdmin(options *praxisv1alpha1.InsecureOptions) bool {
	return options != nil && options.AllowPublicAdmin != nil && *options.AllowPublicAdmin
}

// Praxis treats the IPv6 wildcard as dual-stack and the IPv4 wildcard as IPv4-only.
func addressesOverlap(a, b netip.AddrPort) bool {
	if a.Port() != b.Port() {
		return false
	}
	x, y := a.Addr(), b.Addr()
	return x == y || x == netip.IPv6Unspecified() || y == netip.IPv6Unspecified() ||
		(x.Is4() && y.Is4() && (x.IsUnspecified() || y.IsUnspecified()))
}

func parseAdminAddress(raw string) (netip.AddrPort, error) {
	addr, err := netip.ParseAddrPort(raw)
	if err != nil || addr.Addr().Zone() != "" {
		return netip.AddrPort{}, fmt.Errorf("expected an IPv4 or bracketed IPv6 literal and a numeric port in range 0-65535")
	}
	return netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port()), nil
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
