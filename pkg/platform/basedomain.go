package platform

import "strings"

// Without a custom domain, service names are <sub>.<ip>.nip.io. Booty used to
// take the IP from the control-plane endpoint, so the names pointed at the
// node rather than at the gateway; it now takes the ingress VIP (B8). Every
// save of a bootstrapped platform records the domain in
// Networking.SimpleDomain, so the hosts it was deployed with are never
// renamed under it, and an install an older Booty bootstrapped keeps its
// endpoint names (D-B8).

// usesNipDomain reports whether st's base domain is a nip.io one, that is
// whether it has no custom domain.
func usesNipDomain(st State) bool {
	return st.Networking.Exposure != ExposureCustom || strings.TrimSpace(st.Networking.Domain) == ""
}

// endpointNipDomain is "<endpoint host>.nip.io", the base domain Booty used
// before B8.
func endpointNipDomain(endpoint string) string {
	ep := strings.TrimSpace(endpoint)
	if ep == "" {
		ep = "127.0.0.1"
	}
	if i := strings.IndexByte(ep, ':'); i > 0 {
		ep = ep[:i]
	}
	return ep + ".nip.io"
}

// recordSimpleDomain records domain as st's SimpleDomain only if
// ValidateDomain accepts it, and otherwise leaves SimpleDomain as it is. A
// bracketed IPv6 endpoint, for example, yields "[fd00.nip.io". The freeze
// records a domain after ValidateState has run, so an invalid one would be
// saved and then fail every later Save.
func recordSimpleDomain(st *State, domain string) {
	if ValidateDomain(domain) != nil {
		return
	}
	st.Networking.SimpleDomain = domain
}

// freezeLegacySimpleDomain records the endpoint domain of a loaded state that
// has been bootstrapped but has no SimpleDomain: an older Booty deployed its
// hosts under that name. Open calls it; the next save persists it.
func freezeLegacySimpleDomain(st *State) {
	if !usesNipDomain(*st) || strings.TrimSpace(st.Networking.SimpleDomain) != "" || BootstrapNotStarted(st.Bootstrap.Phase) {
		return
	}
	recordSimpleDomain(st, endpointNipDomain(st.ControlPlaneEndpoint))
}

// freezeSimpleDomainLocked records the current nip.io base domain of a
// platform that has been bootstrapped. saveStateLocked calls it, so the
// domain is recorded when the first bootstrap starts, and also when a
// platform bootstrapped with a custom domain later switches to simple
// exposure: otherwise a restart would take it for a legacy install. The
// caller holds m.mu.
func (m *Manager) freezeSimpleDomainLocked() {
	if BootstrapNotStarted(m.state.Bootstrap.Phase) || !usesNipDomain(m.state) || strings.TrimSpace(m.state.Networking.SimpleDomain) != "" {
		return
	}
	recordSimpleDomain(&m.state, m.state.BaseDomain())
}
