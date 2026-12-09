package main

import (
	"strings"
	"testing"
)

func TestMCPOptionsTLSFlags(t *testing.T) {
	cases := []struct {
		name    string
		opts    MCPServerOptions
		wantErr string
	}{
		{name: "http without TLS", opts: MCPServerOptions{Transport: mcpTransportHTTP}},
		{name: "http with both files", opts: MCPServerOptions{Transport: mcpTransportHTTP, TLSCertFile: "tls.crt", TLSKeyFile: "tls.key"}},
		{name: "http with only the certificate", opts: MCPServerOptions{Transport: mcpTransportHTTP, TLSCertFile: "tls.crt"}, wantErr: "set together"},
		{name: "http with only the key", opts: MCPServerOptions{Transport: mcpTransportHTTP, TLSKeyFile: "tls.key"}, wantErr: "set together"},
		{name: "stdio", opts: MCPServerOptions{Transport: mcpTransportStdio}},
		{name: "stdio with TLS", opts: MCPServerOptions{Transport: mcpTransportStdio, TLSCertFile: "tls.crt", TLSKeyFile: "tls.key"}, wantErr: "apply only to --transport=http"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.opts.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}
