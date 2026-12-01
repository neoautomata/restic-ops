package restic

import (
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

func TestExtractRemoteAddressUsesProxy(t *testing.T) {
	proxyURL, err := url.Parse("http://proxy.corp.internal:8080")
	if err != nil {
		t.Fatal(err)
	}
	proxyFn := func(req *http.Request) (*url.URL, error) {
		if req.URL.User != nil {
			t.Errorf("proxy selector received credentials in URL")
		}
		return proxyURL, nil
	}
	addr, remote := extractRemoteAddressWithProxy("rest:https://user:secret@backup.example.com:8000/repo", proxyFn)
	if !remote || addr != "proxy.corp.internal:8080" {
		t.Fatalf("got (%q, %t), want (proxy.corp.internal:8080, true)", addr, remote)
	}
}
