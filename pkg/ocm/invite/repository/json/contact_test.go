// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package json

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	memoryrepo "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/memory"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestContactFileFailsClosed(t *testing.T) {
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory"}
	actor := &userpb.UserId{OpaqueId: "actor", Idp: "peer.example"}

	t.Run("symlink loop", func(t *testing.T) {
		dir := t.TempDir()
		a, b := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")
		require.NoError(t, os.Symlink(b, a))
		require.NoError(t, os.Symlink(a, b))
		_, err := New(map[string]interface{}{"file": a})
		require.Error(t, err)
	})

	t.Run("damaged after open", func(t *testing.T) {
		mgr := setupTestManager(t)
		require.NoError(t, os.WriteFile(mgr.file, []byte("{"), 0600))
		_, err := mgr.DeleteRemoteUserWithReceipt(t.Context(), owner, actor)
		require.Error(t, err)
		require.Error(t, mgr.AddRemoteUser(t.Context(), owner, &userpb.User{Id: actor}))
		data, err := os.ReadFile(mgr.file)
		require.NoError(t, err)
		require.Equal(t, "{", string(data))
	})

	t.Run("missing after open", func(t *testing.T) {
		mgr := setupTestManager(t)
		require.NoError(t, os.Remove(mgr.file))
		require.Error(t, mgr.AddRemoteUser(t.Context(), owner, &userpb.User{Id: actor}))
		_, err := os.Stat(mgr.file)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("stored file name", func(t *testing.T) {
		dir := t.TempDir()
		file, decoy := filepath.Join(dir, "contacts.json"), filepath.Join(dir, "decoy.json")
		require.NoError(t, os.WriteFile(decoy, []byte("decoy"), 0600))
		data, err := json.Marshal(inviteModel{File: decoy})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(file, data, 0600))
		repo, err := New(map[string]interface{}{"file": file})
		require.NoError(t, err)
		require.NoError(t, repo.AddRemoteUser(t.Context(), owner, &userpb.User{Id: actor}))
		kept, err := os.ReadFile(decoy)
		require.NoError(t, err)
		require.Equal(t, "decoy", string(kept))
		written, err := loadModel(file)
		require.NoError(t, err)
		require.Len(t, written.AcceptedUsers[owner.OpaqueId], 1)
	})
}

func TestUnqualifiedRemovalReturnsStoredProvider(t *testing.T) {
	file := filepath.Join(t.TempDir(), "contacts.json")
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory"}
	stored := &userpb.UserId{OpaqueId: "remote@directory", Idp: "https://PEER.example:8443/old/ocm"}
	other := &userpb.UserId{OpaqueId: "another-actor", Idp: "peer.example:8443"}
	data, err := json.Marshal(inviteModel{AcceptedUsers: map[string][]*userpb.User{owner.OpaqueId: {{Id: stored}, {Id: other}}}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, data, 0600))
	repo, err := New(map[string]interface{}{"file": file})
	require.NoError(t, err)
	remover := repo.(invite.ExactContactRepository)

	selector := &userpb.UserId{OpaqueId: stored.OpaqueId}
	receipt, err := remover.DeleteRemoteUserWithReceipt(t.Context(), owner, selector)
	require.NoError(t, err)
	require.True(t, receipt.Changed)
	require.True(t, proto.Equal(owner, receipt.Initiator))
	require.True(t, proto.Equal(stored, receipt.RemoteUser))
	repo, err = New(map[string]interface{}{"file": file})
	require.NoError(t, err)
	remover = repo.(invite.ExactContactRepository)
	receipt, err = remover.DeleteRemoteUserWithReceipt(t.Context(), owner, selector)
	require.NoError(t, err)
	require.False(t, receipt.Changed)
	_, err = repo.GetRemoteUser(t.Context(), owner, other)
	require.NoError(t, err)
}

func TestContactRemovedAgainAfterReturning(t *testing.T) {
	for name, open := range map[string]func(map[string]interface{}) (invite.Repository, error){
		"json": New, "memory": memoryrepo.New,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			conf := map[string]interface{}{"file": filepath.Join(t.TempDir(), "contacts.json")}
			repo, err := open(conf)
			require.NoError(t, err)
			owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory"}
			carol := &userpb.UserId{OpaqueId: "carol", Idp: "directory"}
			actor := &userpb.UserId{OpaqueId: "actor", Idp: "peer.example"}
			neighbor := &userpb.UserId{OpaqueId: "another-actor", Idp: "peer.example"}
			token := &invitepb.InviteToken{Token: "kept", UserId: owner}
			require.NoError(t, repo.AddToken(ctx, token))
			require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: neighbor, DisplayName: "neighbor"}))
			require.NoError(t, repo.AddRemoteUser(ctx, carol, &userpb.User{Id: actor}))

			for range 2 {
				require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: actor}))
				receipt, err := repo.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt(ctx, owner, actor)
				require.NoError(t, err)
				require.True(t, receipt.Changed)
				require.True(t, proto.Equal(owner, receipt.Initiator))
				require.True(t, proto.Equal(actor, receipt.RemoteUser))

				if name == "json" {
					repo, err = open(conf)
					require.NoError(t, err)
				}
				receipt, err = repo.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt(ctx, owner, actor)
				require.NoError(t, err)
				require.False(t, receipt.Changed)
			}

			_, err = repo.GetRemoteUser(ctx, owner, actor)
			require.ErrorIs(t, err, errtypes.NotFound(actor.OpaqueId))
			kept, err := repo.GetRemoteUser(ctx, owner, neighbor)
			require.NoError(t, err)
			require.Equal(t, "neighbor", kept.DisplayName)
			bound, err := repo.(invite.ContactIdentityRepository).GetContactIdentity(ctx, carol, actor)
			require.NoError(t, err)
			require.True(t, proto.Equal(carol, bound))
			got, err := repo.GetToken(ctx, token.Token)
			require.NoError(t, err)
			require.True(t, proto.Equal(token, got))
		})
	}
}

