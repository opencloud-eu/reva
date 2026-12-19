// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"context"
	"path/filepath"
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/auth/manager/ocmshares"
	"github.com/opencloud-eu/reva/v3/pkg/auth/scope"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	invitejson "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/json"
	sharejson "github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/status"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type grantAuthenticationGateway struct {
	gateway.GatewayAPIClient
	shares       *service
	contacts     invite.Repository
	issuer       *userpb.UserId
	contactReads int
}

func (g *grantAuthenticationGateway) GetOCMShareByToken(ctx context.Context, req *ocm.GetOCMShareByTokenRequest, _ ...grpc.CallOption) (*ocm.GetOCMShareByTokenResponse, error) {
	return g.shares.GetOCMShareByToken(ctx, req)
}

func (g *grantAuthenticationGateway) GetAcceptedUser(ctx context.Context, req *invitepb.GetAcceptedUserRequest, _ ...grpc.CallOption) (*invitepb.GetAcceptedUserResponse, error) {
	g.contactReads++
	u, err := g.contacts.GetRemoteUser(ctx, g.issuer, req.GetRemoteUserId())
	if err != nil {
		return &invitepb.GetAcceptedUserResponse{Status: status.NewNotFound(ctx, "contact not found")}, nil
	}
	return &invitepb.GetAcceptedUserResponse{Status: status.NewOK(ctx), RemoteUser: u}, nil
}

func TestSharedSecretFollowsGrantAfterUnlink(t *testing.T) {
	testStoredGrant(t, "https://peer.example:8443/ocm", "issuer")
}

func TestSharedSecretPreservesMixedCaseGrantee(t *testing.T) {
	testStoredGrant(t, "Receiver-A.Example:8443", "resource-owner")
}

func testStoredGrant(t *testing.T, idp, ownerID string) {
	t.Helper()
	ctx := t.Context()
	shares, err := sharejson.New(map[string]any{"file": filepath.Join(t.TempDir(), "shares.json")})
	require.NoError(t, err)
	contacts, err := invitejson.New(map[string]any{"file": filepath.Join(t.TempDir(), "invites.json")})
	require.NoError(t, err)
	issuer := &userpb.User{Id: &userpb.UserId{Idp: "local.example", OpaqueId: "issuer", TenantId: "local", Type: userpb.UserType_USER_TYPE_PRIMARY}}
	owner := proto.CloneOf(issuer.GetId())
	owner.OpaqueId = ownerID
	recipient := &userpb.UserId{Idp: idp, OpaqueId: "recipient@directory", TenantId: "remote", Type: userpb.UserType_USER_TYPE_FEDERATED}
	require.NoError(t, contacts.AddRemoteUser(ctx, issuer.GetId(), &userpb.User{Id: recipient}))
	resource := &provider.ResourceId{StorageId: "local", OpaqueId: "resource"}
	grant, err := shares.StoreShare(ctx, &ocm.Share{
		Owner: owner, Creator: issuer.GetId(), ResourceId: resource, Token: "shared-secret",
		Grantee:       &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: recipient}},
		AccessMethods: []*ocm.AccessMethod{notificationAccess(true)},
	})
	require.NoError(t, err)
	g := &grantAuthenticationGateway{shares: &service{repo: shares}, contacts: contacts, issuer: issuer.GetId()}
	const gatewayID = "passthrough:///ocm-retained-grant"
	pool.GetSelector("GatewaySelector", gatewayID, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return g }, pool.WithRegistry(nil))
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewayID) })
	mgr, err := ocmshares.New(map[string]any{"gatewaysvc": gatewayID}, nil)
	require.NoError(t, err)
	id, token := grant.GetId().GetOpaqueId(), grant.GetToken()
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: grant.GetId()}}
	assertRole := func(ctx context.Context, want authpb.Role, roleLabel string) {
		t.Helper()
		u, scopes, err := mgr.Authenticate(ctx, id, token)
		require.NoError(t, err)
		require.True(t, proto.Equal(recipient, u.GetId()), "the grant's exact user identity must survive")
		// In OpenCloud the issued-ID read requires the owner or creator.
		stored, err := shares.GetShare(ctx, issuer, ref)
		require.NoError(t, err)
		require.True(t, proto.Equal(owner, stored.GetOwner()))
		require.True(t, proto.Equal(issuer.GetId(), stored.GetCreator()))
		require.True(t, proto.Equal(u.GetId(), stored.GetGrantee().GetUserId()))
		require.Len(t, scopes, 1)
		require.Equal(t, want, scopes["ocmshare:"+id].GetRole())
		require.Equal(t, roleLabel, utils.ReadPlainFromOpaque(u.GetOpaque(), "ocm-share-role"))
		var actor userpb.User
		require.NoError(t, utils.ReadJSONFromOpaque(u.GetOpaque(), "impersonating-user", &actor))
		require.True(t, proto.Equal(recipient, actor.GetId()))
		allowed, err := scope.VerifyScope(ctx, scopes, &provider.InitiateFileUploadRequest{Ref: &provider.Reference{ResourceId: resource}})
		require.NoError(t, err)
		require.Equal(t, want == authpb.Role_ROLE_EDITOR, allowed)
	}
	assertRole(ctx, authpb.Role_ROLE_EDITOR, "editor")

	require.NoError(t, contacts.DeleteRemoteUser(ctx, issuer.GetId(), recipient))
	remaining, err := contacts.FindRemoteUsers(ctx, issuer.GetId(), "")
	require.NoError(t, err)
	require.Empty(t, remaining)
	assertRole(ctx, authpb.Role_ROLE_EDITOR, "editor")
	assertRole(ctxpkg.ContextSetUser(ctx, issuer), authpb.Role_ROLE_EDITOR, "editor")
	require.Zero(t, g.contactReads)

	unrelated := proto.CloneOf(issuer)
	unrelated.Id.TenantId = "other-tenant"
	wrongProvider := proto.CloneOf(issuer)
	wrongProvider.Id.Idp = "other.example"
	for _, tc := range []struct {
		ctx    context.Context
		id     string
		secret string
	}{
		{ctx, "another-share", token},
		{ctx, id, "another-secret"},
		{ctxpkg.ContextSetUser(ctx, unrelated), id, token},
		{ctxpkg.ContextSetUser(ctx, wrongProvider), id, token},
	} {
		u, scopes, err := mgr.Authenticate(tc.ctx, tc.id, tc.secret)
		require.Error(t, err)
		require.Nil(t, u)
		require.Empty(t, scopes)
	}

	_, err = shares.UpdateShare(ctx, issuer, ref, notificationUpdate(ref, false).GetField()...)
	require.NoError(t, err)
	assertRole(ctx, authpb.Role_ROLE_VIEWER, "viewer")

	require.NoError(t, shares.DeleteShare(ctx, issuer, ref))
	u, scopes, err := mgr.Authenticate(ctx, id, token)
	require.ErrorAs(t, err, new(errtypes.NotFound))
	require.Nil(t, u)
	require.Empty(t, scopes)

	invalid := proto.CloneOf(grant)
	invalid.Grantee.GetUserId().Idp = "https://peer.example:8443/ocm#invalid"
	invalid, err = shares.StoreShare(ctx, invalid)
	require.NoError(t, err)
	u, scopes, err = mgr.Authenticate(ctx, invalid.GetId().GetOpaqueId(), invalid.GetToken())
	require.ErrorAs(t, err, new(errtypes.InvalidCredentials))
	require.Nil(t, u)
	require.Empty(t, scopes)
	require.Zero(t, g.contactReads)
}
