package imagex

// Cover-proxy SSRF depth (D4). ServeRemote fetches URLs from
// stored scrape metadata and fetchTMDB fetches from the
// operator-configured TMDB image host; neither may reach
// private/loopback/link-local addresses (a poisoned scrape
// row pointing at 172.17.0.1:8420 or a LAN admin page must
// not turn the poster proxy into an internal scanner).
//
// Three layers, all default-on:
//  1. URL layer: IP-literal hosts in non-public ranges and
//     localhost/*.local names are rejected before any fetch,
//     and re-checked on every redirect hop.
//  2. Dial layer (direct connections): the hostname is
//     resolved here, every answer must be public, and the
//     validated IP is dialed directly — DNS rebinding
//     between check and dial cannot swap in a private IP.
//     TLS still verifies against the original hostname
//     (transport ServerName comes from the URL, not the dial
//     address).
//  3. Proxy case: when an operator-configured proxy would be
//     used, DNS resolution happens at the proxy (trusted,
//     operator-chosen), so only layer 1 applies; forcing the
//     dial guard there would reject the LAN proxy itself.
//
// Escape hatch: TESEA_IMAGE_ALLOW_PRIVATE=1 disables the
// guard for an operator who deliberately mirrors covers on
// the LAN (tmdb_image_base_url to a private host). Tests use
// it for httptest origins on 127.0.0.1.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
)

func allowPrivateImages() bool {
	return os.Getenv("TESEA_IMAGE_ALLOW_PRIVATE") == "1"
}

var errPrivateImageHost = errors.New("imagex: private/loopback image host refused")

// isPublicIP reports whether ip is a globally routable
// unicast address. net.IP.IsPrivate covers RFC1918 + ULA;
// the rest (loopback, link-local incl. 169.254.169.254
// metadata, multicast, unspecified, CGNAT 100.64/10,
// documentation/benchmark ranges) is rejected explicitly.
func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || !ip.IsGlobalUnicast() {
		return false
	}
	// IsGlobalUnicast is true for CGNAT/documentation in Go;
	// exclude the non-routable special ranges by hand.
	for _, cidr := range []string{
		"100.64.0.0/10",   // CGNAT shared address space
		"192.0.0.0/24",    // IETF special registry
		"192.0.2.0/24",    // TEST-NET-1
		"198.51.100.0/24", // TEST-NET-2
		"203.0.113.0/24",  // TEST-NET-3
		"198.18.0.0/15",   // benchmarking
		"240.0.0.0/4",     // reserved (incl. broadcast)
		"2001:db8::/32",   // documentation v6
	} {
		_, n, err := net.ParseCIDR(cidr)
		if err == nil && n.Contains(ip) {
			return false
		}
	}
	return true
}

// validateImageURL is layer 1: scheme + host shape. Hostnames
// pass here (resolution is layer 2's job); IP literals and
// local names are decided immediately.
func validateImageURL(raw string) error {
	if allowPrivateImages() {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.User != nil {
		return fmt.Errorf("imagex: bad image url")
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return errPrivateImageHost
	}
	if ip := net.ParseIP(host); ip != nil && !isPublicIP(ip) {
		return errPrivateImageHost
	}
	return nil
}

// guardedDialContext is layer 2: resolve, require every
// answer public, dial a validated IP literal.
func guardedDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if allowPrivateImages() {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("imagex: no addresses for %s", host)
	}
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return nil, errPrivateImageHost
		}
	}
	d := net.Dialer{Timeout: 10 * time.Second}
	var lastErr error
	for _, ip := range ips {
		conn, err := d.DialContext(ctx, network,
			net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

var guardedTransport = func() *http.Transport {
	tr := httpx.Transport().Clone()
	tr.Proxy = nil // direct only; proxy case uses shared client
	tr.DialContext = guardedDialContext
	return tr
}()

// imageHTTPClient picks the client for one cover fetch:
// guarded direct dial when no proxy applies, shared client
// (layer 1 only) when the operator proxy resolves DNS.
// Redirects are capped and re-validated at layer 1 either way.
func imageHTTPClient(rawURL string, timeout time.Duration) (*http.Client, error) {
	if err := validateImageURL(rawURL); err != nil {
		return nil, err
	}
	transport := http.RoundTripper(guardedTransport)
	if !allowPrivateImages() {
		if proxy, err := httpx.ProxyForURL(rawURL); err == nil && proxy != nil {
			transport = httpx.Transport()
		}
	} else {
		transport = httpx.Transport()
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("imagex: too many redirects")
			}
			return validateImageURL(req.URL.String())
		},
	}, nil
}
