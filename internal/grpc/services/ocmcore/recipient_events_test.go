// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmcore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	core "github.com/cs3org/go-cs3apis/cs3/ocm/core/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/events"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	sharejson "github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	microevents "go-micro.dev/v4/events"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type grantEventDirectory struct {
	gateway.GatewayAPIClient
	requests []*userpb.GetUserRequest
	user     *userpb.UserId
}

func (d *grantEventDirectory) GetUser(_ context.Context, req *userpb.GetUserRequest, _ ...grpc.CallOption) (*userpb.GetUserResponse, error) {
	d.requests = append(d.requests, req)
	return &userpb.GetUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: &userpb.User{Id: d.user}}, nil
}

type grantEventStream struct {
	published []any
	fail      bool
}

func (s *grantEventStream) Publish(_ string, event any, _ ...microevents.PublishOption) error {
	if s.fail {
		return errors.New("test: stream unavailable")
	}
	s.published = append(s.published, event)
	return nil
}

func (s *grantEventStream) Consume(string, ...microevents.ConsumeOption) (<-chan microevents.Event, error) {
	return nil, nil
}

type grantEventSaveFailure struct {
	share.Repository
	share.RemoteRepository
	receipts     share.RemotePermissionReceiptRepository
	file, backup string
}

func (r grantEventSaveFailure) UpdateReceivedShareByRemoteWithReceipt(ctx context.Context, ref share.RemoteShare, update func(*ocm.ReceivedShare) ([]*ocm.Protocol, error)) (*share.ReceivedPermissionUpdate, error) {
	return r.receipts.UpdateReceivedShareByRemoteWithReceipt(ctx, ref, func(received *ocm.ReceivedShare) ([]*ocm.Protocol, error) {
		protocols, err := update(received)
		if err != nil {
			return nil, err
		}
		// The real JSON save fails if its target disappears after loading.
		return protocols, os.Rename(r.file, r.backup)
	})
}

