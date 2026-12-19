// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocminvitemanager

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	authjson "github.com/opencloud-eu/reva/v3/pkg/auth/manager/json"
	"github.com/opencloud-eu/reva/v3/pkg/auth/scope"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	invitejson "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/memory"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/user"
	userjson "github.com/opencloud-eu/reva/v3/pkg/user/manager/json"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type unlinkDirectory struct {
	gateway.GatewayAPIClient
	users user.Manager
	owner *userpb.UserId
	calls int
}

func (d *unlinkDirectory) GetUser(
	ctx context.Context,
	req *userpb.GetUserRequest,
	_ ...grpc.CallOption,
) (*userpb.GetUserResponse, error) {
	d.calls++
	if d.owner != nil {
		return &userpb.GetUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: &userpb.User{Id: d.owner}}, nil
	}
	if d.users == nil {
		return nil, errors.New("directory unavailable")
	}
	u, err := d.users.GetUser(ctx, req.GetUserId(), req.GetSkipFetchingUserGroups())
	if err != nil {
		return nil, err
	}
	return &userpb.GetUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: u}, nil
}

func unlinkSelector(t *testing.T, client gateway.GatewayAPIClient) *pool.Selector[gateway.GatewayAPIClient] {
	t.Helper()
	id := "passthrough:///" + t.Name()
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + id) })
	return pool.GetSelector("GatewaySelector", id, func(grpc.ClientConnInterface) gateway.GatewayAPIClient {
		return client
	}, pool.WithRegistry(nil))
}

func TestLocalUnlinkAfterDirectoryEnrichment(t *testing.T) {
	partial := &userpb.UserId{OpaqueId: "owner", TenantId: "tenant"}
	owner := proto.CloneOf(partial)
	owner.Idp, owner.Type = "local-directory", userpb.UserType_USER_TYPE_PRIMARY
	write := func(name string, rows any) map[string]any {
		t.Helper()
		file := filepath.Join(t.TempDir(), name)
		data, err := json.Marshal(rows)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(file, data, 0600))
		return map[string]any{"users": file}
	}
	credentials := write("login.json", []authjson.Credentials{{ID: partial, Username: "owner", Secret: "test-login"}})
	users, err := userjson.New(write("directory.json", []*userpb.User{{Id: owner}}), nil)
	require.NoError(t, err)
	login := func(t *testing.T) context.Context {
		t.Helper()
		auth, err := authjson.New(credentials, nil)
		require.NoError(t, err)
		u, scopes, err := auth.Authenticate(t.Context(), "owner", "test-login")
		require.NoError(t, err)
		require.True(t, proto.Equal(partial, u.GetId()))
		ctx := ctxpkg.ContextSetUser(t.Context(), u)
		return ctxpkg.ContextSetScopes(ctxpkg.ContextSetToken(ctx, "local-test-token"), scopes)
	}
	for driver, open := range map[string]func(map[string]any) (invite.Repository, error){
		"json": invitejson.New, "memory": memory.New,
	} {
		t.Run(driver, func(t *testing.T) {
			cfg := map[string]any{"file": filepath.Join(t.TempDir(), "contacts.json")}
			repo, err := open(cfg)
			require.NoError(t, err)
			directory := &unlinkDirectory{users: users}
			m := &service{conf: &config{tokenExpiration: time.Minute}, repo: repo, gatewaySelector: unlinkSelector(t, directory)}
			generated, err := m.GenerateInviteToken(login(t), &invitepb.GenerateInviteTokenRequest{})
			require.NoError(t, err)
			require.True(t, proto.Equal(partial, generated.GetInviteToken().GetUserId()))
			actor := &userpb.UserId{OpaqueId: "actor", Idp: "https://PEER.example:8443/ocm"}
			accepted, err := m.AcceptInvite(t.Context(), &invitepb.AcceptInviteRequest{
				InviteToken: generated.GetInviteToken(), RemoteUser: &userpb.User{Id: actor},
			})
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_OK, accepted.GetStatus().GetCode())
			require.True(t, proto.Equal(owner, accepted.GetUserId()))
			sibling := &userpb.UserId{OpaqueId: actor.OpaqueId, Idp: "peer.example:9443"}
			require.NoError(t, repo.AddRemoteUser(t.Context(), owner, &userpb.User{Id: sibling}))
			request := &invitepb.DeleteAcceptedUserRequest{RemoteUserId: &userpb.UserId{
				OpaqueId: actor.OpaqueId, Idp: "peer.example:8443", Type: userpb.UserType_USER_TYPE_FEDERATED,
			}}
			for range 2 {
				resp, err := m.DeleteAcceptedUser(login(t), request)
				require.NoError(t, err)
				require.Equal(t, rpc.Code_CODE_OK, resp.GetStatus().GetCode(), resp.GetStatus().GetMessage())
				if driver == "json" {
					repo, err = open(cfg)
					require.NoError(t, err)
					m.repo = repo
				}
				left, err := repo.FindRemoteUsers(t.Context(), owner, "")
				require.NoError(t, err)
				require.Len(t, left, 1)
				require.True(t, proto.Equal(sibling, left[0].GetId()))
				bound, err := repo.(invite.ContactIdentityRepository).GetContactIdentity(t.Context(), owner, sibling)
				require.NoError(t, err)
				require.True(t, proto.Equal(owner, bound))
			}
			require.Equal(t, 2, directory.calls, "only acceptance and the first unlink need the directory")
		})
	}
}

