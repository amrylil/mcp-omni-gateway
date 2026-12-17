package security

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// ValidateOutboundURL verifies that an outbound HTTP target URL does not resolve to
// loopback, private, link-local, or cloud metadata IP ranges unless the hostname
// or IP is explicitly present in allowedHosts.
func ValidateOutboundURL(rawURL string, allowedHosts []string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported URL scheme %q (only http/https allowed)", u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("URL must not contain userinfo credentials")
	}

	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return fmt.Errorf("URL missing hostname")
	}

	allowed := make(map[string]struct{}, len(allowedHosts))
	for _, h := range allowedHosts {
		clean := strings.ToLower(strings.Trim(strings.TrimSpace(h), "[]"))
		if clean != "" {
			allowed[clean] = struct{}{}
		}
	}
	if _, ok := allowed[host]; ok {
		return nil
	}

	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return fmt.Errorf("destination IP %s is blocked by SSRF policy (add host to SSRF_ALLOWED_HOSTS if intentional)", ip.String())
		}
		return nil
	}

	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("internal hostname %q is blocked by SSRF policy (add host to SSRF_ALLOWED_HOSTS if intentional)", host)
	}

	ips, lookupErr := net.LookupIP(host)
	if lookupErr == nil {
		for _, ip := range ips {
			if isBlockedIP(ip) {
				return fmt.Errorf("hostname %q resolves to private/blocked IP %s", host, ip.String())
			}
		}
	}
	return nil
}

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}
