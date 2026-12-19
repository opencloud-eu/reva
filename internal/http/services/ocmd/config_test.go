// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestOCMHTTPSignatureStartup(t *testing.T) {
	log := zerolog.Nop()
	for _, tc := range []struct {
		name     string
		enabled  bool
		mode     string
		endpoint string
		peers    map[string][]string
		want     string
	}{
		{name: "disabled with no shared JWT secret"},
		{name: "strict without verification", mode: "strict", want: "strict http_sig_mode requires http_sig"},
		{name: "unknown mode", mode: "unknown", want: "http_sig_mode must be permissive or strict"},
		{name: "enabled with no endpoint", enabled: true, want: "http_sig requires an absolute HTTPS endpoint"},
		{name: "enabled with HTTP endpoint", enabled: true, endpoint: "http://local.example", want: "http_sig requires an absolute HTTPS endpoint"},
		{name: "enabled with invalid peer socket", enabled: true, endpoint: "https://local.example", peers: map[string][]string{"peer.example": {"127.0.0.1"}}, want: "http_sig_private_peers"},
		{name: "enabled with no shared JWT secret", enabled: true, endpoint: "https://local.example:8443/public", want: "shared.jwt_secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, err := New(map[string]any{
				"gatewaysvc": "127.0.0.1:19000", "http_sig": tc.enabled, "http_sig_mode": tc.mode,
				"endpoint": tc.endpoint, "http_sig_private_peers": tc.peers,
			}, &log)
			if tc.want == "" {
				require.NoError(t, err)
				require.False(t, service.(*svc).NotificationIngressEnabled())
				return
			}
			require.Nil(t, service)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
