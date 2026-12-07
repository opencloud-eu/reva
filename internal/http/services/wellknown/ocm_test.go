// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package wellknown

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestOCMDiscoveryResourceTypes(t *testing.T) {
	tests := []struct {
		name    string
		config  map[string]any
		enabled bool
		want    []resourceTypes
	}{
		{
			name:    "enabled defaults",
			config:  map[string]any{"endpoint": "https://example.org"},
			enabled: true,
			want: []resourceTypes{
				{Name: "file", ShareTypes: []string{"user"}, Protocols: map[string]string{"webdav": "/remote.php/dav/ocm"}},
				{Name: "folder", ShareTypes: []string{"user"}, Protocols: map[string]string{"webdav": "/remote.php/dav/ocm"}},
			},
		},
		{
			name: "configured file protocols",
			config: map[string]any{
				"endpoint":      "https://example.org/base",
				"webdav_root":   "/dav/ocm",
				"webapp_root":   "/apps",
				"enable_webapp": true,
				"enable_datatx": true,
			},
			enabled: true,
			want: []resourceTypes{
				{Name: "file", ShareTypes: []string{"user"}, Protocols: map[string]string{
					"webdav": "/base/dav/ocm", "datatx": "/base/dav/ocm", "webapp": "/base/apps",
				}},
				{Name: "folder", ShareTypes: []string{"user"}, Protocols: map[string]string{"webdav": "/base/dav/ocm"}},
			},
		},
		{
			name: "disabled",
			want: []resourceTypes{
				{Name: "file", ShareTypes: []string{}, Protocols: map[string]string{}},
			},
		},
	}
	routes := []struct{ path, agent, apiVersion string }{
		{"/.well-known/ocm", "", OCMAPIVersion},
		{"/ocm-provider", "Nextcloud Server Crawler", "1.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := map[string]any{}
			if tt.config != nil {
				cfg["ocmprovider"] = tt.config
			}
			log := zerolog.Nop()
			service, err := New(cfg, &log)
			if err != nil {
				t.Fatal(err)
			}
			for _, route := range routes {
				response := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodGet, route.path, nil)
				request.Header.Set("User-Agent", route.agent)
				service.Handler().ServeHTTP(response, request)
				var discovery OcmDiscoveryData
				if err := json.Unmarshal(response.Body.Bytes(), &discovery); err != nil {
					t.Fatal(err)
				}
				if response.Code != http.StatusOK || discovery.Enabled != tt.enabled || discovery.APIVersion != route.apiVersion {
					t.Fatalf("%s returned status %d and discovery %s", route.path, response.Code, response.Body)
				}
				if !reflect.DeepEqual(discovery.ResourceTypes, tt.want) {
					t.Errorf("%s returned resource types %+v, want %+v", route.path, discovery.ResourceTypes, tt.want)
				}
			}
		})
	}
}

