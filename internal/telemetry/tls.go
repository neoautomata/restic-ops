package telemetry

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

const defaultHTTPTimeout = 10 * time.Second

// NewHTTPClient creates an HTTP client with optional custom CA roots or TLS bypass.
func NewHTTPClient(caCertFile string, insecureTLS bool, timeout time.Duration) (*http.Client, error) {
	caPath := strings.TrimSpace(caCertFile)
	if caPath != "" && insecureTLS {
		return nil, errors.New("cannot combine CA certificate file with insecure TLS")
	}

	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: insecureTLS, //nolint:gosec // Operator explicitly enabled TLS bypass for this endpoint.
	}

	if caPath != "" {
		pemData, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("read CA certificate %q: %w", caPath, err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemData) {
			return nil, fmt.Errorf("parse CA certificate %q: no valid PEM certificates", caPath)
		}
		tlsCfg.RootCAs = pool
	}

	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
		}
	}
	transport.TLSClientConfig = tlsCfg

	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}, nil
}
