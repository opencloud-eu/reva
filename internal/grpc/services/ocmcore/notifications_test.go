// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmcore

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	app "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	core "github.com/cs3org/go-cs3apis/cs3/ocm/core/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/events"
	"github.com/opencloud-eu/reva/v3/pkg/events/stream"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestAttestedReceivedShareMutations(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "shares.json")
	repo, err := jsonrepo.New(map[string]any{"file": file})
	require.NoError(t, err)
	attester, err := notification.NewAttester("test-only-shared-key")
	require.NoError(t, err)
	eventChannel := make(chan any, 1)
	log := zerolog.Nop()
	s := &service{repo: repo, attester: attester, log: &log, eventStream: stream.Chan{eventChannel, nil}}

	grantee := &user.UserId{Idp: "local.example", OpaqueId: "grantee"}
	storeWithProtocols := func(domain, remoteID string, kind provider.ResourceType, protocols ...*ocm.Protocol) string {
		t.Helper()
		received, err := repo.StoreReceivedShare(ctx, &ocm.ReceivedShare{
			RemoteShareId: remoteID,
			Creator:       &user.UserId{Idp: domain, OpaqueId: "sender"},
			Grantee:       &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: grantee}},
			ResourceType:  kind,
			ShareType:     ocm.ShareType_SHARE_TYPE_USER,
			Protocols:     protocols,
		})
		require.NoError(t, err)
		return received.GetId().GetOpaqueId()
	}
	webApp := share.NewWebappProtocol("https://source.example/app/{token}", app.ViewMode_VIEW_MODE_READ_ONLY)
	store := func(domain, remoteID string) string {
		t.Helper()
		webDAV := share.NewWebDAVProtocol("https://source.example/dav", "test-token", &ocm.SharePermissions{
			Permissions: &provider.ResourcePermissions{InitiateFileDownload: true},
		})
		return storeWithProtocols(domain, remoteID, provider.ResourceType_RESOURCE_TYPE_CONTAINER, webDAV, webApp)
	}

	first := store("FIRST.EXAMPLE", "remote-id")
	second := store("second.example", "remote-id")
	get := func(id string) *ocm.ReceivedShare {
		t.Helper()
		r, err := repo.GetReceivedShare(ctx, &user.User{Id: grantee}, &ocm.ShareReference{
			Spec: &ocm.ShareReference_Id{Id: &ocm.ShareId{OpaqueId: id}},
		})
		require.NoError(t, err)
		return r
	}
	claims := notification.Claims{
		Type: notification.PermissionChange, SenderDomain: "first.example", ProviderID: "remote-id",
		ResourceType: "folder", ShareType: "user", BodyDigest: "test-digest",
		Permissions: &[]string{"write"},
	}
	opaque := func(claims notification.Claims) *types.Opaque {
		t.Helper()
		token, err := attester.Sign(claims)
		require.NoError(t, err)
		return utils.AppendPlainToOpaque(&types.Opaque{}, notification.AttestationKey, token)
	}
	update := func(payload *types.Opaque) rpc.Code {
		t.Helper()
		response, err := s.UpdateOCMCoreShare(ctx, &core.UpdateOCMCoreShareRequest{
			OcmShareId: second,
			Opaque:     payload,
		})
		require.NoError(t, err)
		return response.GetStatus().GetCode()
	}
	unshare := func(payload *types.Opaque) rpc.Code {
		t.Helper()
		response, err := s.DeleteOCMCoreShare(ctx, &core.DeleteOCMCoreShareRequest{Id: second, Opaque: payload})
		require.NoError(t, err)
		return response.GetStatus().GetCode()
	}

	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, update(utils.AppendPlainToOpaque(&types.Opaque{}, "sdom", "first.example")))
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, unshare(utils.AppendPlainToOpaque(&types.Opaque{}, "senderDomain", "first.example")))
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, update(utils.AppendPlainToOpaque(&types.Opaque{}, notification.AttestationKey, "forged")))
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, update(&types.Opaque{Map: map[string]*types.OpaqueEntry{notification.AttestationKey: nil}}))
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, unshare(opaque(claims)))
	other := claims
	other.ProviderID = first
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, update(opaque(other)))
	other = claims
	other.ResourceType = "file"
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, update(opaque(other)))
	other = claims
	other.ShareType = "group"
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, update(opaque(other)))

	noChange := claims
	noChange.Permissions = nil
	initialNeighbor := get(second)
	before := get(first).GetMtime()
	require.Equal(t, rpc.Code_CODE_OK, update(opaque(noChange)))
	require.Equal(t, before, get(first).GetMtime())
	require.True(t, get(first).GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions().GetInitiateFileDownload())
	noChange.ProviderID = "missing-grant"
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, update(opaque(noChange)))

	require.Equal(t, rpc.Code_CODE_OK, update(utils.AppendPlainToOpaque(opaque(claims), "sdom", "second.example")))
	webdav := get(first).GetProtocols()[0].GetWebdavOptions()
	require.Equal(t, "https://source.example/dav", webdav.GetUri())
	require.Equal(t, "test-token", webdav.GetSharedSecret())
	bits := webdav.GetPermissions().GetPermissions()
	require.True(t, bits.GetInitiateFileUpload())
	require.True(t, bits.GetMove())
	require.True(t, bits.GetCreateContainer())
	require.True(t, bits.GetDelete())
	require.False(t, get(second).GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions().GetInitiateFileUpload())
	require.Equal(t, "https://source.example/app/{token}", get(first).GetProtocols()[1].GetWebappOptions().GetUri())

	requireNoWrite := func(id string, payload *types.Opaque, want rpc.Code) {
		t.Helper()
		before := get(id).GetMtime()
		info, err := os.Stat(file)
		require.NoError(t, err)
		require.Equal(t, want, update(payload))
		after, err := os.Stat(file)
		require.NoError(t, err)
		require.True(t, os.SameFile(info, after), "share file was replaced")
		require.Equal(t, before, get(id).GetMtime())
	}
	requireNoWrite(first, opaque(claims), rpc.Code_CODE_OK)

	fileGrant := storeWithProtocols("first.example", "file-id", provider.ResourceType_RESOURCE_TYPE_FILE,
		share.NewWebDAVProtocol("https://source.example/dav/file", "test-token", &ocm.SharePermissions{
			Permissions: &provider.ResourcePermissions{InitiateFileDownload: true},
		}))
	fileClaims := claims
	fileClaims.ProviderID = "file-id"
	fileClaims.ResourceType = "file"
	read := &provider.ResourcePermissions{
		GetPath: true, GetQuota: true, InitiateFileDownload: true,
		ListContainer: true, ListRecycle: true, Stat: true,
	}
	fileOverwrite := proto.CloneOf(read)
	fileOverwrite.InitiateFileUpload = true
	folderUpload := proto.CloneOf(fileOverwrite)
	folderUpload.CreateContainer = true
	coarseFile := proto.CloneOf(fileOverwrite)
	coarseFile.RestoreRecycleItem = true
	coarseFolder := proto.CloneOf(folderUpload)
	coarseFolder.RestoreRecycleItem, coarseFolder.Move, coarseFolder.Delete = true, true, true
	for _, tc := range []struct {
		name   string
		id     string
		claims notification.Claims
		wire   []string
		want   *provider.ResourcePermissions
	}{
		{"file read and update", fileGrant, fileClaims, []string{"read", "update"}, fileOverwrite},
		{"folder read, create and update", first, claims, []string{"read", "create", "update"}, folderUpload},
		{"coarse file read and write", fileGrant, fileClaims, []string{"read", "write"}, coarseFile},
		{"coarse folder write covers create and update", first, claims, []string{"read", "create", "write"}, coarseFolder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.claims.Permissions = &tc.wire
			payload := opaque(tc.claims)
			require.Equal(t, rpc.Code_CODE_OK, update(payload))
			got := get(tc.id).GetProtocols()[0].GetWebdavOptions().GetPermissions()
			require.True(t, proto.Equal(&ocm.SharePermissions{Permissions: tc.want}, got), "unexpected persisted permission snapshot: %v", got)
			requireNoWrite(tc.id, payload, rpc.Code_CODE_OK)
		})
	}
	for _, tc := range []struct {
		name   string
		id     string
		claims notification.Claims
		wire   []string
	}{
		{"folder update without create", first, claims, []string{"read", "update"}},
		{"folder create without update", first, claims, []string{"read", "create"}},
		{"file cannot create", fileGrant, fileClaims, []string{"read", "create", "update"}},
		{"folder reshare remains unsupported", first, claims, []string{"read", "share"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := get(tc.id)
			tc.claims.Permissions = &tc.wire
			requireNoWrite(tc.id, opaque(tc.claims), rpc.Code_CODE_UNIMPLEMENTED)
			require.True(t, proto.Equal(previous, get(tc.id)), "unsupported snapshot changed the stored grant")
		})
	}
	require.True(t, proto.Equal(initialNeighbor, get(second)), "same provider ID on another sender changed")
	webAppOnly := storeWithProtocols("first.example", "webapp-only", provider.ResourceType_RESOURCE_TYPE_CONTAINER, webApp)
	webAppClaims := claims
	webAppClaims.ProviderID = "webapp-only"
	requireNoWrite(webAppOnly, opaque(webAppClaims), rpc.Code_CODE_UNIMPLEMENTED)
	require.Equal(t, "https://source.example/app/{token}", get(webAppOnly).GetProtocols()[0].GetWebappOptions().GetUri())
	webAppClaims.Permissions = nil
	requireNoWrite(webAppOnly, opaque(webAppClaims), rpc.Code_CODE_OK)

	empty := claims
	empty.Permissions = &[]string{}
	require.Equal(t, rpc.Code_CODE_OK, update(opaque(empty)))
	require.True(t, proto.Equal(&ocm.SharePermissions{Permissions: &provider.ResourcePermissions{}}, get(first).GetProtocols()[0].GetWebdavOptions().GetPermissions()), "explicit empty snapshot must clear all permissions")
	requireNoWrite(first, opaque(empty), rpc.Code_CODE_OK)
	webAppClaims.Permissions = &[]string{}
	requireNoWrite(webAppOnly, opaque(webAppClaims), rpc.Code_CODE_UNIMPLEMENTED)

	withdraw := claims
	withdraw.Type = notification.Unshare
	require.Equal(t, rpc.Code_CODE_OK, unshare(opaque(withdraw)))
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, unshare(opaque(withdraw)))
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, update(opaque(claims)))
	require.Equal(t, second, get(second).GetId().GetOpaqueId())
	select {
	case event := <-eventChannel:
		require.Equal(t, first, event.(events.OCMCoreShareDelete).ShareID)
	case <-time.After(time.Second):
		t.Fatal("withdrawal event was not published")
	}

	one := store("first.example", "duplicate")
	two := store("first.example", "duplicate")
	withdraw.ProviderID = "duplicate"
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, unshare(opaque(withdraw)))
	require.NotNil(t, get(one))
	require.NotNil(t, get(two))

	orphan := store("", "missing-origin")
	withdraw.ProviderID = "missing-origin"
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, unshare(opaque(withdraw)))
	require.NotNil(t, get(orphan))
}
