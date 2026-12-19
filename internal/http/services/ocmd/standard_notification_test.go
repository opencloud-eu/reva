// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocmcore "github.com/cs3org/go-cs3apis/cs3/ocm/core/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	ocmnotification "github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification/peer"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type notificationGateway struct {
	gateway.GatewayAPIClient
	allowed       bool
	status        rpc.Code // overrides the provider check result when set
	mutation      func(*ocmcore.UpdateOCMCoreShareRequest)
	delete        func(*ocmcore.DeleteOCMCoreShareRequest)
	removeContact func(*invitepb.DeleteAcceptedUserRequest)
}

func (g *notificationGateway) IsProviderAllowed(context.Context, *provider.IsProviderAllowedRequest, ...grpc.CallOption) (*provider.IsProviderAllowedResponse, error) {
	code := rpc.Code_CODE_PERMISSION_DENIED
	if g.allowed {
		code = rpc.Code_CODE_OK
	}
	if g.status != rpc.Code_CODE_INVALID {
		code = g.status
	}
	return &provider.IsProviderAllowedResponse{Status: &rpc.Status{Code: code}}, nil
}

func (g *notificationGateway) ListAllProviders(context.Context, *provider.ListAllProvidersRequest, ...grpc.CallOption) (*provider.ListAllProvidersResponse, error) {
	return &provider.ListAllProvidersResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *notificationGateway) UpdateOCMCoreShare(_ context.Context, req *ocmcore.UpdateOCMCoreShareRequest, _ ...grpc.CallOption) (*ocmcore.UpdateOCMCoreShareResponse, error) {
	g.mutation(req)
	return &ocmcore.UpdateOCMCoreShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *notificationGateway) DeleteOCMCoreShare(_ context.Context, req *ocmcore.DeleteOCMCoreShareRequest, _ ...grpc.CallOption) (*ocmcore.DeleteOCMCoreShareResponse, error) {
	g.delete(req)
	return &ocmcore.DeleteOCMCoreShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *notificationGateway) DeleteAcceptedUser(_ context.Context, req *invitepb.DeleteAcceptedUserRequest, _ ...grpc.CallOption) (*invitepb.DeleteAcceptedUserResponse, error) {
	g.removeContact(req)
	return &invitepb.DeleteAcceptedUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func testNotificationKey(t *testing.T) *httpsig.Key {
	t.Helper()
	key, _ := testNotificationKeyPair(t)
	return key
}

func testNotificationKeyPair(t *testing.T) (*httpsig.Key, ed25519.PrivateKey) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "key.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600))
	key, err := httpsig.LoadKey(path)
	require.NoError(t, err)
	return key, private
}

