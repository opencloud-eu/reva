// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package rhttp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	_ "github.com/opencloud-eu/reva/v3/internal/http/services/ocmd"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
	"github.com/opencloud-eu/reva/v3/pkg/sharedconf"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestDiscoveryAdvertisesRegisteredNotificationIngress(t *testing.T) {
	require.NoError(t, sharedconf.Decode(map[string]any{"jwt_secret": "test-only-shared-key"}))
	for _, tc := range []struct {
		name       string
		registered bool
		enabled    bool
		mode       string
	}{
		{name: "discovery only"},
		{name: "disabled ingress", registered: true},
		{name: "enabled ingress", registered: true, enabled: true},
		{name: "strict enabled ingress", registered: true, enabled: true, mode: "strict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			services := map[string]any{
				"wellknown": map[string]any{"ocmprovider": map[string]any{"endpoint": "https://local.example"}},
			}
			if tc.registered {
				services["ocmd"] = map[string]any{"http_sig": tc.enabled, "http_sig_mode": tc.mode, "endpoint": "https://local.example"}
			}
			server, err := New(map[string]any{"services": services}, zerolog.Nop(), noop.NewTracerProvider())
			require.NoError(t, err)
			require.NoError(t, server.registerServices())
			rec := httptest.NewRecorder()
			server.handlers[""].ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/ocm", nil))
			require.Equal(t, http.StatusOK, rec.Code)
			var data wellknown.OcmDiscoveryData
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &data))
			if tc.enabled {
				require.Contains(t, data.Capabilities, "notifications")
			} else {
				require.NotContains(t, data.Capabilities, "notifications")
			}
			require.NotContains(t, data.Capabilities, "http-sig")
			require.Empty(t, data.Criteria)
		})
	}
}
