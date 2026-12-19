// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	provider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type directory struct {
	providers []*provider.ProviderInfo
}

func (g *directory) ListAllProviders(context.Context, *provider.ListAllProvidersRequest, ...grpc.CallOption) (*provider.ListAllProvidersResponse, error) {
	return &provider.ListAllProvidersResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Providers: g.providers}, nil
}

func TestNotificationJWKSAuthority(t *testing.T) {
	sender := "sender.example"
	c := Client{privatePeers: map[string][]netip.AddrPort{sender: {netip.MustParseAddrPort("10.0.0.1:443")}}}
	providers := &directory{}
	discovery := discoveryMetadata{
		Endpoint: "https://public-jwks.example/ocm",
		JWKSURI:  "https://public-jwks.example/keys",
	}
	target, private, err := c.jwksTarget(t.Context(), sender, discovery, providers)
	require.NoError(t, err)
	require.Equal(t, "public-jwks.example", target.Host)
	require.NoError(t, checkNotificationAddress("93.184.216.34:443", private))
	require.Error(t, checkNotificationAddress("10.0.0.1:443", private))
	require.Error(t, checkNotificationAddress("[64:ff9b::a00:1]:443", private))

	discovery.JWKSURI = "https://unlisted.example/keys"
	_, _, err = c.jwksTarget(t.Context(), sender, discovery, providers)
	require.Error(t, err)
	providers.providers = []*provider.ProviderInfo{{
		Domain: sender, Services: []*provider.Service{{Host: "unlisted.example"}},
	}}
	_, private, err = c.jwksTarget(t.Context(), sender, discovery, providers)
	require.NoError(t, err)
	require.NoError(t, checkNotificationAddress("10.0.0.1:443", private))

	discovery.JWKSURI = "https://sender.example/keys"
	_, private, err = c.jwksTarget(t.Context(), sender, discovery, providers)
	require.NoError(t, err)
	require.NoError(t, checkNotificationAddress("10.0.0.1:443", private))
	require.Error(t, checkNotificationAddress("10.0.0.1:444", private))
}

func TestNotificationEndpointAuthority(t *testing.T) {
	policy, err := New(true, time.Second, nil)
	require.NoError(t, err)
	directory := &directory{providers: []*provider.ProviderInfo{{
		Domain: "other.example", Services: []*provider.Service{{Host: "delegate.example"}},
	}}}
	_, err = policy.Endpoint(t.Context(), "sender.example", "https://delegate.example/ocm", directory)
	require.Error(t, err)
	directory.providers[0].Domain = "SENDER.EXAMPLE"
	target, err := policy.Endpoint(t.Context(), "sender.example", "https://delegate.example/ocm", directory)
	require.NoError(t, err)
	require.Equal(t, "delegate.example", target.Host)
	_, err = policy.Endpoint(t.Context(), "sender.example", "http://delegate.example/ocm", directory)
	require.Error(t, err)
}

func TestDiscoveryErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"connection refused", 0, "connection refused"},
		{"server error", http.StatusInternalServerError, "HTTP 500"},
		{"broken JSON", http.StatusOK, "unexpected end of JSON input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"private-marker":`)
			}))
			domain := strings.TrimPrefix(server.URL, "https://")
			if tc.status == 0 {
				server.Close()
			} else {
				defer server.Close()
			}
			client, err := New(true, time.Second, map[string][]string{domain: {domain}})
			require.NoError(t, err)
			_, err = client.Discover(t.Context(), domain)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "private-marker")
			switch tc.status {
			case 0:
				require.ErrorIs(t, err, syscall.ECONNREFUSED)
			case http.StatusOK:
				var syntax *json.SyntaxError
				require.ErrorAs(t, err, &syntax)
			}
		})
	}
}

func TestNotificationDiscoveryConsumedFields(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		field                                   string
		value                                   any
		validMetadata, allowedEndpoint, keyRead bool
		blockPrivate                            bool
	}{
		{name: "legacy resource protocols", validMetadata: true, allowedEndpoint: true, keyRead: true},
		{name: "missing enabled", field: "enabled"},
		{name: "disabled", field: "enabled", value: false},
		{name: "non-boolean enabled", field: "enabled", value: "true"},
		{name: "missing endpoint", field: "endPoint", validMetadata: true, keyRead: true},
		{name: "non-string endpoint", field: "endPoint", value: false},
		{name: "HTTP endpoint", field: "endPoint", value: "http://example.test/ocm", validMetadata: true, keyRead: true},
		{name: "unauthorized endpoint", field: "endPoint", value: "https://other.example/ocm", validMetadata: true, keyRead: true},
		{name: "capability object", field: "capabilities", value: map[string]bool{"notifications": true}},
		{name: "invalid criterion", field: "criteria", value: []bool{true}},
		{name: "missing key URI", field: "jwksUri", validMetadata: true, allowedEndpoint: true},
		{name: "non-string key URI", field: "jwksUri", value: []string{"https://example.test/keys"}},
		{name: "HTTP key URI", field: "jwksUri", value: "http://example.test/keys", validMetadata: true, allowedEndpoint: true},
		{name: "unauthorized key URI", field: "jwksUri", value: "https://other.example/keys", validMetadata: true, allowedEndpoint: true},
		{name: "private address without a peer socket", blockPrivate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var keyRequests atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
				origin := "https://" + r.Host
				metadata := map[string]any{
					"enabled": true, "endPoint": origin + "/ocm", "jwksUri": origin + "/keys",
					"resourceTypes": []map[string]any{{"name": "file", "protocols": map[string]string{"webdav": "/dav"}}},
				}
				if tc.field != "" {
					if tc.value == nil {
						delete(metadata, tc.field)
					} else {
						metadata[tc.field] = tc.value
					}
				}
				_ = json.NewEncoder(w).Encode(metadata)
			})
			mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
				keyRequests.Add(1)
				_, _ = io.WriteString(w, `{"keys":[]}`)
			})
			server := httptest.NewTLSServer(mux)
			defer server.Close()
			domain := strings.TrimPrefix(server.URL, "https://")

			var privatePeers map[string][]string
			if !tc.blockPrivate {
				privatePeers = map[string][]string{domain: {domain}}
			}
			c, err := New(true, time.Second, privatePeers)
			require.NoError(t, err)
			directory := &directory{}
			metadata, err := c.Discover(t.Context(), domain)
			if tc.validMetadata {
				require.NoError(t, err)
				_, err := c.Endpoint(t.Context(), domain, metadata.Endpoint, directory)
				require.Equal(t, tc.allowedEndpoint, err == nil)
			} else {
				require.Error(t, err)
			}
			keySet, err := c.JWKS(t.Context(), domain, directory)
			if tc.keyRead {
				require.NoError(t, err)
				require.JSONEq(t, `{"keys":[]}`, string(keySet))
				require.EqualValues(t, 1, keyRequests.Load())
			} else {
				require.Error(t, err)
				require.Zero(t, keyRequests.Load())
			}
		})
	}
}
