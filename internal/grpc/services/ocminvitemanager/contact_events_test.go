// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocminvitemanager

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/auth/scope"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/events"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	invitejson "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	microevents "go-micro.dev/v4/events"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type contactEventStream struct {
	published []any
	fail      bool
}

func (s *contactEventStream) Publish(_ string, value any, _ ...microevents.PublishOption) error {
	if s.fail {
		return errors.New("test: stream unavailable")
	}
	s.published = append(s.published, value)
	return nil
}

func (*contactEventStream) Consume(string, ...microevents.ConsumeOption) (<-chan microevents.Event, error) {
	return nil, nil
}

type contactEventDirectory struct {
	gateway.GatewayAPIClient
	owner    *userpb.UserId
	requests []*userpb.GetUserRequest
}

func (d *contactEventDirectory) GetUser(_ context.Context, req *userpb.GetUserRequest, _ ...grpc.CallOption) (*userpb.GetUserResponse, error) {
	d.requests = append(d.requests, req)
	return &userpb.GetUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: &userpb.User{Id: d.owner}}, nil
}

type failedContactEventRemoval struct {
	invite.Repository
	invite.ContactIdentityRepository
	invite.ExactContactRepository
}

func (failedContactEventRemoval) DeleteRemoteUserWithReceipt(context.Context, *userpb.UserId, *userpb.UserId) (*invite.RemoteUserRemoval, error) {
	return &invite.RemoteUserRemoval{Changed: true}, errors.New("test: removal was not acknowledged")
}

func TestContactEventFollowsAcknowledgedInboundRemoval(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "invites.json")
	repo, err := invitejson.New(map[string]any{"file": file})
	require.NoError(t, err)
	attester, err := notification.NewContactAttester("contact-event-test-secret")
	require.NoError(t, err)
	owner := &userpb.UserId{Idp: "local-directory", OpaqueId: "owner", TenantId: "tenant", Type: userpb.UserType_USER_TYPE_PRIMARY}
	claims := notification.ContactClaims{
		SenderDomain: "peer.example", ActorID: "actor@directory",
		TargetDomain: "local.example", TargetID: owner.GetOpaqueId(), BodyDigest: strings.Repeat("0", 64),
	}
	stored := claims.Actor()
	stored.OpaqueId += "@https://" + claims.SenderDomain
	stored.TenantId = "remote-tenant"
	directory := &contactEventDirectory{owner: owner}
	const gatewayID = "passthrough:///contact-event-directory"
	selector := pool.GetSelector("GatewaySelector", gatewayID, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return directory }, pool.WithRegistry(nil))
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewayID) })
	stream := &contactEventStream{}
	m := &service{conf: &config{ProviderDomain: claims.TargetDomain}, repo: repo, contactAttester: attester, gatewaySelector: selector, eventStream: stream}
	require.Empty(t, stream.published)

	signed, err := attester.Sign(claims)
	require.NoError(t, err)
	notified := &invitepb.DeleteAcceptedUserRequest{
		RemoteUserId: claims.Actor(),
		Opaque:       utils.AppendPlainToOpaque(&typespb.Opaque{}, notification.ContactAttestationKey, signed),
	}
	add := func() {
		t.Helper()
		require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: stored}))
	}
	remove := func(ctx context.Context, req *invitepb.DeleteAcceptedUserRequest, code rpc.Code) {
		t.Helper()
		res, err := m.DeleteAcceptedUser(ctx, req)
		require.NoError(t, err)
		require.Equal(t, code, res.GetStatus().GetCode())
	}
	read := func() []*userpb.User {
		t.Helper()
		reopened, err := invitejson.New(map[string]any{"file": file})
		require.NoError(t, err)
		users, err := reopened.FindRemoteUsers(ctx, owner, "")
		require.NoError(t, err)
		return users
	}

	add()
	remove(ctx, notified, rpc.Code_CODE_OK)
	require.Empty(t, read())
	require.Len(t, stream.published, 1)
	event, ok := stream.published[0].(events.OCMContactRemoved)
	require.True(t, ok)
	require.True(t, proto.Equal(stored, event.Executant))
	require.True(t, proto.Equal(owner, event.Recipient))
	require.NotZero(t, event.Timestamp.GetSeconds())
	stream.published = nil
	remove(ctx, notified, rpc.Code_CODE_OK)
	require.Empty(t, stream.published)
	require.Len(t, directory.requests, 1)

	withoutProvider := proto.CloneOf(owner)
	withoutProvider.Idp = ""
	require.NoError(t, repo.AddRemoteUser(ctx, withoutProvider, &userpb.User{Id: stored}))
	remove(ctx, notified, rpc.Code_CODE_OK)
	require.Empty(t, read())
	require.Empty(t, stream.published)
	require.Len(t, directory.requests, 1)

	add()
	directory.owner = proto.CloneOf(owner)
	directory.owner.TenantId = "other-tenant"
	remove(ctx, notified, rpc.Code_CODE_OK)
	require.Empty(t, read())
	require.Empty(t, stream.published)
	require.Len(t, directory.requests, 2)
	directory.owner = owner

	add()
	m.repo = failedContactEventRemoval{repo, repo.(invite.ContactIdentityRepository), repo.(invite.ExactContactRepository)}
	remove(ctx, notified, rpc.Code_CODE_INTERNAL)
	require.True(t, proto.Equal(stored, requireSingleContact(t, read())))
	require.Empty(t, stream.published)
	require.Len(t, directory.requests, 2)
	m.repo = repo

	scopes, err := scope.AddOwnerScope(nil)
	require.NoError(t, err)
	local := ctxpkg.ContextSetUser(ctx, &userpb.User{Id: owner})
	local = ctxpkg.ContextSetScopes(ctxpkg.ContextSetToken(local, "local-test-token"), scopes)
	remove(local, &invitepb.DeleteAcceptedUserRequest{RemoteUserId: stored}, rpc.Code_CODE_OK)
	require.Empty(t, read())
	require.Empty(t, stream.published)
	require.Len(t, directory.requests, 2)

	add()
	stream.fail = true
	var logs bytes.Buffer
	log := zerolog.New(&logs)
	remove(appctx.WithLogger(ctx, &log), notified, rpc.Code_CODE_OK)
	require.Contains(t, logs.String(), "test: stream unavailable")
	require.Contains(t, logs.String(), `"peer":"`+claims.SenderDomain+`"`)
	require.NotContains(t, logs.String(), signed)
	require.NotContains(t, logs.String(), "contact-event-test-secret")
	require.Empty(t, read())
	require.Len(t, directory.requests, 3)
	require.Empty(t, stream.published)
	m.eventStream = nil
	add()
	remove(ctx, notified, rpc.Code_CODE_OK)
	require.Empty(t, read())
	require.Len(t, directory.requests, 3)
	for _, req := range directory.requests {
		require.True(t, proto.Equal(owner, req.GetUserId()))
		require.True(t, req.GetSkipFetchingUserGroups())
	}
}

func requireSingleContact(t *testing.T, users []*userpb.User) *userpb.UserId {
	t.Helper()
	require.Len(t, users, 1)
	return users[0].GetId()
}
