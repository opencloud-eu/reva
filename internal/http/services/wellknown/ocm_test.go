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
	service, err := New(map[string]any{"ocmprovider": map[string]any{
		"endpoint":      "https://example.org:8443/base",
		"signing_key":   keyFile,
		"http_sig_mode": "strict",
	}}, &log)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(service.Unprotected(), jwksPath) {
		t.Fatalf("JWKS path missing from unprotected routes: %v", service.Unprotected())
	}

	handler := service.Handler()
	for _, path := range []string{"/.well-known/ocm", "/ocm-provider"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		var discovery OcmDiscoveryData
		if err := json.Unmarshal(response.Body.Bytes(), &discovery); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || !discovery.Enabled || discovery.JWKSURI != "https://example.org:8443/.well-known/jwks.json" {
			t.Fatalf("%s status %d, discovery %s", path, response.Code, response.Body)
		}
		if !slices.Equal(discovery.Capabilities, []string{"invites", "webdav-uri", "protocol-object", "invite-wayf"}) || len(discovery.Criteria) != 0 {
			t.Fatalf("unexpected discovery capabilities or criteria: %s", response.Body)
		}
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, jwksPath, nil))
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/jwk-set+json" {
		t.Fatalf("JWKS status %d, headers %v", response.Code, response.Header())
	}
	var jwks struct {
		Keys []map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &jwks); err != nil {
		t.Fatal(err)
	}
	if len(jwks.Keys) != 1 {
		t.Fatalf("got %d published keys, want 1", len(jwks.Keys))
	}
	key := jwks.Keys[0]
	if _, private := key["d"]; private {
		t.Fatal("JWKS contains private key material")
	}
	if key["kty"] != "OKP" || key["crv"] != "Ed25519" || key["alg"] != "Ed25519" || key["kid"] == "" ||
		key["x"] != base64.RawURLEncoding.EncodeToString(public) {
		t.Fatalf("unexpected public key: %v", key)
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
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/ocm", nil))
	var discovery map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &discovery); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"jwksUri", "criteria"} {
		if _, ok := discovery[field]; ok {
			t.Errorf("discovery includes %s without a signing key", field)
		}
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
