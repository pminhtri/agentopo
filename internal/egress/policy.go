package egress

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

const maxHostLength = 253

// The last label must start with a letter, which excludes IPv4 literals and shorthands such as "127.1".
var domainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Policy is an exact-match allowlist of domain names; subdomains are not implied.
// An open policy is the opposite: it allows every name except the listed ones.
type Policy struct {
	hosts map[string]struct{}
	open  bool
}

// NewOpenPolicy allows every host name except the given ones. The proxy still refuses private addresses.
func NewOpenPolicy(except []string) (Policy, error) {
	p, err := NewPolicy(except)
	p.open = true
	return p, err
}

// NewPolicy builds a Policy; an empty list denies everything.
func NewPolicy(domains []string) (Policy, error) {
	hosts := make(map[string]struct{}, len(domains))
	for _, domain := range domains {
		host := normalizeHost(domain)
		if len(host) > maxHostLength || !domainPattern.MatchString(host) {
			return Policy{}, fmt.Errorf("invalid egress domain %q", domain)
		}
		hosts[host] = struct{}{}
	}
	return Policy{hosts: hosts}, nil
}

// check returns nil for a host that the sandbox may reach.
func (p Policy) check(host string) error {
	_, listed := p.hosts[host]
	switch {
	case !p.open && !listed:
		return fmt.Errorf("%w: host is not in the allowlist", ErrDenied)
	case !p.open:
		return nil
	case listed:
		return fmt.Errorf("%w: host is reachable only through its broker", ErrDenied)
	case len(host) > maxHostLength || !domainPattern.MatchString(host):
		// An address instead of a name would say nothing in the log about where data went.
		return fmt.Errorf("%w: not a host name", ErrDenied)
	default:
		return nil
	}
}

func normalizeHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// Special-purpose ranges that netip still reports as global unicast.
func reservedPrefixes() []netip.Prefix {
	return []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2002::/16"),
	}
}

func isPublic(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	// Outside 2000::/3 lie forms that can embed private IPv4 addresses, such as NAT64.
	if addr.Is6() && !netip.MustParsePrefix("2000::/3").Contains(addr) {
		return false
	}
	for _, prefix := range reservedPrefixes() {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}
