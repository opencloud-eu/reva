// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocminvitemanager

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/auth/scope"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	invitejson "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/json"
	invitememory "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/memory"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

func TestDeleteAcceptedContactSelectsExactPair(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "invites.json")
	repo, err := invitejson.New(map[string]any{"file": file})
	require.NoError(t, err)
	attester, err := notification.NewContactAttester("contact-ingress-test-secret")
	require.NoError(t, err)
	claims := notification.ContactClaims{
		SenderDomain: "peer.example:8443", ActorID: "actor@directory",
		TargetDomain: "local.example:8443", TargetID: "owner@local-directory",
		BodyDigest: strings.Repeat("0", 64),
	}
	makeRequest := func(claims notification.ContactClaims) *invitepb.DeleteAcceptedUserRequest {
		credential, err := attester.Sign(claims)
		require.NoError(t, err)
		return &invitepb.DeleteAcceptedUserRequest{
			RemoteUserId: claims.Actor(),
			Opaque:       utils.AppendPlainToOpaque(&typespb.Opaque{}, notification.ContactAttestationKey, credential),
		}
	}
	m := &service{conf: &config{ProviderDomain: claims.TargetDomain}, repo: repo, contactAttester: attester}
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "local-directory", TenantId: "a", Type: userpb.UserType_USER_TYPE_PRIMARY}
	otherOwner := &userpb.UserId{OpaqueId: "other", Idp: owner.Idp, TenantId: "b", Type: owner.Type}
	otherPeer := claims.Actor()
	otherPeer.Idp = "peer.example:9443"
	require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: claims.Actor()}))
	require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: otherPeer}))
	require.NoError(t, repo.AddRemoteUser(ctx, otherOwner, &userpb.User{Id: claims.Actor()}))

	statusCode := func(ctx context.Context, req *invitepb.DeleteAcceptedUserRequest) rpc.Code {
		res, err := m.DeleteAcceptedUser(ctx, req)
		require.NoError(t, err)
		return res.GetStatus().GetCode()
	}
	request := makeRequest(claims)
	local := func(id *userpb.UserId) context.Context {
		scopes, err := scope.AddOwnerScope(nil)
		require.NoError(t, err)
		return ctxpkg.ContextSetScopes(ctxpkg.ContextSetToken(ctxpkg.ContextSetUser(ctx, &userpb.User{Id: id}), "local-user-token"), scopes)
	}
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, statusCode(local(owner), request))
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, statusCode(metadata.NewIncomingContext(ctx, metadata.Pairs(ctxpkg.TokenHeader, "")), request))
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, statusCode(ctx, &invitepb.DeleteAcceptedUserRequest{RemoteUserId: claims.Actor()}))
	wrongTarget := claims
	wrongTarget.TargetDomain = "local.example:9443"
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, statusCode(ctx, makeRequest(wrongTarget)))
	wrongTarget = claims
	wrongTarget.TargetID = "owner@unbound-directory"
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, statusCode(ctx, makeRequest(wrongTarget)))

	// A full opaque ID and OpenCloud's formatted ID must not select two owners.
	ambiguous := &userpb.UserId{OpaqueId: claims.TargetID, Idp: "another-directory", TenantId: otherOwner.TenantId, Type: owner.Type}
	require.NoError(t, repo.AddRemoteUser(ctx, ambiguous, &userpb.User{Id: claims.Actor()}))
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, statusCode(ctx, request))
	require.Equal(t, rpc.Code_CODE_OK, statusCode(local(ambiguous), &invitepb.DeleteAcceptedUserRequest{RemoteUserId: claims.Actor()}))

	alias := claims.Actor()
	alias.OpaqueId += "@https://" + claims.SenderDomain
	require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: alias}))
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, statusCode(ctx, request))
	contacts, err := repo.FindRemoteUsers(ctx, owner, "")
	require.NoError(t, err)
	require.Len(t, contacts, 3)
	require.Equal(t, rpc.Code_CODE_OK, statusCode(local(owner), &invitepb.DeleteAcceptedUserRequest{RemoteUserId: alias}))

	require.Equal(t, rpc.Code_CODE_OK, statusCode(ctx, request))
	require.Equal(t, rpc.Code_CODE_OK, statusCode(ctx, request))
	reopened, err := invitejson.New(map[string]any{"file": file})
	require.NoError(t, err)
	remaining, err := reopened.FindRemoteUsers(ctx, owner, "")
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.True(t, proto.Equal(otherPeer, remaining[0].GetId()))
	remaining, err = reopened.FindRemoteUsers(ctx, otherOwner, "")
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.True(t, proto.Equal(claims.Actor(), remaining[0].GetId()))
}

