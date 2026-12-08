// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package json

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	"github.com/stretchr/testify/require"
)

func TestRemoteMutationOwnsRepositoryTransaction(t *testing.T) {
	config := map[string]any{"file": filepath.Join(t.TempDir(), "shares.json")}
	repo, err := New(config)
	require.NoError(t, err)
	other, err := New(config)
	require.NoError(t, err)
	ctx := t.Context()
	ref := share.RemoteShare{SenderDomain: "peer.example", ProviderID: "remote-id", ResourceType: provider.ResourceType_RESOURCE_TYPE_FILE}
	_, err = repo.StoreReceivedShare(ctx, &ocm.ReceivedShare{
		RemoteShareId: ref.ProviderID,
		Creator:       &user.UserId{Idp: ref.SenderDomain},
		ResourceType:  ref.ResourceType,
	})
	require.NoError(t, err)

	entered := make(chan struct{})
	continueUpdate := make(chan struct{})
	updated := make(chan error, 1)
	go func() {
		updated <- repo.(share.RemoteRepository).UpdateReceivedShareByRemote(ctx, ref, func(*ocm.ReceivedShare) ([]*ocm.Protocol, error) {
			close(entered)
			<-continueUpdate
			return []*ocm.Protocol{share.NewWebDAVProtocol("https://peer.example/dav", "test-token", nil)}, nil
		})
	}()
	select {
	case <-entered:
	case err := <-updated:
		t.Fatalf("update did not enter the transaction: %v", err)
	}
	withdraw, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = other.(share.RemoteRepository).DeleteReceivedShareByRemote(withdraw, ref)
	close(continueUpdate)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, <-updated)
	deleted, err := other.(share.RemoteRepository).DeleteReceivedShareByRemote(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, "https://peer.example/dav", deleted.GetProtocols()[0].GetWebdavOptions().GetUri())
}

func TestDanglingShareFileSymlinkUsesTargetRepository(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shares.json")
	alias := filepath.Join(dir, "shares-link.json")
	require.NoError(t, os.Symlink(filepath.Base(path), alias))

	aliased, err := New(map[string]any{"file": alias})
	require.NoError(t, err)
	direct, err := New(map[string]any{"file": path})
	require.NoError(t, err)
	require.Equal(t, direct.(*mgr).c.File, aliased.(*mgr).c.File)
	_, err = os.Stat(alias + ".lock")
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(path + ".lock")
	require.NoError(t, err)

	ctx := t.Context()
	ref := share.RemoteShare{SenderDomain: "peer.example", ProviderID: "remote-id", ResourceType: provider.ResourceType_RESOURCE_TYPE_FILE}
	stored, err := aliased.StoreReceivedShare(ctx, &ocm.ReceivedShare{
		RemoteShareId: ref.ProviderID,
		Creator:       &user.UserId{Idp: ref.SenderDomain},
		ResourceType:  ref.ResourceType,
	})
	require.NoError(t, err)
	lookup := direct.(share.RemoteRepository)
	read, err := lookup.GetReceivedShareByRemote(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, stored.GetId().GetOpaqueId(), read.GetId().GetOpaqueId())
	require.NoError(t, lookup.UpdateReceivedShareByRemote(ctx, ref, func(*ocm.ReceivedShare) ([]*ocm.Protocol, error) {
		return []*ocm.Protocol{share.NewWebDAVProtocol("https://peer.example/dav", "test-token", nil)}, nil
	}))
	read, err = aliased.(share.RemoteRepository).GetReceivedShareByRemote(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, "https://peer.example/dav", read.GetProtocols()[0].GetWebdavOptions().GetUri())
	link, err := os.Readlink(alias)
	require.NoError(t, err)
	require.Equal(t, filepath.Base(path), link)
}
