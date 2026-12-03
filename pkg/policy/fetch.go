package policy

import (
	"fmt"
	"net"
	"os"
	"strings"
)

// Domain allowlist for the opt-in fetch_url tool. Nothing is reachable unless the user names it:
// an entry is an exact host (no wildcards, no scheme, no path), optionally with an explicit port;
// without a port only 443 is allowed.

// NormalizeFetchEntry validates and canonicalizes one --allow-fetch / constraints.fetch_domains
// entry to host:port form ("example.org:443").
func NormalizeFetchEntry(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("allow-fetch: empty domain")
	}
	if strings.ContainsAny(s, "/?#@ \t*") || strings.Contains(s, "://") {
		return "", fmt.Errorf("allow-fetch %q: want an exact host or host:port (no scheme, path, userinfo or wildcard)", raw)
	}
	host, port := s, "443"
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]")
		if end < 0 {
			return "", fmt.Errorf("allow-fetch %q: unbalanced bracket", raw)
		}
		host = s[1:end]
		if rest := s[end+1:]; rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", fmt.Errorf("allow-fetch %q: bad port", raw)
			}
			port = rest[1:]
		}
		if net.ParseIP(host) == nil {
			return "", fmt.Errorf("allow-fetch %q: brackets are for IPv6 literals only", raw)
		}
	} else if strings.Count(s, ":") == 1 {
		h, p, err := net.SplitHostPort(s)
		if err != nil {
			return "", fmt.Errorf("allow-fetch %q: %v", raw, err)
		}
		host, port = h, p
	} else if strings.Count(s, ":") > 1 {
		if net.ParseIP(s) == nil {
			return "", fmt.Errorf("allow-fetch %q: invalid host", raw)
		}
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || !validFetchHost(host) {
		return "", fmt.Errorf("allow-fetch %q: invalid host", raw)
	}
	if !validPort(port) {
		return "", fmt.Errorf("allow-fetch %q: invalid port", raw)
	}
	return net.JoinHostPort(host, port), nil
}

func validPort(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	n := 0
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= 1 && n <= 65535
}

func validFetchHost(h string) bool {
	if net.ParseIP(h) != nil {
		return true
	}
	for _, c := range h {
		ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.'
		if !ok {
			return false
		}
	}
	return !strings.HasPrefix(h, ".") && !strings.Contains(h, "..")
}

// NormalizeFetchEntries validates and canonicalizes a list, dropping duplicates (order kept).
func NormalizeFetchEntries(raw []string) ([]string, error) {
	out := []string{}
	for _, r := range raw {
		e, err := NormalizeFetchEntry(r)
		if err != nil {
			return nil, err
		}
		if !containsName(out, e) {
			out = append(out, e)
		}
	}
	return out, nil
}

// ValidateFetchDomains rejects any malformed entry.
func ValidateFetchDomains(names []string) error {
	_, err := NormalizeFetchEntries(names)
	return err
}

// EffectiveFetchDomains applies the global and agent layers (operator-set via
// LOOM_GLOBAL_FETCH_DOMAINS / LOOM_AGENT_FETCH_DOMAINS, comma-separated) to the task list,
// like EffectiveOpenWrappers: the result is global ∩ agent ∩ task, an unset layer does not
// restrict, and no layer widens another. Malformed entries are dropped (they can never match).
func EffectiveFetchDomains(task []string) []string {
	norm := func(in []string) []string {
		out, _ := NormalizeFetchEntries(validEntries(in))
		return out
	}
	layer := func(env string) []string {
		v := strings.TrimSpace(os.Getenv(env))
		if v == "" {
			return norm(task)
		}
		return norm(strings.Split(v, ","))
	}
	t := norm(task)
	return IntersectOpenWrappers(IntersectOpenWrappers(layer("LOOM_GLOBAL_FETCH_DOMAINS"), layer("LOOM_AGENT_FETCH_DOMAINS")), t)
}

func validEntries(in []string) []string {
	out := []string{}
	for _, e := range in {
		if _, err := NormalizeFetchEntry(e); err == nil {
			out = append(out, e)
		}
	}
	return out
}

// FetchAllowed reports whether hostport (canonical host:port) is in the effective allowlist.
func FetchAllowed(cfg *PolicyConfig, hostport string) bool {
	return cfg != nil && containsName(cfg.FetchDomains, hostport)
}

// FetchHostNamedPrivate reports whether the user named a private-network target explicitly:
// an IP literal or the name "localhost". Only such an entry may reach a loopback, private or
// link-local address; a DNS name never may (a name that resolves into the private network is
// refused after resolution).
func FetchHostNamedPrivate(host string) bool {
	return net.ParseIP(host) != nil || host == "localhost"
}

var fetchBlockedNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "64:ff9b::/96", "2001:db8::/32",
		// Teredo (2001::/32) tunnels to an IPv4 host this check cannot see; IPv4-compatible
		// ::a.b.c.d (deprecated, ::/96) would reach the embedded IPv4 address.
		"2001::/32", "::/96",
	} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

// FetchPrivateIP reports whether ip is not a globally routable unicast address: loopback,
// RFC 1918 / ULA private, link-local (incl. cloud metadata 169.254.0.0/16), multicast,
// unspecified, CGNAT, documentation and other reserved ranges. An IPv4 address embedded in an
// IPv4-mapped or 6to4 IPv6 address is judged as that IPv4 address; Teredo and IPv4-compatible
// addresses are always refused.
func FetchPrivateIP(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	} else if len(ip) == net.IPv6len && ip[0] == 0x20 && ip[1] == 0x02 {
		return FetchPrivateIP(net.IPv4(ip[2], ip[3], ip[4], ip[5])) // 6to4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, n := range fetchBlockedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
