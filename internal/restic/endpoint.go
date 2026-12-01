package restic

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// ExtractRemoteAddress extracts a probeable TCP host:port from a remote restic repository URI.
// It returns false for local paths and backends that do not use direct HTTP or S3 TCP hosts.
func ExtractRemoteAddress(repoURI string) (string, bool) {
	return extractRemoteAddressWithProxy(repoURI, http.ProxyFromEnvironment)
}

func extractRemoteAddressWithProxy(repoURI string, proxyFn func(*http.Request) (*url.URL, error)) (string, bool) {
	trimmed := strings.TrimSpace(repoURI)
	if trimmed == "" {
		return "", false
	}

	var u *url.URL
	switch {
	case strings.HasPrefix(trimmed, "s3:"):
		rest := strings.TrimPrefix(trimmed, "s3:")
		if rest == "" {
			return "", false
		}
		if strings.HasPrefix(rest, "//") {
			rest = "https:" + rest
		} else if !hasURLScheme(rest) {
			rest = "https://" + rest
		}
		parsed, err := url.Parse(rest)
		if err != nil {
			return "", false
		}
		u = parsed

	case strings.HasPrefix(trimmed, "rest:"):
		rest := strings.TrimPrefix(trimmed, "rest:")
		parsed, err := url.Parse(rest)
		if err != nil {
			return "", false
		}
		u = parsed

	default:
		return "", false
	}

	return resolveHTTPTargetAddress(u, proxyFn)
}

func hasURLScheme(s string) bool {
	idx := strings.Index(s, "://")
	if idx <= 0 {
		return false
	}
	return !strings.ContainsAny(s[:idx], "/?#")
}

func resolveHTTPTargetAddress(u *url.URL, proxyFn func(*http.Request) (*url.URL, error)) (string, bool) {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	host := u.Hostname()
	if host == "" {
		return "", false
	}

	if proxyFn != nil {
		// Strip credentials before asking the proxy selector for a route.
		clean := *u
		clean.User = nil
		if proxyURL, err := proxyFn(&http.Request{URL: &clean}); err == nil && proxyURL != nil && proxyURL.Hostname() != "" {
			if addr, ok := urlHostPort(proxyURL); ok {
				return addr, true
			}
		}
	}

	return urlHostPort(u)
}

func urlHostPort(u *url.URL) (string, bool) {
	if u == nil {
		return "", false
	}
	host := u.Hostname()
	if host == "" {
		return "", false
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			return "", false
		}
	}
	return net.JoinHostPort(host, port), true
}