func TestCommittedGrantEventsReachExactRecipient(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "shares.json")
	repo, err := sharejson.New(map[string]any{"file": file})
	require.NoError(t, err)
	attester, err := notification.NewAttester("recipient-event-test-secret")
	require.NoError(t, err)
	recipient := &userpb.UserId{Idp: "local.example", OpaqueId: "recipient", TenantId: "tenant", Type: userpb.UserType_USER_TYPE_PRIMARY}
	directory := &grantEventDirectory{user: recipient}
	const gatewayID = "passthrough:///grant-event-directory"
	selector := pool.GetSelector("GatewaySelector", gatewayID, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return directory }, pool.WithRegistry(nil))
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewayID) })
	stream := &grantEventStream{}
	var logs bytes.Buffer
	log := zerolog.New(&logs)
	s := &service{repo: repo, attester: attester, log: &log, eventStream: stream, gatewaySelector: selector}
	creator := &userpb.UserId{Idp: "issuer.example", OpaqueId: "original-sender"}
	owner := &userpb.UserId{Idp: "owner.example", OpaqueId: "resource-owner"}
	read, err := notificationPermissions([]string{"read"}, true)
	require.NoError(t, err)
	store := func(providerID string, grantee *provider.Grantee) *ocm.ReceivedShare {
		t.Helper()
		received, err := repo.StoreReceivedShare(ctx, &ocm.ReceivedShare{
			RemoteShareId: providerID, Creator: creator, Owner: owner, Grantee: grantee, Name: "folder",
			ResourceType: provider.ResourceType_RESOURCE_TYPE_CONTAINER,
			ShareType:    ocm.ShareType_SHARE_TYPE_USER,
			Protocols:    []*ocm.Protocol{share.NewWebDAVProtocol("https://issuer.example/dav", "test-secret", read)},
		})
		require.NoError(t, err)
		return received
	}
	userGrant := &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: recipient}}
	received := store("original-id", userGrant)
	send := func(kind, providerID string, permissions *[]string, want rpc.Code) {
		t.Helper()
		signed, err := attester.Sign(notification.Claims{
			Type: kind, SenderDomain: creator.GetIdp(), ProviderID: providerID,
			ResourceType: "folder", Permissions: permissions, BodyDigest: "test-digest",
		})
		require.NoError(t, err)
		opaque := utils.AppendPlainToOpaque(&typespb.Opaque{}, notification.AttestationKey, signed)
		if kind == notification.Unshare {
			res, err := s.DeleteOCMCoreShare(ctx, &core.DeleteOCMCoreShareRequest{Opaque: opaque})
			require.NoError(t, err)
			require.Equal(t, want, res.GetStatus().GetCode())
			return
		}
		res, err := s.UpdateOCMCoreShare(ctx, &core.UpdateOCMCoreShareRequest{Opaque: opaque})
		require.NoError(t, err)
		require.Equal(t, want, res.GetStatus().GetCode())
	}
	noEvent := func(previousLookups int) {
		t.Helper()
		require.Empty(t, stream.published)
		require.Len(t, directory.requests, previousLookups)
	}
	event := func() any {
		t.Helper()
		require.Len(t, stream.published, 1)
		e := stream.published[0]
		stream.published = nil
		return e
	}
	readGrant := func(remoteID string) *ocm.ReceivedShare {
		t.Helper()
		grant, err := repo.(share.RemoteRepository).GetReceivedShareByRemote(ctx, share.RemoteShare{
			SenderDomain: creator.GetIdp(), ProviderID: remoteID, ResourceType: provider.ResourceType_RESOURCE_TYPE_CONTAINER,
		})
		require.NoError(t, err)
		return grant
	}
	assertUpdate := func(upload bool) {
		t.Helper()
		updated, ok := event().(events.OCMCoreShareUpdated)
		require.True(t, ok)
		require.Equal(t, received.GetId().GetOpaqueId(), updated.ShareID)
		require.True(t, proto.Equal(recipient, updated.Grantee))
		require.True(t, proto.Equal(creator, updated.Executant))
		require.True(t, proto.Equal(owner, updated.Sharer))
		persisted := readGrant("original-id")
		require.True(t, proto.Equal(persisted.GetMtime(), updated.CTime))
		require.True(t, proto.Equal(persisted.GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions(), updated.Permissions))
		require.Equal(t, upload, updated.Permissions.GetInitiateFileUpload())
	}

	send(notification.PermissionChange, "original-id", nil, rpc.Code_CODE_OK)
	send(notification.PermissionChange, "original-id", &[]string{"read"}, rpc.Code_CODE_OK)
	noEvent(0)
	send(notification.PermissionChange, "missing-id", &[]string{"read", "write"}, rpc.Code_CODE_NOT_FOUND)
	noEvent(0)
	send(notification.PermissionChange, "original-id", &[]string{"read", "write"}, rpc.Code_CODE_OK)
	assertUpdate(true)
	send(notification.PermissionChange, "original-id", &[]string{"write", "read", "read"}, rpc.Code_CODE_OK)
	noEvent(1)
	send(notification.PermissionChange, "original-id", &[]string{"read"}, rpc.Code_CODE_OK)
	assertUpdate(false)
	send(notification.Unshare, "original-id", nil, rpc.Code_CODE_OK)
	deleted, ok := event().(events.OCMCoreShareDelete)
	require.True(t, ok)
	require.Equal(t, received.GetId().GetOpaqueId(), deleted.ShareID)
	require.True(t, proto.Equal(recipient, deleted.Grantee))
	require.True(t, proto.Equal(creator, deleted.Executant))
	require.True(t, proto.Equal(owner, deleted.Sharer))
	send(notification.Unshare, "original-id", nil, rpc.Code_CODE_NOT_FOUND)
	noEvent(3)

	store("group", &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_GROUP})
	send(notification.PermissionChange, "group", &[]string{"read", "write"}, rpc.Code_CODE_OK)
	send(notification.Unshare, "group", nil, rpc.Code_CODE_OK)
	noEvent(3)

	// Committed changes to incomplete recipients never trigger a directory
	// lookup or a notification, even if the opaque ID would match.
	for _, invalid := range []struct {
		id   string
		kind userpb.UserType
		idp  string
	}{
		{id: "missing-idp", kind: userpb.UserType_USER_TYPE_PRIMARY},
		{id: "untyped", idp: recipient.Idp},
		{id: "federated", kind: userpb.UserType_USER_TYPE_FEDERATED, idp: recipient.Idp},
	} {
		grant := proto.CloneOf(userGrant)
		grant.GetUserId().Idp = invalid.idp
		grant.GetUserId().Type = invalid.kind
		store(invalid.id, grant)
		send(notification.PermissionChange, invalid.id, &[]string{"read", "write"}, rpc.Code_CODE_OK)
		permissions := readGrant(invalid.id).GetProtocols()[0].GetWebdavOptions().GetPermissions()
		require.True(t, permissions.GetPermissions().GetInitiateFileUpload())
		send(notification.Unshare, invalid.id, nil, rpc.Code_CODE_OK)
		send(notification.Unshare, invalid.id, nil, rpc.Code_CODE_NOT_FOUND)
		noEvent(3)
	}

	directory.user = proto.CloneOf(recipient)
	directory.user.TenantId = "different-tenant"
	store("wrong-tenant", userGrant)
	send(notification.PermissionChange, "wrong-tenant", &[]string{"read", "write"}, rpc.Code_CODE_OK)
	require.True(t, readGrant("wrong-tenant").GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions().GetInitiateFileUpload())
	send(notification.Unshare, "wrong-tenant", nil, rpc.Code_CODE_OK)
	noEvent(5)
	directory.user = recipient

	store("failed-save", userGrant)
	failing := grantEventSaveFailure{
		Repository: repo, RemoteRepository: repo.(share.RemoteRepository),
		receipts: repo.(share.RemotePermissionReceiptRepository), file: file, backup: file + ".original",
	}
	s.repo = failing
	send(notification.PermissionChange, "failed-save", &[]string{"read", "write"}, rpc.Code_CODE_INTERNAL)
	require.NoError(t, os.Rename(failing.backup, file))
	require.False(t, readGrant("failed-save").GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions().GetInitiateFileUpload())
	noEvent(5)
	s.repo = repo

	failed := store("stream-failure", userGrant)
	stream.fail = true
	send(notification.PermissionChange, "stream-failure", &[]string{"read", "write"}, rpc.Code_CODE_OK)
	require.True(t, readGrant("stream-failure").GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions().GetInitiateFileUpload())
	noEvent(6)
	require.Contains(t, logs.String(), "test: stream unavailable")
	require.Contains(t, logs.String(), `"share_id":"`+failed.GetId().GetOpaqueId()+`"`)
	require.NotContains(t, logs.String(), "test-secret")

	logs.Reset()
	withdrawn := store("delete-stream-failure", userGrant)
	send(notification.Unshare, "delete-stream-failure", nil, rpc.Code_CODE_OK)
	noEvent(7)
	require.Contains(t, logs.String(), "test: stream unavailable")
	require.Contains(t, logs.String(), `"share_id":"`+withdrawn.GetId().GetOpaqueId()+`"`)
	require.NotContains(t, logs.String(), "test-secret")

	s.eventStream = nil
	send(notification.PermissionChange, "stream-failure", &[]string{"read"}, rpc.Code_CODE_OK)
	send(notification.Unshare, "stream-failure", nil, rpc.Code_CODE_OK)
	noEvent(7)
	for _, req := range directory.requests {
		require.True(t, proto.Equal(recipient, req.GetUserId()))
		require.True(t, req.GetSkipFetchingUserGroups())
	}
}
