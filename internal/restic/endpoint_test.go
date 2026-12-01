package restic

import (
	"errors"
	"net/http"
	"net/url"
	"testing"
)

func TestExtractRemoteAddress(t *testing.T) {
	tests := []struct {
		name       string
		uri        string
		wantAddr   string
		wantRemote bool
	}{
		{
			name:       "s3 https with explicit port",
			uri:        "s3:https://truenas.example.com:9000/restic",
			wantAddr:   "truenas.example.com:9000",
			wantRemote: true,
		},
		{
			name:       "s3 https default port",
			uri:        "s3:https://minio.example.internal/restic",
			wantAddr:   "minio.example.internal:443",
			wantRemote: true,
		},
		{
			name:       "s3 http default port",
			uri:        "s3:http://minio.local/restic",
			wantAddr:   "minio.local:80",
			wantRemote: true,
		},
		{
			name:       "s3 schemeless defaults to https 443",
			uri:        "s3:s3.amazonaws.com/my-bucket/prefix",
			wantAddr:   "s3.amazonaws.com:443",
			wantRemote: true,
		},
		{
			name:       "s3 schemeless with port",
			uri:        "s3:truenas.example.com:9000/restic",
			wantAddr:   "truenas.example.com:9000",
			wantRemote: true,
		},
		{
			name:       "s3 double-slash shorthand",
			uri:        "s3://truenas.example.com:9000/restic",
			wantAddr:   "truenas.example.com:9000",
			wantRemote: true,
		},
		{
			name:       "s3 ipv6 with port",
			uri:        "s3:https://[fd00::1]:9000/restic",
			wantAddr:   "[fd00::1]:9000",
			wantRemote: true,
		},
		{
			name:       "s3 strips embedded credentials",
			uri:        "s3:https://user:secret@truenas.example.com:9000/restic",
			wantAddr:   "truenas.example.com:9000",
			wantRemote: true,
		},
		{
			name:       "rest https with port and credentials stripped",
			uri:        "rest:https://backup:pw@backup.example.com:8000/repo",
			wantAddr:   "backup.example.com:8000",
			wantRemote: true,
		},
		{
			name:       "rest https default port",
			uri:        "rest:https://backup.example.com/repo",
			wantAddr:   "backup.example.com:443",
			wantRemote: true,
		},
		{
			name:       "rest http default port",
			uri:        "rest:http://10.0.0.5/repo",
			wantAddr:   "10.0.0.5:80",
			wantRemote: true,
		},
		{
			name:       "local unix path",
			uri:        "/srv/restic",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "local scheme",
			uri:        "local:/srv/restic",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "windows path",
			uri:        `C:\restic\repo`,
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "sftp backend skipped to preserve ssh config aliases",
			uri:        "sftp:user@backup-alias:/srv/restic",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "b2 backend skipped",
			uri:        "b2:bucketname:path/to/repo",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "empty string",
			uri:        "   ",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "rest with unsupported scheme",
			uri:        "rest:ftp://backup.example.com/repo",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "s3 uppercase https with explicit port",
			uri:        "s3:HTTPS://truenas.example.com:9000/restic",
			wantAddr:   "truenas.example.com:9000",
			wantRemote: true,
		},
		{
			name:       "s3 uppercase http default port",
			uri:        "s3:HTTP://minio.local/restic",
			wantAddr:   "minio.local:80",
			wantRemote: true,
		},
		{
			name:       "rest uppercase https default port",
			uri:        "rest:HTTPS://backup.example.com/repo",
			wantAddr:   "backup.example.com:443",
			wantRemote: true,
		},
		{
			name:       "s3 non-http ftp scheme rejected",
			uri:        "s3:ftp://bad.example/bucket",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "s3 non-http file scheme rejected",
			uri:        "s3:file:///tmp/bucket",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "s3 empty body rejected",
			uri:        "s3:",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "s3 malformed ipv6 URL rejected",
			uri:        "s3:https://[::1/restic",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "rest malformed ipv6 URL rejected",
			uri:        "rest:https://[::1/repo",
			wantAddr:   "",
			wantRemote: false,
		},
		{
			name:       "s3 empty host rejected",
			uri:        "s3:https:///bucket",
			wantAddr:   "",
			wantRemote: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			addr, remote := extractRemoteAddressWithProxy(tc.uri, nil)
			if addr != tc.wantAddr || remote != tc.wantRemote {
				t.Errorf("extractRemoteAddressWithProxy(%q) = (%q, %t), want (%q, %t)",
					tc.uri, addr, remote, tc.wantAddr, tc.wantRemote)
			}
		})
	}
}

func TestExtractRemoteAddressDirect(t *testing.T) {
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(key, "")
	}

	addr, remote := ExtractRemoteAddress("s3:HTTPS://truenas.example.com:9000/restic")
	if !remote || addr != "truenas.example.com:9000" {
		t.Fatalf("ExtractRemoteAddress remote got (%q, %t), want (truenas.example.com:9000, true)", addr, remote)
	}

	addr, remote = ExtractRemoteAddress("/srv/restic")
	if remote || addr != "" {
		t.Fatalf("ExtractRemoteAddress local got (%q, %t), want (\"\", false)", addr, remote)
	}
}

func TestExtractRemoteAddressUsesProxy(t *testing.T) {
	tests := []struct {
		name      string
		proxyRaw  string
		proxyErr  error
		wantAddr  string
		wantProxy bool
	}{
		{
			name:      "http proxy with explicit port",
			proxyRaw:  "http://proxy.corp.internal:8080",
			wantAddr:  "proxy.corp.internal:8080",
			wantProxy: true,
		},
		{
			name:      "http proxy default port",
			proxyRaw:  "http://proxy.corp.internal",
			wantAddr:  "proxy.corp.internal:80",
			wantProxy: true,
		},
		{
			name:      "https proxy default port",
			proxyRaw:  "https://proxy.corp.internal",
			wantAddr:  "proxy.corp.internal:443",
			wantProxy: true,
		},
		{
			name:      "socks5 proxy default port",
			proxyRaw:  "socks5://socks.corp.internal",
			wantAddr:  "socks.corp.internal:1080",
			wantProxy: true,
		},
		{
			name:      "socks5h proxy default port",
			proxyRaw:  "socks5h://socks.corp.internal",
			wantAddr:  "socks.corp.internal:1080",
			wantProxy: true,
		},
		{
			name:      "unsupported proxy scheme falls back to target",
			proxyRaw:  "ftp://proxy.corp.internal",
			wantAddr:  "backup.example.com:8000",
			wantProxy: true,
		},
		{
			name:      "proxy error falls back to target",
			proxyErr:  errors.New("invalid proxy config"),
			wantAddr:  "backup.example.com:8000",
			wantProxy: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var proxyURL *url.URL
			if tc.proxyRaw != "" {
				var err error
				proxyURL, err = url.Parse(tc.proxyRaw)
				if err != nil {
					t.Fatal(err)
				}
			}
			proxyFn := func(req *http.Request) (*url.URL, error) {
				if req.URL.User != nil {
					t.Errorf("proxy selector received credentials in URL")
				}
				if tc.proxyErr != nil {
					return nil, tc.proxyErr
				}
				return proxyURL, nil
			}
			addr, remote := extractRemoteAddressWithProxy("rest:https://user:secret@backup.example.com:8000/repo", proxyFn)
			if remote != tc.wantProxy || addr != tc.wantAddr {
				t.Fatalf("got (%q, %t), want (%q, %t)", addr, remote, tc.wantAddr, tc.wantProxy)
			}
		})
	}
}
