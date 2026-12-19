// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocminvitemanager

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/http/services/ocmd"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/sharedconf"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type inviteReplayGateway struct {
	gateway.GatewayAPIClient
	manager *service
	owner   *userpb.UserId
}

func (*inviteReplayGateway) IsProviderAllowed(context.Context, *provider.IsProviderAllowedRequest, ...grpc.CallOption) (*provider.IsProviderAllowedResponse, error) {
	return &provider.IsProviderAllowedResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *inviteReplayGateway) GetUser(context.Context, *userpb.GetUserRequest, ...grpc.CallOption) (*userpb.GetUserResponse, error) {
	return &userpb.GetUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: &userpb.User{Id: g.owner}}, nil
}

func (g *inviteReplayGateway) AcceptInvite(ctx context.Context, req *invitepb.AcceptInviteRequest, _ ...grpc.CallOption) (*invitepb.AcceptInviteResponse, error) {
	return g.manager.AcceptInvite(ctx, req)
}

func (g *inviteReplayGateway) DeleteAcceptedUser(ctx context.Context, req *invitepb.DeleteAcceptedUserRequest, _ ...grpc.CallOption) (*invitepb.DeleteAcceptedUserResponse, error) {
	return g.manager.DeleteAcceptedUser(ctx, req)
}

func TestSignedInviteReplayStoresOneContact(t *testing.T) {
	key, err := httpsig.LoadKey(inviteSigningKeyFile(t))
	require.NoError(t, err)
	jwks, err := key.JWKS()
	require.NoError(t, err)
	var discoveries, keyFetches atomic.Int32
	mux := http.NewServeMux()
	sender := httptest.NewTLSServer(mux)
	defer sender.Close()
	authority := sender.Listener.Addr().String()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
		discoveries.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"enabled": true, "jwksUri": sender.URL + "/keys", "capabilities": []string{"http-sig"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		keyFetches.Add(1)
		_, _ = w.Write(jwks)
	})

	const receiverAuthority = "receiver.example:8443"
	const receiver = "https://" + receiverAuthority
	owner := &userpb.UserId{OpaqueId: "inviter", Idp: receiver}
	g := &inviteReplayGateway{owner: owner}
	gatewayID := "passthrough:///signed-invite-replay"
	pool.GetSelector("GatewaySelector", gatewayID, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return g })
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewayID) })
	log := zerolog.Nop()
	require.NoError(t, sharedconf.Decode(map[string]any{"jwt_secret": "test-invite-replay-secret"}))
	manager, err := New(map[string]any{
		"driver": "json", "gatewaysvc": gatewayID, "provider_domain": receiverAuthority,
		"drivers": map[string]any{"json": map[string]any{"file": filepath.Join(t.TempDir(), "invites.json")}},
	}, nil, &log)
	require.NoError(t, err)
	g.manager = manager.(*service)
	token := CreateToken(time.Minute, owner, "single contact")
	require.NoError(t, g.manager.repo.AddToken(t.Context(), token))

	ingress, err := ocmd.New(map[string]any{
		"gatewaysvc": gatewayID, "http_sig": true, "http_sig_mode": "strict", "endpoint": receiver, "insecure": true,
		"http_sig_private_peers": map[string][]string{authority: {authority}},
	}, &log)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]string{
		"token": token.GetToken(), "recipientProvider": authority, "userID": "recipient@peer-directory@https://" + authority, "name": "Recipient",
	})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, receiver+"/ocm/invite-accepted", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	require.NoError(t, key.Sign(request, body))
	request.RequestURI = request.URL.RequestURI()
	request.URL.Path = "/invite-accepted"
	handler := ingress.Handler()
	for range 2 {
		replayed := request.Clone(t.Context())
		replayed.Body = io.NopCloser(bytes.NewReader(body))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, replayed)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	}

	contacts, err := g.manager.repo.FindRemoteUsers(t.Context(), owner, "")
	require.NoError(t, err)
	require.Len(t, contacts, 1)
	require.Equal(t, authority, contacts[0].GetId().GetIdp())
	require.Equal(t, "recipient@peer-directory@https://"+authority, contacts[0].GetId().GetOpaqueId())
	// The replay reuses the discovery answer and the keys of the first request.
	require.EqualValues(t, 1, discoveries.Load())
	require.EqualValues(t, 1, keyFetches.Load())

	removal, err := json.Marshal(map[string]any{
		"notificationType": "CONTACT_REMOVED", "senderDomain": authority, "shareType": "user",
		"notification": map[string]any{"user": map[string]string{
			"userId": "recipient@peer-directory@" + authority, "targetUserId": "inviter@" + receiverAuthority + "@" + receiverAuthority,
		}},
	})
	require.NoError(t, err)
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, receiver+"/ocm/notifications", bytes.NewReader(removal))
		req.Header.Set("Content-Type", "application/json")
		require.NoError(t, key.Sign(req, removal))
		req.RequestURI = req.URL.RequestURI()
		req.URL.Path = "/notifications"
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
		contacts, err := g.manager.repo.FindRemoteUsers(t.Context(), owner, "")
		require.NoError(t, err)
		require.Empty(t, contacts)
	}
}
