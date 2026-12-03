// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocmcore "github.com/cs3org/go-cs3apis/cs3/ocm/core/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	ocmnotification "github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type notificationGateway struct {
	gateway.GatewayAPIClient
	allowed   bool
	mutation  func(*ocmcore.UpdateOCMCoreShareRequest)
	delete    func(*ocmcore.DeleteOCMCoreShareRequest)
	providers []*provider.ProviderInfo
}

func (g *notificationGateway) IsProviderAllowed(context.Context, *provider.IsProviderAllowedRequest, ...grpc.CallOption) (*provider.IsProviderAllowedResponse, error) {
	code := rpc.Code_CODE_PERMISSION_DENIED
	if g.allowed {
		code = rpc.Code_CODE_OK
	}
	return &provider.IsProviderAllowedResponse{Status: &rpc.Status{Code: code}}, nil
}

func (g *notificationGateway) ListAllProviders(context.Context, *provider.ListAllProvidersRequest, ...grpc.CallOption) (*provider.ListAllProvidersResponse, error) {
	return &provider.ListAllProvidersResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Providers: g.providers}, nil
}

func (g *notificationGateway) UpdateOCMCoreShare(_ context.Context, req *ocmcore.UpdateOCMCoreShareRequest, _ ...grpc.CallOption) (*ocmcore.UpdateOCMCoreShareResponse, error) {
	g.mutation(req)
	return &ocmcore.UpdateOCMCoreShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *notificationGateway) DeleteOCMCoreShare(_ context.Context, req *ocmcore.DeleteOCMCoreShareRequest, _ ...grpc.CallOption) (*ocmcore.DeleteOCMCoreShareResponse, error) {
	g.delete(req)
	return &ocmcore.DeleteOCMCoreShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func testNotificationKey(t *testing.T) *httpsig.Key {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "key.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600))
	key, err := httpsig.LoadKey(path)
	require.NoError(t, err)
	return key
}

func TestStandardNotifications(t *testing.T) {
	key, other := testNotificationKey(t), testNotificationKey(t)
	jwks, err := key.JWKS()
	require.NoError(t, err)
	var requests atomic.Int32
	var jwksURI atomic.Value
	mux := http.NewServeMux()
	peer := httptest.NewTLSServer(mux)
	defer peer.Close()
	jwksURI.Store(peer.URL + "/jwks")
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(wellknown.OcmDiscoveryData{Enabled: true, Endpoint: peer.URL, JWKSURI: jwksURI.Load().(string)})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write(jwks)
	})
	sender := strings.TrimPrefix(peer.URL, "https://")
	address, err := netip.ParseAddrPort(sender)
	require.NoError(t, err)

	attester, err := ocmnotification.NewAttester("test-only-notification-secret")
	require.NoError(t, err)
	g := &notificationGateway{allowed: true}
	h := notifHandler{
		attester: attester, publicURL: "https://receiver.example",
		gatewayClient: func() (gateway.GatewayAPIClient, error) { return g, nil },
		client:        notificationClient{insecure: true, privatePeers: map[string][]netip.AddrPort{sender: {address}}},
	}
	const standard = `{"notificationType":"SHARE_CHANGE_PERMISSION","senderDomain":"SENDER","resourceType":"folder","shareType":"user","notification":{"file":{"providerId":"remote-id","permissions":[]}}}`
	const legacy = `{"notificationType":"SHARE_UNSHARED","providerId":"remote-id","notification":{"grantee":"user@host"}}`
	body := strings.ReplaceAll(standard, "SENDER", sender)

	type result struct {
		status  int
		changes int
		fetches int32
	}
	run := func(t *testing.T, data string, signer *httpsig.Key, tamper bool, target string) result {
		t.Helper()
		requests.Store(0)
		mutations := 0
		g.mutation = func(req *ocmcore.UpdateOCMCoreShareRequest) {
			mutations++
			require.Len(t, req.GetOpaque().GetMap(), 1)
			require.Empty(t, req.GetOcmShareId())
			claims, err := attester.Verify(utils.ReadPlainFromOpaque(req.GetOpaque(), ocmnotification.AttestationKey), ocmnotification.PermissionChange)
			require.NoError(t, err)
			require.Equal(t, "remote-id", claims.ProviderID)
			require.Equal(t, sender, claims.SenderDomain)
			require.Equal(t, "folder", claims.ResourceType)
			require.NotNil(t, claims.Permissions)
			require.Empty(t, *claims.Permissions)
		}
		g.delete = func(req *ocmcore.DeleteOCMCoreShareRequest) {
			mutations++
			require.Equal(t, "remote-id", req.GetId())
			require.Equal(t, "user@host", utils.ReadPlainFromOpaque(req.GetOpaque(), "grantee"))
		}
		r := httptest.NewRequest(http.MethodPost, target+"/ocm/notifications", strings.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		if signer != nil {
			require.NoError(t, signer.Sign(r, []byte(data)))
		}
		r.RequestURI = "/ocm/notifications"
		if tamper {
			r.Body = io.NopCloser(strings.NewReader(strings.Replace(data, "remote-id", "other-id", 1)))
		}
		w := httptest.NewRecorder()
		h.Notifications(w, r)
		if w.Code == http.StatusCreated {
			require.Zero(t, w.Body.Len())
		}
		return result{w.Code, mutations, requests.Load()}
	}

	require.Equal(t, result{201, 1, 2}, run(t, body, key, false, h.publicURL))
	require.Equal(t, result{401, 0, 0}, run(t, body, nil, false, h.publicURL))
	h.strict = true
	require.Equal(t, result{401, 0, 0}, run(t, body, nil, false, h.publicURL))
	require.Equal(t, result{401, 0, 0}, run(t, legacy, nil, false, h.publicURL))
	require.Equal(t, result{400, 0, 0}, run(t, legacy, key, false, h.publicURL))
	h.strict = false
	require.Equal(t, result{201, 1, 0}, run(t, legacy, nil, false, h.publicURL))
	require.Equal(t, result{401, 0, 2}, run(t, body, key, true, h.publicURL))
	require.Equal(t, result{401, 0, 2}, run(t, body, other, false, h.publicURL))
	require.Equal(t, result{401, 0, 2}, run(t, body, key, false, "https://different.example"))
	require.Equal(t, result{400, 0, 0}, run(t, strings.Replace(body, `"senderDomain":"`+sender+`",`, "", 1), key, false, h.publicURL))
	mixed := strings.Replace(body, `"notification":{`, `"providerId":"legacy","notification":{"grantee":"legacy@host",`, 1)
	require.Equal(t, result{401, 0, 2}, run(t, mixed, other, false, h.publicURL))
	require.Equal(t, result{400, 0, 0}, run(t, strings.Replace(body, "[]", `["unrecognized"]`, 1), key, false, h.publicURL))
	contact := `{"notificationType":"CONTACT_REMOVED","senderDomain":"` + sender + `","shareType":"user","notification":{"user":{"userId":"a@example.org","targetUserId":"b@example.org"}}}`
	require.Equal(t, result{501, 0, 2}, run(t, contact, key, false, h.publicURL))
	require.Equal(t, result{201, 0, 2}, run(t, strings.Replace(body, "SHARE_CHANGE_PERMISSION", "FUTURE_EVENT", 1), key, false, h.publicURL))
	g.allowed = false
	require.Equal(t, result{403, 0, 0}, run(t, body, key, false, h.publicURL))
	g.allowed = true
	jwksURI.Store("https://unlisted.example/jwks")
	require.Equal(t, result{401, 0, 1}, run(t, body, key, false, h.publicURL))
	jwksURI.Store("http://" + sender + "/jwks")
	require.Equal(t, result{401, 0, 1}, run(t, body, key, false, h.publicURL))

	delete(h.client.privatePeers, sender)
	require.Equal(t, result{401, 0, 0}, run(t, body, key, false, h.publicURL))

	large := httptest.NewRequest(http.MethodPost, "/ocm/notifications", bytes.NewReader(make([]byte, maxNotificationBytes+1)))
	large.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.Notifications(rec, large)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
}

func TestNotificationJWKSAuthority(t *testing.T) {
	sender := "sender.example"
	c := notificationClient{privatePeers: map[string][]netip.AddrPort{sender: {netip.MustParseAddrPort("10.0.0.1:443")}}}
	providers := &notificationGateway{}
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