func TestStandardNotifications(t *testing.T) {
	key, private := testNotificationKeyPair(t)
	other := testNotificationKey(t)
	jwks, err := key.JWKS()
	require.NoError(t, err)
	var requests atomic.Int32
	var jwksURI atomic.Value
	mux := http.NewServeMux()
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	jwksURI.Store(server.URL + "/jwks")
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(wellknown.OcmDiscoveryData{Enabled: true, Endpoint: server.URL, JWKSURI: jwksURI.Load().(string)})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write(jwks)
	})
	sender := strings.TrimPrefix(server.URL, "https://")
	client, err := peer.New(true, 5*time.Second, map[string][]string{sender: {sender}})
	require.NoError(t, err)

	attester, err := ocmnotification.NewAttester("test-only-notification-secret")
	require.NoError(t, err)
	contactAttester, err := ocmnotification.NewContactAttester("test-only-notification-secret")
	require.NoError(t, err)
	g := &notificationGateway{allowed: true}
	const publicURL = "https://receiver.example"
	h := notifHandler{
		attester:        attester,
		contactAttester: contactAttester,
		gatewayClient:   func() (gateway.GatewayAPIClient, error) { return g, nil },
		signatures:      &inboundSignatures{endpoint: publicURL, client: client},
	}
	const standard = `{"notificationType":"SHARE_CHANGE_PERMISSION","senderDomain":"SENDER","resourceType":"folder","shareType":"user","notification":{"file":{"providerId":"remote-id","permissions":[]}}}`
	const legacy = `{"notificationType":"SHARE_UNSHARED","providerId":"remote-id","notification":{"grantee":"user@host"}}`
	body := strings.ReplaceAll(standard, "SENDER", sender)

	type result struct {
		status  int
		changes int
		fetches int32
	}
	stranger := false
	run := func(t *testing.T, data string, signer *httpsig.Key, tamper bool, target string) result {
		t.Helper()
		requests.Store(0)
		if !stranger {
			// Each request starts cold, as the sender's metadata and keys are reused otherwise.
			fresh, err := peer.New(true, 5*time.Second, map[string][]string{sender: {sender}})
			require.NoError(t, err)
			h.signatures.client = fresh
		}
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
		g.removeContact = func(req *invitepb.DeleteAcceptedUserRequest) {
			mutations++
			require.Equal(t, "a@directory", req.GetRemoteUserId().GetOpaqueId())
			require.Equal(t, sender, req.GetRemoteUserId().GetIdp())
			claims, err := contactAttester.AuthorizeDelete(context.Background(), req)
			require.NoError(t, err)
			require.Equal(t, "receiver.example", claims.TargetDomain)
			require.Equal(t, "b", claims.TargetID)
			digest := sha256.Sum256([]byte(data))
			require.Equal(t, hex.EncodeToString(digest[:]), claims.BodyDigest)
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

	require.Equal(t, result{201, 1, 2}, run(t, body, key, false, publicURL))
	t.Run("expired signature stops before gateway and fetch", func(t *testing.T) {
		requests.Store(0)
		gatewayCalls := 0
		getGateway := h.gatewayClient
		defer func() { h.gatewayClient = getGateway }()
		h.gatewayClient = func() (gateway.GatewayAPIClient, error) {
			gatewayCalls++
			return getGateway()
		}
		r := httptest.NewRequest(http.MethodPost, publicURL+"/ocm/notifications", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		signExpired(t, r, []byte(body), key, private)
		r.RequestURI = "/ocm/notifications"
		w := httptest.NewRecorder()
		h.Notifications(w, r)
		require.Equal(t, http.StatusUnauthorized, w.Code)
		require.Zero(t, gatewayCalls)
		require.Zero(t, requests.Load())
	})
	require.Equal(t, result{401, 0, 0}, run(t, body, nil, false, publicURL))
	h.signatures.strict = true
	require.Equal(t, result{401, 0, 0}, run(t, body, nil, false, publicURL))
	require.Equal(t, result{401, 0, 0}, run(t, legacy, nil, false, publicURL))
	require.Equal(t, result{401, 0, 0}, run(t, legacy, key, false, publicURL))
	h.signatures.strict = false
	require.Equal(t, result{201, 1, 0}, run(t, legacy, nil, false, publicURL))
	require.Equal(t, result{201, 1, 0}, run(t, legacy, key, false, publicURL))
	require.Equal(t, result{401, 0, 2}, run(t, body, key, true, publicURL))
	require.Equal(t, result{401, 0, 2}, run(t, body, other, false, publicURL))
	require.Equal(t, result{401, 0, 2}, run(t, body, key, false, "https://different.example"))
	require.Equal(t, result{400, 0, 0}, run(t, strings.Replace(body, `"senderDomain":"`+sender+`",`, "", 1), key, false, publicURL))
	mixed := strings.Replace(body, `"notification":{`, `"providerId":"legacy","notification":{"grantee":"legacy@host",`, 1)
	require.Equal(t, result{401, 0, 2}, run(t, mixed, other, false, publicURL))
	require.Equal(t, result{400, 0, 0}, run(t, strings.Replace(body, "[]", `["unrecognized"]`, 1), key, false, publicURL))
	contact := `{"notificationType":"CONTACT_REMOVED","senderDomain":"` + sender + `","shareType":"user","notification":{"user":{"userId":"a@directory@` + sender + `","targetUserId":"b@receiver.example"}}}`
	require.Equal(t, result{201, 1, 2}, run(t, contact, key, false, publicURL))
	require.Equal(t, result{401, 0, 0}, run(t, contact, nil, false, publicURL))
	require.Equal(t, result{400, 0, 2}, run(t, strings.Replace(contact, "a@directory@"+sender, "a@directory@other.example", 1), key, false, publicURL))
	require.Equal(t, result{400, 0, 2}, run(t, strings.Replace(contact, "b@receiver.example", "b@receiver.example:8443", 1), key, false, publicURL))
	departure := `{"notificationType":"USER_REMOVED","senderDomain":"` + sender + `","shareType":"user","notification":{"user":{"userId":"a@directory@` + sender + `"}}}`
	require.Equal(t, result{501, 0, 2}, run(t, departure, key, false, publicURL))
	require.Equal(t, result{201, 0, 2}, run(t, strings.Replace(body, "SHARE_CHANGE_PERMISSION", "FUTURE_EVENT", 1), key, false, publicURL))

	notice := func(event, address, payload string) string {
		return `{"notificationType":"` + event + `","senderDomain":"` + sender + `",` + address + `,"notification":` + payload + `}`
	}
	const (
		federationAddress = `"resourceType":"federation"`
		federationPayload = `{"federation":{"federationId":"research-1"}}`
	)
	for _, tc := range []struct {
		name, event, address, payload string
		want                          result
	}{
		{"valid server left", "OCM_SERVER_LEFT", federationAddress, federationPayload, result{501, 0, 2}},
		{"missing federation ID", "OCM_SERVER_LEFT", federationAddress, `{"federation":{}}`, result{400, 0, 0}},
		{"invalid federation ID", "OCM_SERVER_LEFT", federationAddress, `{"federation":{"federationId":"Research_1"}}`, result{400, 0, 0}},
		{"wrong resource type", "OCM_SERVER_LEFT", `"resourceType":"file"`, federationPayload, result{400, 0, 0}},
		{"share type must be absent", "OCM_SERVER_LEFT", federationAddress + `,"shareType":"user"`, federationPayload, result{400, 0, 0}},
		{"valid server added", "OCM_SERVER_ADDED", federationAddress, federationPayload, result{501, 0, 2}},
		{"missing added federation ID", "OCM_SERVER_ADDED", federationAddress, `{"federation":{"url":"https://old.example"}}`, result{400, 0, 0}},
		{"invalid added federation ID", "OCM_SERVER_ADDED", federationAddress, `{"federation":{"federationId":"research_1","url":"https://old.example"}}`, result{400, 0, 0}},
		{"server added with legacy URL", "OCM_SERVER_ADDED", federationAddress, `{"federation":{"federationId":"research-1","name":"Research","mlsGroupId":"group-1","url":"https://old.example"}}`, result{501, 0, 2}},
		{"future event", "FUTURE_FEDERATION_EVENT", federationAddress, `{}`, result{201, 0, 2}},
		{"previous spelling with URL", "OCM_SERVER_REMOVED", federationAddress, `{"federation":{"federationId":"research-1","url":"https://old.example"}}`, result{501, 0, 2}},
		{"previous spelling without URL", "OCM_SERVER_REMOVED", federationAddress, federationPayload, result{400, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, run(t, notice(tc.event, tc.address, tc.payload), key, false, publicURL))
		})
	}

	const (
		requestScope = `"resourceType":"collection","shareType":"user","collectionId":"example-collection"`
		declineScope = `"resourceType":"collection","collectionId":"example-collection"`
	)
	requestPayload := `{"collection":{"owner":"owner@receiver.example","shareWith":"a@directory@` + sender + `","permissions":["read","view"]},"message":"Please share"}`
	declinePayload := `{"collection":{"shareWith":"owner@receiver.example"}}`
	declineWithFile := `{"collection":{"shareWith":"owner@receiver.example"},"file":{"providerId":"remote-id"}}`
	for _, tc := range []struct {
		name, event, scope, payload string
		want                        result
	}{
		{"valid collection request", "REQUEST_SHARE", requestScope, requestPayload, result{501, 0, 2}},
		{"request without collection ID", "REQUEST_SHARE", `"resourceType":"collection","shareType":"user"`, requestPayload, result{400, 0, 0}},
		{"request with nonstring collection ID", "REQUEST_SHARE", strings.Replace(requestScope, `"example-collection"`, "3", 1), requestPayload, result{400, 0, 0}},
		{"request without share type", "REQUEST_SHARE", declineScope, requestPayload, result{400, 0, 0}},
		{"request outside collection scope", "REQUEST_SHARE", strings.Replace(requestScope, `"resourceType":"collection"`, `"resourceType":"folder"`, 1), requestPayload, result{400, 0, 0}},
		{"request with collection size", "REQUEST_SHARE", requestScope + `,"collectionSize":1`, requestPayload, result{400, 0, 0}},
		{"request without collection", "REQUEST_SHARE", requestScope, `{}`, result{400, 0, 0}},
		{"request without owner", "REQUEST_SHARE", requestScope, strings.Replace(requestPayload, `"owner":"owner@receiver.example",`, "", 1), result{400, 0, 0}},
		{"request with malformed recipient", "REQUEST_SHARE", requestScope, strings.Replace(requestPayload, "a@directory@"+sender, "party", 1), result{400, 0, 0}},
		{"request without permissions", "REQUEST_SHARE", requestScope, strings.Replace(requestPayload, `,"permissions":["read","view"]`, "", 1), result{400, 0, 0}},
		{"request with empty permissions", "REQUEST_SHARE", requestScope, strings.Replace(requestPayload, `["read","view"]`, "[]", 1), result{501, 0, 2}},
		{"request with null permissions", "REQUEST_SHARE", requestScope, strings.Replace(requestPayload, `["read","view"]`, "null", 1), result{400, 0, 0}},
		{"request with nonarray permissions", "REQUEST_SHARE", requestScope, strings.Replace(requestPayload, `["read","view"]`, `"read"`, 1), result{400, 0, 0}},
		{"request with unknown permission", "REQUEST_SHARE", requestScope, strings.Replace(requestPayload, `"view"`, `"unknown"`, 1), result{400, 0, 0}},
		{"request with nonstring message", "REQUEST_SHARE", requestScope, strings.Replace(requestPayload, `"Please share"`, "3", 1), result{400, 0, 0}},
		{"request owner must be local", "REQUEST_SHARE", requestScope, strings.Replace(requestPayload, "owner@receiver.example", "owner@receiver.example:8443", 1), result{400, 0, 2}},
		{"request recipient must be at the verified sender", "REQUEST_SHARE", requestScope, strings.Replace(requestPayload, "a@directory@"+sender, "a@directory@other.example", 1), result{400, 0, 2}},
		{"valid collection decline", "SHARE_DECLINED", declineScope, declinePayload, result{501, 0, 2}},
		{"collection decline with collection size", "SHARE_DECLINED", declineScope + `,"collectionSize":1`, declinePayload, result{501, 0, 2}},
		{"collection decline with known share ID stays inert", "SHARE_DECLINED", requestScope + `,"providerId":"remote-id"`, declineWithFile, result{501, 0, 2}},
		{"collection decline without collection ID", "SHARE_DECLINED", `"resourceType":"collection"`, declineWithFile, result{400, 0, 0}},
		{"collection decline without recipient stays inert", "SHARE_DECLINED", declineScope, `{"collection":{},"file":{"providerId":"remote-id"}}`, result{400, 0, 0}},
		{"collection decline recipient must be local", "SHARE_DECLINED", declineScope, strings.Replace(declinePayload, "owner@receiver.example", "owner@other.example", 1), result{400, 0, 2}},
		{"ordinary share decline", "SHARE_DECLINED", `"resourceType":"folder","shareType":"user"`, `{"file":{"providerId":"remote-id"}}`, result{501, 0, 2}},
		{"future event scalar extension", "FUTURE_EXAMPLE", `"resourceType":"folder","shareType":"user"`, `{"count":3}`, result{400, 0, 0}},
		{"future collection event scalar extension", "FUTURE_EXAMPLE", `"resourceType":"collection"`, `{"count":3}`, result{400, 0, 0}},
		{"future event text extension", "FUTURE_EXAMPLE", `"resourceType":"folder"`, `{"example":"text"}`, result{400, 0, 0}},
		{"future event nonstring message", "FUTURE_EXAMPLE", `"resourceType":"folder"`, `{"message":{}}`, result{400, 0, 0}},
		{"future event does not require the collection payload", "FUTURE_EXAMPLE", `"resourceType":"collection"`, `{"example":{"count":3},"message":"hello"}`, result{201, 0, 2}},
		{"future event still needs an object envelope payload", "FUTURE_EXAMPLE", `"resourceType":"folder"`, "3", result{400, 0, 0}},
		{"future event validates optional envelope field types", "FUTURE_EXAMPLE", `"resourceType":"folder","collectionId":3`, `{"example":{"count":3}}`, result{400, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, run(t, notice(tc.event, tc.scope, tc.payload), key, false, publicURL))
		})
	}

	g.allowed = false
	require.Equal(t, result{403, 0, 0}, run(t, body, key, false, publicURL))
	require.Equal(t, result{403, 0, 0}, run(t, contact, key, false, publicURL))
	g.allowed = true
	jwksURI.Store("https://unlisted.example/jwks")
	require.Equal(t, result{401, 0, 1}, run(t, body, key, false, publicURL))
	jwksURI.Store("http://" + sender + "/jwks")
	require.Equal(t, result{401, 0, 1}, run(t, body, key, false, publicURL))

	h.signatures.client, err = peer.New(true, 5*time.Second, nil)
	require.NoError(t, err)
	stranger = true
	require.Equal(t, result{401, 0, 0}, run(t, body, key, false, publicURL))

	large := httptest.NewRequest(http.MethodPost, "/ocm/notifications", bytes.NewReader(make([]byte, maxOCMRequestBytes+1)))
	large.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.Notifications(rec, large)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
}

