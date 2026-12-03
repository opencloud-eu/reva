// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"context"
	"net/netip"
	"testing"
	"time"

	provider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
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
	discovery := wellknown.OcmDiscoveryData{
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
