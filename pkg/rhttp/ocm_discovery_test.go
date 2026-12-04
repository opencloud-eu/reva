// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package rhttp

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/opencloud-eu/reva/v3/internal/http/services/ocmd"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
	"github.com/opencloud-eu/reva/v3/pkg/sharedconf"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestOCMDiscoveryWithRegisteredServices(t *testing.T) {
	require.NoError(t, sharedconf.Decode(map[string]any{"jwt_secret": "test-only-shared-key"}))
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600))

	const endpoint = "https://local.example:8443"
	const jwksPath = "/.well-known/jwks.json"
	for _, tc := range []struct {
		name              string
		discoveryDisabled bool
		publishesKey      bool
		ingressRegistered bool
		ingressEnabled    bool
		mode              string
	}{
		{name: "discovery only"},
		{name: "disabled ingress", ingressRegistered: true},
		{name: "enabled ingress without a publication key", ingressRegistered: true, ingressEnabled: true},
		{name: "strict ingress without a publication key", ingressRegistered: true, ingressEnabled: true, mode: "strict"},
		{name: "disabled discovery with enabled ingress", discoveryDisabled: true, ingressRegistered: true, ingressEnabled: true},
		{name: "key publisher without ingress", publishesKey: true},
		{name: "key publisher with disabled ingress", publishesKey: true, ingressRegistered: true},
		{name: "permissive key publisher with enabled ingress", publishesKey: true, ingressRegistered: true, ingressEnabled: true, mode: "permissive"},
		{name: "strict key publisher with enabled ingress", publishesKey: true, ingressRegistered: true, ingressEnabled: true, mode: "strict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discoveryConfig := map[string]any{}
			if !tc.discoveryDisabled {
				discoveryConfig["endpoint"] = endpoint
			}
			if tc.publishesKey {
				discoveryConfig["signing_key"] = keyFile
				discoveryConfig["http_sig_mode"] = tc.mode
			}
			services := map[string]any{
				"wellknown": map[string]any{"ocmprovider": discoveryConfig},
			}
			if tc.ingressRegistered {
				services["ocmd"] = map[string]any{"http_sig": tc.ingressEnabled, "http_sig_mode": tc.mode, "endpoint": endpoint}
			}
			server, err := New(map[string]any{"services": services}, zerolog.Nop(), noop.NewTracerProvider())
			require.NoError(t, err)
			require.NoError(t, server.registerServices())

			var capabilities, criteria []string
			if !tc.discoveryDisabled {
				capabilities = []string{"invites", "webdav-uri", "protocol-object", "invite-wayf"}
				if tc.ingressEnabled {
					capabilities = append(capabilities, "notifications")
				}
			}
			var jwksURI string
			jwksStatus := http.StatusNotFound
			if tc.publishesKey {
				capabilities = append(capabilities, "http-sig")
				jwksURI = endpoint + jwksPath
				jwksStatus = http.StatusOK
				if tc.mode == "strict" {
					criteria = []string{"must-use-http-sig"}
				}
			}
			for _, path := range []string{"/.well-known/ocm", "/ocm-provider"} {
				rec := httptest.NewRecorder()
				server.handlers[""].ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				require.Equal(t, http.StatusOK, rec.Code, path)
				var data wellknown.OcmDiscoveryData
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &data))
				require.Equal(t, !tc.discoveryDisabled, data.Enabled, path)
				require.Equal(t, jwksURI, data.JWKSURI, path)
				require.ElementsMatch(t, capabilities, data.Capabilities, path)
				require.Equal(t, criteria, data.Criteria, path)
			}
			rec := httptest.NewRecorder()
			server.handlers[""].ServeHTTP(rec, httptest.NewRequest(http.MethodGet, jwksPath, nil))
			require.Equal(t, jwksStatus, rec.Code)
		})
	}
}
