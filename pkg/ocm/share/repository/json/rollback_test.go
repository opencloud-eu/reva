// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package json

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestOutgoingShareConditionalRestore(t *testing.T) {
	config := map[string]any{"file": filepath.Join(t.TempDir(), "shares.json")}
	repo, err := New(config)
	require.NoError(t, err)
	other, err := New(config)
	require.NoError(t, err)
	versioned := repo.(share.VersionedRepository)
	ctx := t.Context()
	owner := &user.User{Id: &user.UserId{Idp: "local.example", OpaqueId: "owner"}}

	created, err := repo.StoreShare(ctx, &ocm.Share{
		Owner: owner.GetId(), Creator: owner.GetId(), Token: "test-unlisted-token",
		ResourceId:    &provider.ResourceId{StorageId: "local", OpaqueId: "resource"},
		Mtime:         utils.TimeToTS(time.Now().Add(time.Hour)),
		Expiration:    &types.Timestamp{Seconds: 100},
		AccessMethods: []*ocm.AccessMethod{rollbackAccess(false).GetAccessMethods()},
	})
	require.NoError(t, err)
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: created.GetId()}}
	access := rollbackAccess(true)
	expiration := &ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{
		Expiration: &types.Timestamp{Seconds: 200},
	}}
	isLater := func(next, prev *types.Timestamp) {
		t.Helper()
		require.True(t, utils.TSToTime(next).After(utils.TSToTime(prev)))
	}
	read := func() *ocm.Share {
		t.Helper()
		result, err := other.GetShare(ctx, owner, ref)
		require.NoError(t, err)
		return result
	}

	previous, written, err := versioned.UpdateShareWithPrevious(ctx, owner, ref, access, expiration)
	require.NoError(t, err)
	require.True(t, proto.Equal(created, previous))
	require.True(t, proto.Equal(written, read()))
	isLater(written.GetMtime(), previous.GetMtime())

	restored, err := versioned.RestoreShareIfUnchanged(ctx, owner, ref, written, previous)
	require.NoError(t, err)
	require.True(t, restored)
	result := read()
	isLater(result.GetMtime(), written.GetMtime())
	result.Mtime = previous.GetMtime()
	require.True(t, proto.Equal(previous, result), "restore changed unrelated share fields")

	previous, written, err = versioned.UpdateShareWithPrevious(ctx, owner, ref, access, expiration)
	require.NoError(t, err)
	// A second update deliberately writes the same access methods and expiry.
	concurrent, err := other.UpdateShare(ctx, owner, ref, access, expiration)
	require.NoError(t, err)
	isLater(concurrent.GetMtime(), written.GetMtime())
	restored, err = versioned.RestoreShareIfUnchanged(ctx, owner, ref, written, previous)
	require.NoError(t, err)
	require.False(t, restored)
	require.True(t, proto.Equal(concurrent, read()))

	require.NoError(t, other.DeleteShare(ctx, owner, ref))
	restored, err = versioned.RestoreShareIfUnchanged(ctx, owner, ref, concurrent, previous)
	require.ErrorIs(t, err, share.ErrShareNotFound)
	require.False(t, restored)
	_, err = repo.GetShare(ctx, owner, ref)
	require.Error(t, err)
}

func TestOutgoingShareValidationRefusesBeforeWriting(t *testing.T) {
	file := filepath.Join(t.TempDir(), "shares.json")
	repo, err := New(map[string]any{"file": file})
	require.NoError(t, err)
	owner := &user.User{Id: &user.UserId{Idp: "local.example", OpaqueId: "owner"}}
	original, err := repo.StoreShare(t.Context(), &ocm.Share{
		Owner: owner.GetId(), Creator: owner.GetId(),
		ResourceId: &provider.ResourceId{StorageId: "local", OpaqueId: "resource"},
		Mtime:      utils.TSNow(), AccessMethods: []*ocm.AccessMethod{rollbackAccess(false).GetAccessMethods()},
	})
	require.NoError(t, err)
	before, err := os.ReadFile(file)
	require.NoError(t, err)

	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: original.GetId()}}
	rejected := errors.New("unrepresentable permissions")
	versioned := repo.(share.ValidatingVersionedRepository)
	previous, written, err := versioned.UpdateShareWithValidation(t.Context(), owner, ref, func(previous, candidate *ocm.Share) error {
		require.True(t, proto.Equal(original, previous))
		require.True(t, candidate.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
		require.True(t, proto.Equal(previous.GetMtime(), candidate.GetMtime()))
		return rejected
	}, rollbackAccess(true))
	require.ErrorIs(t, err, rejected)
	require.Nil(t, previous)
	require.Nil(t, written)
	after, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func rollbackAccess(write bool) *ocm.UpdateOCMShareRequest_UpdateField {
	access := &ocm.AccessMethod{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{
		Permissions: &provider.ResourcePermissions{InitiateFileDownload: true, InitiateFileUpload: write},
	}}}
	return &ocm.UpdateOCMShareRequest_UpdateField{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: access},
	}
}