func TestLocalUnlinkOwnerChecks(t *testing.T) {
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory", TenantId: "one", Type: userpb.UserType_USER_TYPE_PRIMARY}
	partial := &userpb.UserId{OpaqueId: owner.OpaqueId}
	actor := &userpb.UserId{OpaqueId: "actor", Idp: "peer.example"}
	otherTenant := proto.CloneOf(owner)
	otherTenant.TenantId = "two"
	otherType := proto.CloneOf(owner)
	otherType.Type = userpb.UserType_USER_TYPE_FEDERATED
	for _, tc := range []struct {
		name                     string
		login, stored, directory *userpb.UserId
		shareOnly, allowed       bool
		wantLookups              int
	}{
		{name: "forwarded raw binding", login: partial, stored: partial, allowed: true},
		{name: "complete binding", login: owner, stored: owner, allowed: true},
		{name: "directory unavailable", login: partial, stored: owner, wantLookups: 1},
		{name: "different opaque ID", login: partial, stored: owner, directory: &userpb.UserId{OpaqueId: "other"}, wantLookups: 1},
		{name: "different directory", login: &userpb.UserId{OpaqueId: "owner", Idp: "other"}, stored: owner, directory: owner},
		{name: "different tenant", login: &userpb.UserId{OpaqueId: "owner", TenantId: "two"}, stored: owner, directory: owner},
		{
			name: "different type", login: &userpb.UserId{OpaqueId: "owner", Type: userpb.UserType_USER_TYPE_SERVICE},
			stored: owner, directory: owner,
		},
		{
			name: "changed binding", login: partial, stored: owner,
			directory: &userpb.UserId{OpaqueId: "owner", Idp: "other"}, wantLookups: 1,
		},
		{name: "changed directory tenant", login: partial, stored: owner, directory: otherTenant, wantLookups: 1},
		{name: "changed directory type", login: partial, stored: owner, directory: otherType, wantLookups: 1},
		{name: "share scope", login: partial, stored: owner, directory: owner, shareOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, err := memory.New(nil)
			require.NoError(t, err)
			require.NoError(t, repo.AddRemoteUser(t.Context(), tc.stored, &userpb.User{Id: actor}))
			dir := &unlinkDirectory{owner: tc.directory}
			m := &service{repo: repo, gatewaySelector: unlinkSelector(t, dir)}
			scopes, err := scope.AddOwnerScope(nil)
			require.NoError(t, err)
			if tc.shareOnly {
				scopes = map[string]*authpb.Scope{"ocmshare:example": {Role: authpb.Role_ROLE_VIEWER}}
			}
			ctx := ctxpkg.ContextSetUser(t.Context(), &userpb.User{Id: tc.login})
			ctx = ctxpkg.ContextSetScopes(ctxpkg.ContextSetToken(ctx, "user-token"), scopes)
			res, err := m.DeleteAcceptedUser(ctx, &invitepb.DeleteAcceptedUserRequest{RemoteUserId: actor})
			require.NoError(t, err)
			bound, err := repo.(invite.ContactIdentityRepository).GetContactIdentity(t.Context(), owner, actor)
			require.NoError(t, err)
			if tc.allowed {
				require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
				require.Nil(t, bound)
			} else {
				require.NotEqual(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
				require.True(t, proto.Equal(tc.stored, bound))
			}
			require.Equal(t, tc.wantLookups, dir.calls)
		})
	}
}

type unacknowledgedRemoval struct {
	invite.Repository
	calls   int
	receipt *invite.RemoteUserRemoval
}

func (repo *unacknowledgedRemoval) DeleteVerifiedRemoteUser(
	ctx context.Context,
	local, remote *userpb.UserId,
	options invite.ContactRemovalOptions,
) (*invite.RemoteUserRemoval, error) {
	repo.calls++
	receipt, err := repo.Repository.(invite.VerifiedContactRepository).DeleteVerifiedRemoteUser(ctx, local, remote, options)
	if err != nil {
		return nil, err
	}
	repo.receipt = receipt
	return receipt, errors.New("lost acknowledgement after removal")
}

func TestLocalUnlinkDoesNotRetryUnacknowledgedRemoval(t *testing.T) {
	ctx := t.Context()
	cfg := map[string]any{"file": filepath.Join(t.TempDir(), "contacts.json")}
	repo, err := invitejson.New(cfg)
	require.NoError(t, err)
	login := &userpb.UserId{OpaqueId: "owner", TenantId: "one"}
	owner := proto.CloneOf(login)
	owner.Idp, owner.Type = "directory", userpb.UserType_USER_TYPE_PRIMARY
	actor := &userpb.UserId{OpaqueId: "actor", Idp: "https://PEER.example:8443/ocm"}
	require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: actor}))
	fault := &unacknowledgedRemoval{Repository: repo}
	dir := &unlinkDirectory{owner: owner}
	m := &service{
		repo: fault, gatewaySelector: unlinkSelector(t, dir),
		contactNotifier: &contactNotifier{local: "local.example", timeout: time.Second},
	}
	err = m.deleteLocalContact(ctx, login, &userpb.UserId{OpaqueId: actor.OpaqueId})
	require.ErrorContains(t, err, "lost acknowledgement")
	require.Equal(t, 1, fault.calls)
	require.Equal(t, 1, dir.calls)
	require.True(t, fault.receipt.Changed)
	require.True(t, proto.Equal(owner, fault.receipt.Initiator))
	require.True(t, proto.Equal(actor, fault.receipt.RemoteUser))
	reopened, err := invitejson.New(cfg)
	require.NoError(t, err)
	rows, err := reopened.FindRemoteUsers(ctx, owner, "")
	require.NoError(t, err)
	require.Empty(t, rows)
}
