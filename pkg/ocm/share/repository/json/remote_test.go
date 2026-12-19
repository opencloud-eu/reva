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

func TestShareFileBehindFolderLink(t *testing.T) {
	// hop points to sub/leaf, so hop/../shares.json is sub/shares.json.
	for name, configured := range map[string]string{
		"share file link": "shares-link.json", "configured path": "hop/../shares.json",
	} {
		for _, otherFile := range []bool{false, true} {
			if otherFile {
				name += " with other file"
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				links := map[string]string{"hop": "sub/leaf", "shares-link.json": "hop/../shares.json"}
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "leaf"), 0700))
				for link, target := range links {
					require.NoError(t, os.Symlink(target, filepath.Join(dir, link)))
				}
				other := filepath.Join(dir, "shares.json")
				if otherFile {
					require.NoError(t, os.WriteFile(other, []byte("{}"), 0600))
				}
				direct := map[string]any{"file": filepath.Join(dir, "sub", "shares.json")}
				linked := map[string]any{"file": dir + "/" + configured}

				// Each side must read what the other one stored.
				configs := []map[string]any{direct, linked}
				for i, id := range []string{"first", "second"} {
					ref := share.RemoteShare{SenderDomain: "peer.example", ProviderID: id, ResourceType: provider.ResourceType_RESOURCE_TYPE_FILE}
					writer, err := New(configs[i])
					require.NoError(t, err)
					_, err = writer.StoreReceivedShare(t.Context(), &ocm.ReceivedShare{
						RemoteShareId: id, Creator: &user.UserId{Idp: ref.SenderDomain}, ResourceType: ref.ResourceType,
					})
					require.NoError(t, err)
					reader, err := New(configs[1-i])
					require.NoError(t, err)
					_, err = reader.(share.RemoteRepository).GetReceivedShareByRemote(t.Context(), ref)
					require.NoError(t, err)
				}

				outer, err := filepath.Glob(filepath.Join(dir, "*.lock"))
				require.NoError(t, err)
				require.Empty(t, outer)
				require.FileExists(t, filepath.Join(dir, "sub", "shares.json.lock"))
				for link, target := range links {
					got, err := os.Readlink(filepath.Join(dir, link))
					require.NoError(t, err)
					require.Equal(t, target, got)
				}
				data, err := os.ReadFile(other)
				if otherFile {
					require.NoError(t, err)
					require.Equal(t, "{}", string(data))
				} else {
					require.ErrorIs(t, err, os.ErrNotExist)
				}
			})
		}
	}
}

func TestShareFileFolderIsNotShortened(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "leaf"), 0700))
	require.NoError(t, os.Symlink("sub/leaf", filepath.Join(dir, "hop")))
	_, err := New(map[string]any{"file": filepath.Join(dir, "sub", "book", "shares.json")})
	require.NoError(t, err)
	_, err = New(map[string]any{"file": dir + "/hop/../book/shares.json"})
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(dir, "book"))
}