func TestLocalContactRemovalConflicts(t *testing.T) {
	for name, open := range map[string]func(map[string]any) (invite.Repository, error){
		"json": invitejson.New, "memory": invitememory.New,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			repo, err := open(map[string]any{"file": filepath.Join(t.TempDir(), "contacts.json")})
			require.NoError(t, err)
			m := &service{repo: repo}
			owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory", TenantId: "a", Type: userpb.UserType_USER_TYPE_PRIMARY}
			for _, host := range []string{"peer.example:8443", "peer.example:9443"} {
				actor := &userpb.UserId{OpaqueId: "actor", Idp: host, Type: userpb.UserType_USER_TYPE_FEDERATED}
				require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: actor}))
			}
			scopes, err := scope.AddOwnerScope(nil)
			require.NoError(t, err)
			ctx = ctxpkg.ContextSetScopes(ctxpkg.ContextSetToken(ctx, "local-user-token"), scopes)
			req := &invitepb.DeleteAcceptedUserRequest{RemoteUserId: &userpb.UserId{OpaqueId: "actor", Type: userpb.UserType_USER_TYPE_FEDERATED}}
			remove := func(id *userpb.UserId) rpc.Code {
				t.Helper()
				res, err := m.DeleteAcceptedUser(ctxpkg.ContextSetUser(ctx, &userpb.User{Id: id}), req)
				require.NoError(t, err)
				return res.GetStatus().GetCode()
			}
			other := proto.CloneOf(owner)
			other.TenantId = "b"
			assert.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, remove(other))
			assert.Equal(t, rpc.Code_CODE_INVALID_ARGUMENT, remove(owner))

			m.contactNotifier = &contactNotifier{local: "local.example"}
			assert.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, remove(other))
			assert.Equal(t, rpc.Code_CODE_INVALID_ARGUMENT, remove(owner))
			users, err := repo.FindRemoteUsers(ctx, owner, "")
			require.NoError(t, err)
			require.Len(t, users, 2)
		})
	}
}

type contactDirectory struct {
	gateway.GatewayAPIClient
	owner *userpb.UserId
}

func (d *contactDirectory) GetUserByClaim(_ context.Context, req *userpb.GetUserByClaimRequest, _ ...grpc.CallOption) (*userpb.GetUserByClaimResponse, error) {
	if req.GetClaim() != "userid" || req.GetValue() != d.owner.GetOpaqueId() {
		return &userpb.GetUserByClaimResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil
	}
	return &userpb.GetUserByClaimResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: &userpb.User{Id: d.owner}}, nil
}

func TestDeleteAcceptedContactResolvesHistoricalOwner(t *testing.T) {
	dir := &contactDirectory{}
	gatewayID := "passthrough:///historical-contact-directory"
	selector := pool.GetSelector("GatewaySelector", gatewayID, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return dir })
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewayID) })
	file := filepath.Join(t.TempDir(), "invites.json")
	claims := notification.ContactClaims{
		SenderDomain: "peer.example", ActorID: "actor", TargetDomain: "local.example", TargetID: "historical-owner",
	}
	legacy, err := json.Marshal(map[string]any{"accepted_users": map[string][]*userpb.User{
		claims.TargetID: {{Id: claims.Actor()}},
	}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, legacy, 0600))
	repo, err := invitejson.New(map[string]any{"file": file})
	require.NoError(t, err)
	m := &service{conf: &config{ProviderDomain: claims.TargetDomain}, repo: repo, gatewaySelector: selector}
	owner := &userpb.UserId{OpaqueId: claims.TargetID, Idp: "directory", Type: userpb.UserType_USER_TYPE_FEDERATED}
	dir.owner = owner
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, m.deleteNotifiedContact(t.Context(), &claims).GetCode())
	copy := proto.CloneOf(owner)
	copy.Type = userpb.UserType_USER_TYPE_PRIMARY
	dir.owner = copy
	require.Equal(t, rpc.Code_CODE_OK, m.deleteNotifiedContact(t.Context(), &claims).GetCode())
	relations, err := repo.FindRemoteUsers(t.Context(), owner, "")
	require.NoError(t, err)
	require.Empty(t, relations)

	// Historical spellings of the same pair must still be denied on signed removal.
	alias := claims.Actor()
	alias.Idp = "https://peer.example/ocm"
	twins, err := json.Marshal(map[string]any{"accepted_users": map[string][]*userpb.User{
		claims.TargetID: {{Id: claims.Actor()}, {Id: alias}},
	}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, twins, 0600))
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, m.deleteNotifiedContact(t.Context(), &claims).GetCode())
	after, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, twins, after)
}

func TestAcceptInviteBindsResolvedIssuer(t *testing.T) {
	issued := &userpb.UserId{OpaqueId: "owner"}
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory", TenantId: "tenant", Type: userpb.UserType_USER_TYPE_PRIMARY}
	dir := &inviteReplayGateway{owner: owner}
	gatewayID := "passthrough:///invite-issuer-directory"
	selector := pool.GetSelector("GatewaySelector", gatewayID, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return dir })
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewayID) })
	repo, err := invitejson.New(map[string]any{"file": filepath.Join(t.TempDir(), "invites.json")})
	require.NoError(t, err)
	m := &service{repo: repo, gatewaySelector: selector}

	token := CreateToken(time.Minute, issued, "invite")
	require.NoError(t, repo.AddToken(t.Context(), token))
	remote := &userpb.UserId{OpaqueId: "actor@directory", Idp: "peer.example"}
	res, err := m.AcceptInvite(t.Context(), &invitepb.AcceptInviteRequest{InviteToken: token, RemoteUser: &userpb.User{Id: remote}})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
	bound, err := repo.(invite.ContactIdentityRepository).GetContactIdentity(t.Context(), owner, remote)
	require.NoError(t, err)
	require.True(t, proto.Equal(owner, bound))
}
