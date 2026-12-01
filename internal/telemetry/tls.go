package telemetry

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
)

const (
	defaultHTTPTimeout = 10 * time.Second
	maxCACertBytes     = 10 << 20
)

// NewHTTPClient creates an HTTP client with optional custom CA roots or TLS bypass.
func NewHTTPClient(caCertFile string, insecureTLS bool, timeout time.Duration) (*http.Client, error) {
	caPath := strings.TrimSpace(caCertFile)
	if caPath != "" && insecureTLS {
		return nil, errors.New("do not combine CA certificate file with insecure TLS")
	}

	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: insecureTLS, //nolint:gosec // Operator explicitly enabled TLS bypass for this endpoint.
	}

	if caPath != "" {
		pemData, err := readCACertFile(caPath)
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

	transport := newTransport(http.DefaultTransport, tlsCfg)

	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("HTTP client rejects redirects")
		},
	}, nil
}

func newTransport(base http.RoundTripper, tlsCfg *tls.Config) *http.Transport {
	var transport *http.Transport
	if dt, ok := base.(*http.Transport); ok && dt != nil {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}
	}
	transport.TLSClientConfig = tlsCfg
	return transport
}

func readCACertFile(caPath string) ([]byte, error) {
	// Pass O_NONBLOCK so a FIFO does not block on open.
	// Follow symlinks because system CA bundles often use symlinks.
	f, err := os.OpenFile(caPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() {
		// Ignore close errors on a read-only certificate handle.
		_ = f.Close()
	}()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("path is not a regular file")
	}
	if info.Size() > maxCACertBytes {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes", maxCACertBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxCACertBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCACertBytes {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes", maxCACertBytes)
	}
	return data, nil
}