func TestLegacyNotificationsIgnoreSignatureHeadersWhenAllowed(t *testing.T) {
	const legacy = `{"notificationType":"SHARE_UNSHARED","providerId":"remote-id","notification":{"grantee":"user@host"}}`
	for _, mode := range []string{"off", "permissive", "strict"} {
		t.Run(mode, func(t *testing.T) {
			deletions := 0
			g := &notificationGateway{delete: func(req *ocmcore.DeleteOCMCoreShareRequest) {
				deletions++
				require.Equal(t, "remote-id", req.GetId())
				require.Empty(t, utils.ReadPlainFromOpaque(req.GetOpaque(), ocmnotification.AttestationKey))
			}}
			h := notifHandler{gatewayClient: func() (gateway.GatewayAPIClient, error) { return g, nil }}
			if mode != "off" {
				attester, err := ocmnotification.NewAttester("test-only-notification-secret")
				require.NoError(t, err)
				h.attester = attester
				h.signatures = &inboundSignatures{strict: mode == "strict"}
			}
			r := httptest.NewRequest(http.MethodPost, "/ocm/notifications", strings.NewReader(legacy))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Signature-Input", "malformed")
			w := httptest.NewRecorder()
			h.Notifications(w, r)
			if mode == "strict" {
				require.Equal(t, http.StatusUnauthorized, w.Code)
				require.Zero(t, deletions)
			} else {
				require.Equal(t, http.StatusCreated, w.Code)
				require.Equal(t, 1, deletions)
			}
		})
	}
}