func TestFailedRemovalCanBeRetried(t *testing.T) {
	ctx := t.Context()
	mgr := setupTestManager(t)
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory"}
	actor := &userpb.UserId{OpaqueId: "actor", Idp: "peer.example"}
	neighbor := &userpb.UserId{OpaqueId: "another-actor", Idp: "peer.example"}
	token := &invitepb.InviteToken{Token: "kept", UserId: owner}
	require.NoError(t, mgr.AddToken(ctx, token))
	for _, id := range []*userpb.UserId{actor, neighbor} {
		require.NoError(t, mgr.AddRemoteUser(ctx, owner, &userpb.User{Id: id}))
	}
	before, err := os.ReadFile(mgr.file)
	require.NoError(t, err)

	model, unlock, err := mgr.loadLocked(ctx)
	require.NoError(t, err)
	model.File = t.TempDir() // a directory cannot be replaced by the data file
	receipt, err := model.deleteRemoteUser(owner, actor, invite.ContactRemovalOptions{})
	unlock()
	require.Error(t, err)
	require.Nil(t, receipt)
	after, err := os.ReadFile(mgr.file)
	require.NoError(t, err)
	require.Equal(t, before, after)

	for _, changed := range []bool{true, false} {
		receipt, err := mgr.DeleteRemoteUserWithReceipt(ctx, owner, actor)
		require.NoError(t, err)
		require.Equal(t, changed, receipt.Changed)
	}
	reopened, err := New(map[string]interface{}{"file": mgr.file})
	require.NoError(t, err)
	_, err = reopened.GetRemoteUser(ctx, owner, actor)
	require.ErrorIs(t, err, errtypes.NotFound(actor.OpaqueId))
	bound, err := reopened.(invite.ContactIdentityRepository).GetContactIdentity(ctx, owner, neighbor)
	require.NoError(t, err)
	require.True(t, proto.Equal(owner, bound))
	got, err := reopened.GetToken(ctx, token.Token)
	require.NoError(t, err)
	require.True(t, proto.Equal(token, got))
}

func TestContactFileBehindFolderLink(t *testing.T) {
	// hop points to sub/leaf, so hop/../contacts.json is sub/contacts.json.
	for name, configured := range map[string]string{
		"contact file link": "contacts-link.json", "configured path": "hop/../contacts.json",
	} {
		for _, otherFile := range []bool{false, true} {
			if otherFile {
				name += " with other file"
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				links := map[string]string{"hop": "sub/leaf", "contacts-link.json": "hop/../contacts.json"}
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "leaf"), 0700))
				for link, target := range links {
					require.NoError(t, os.Symlink(target, filepath.Join(dir, link)))
				}
				other := filepath.Join(dir, "contacts.json")
				if otherFile {
					require.NoError(t, os.WriteFile(other, []byte("{}"), 0600))
				}
				direct := map[string]interface{}{"file": filepath.Join(dir, "sub", "contacts.json")}
				linked := map[string]interface{}{"file": dir + "/" + configured}

				// Each side must read what the other one stored.
				owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory"}
				configs := []map[string]interface{}{direct, linked}
				for i, id := range []string{"first", "second"} {
					actor := &userpb.UserId{OpaqueId: id, Idp: "peer.example"}
					writer, err := New(configs[i])
					require.NoError(t, err)
					require.NoError(t, writer.AddRemoteUser(t.Context(), owner, &userpb.User{Id: actor}))
					reader, err := New(configs[1-i])
					require.NoError(t, err)
					_, err = reader.GetRemoteUser(t.Context(), owner, actor)
					require.NoError(t, err)
				}

				outer, err := filepath.Glob(filepath.Join(dir, "*.lock"))
				require.NoError(t, err)
				require.Empty(t, outer)
				require.FileExists(t, filepath.Join(dir, "sub", "contacts.json.lock"))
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

func TestContactFileFolderIsNotShortened(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "leaf"), 0700))
	require.NoError(t, os.Symlink("sub/leaf", filepath.Join(dir, "hop")))
	_, err := New(map[string]interface{}{"file": filepath.Join(dir, "sub", "book", "contacts.json")})
	require.NoError(t, err)
	_, err = New(map[string]interface{}{"file": dir + "/hop/../book/contacts.json"})
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(dir, "book"))
}