func TestOCMKeyPublication(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "ed25519.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}

	log := zerolog.Nop()
	for _, tc := range []struct {
		name, mode string
		criteria   []string
	}{
		{name: "default"},
		{name: "permissive", mode: "permissive"},
		{name: "strict", mode: "strict", criteria: []string{"must-use-http-sig"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, err := New(map[string]any{"ocmprovider": map[string]any{
				"endpoint":      "https://example.org:8443/base",
				"signing_key":   keyFile,
				"http_sig_mode": tc.mode,
			}}, &log)
			require.NoError(t, err)
			require.Contains(t, service.Unprotected(), jwksPath)

			handler := service.Handler()
			for _, path := range []string{"/.well-known/ocm", "/ocm-provider"} {
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
				require.Equal(t, http.StatusOK, response.Code, path)
				var discovery OcmDiscoveryData
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &discovery))
				require.True(t, discovery.Enabled, path)
				require.Equal(t, "https://example.org:8443/base/ocm", discovery.Endpoint, path)
				require.Equal(t, "https://example.org:8443/.well-known/jwks.json", discovery.JWKSURI, path)
				require.ElementsMatch(t, []string{"invites", "webdav-uri", "protocol-object", "invite-wayf", "http-sig"}, discovery.Capabilities, path)
				require.Equal(t, tc.criteria, discovery.Criteria, path)
				require.Equal(t, []resourceTypes{
					{Name: "file", ShareTypes: []string{"user"}, Protocols: map[string]string{"webdav": "/base/remote.php/dav/ocm"}},
					{Name: "folder", ShareTypes: []string{"user"}, Protocols: map[string]string{"webdav": "/base/remote.php/dav/ocm"}},
				}, discovery.ResourceTypes, path)
			}

			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, jwksPath, nil))
			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, "application/jwk-set+json", response.Header().Get("Content-Type"))
			var jwks struct {
				Keys []map[string]string `json:"keys"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &jwks))
			require.Len(t, jwks.Keys, 1)
			key := jwks.Keys[0]
			require.NotContains(t, key, "d")
			require.Equal(t, "OKP", key["kty"])
			require.Equal(t, "Ed25519", key["crv"])
			require.Equal(t, "Ed25519", key["alg"])
			require.NotEmpty(t, key["kid"])
			require.Equal(t, base64.RawURLEncoding.EncodeToString(public), key["x"])
		})
	}

	for _, tt := range []struct{ name, endpoint string }{
		{"disabled", ""},
		{"relative", "/base"},
		{"invalid", "https://[bad"},
		{"missing host", "https://"},
		{"empty port", "https://example.org:"},
		{"port out of range", "https://example.org:65536"},
		{"credentials", "https://user:secret@example.org"},
		{"fragment", "https://example.org/#"},
		{"insecure", "http://example.org"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			service, err := New(map[string]any{"ocmprovider": map[string]any{
				"endpoint":    tt.endpoint,
				"signing_key": keyFile,
			}}, &log)
			require.Nil(t, service)
			require.ErrorContains(t, err, "wellknown.ocmprovider.endpoint")
			require.NotContains(t, err.Error(), "user:secret")
		})
	}
}

func TestOCMDiscoveryModeValidation(t *testing.T) {
	log := zerolog.Nop()
	for _, tc := range []struct {
		mode string
		want string
	}{
		{mode: "strict", want: "strict http_sig_mode requires signing_key"},
		{mode: "unknown", want: "http_sig_mode must be permissive or strict"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			service, err := New(map[string]any{"ocmprovider": map[string]any{
				"endpoint": "https://example.org", "http_sig_mode": tc.mode,
			}}, &log)
			require.Nil(t, service)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestOCMWithoutSigningKey(t *testing.T) {
	log := zerolog.Nop()
	service, err := New(map[string]any{"ocmprovider": map[string]any{"endpoint": "https://example.org"}}, &log)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(service.Unprotected(), jwksPath) {
		t.Fatal("JWKS path is unprotected without a signing key")
	}
	handler := service.Handler()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, jwksPath, nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("JWKS status %d, want 404", response.Code)
	}
	for _, path := range []string{"/.well-known/ocm", "/ocm-provider"} {
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, response.Code, path)
		var discovery map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &discovery))
		require.NotContains(t, discovery, "jwksUri", path)
		require.NotContains(t, discovery, "criteria", path)
		var capabilities []string
		require.NoError(t, json.Unmarshal(discovery["capabilities"], &capabilities))
		require.ElementsMatch(t, []string{"invites", "webdav-uri", "protocol-object", "invite-wayf"}, capabilities, path)
	}
}

func TestOCMInvalidSigningKeyFailsStartup(t *testing.T) {
	log := zerolog.Nop()
	path := filepath.Join(t.TempDir(), "bad.pem")
	for _, name := range []string{"missing", "malformed"} {
		t.Run(name, func(t *testing.T) {
			if name == "malformed" {
				if err := os.WriteFile(path, []byte("invalid key"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			service, err := New(map[string]any{"ocmprovider": map[string]any{
				"endpoint": "https://example.org", "signing_key": path,
			}}, &log)
			require.Nil(t, service)
			require.ErrorContains(t, err, "wellknown.ocmprovider.signing_key")
		})
	}
}
