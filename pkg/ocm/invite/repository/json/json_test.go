// Copyright 2018-2023 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization
// or submit itself to any jurisdiction.

package json

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	memoryrepo "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/memory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func setupTestManager(t *testing.T) *manager {
	// Create a temporary file for the test
	tmpDir, err := os.MkdirTemp("", "invite-manager-test")
	if err != nil {
		t.Fatalf("error creating temp file: %v", err)
	}

	// Initialize a new manager with the temp file
	config := map[string]interface{}{
		"file": filepath.Join(tmpDir, "ocm-invites.json"),
	}
	mgr, err := New(config)
	if err != nil {
		t.Fatalf("error initializing invite manager: %v", err)
	}

	return mgr.(*manager)
}

func TestAddToken(t *testing.T) {
	mgr := setupTestManager(t)
	ctx := context.Background()

	// Test data
	token := &invitepb.InviteToken{
		Token: "test-token",
		UserId: &userpb.UserId{
			OpaqueId: "user1",
		},
		Expiration: &typespb.Timestamp{
			Seconds: uint64(time.Now().Add(24 * time.Hour).Unix()),
		},
	}

	// Add token
	err := mgr.AddToken(ctx, token)
	assert.NoError(t, err)

	// Check if the token was added correctly
	storedToken, err := mgr.GetToken(ctx, token.Token)
	assert.NoError(t, err)
	assert.Equal(t, token, storedToken)
}

func TestGetToken_NotFound(t *testing.T) {
	mgr := setupTestManager(t)
	ctx := context.Background()

	// Try to get a non-existent token
	_, err := mgr.GetToken(ctx, "non-existent-token")
	assert.ErrorIs(t, err, invite.ErrTokenNotFound)
}

func TestListTokens(t *testing.T) {
	mgr := setupTestManager(t)
	ctx := context.Background()

	initiator := &userpb.UserId{
		OpaqueId: "user1",
	}

	// Add some tokens
	token1 := &invitepb.InviteToken{
		Token:  "token1",
		UserId: initiator,
	}
	token2 := &invitepb.InviteToken{
		Token:  "token2",
		UserId: initiator,
	}

	_ = mgr.AddToken(ctx, token1)
	_ = mgr.AddToken(ctx, token2)

	// List tokens
	tokens, err := mgr.ListTokens(ctx, initiator)
	assert.NoError(t, err)
	assert.Len(t, tokens, 2)
}

func TestAddRemoteUser(t *testing.T) {
	mgr := setupTestManager(t)
	ctx := context.Background()

	initiator := &userpb.UserId{
		OpaqueId: "user1",
	}

	remoteUser := &userpb.User{
		Id: &userpb.UserId{
			OpaqueId: "remoteUser1",
		},
	}

	// Add remote user
	err := mgr.AddRemoteUser(ctx, initiator, remoteUser)
	assert.NoError(t, err)

	// Retrieve remote user and verify
	storedUser, err := mgr.GetRemoteUser(ctx, initiator, remoteUser.Id)
	assert.NoError(t, err)
	assert.Equal(t, remoteUser, storedUser)
}

func TestIdentityProviderAuthorities(t *testing.T) {
	for _, tc := range []struct {
		name        string
		left, right string
		equal       bool
	}{
		{name: "IPv4 authority", left: "127.0.0.1:19000", right: "127.0.0.1:19000", equal: true},
		{name: "DNS names keep their ports", left: "peer.example:19000", right: "peer.example:19001"},
		{name: "URLs keep their ports", left: "https://peer.example:19000/ocm", right: "https://peer.example:19001/ocm"},
		{name: "URL and authority match", left: "https://PEER.example:19000/ocm", right: "peer.example:19000", equal: true},
		{name: "bare name and existing URL match", left: "peer.example", right: "https://PEER.example/ocm", equal: true},
		{name: "IPv6 authority", left: "[::1]:19000", right: "https://[::1]:19000/ocm", equal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.equal, idpsEqual(tc.left, tc.right))
		})
	}
}

func TestGetRemoteUserHistoricalAliases(t *testing.T) {
	owner := &userpb.UserId{OpaqueId: "owner"}
	const opaque = "Peer "
	const variant = "PEER.example:8443"
	row := func(id, provider, name string) *userpb.User {
		return &userpb.User{
			Id:          &userpb.UserId{OpaqueId: id, Idp: provider},
			DisplayName: name,
			Mail:        name + "@example.org",
		}
	}
	mixed := row(opaque, "Peer.example:8443", "mixed")
	lower := row(opaque, "peer.example:8443", "lower")
	legacy := row(opaque, "https://PEER.example:8443/ocm", "legacy")
	mixedFirst := []*userpb.User{mixed, lower}
	lowerFirst := []*userpb.User{lower, mixed}
	for _, tc := range []struct {
		name    string
		users   []*userpb.User
		idp     string
		want    *userpb.User
		wantErr error
	}{
		{name: "mixed first exact mixed", users: mixedFirst, idp: mixed.Id.Idp, want: mixed},
		{name: "mixed first exact lower", users: mixedFirst, idp: lower.Id.Idp, want: lower},
		{name: "lower first exact lower", users: lowerFirst, idp: lower.Id.Idp, want: lower},
		{name: "lower first exact mixed", users: lowerFirst, idp: mixed.Id.Idp, want: mixed},
		{name: "mixed first ambiguous", users: mixedFirst, idp: variant, wantErr: invite.ErrContactIdentityConflict},
		{name: "lower first ambiguous", users: lowerFirst, idp: variant, wantErr: invite.ErrContactIdentityConflict},
		{name: "mixed first unqualified", users: mixedFirst, want: mixed},
		{name: "lower first unqualified", users: lowerFirst, want: lower},
		{
			name:  "unique fallback requires byte exact opaque ID",
			users: []*userpb.User{row("peer ", variant, "different"), row("Peer", variant, "trimmed"), mixed},
			idp:   variant, want: mixed,
		},
		{name: "historical URL fallback", users: []*userpb.User{legacy}, idp: variant, want: legacy},
		{name: "exact URL after two aliases", users: []*userpb.User{mixed, lower, legacy}, idp: legacy.Id.Idp, want: legacy},
		{
			name: "duplicate exact", users: []*userpb.User{mixed, mixed}, idp: mixed.Id.Idp,
			wantErr: invite.ErrContactIdentityConflict,
		},
		{
			name: "different port", users: []*userpb.User{mixed, legacy}, idp: "peer.example:9443",
			wantErr: errtypes.NotFound(opaque),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Historical files can contain provider spellings that current admission treats as one pair.
			file := filepath.Join(t.TempDir(), "invites.json")
			data, err := json.Marshal(inviteModel{AcceptedUsers: map[string][]*userpb.User{owner.OpaqueId: tc.users}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(file, data, 0600))
			repo, err := New(map[string]interface{}{"file": file})
			require.NoError(t, err)

			got, err := repo.GetRemoteUser(t.Context(), owner, &userpb.UserId{OpaqueId: opaque, Idp: tc.idp})
			assert.ErrorIs(t, err, tc.wantErr)
			if !proto.Equal(got, tc.want) {
				t.Errorf("lookup for %q returned %v, want %v", tc.idp, got, tc.want)
			}
			after, err := os.ReadFile(file)
			require.NoError(t, err)
			assert.Equal(t, data, after)
		})
	}
}

func TestGetRemoteUser_NotFound(t *testing.T) {
	mgr := setupTestManager(t)
	ctx := context.Background()

	initiator := &userpb.UserId{
		OpaqueId: "user1",
	}

	// Try to get a non-existent remote user
	_, err := mgr.GetRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "non-existent"})
	assert.Error(t, err)
}

func TestDeleteRemoteUser(t *testing.T) {
	mgr := setupTestManager(t)
	ctx := context.Background()

	initiator := &userpb.UserId{
		OpaqueId: "user1",
	}

	remoteUser1 := &userpb.User{
		Id: &userpb.UserId{
			OpaqueId: "remoteUser1",
		},
	}
	remoteUser2 := &userpb.User{
		Id: &userpb.UserId{
			OpaqueId: "remoteUser2",
		},
	}
	remoteUser3 := &userpb.User{
		Id: &userpb.UserId{
			OpaqueId: "remoteUser3",
		},
	}

	// Add remote users
	err := mgr.AddRemoteUser(ctx, initiator, remoteUser1)
	assert.NoError(t, err)
	err = mgr.AddRemoteUser(ctx, initiator, remoteUser2)
	assert.NoError(t, err)
	err = mgr.AddRemoteUser(ctx, initiator, remoteUser3)
	assert.NoError(t, err)

	// Delete remote user
	err = mgr.DeleteRemoteUser(ctx, initiator, remoteUser2.Id)
	assert.NoError(t, err)

	// Try to get the deleted user
	_, err = mgr.GetRemoteUser(ctx, initiator, remoteUser1.Id)
	assert.NoError(t, err)
	_, err = mgr.GetRemoteUser(ctx, initiator, remoteUser2.Id)
	assert.Error(t, err)
	_, err = mgr.GetRemoteUser(ctx, initiator, remoteUser3.Id)
	assert.NoError(t, err)
}

func TestLocalUnlinkKeepsDifferentOwner(t *testing.T) {
	file := filepath.Join(t.TempDir(), "contacts.json")
	repo, err := New(map[string]interface{}{"file": file})
	require.NoError(t, err)
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory", TenantId: "one", Type: userpb.UserType_USER_TYPE_PRIMARY}
	other := &userpb.UserId{OpaqueId: "owner", Idp: "directory", TenantId: "two", Type: userpb.UserType_USER_TYPE_PRIMARY}
	actor := &userpb.UserId{OpaqueId: "actor@directory", Idp: "peer.example:8443", Type: userpb.UserType_USER_TYPE_FEDERATED}
	require.NoError(t, repo.AddRemoteUser(t.Context(), owner, &userpb.User{Id: actor}))

	err = repo.DeleteRemoteUser(t.Context(), other, actor)
	reopened, openErr := New(map[string]interface{}{"file": file})
	require.NoError(t, openErr)
	_, readErr := reopened.GetRemoteUser(t.Context(), owner, actor)
	require.NoError(t, readErr, "unlink from another tenant removed the persisted contact")
	require.Error(t, err)
}

func TestExactContactReceipt(t *testing.T) {
	for name, open := range map[string]func(map[string]interface{}) (invite.Repository, error){
		"json": New, "memory": memoryrepo.New,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			conf := map[string]interface{}{"file": filepath.Join(t.TempDir(), "contacts.json")}
			repo, err := open(conf)
			require.NoError(t, err)
			owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory", TenantId: "tenant", Type: userpb.UserType_USER_TYPE_PRIMARY}
			target := &userpb.UserId{OpaqueId: owner.OpaqueId, Idp: "local.example:8443"}
			otherOwner := proto.CloneOf(owner)
			otherOwner.OpaqueId = "other-owner"
			actor := &userpb.UserId{OpaqueId: "Actor@directory", Idp: "PEER.example:8443", TenantId: "remote-tenant", Type: userpb.UserType_USER_TYPE_FEDERATED}
			selector := &userpb.UserId{OpaqueId: actor.OpaqueId, Idp: "peer.example:8443", Type: actor.Type}
			otherPort := proto.CloneOf(actor)
			otherPort.Idp = "peer.example:8444"
			otherActor := proto.CloneOf(actor)
			otherActor.OpaqueId = "actor@directory"
			for _, id := range []*userpb.UserId{actor, otherPort, otherActor} {
				require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: id}))
			}
			require.NoError(t, repo.AddRemoteUser(ctx, otherOwner, &userpb.User{Id: actor}))

			if name == "json" {
				repo, err = open(conf)
				require.NoError(t, err)
			}
			pairs := repo.(invite.ContactIdentityRepository)
			remover := repo.(invite.ExactContactRepository)
			bound, err := pairs.GetContactIdentity(ctx, target, selector)
			require.NoError(t, err)
			require.True(t, proto.Equal(owner, bound))

			otherTenant := proto.CloneOf(owner)
			otherTenant.TenantId = "another-tenant"
			require.ErrorIs(t, repo.AddRemoteUser(ctx, otherTenant, &userpb.User{Id: actor}), invite.ErrContactIdentityConflict)
			receipt, err := remover.DeleteRemoteUserWithReceipt(ctx, otherTenant, selector)
			require.ErrorIs(t, err, invite.ErrContactIdentityConflict)
			require.Nil(t, receipt)

			wrongActorTenant := proto.CloneOf(selector)
			wrongActorTenant.TenantId = "another-tenant"
			receipt, err = remover.DeleteRemoteUserWithReceipt(ctx, owner, wrongActorTenant)
			require.ErrorIs(t, err, invite.ErrContactIdentityConflict)
			require.Nil(t, receipt)

			withoutProvider := &userpb.UserId{OpaqueId: actor.OpaqueId}
			receipt, err = remover.DeleteRemoteUserWithReceipt(ctx, owner, withoutProvider)
			require.ErrorIs(t, err, invite.ErrContactIdentityConflict)
			require.Nil(t, receipt)
			_, err = pairs.GetContactIdentity(ctx, target, withoutProvider)
			require.ErrorIs(t, err, invite.ErrIncompletePair)

			// Two concurrent deliveries can acknowledge only one removal.
			type result struct {
				receipt *invite.RemoteUserRemoval
				err     error
			}
			results := make(chan result, 2)
			for range 2 {
				go func() {
					receipt, err := remover.DeleteRemoteUserWithReceipt(ctx, owner, selector)
					results <- result{receipt, err}
				}()
			}
			changed := 0
			for range 2 {
				got := <-results
				require.NoError(t, got.err)
				require.NotNil(t, got.receipt)
				if got.receipt.Changed {
					changed++
					require.True(t, proto.Equal(owner, got.receipt.Initiator))
					require.True(t, proto.Equal(actor, got.receipt.RemoteUser))
				}
			}
			require.Equal(t, 1, changed)

			if name == "json" {
				repo, err = open(conf)
				require.NoError(t, err)
			}
			pairs = repo.(invite.ContactIdentityRepository)
			gone, err := pairs.GetContactIdentity(ctx, target, selector)
			require.NoError(t, err)
			require.Nil(t, gone)
			for _, id := range []*userpb.UserId{otherPort, otherActor} {
				kept, err := pairs.GetContactIdentity(ctx, target, id)
				require.NoError(t, err)
				require.True(t, proto.Equal(owner, kept))
			}
			kept, err := pairs.GetContactIdentity(ctx, otherOwner, selector)
			require.NoError(t, err)
			require.True(t, proto.Equal(otherOwner, kept))
		})
	}
}

func TestHistoricalContactReceipt(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		name := "unique"
		if ambiguous {
			name = "ambiguous"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			file := filepath.Join(t.TempDir(), "invites.json")
			owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory", Type: userpb.UserType_USER_TYPE_PRIMARY}
			selector := &userpb.UserId{OpaqueId: "actor@peer-directory", Idp: "peer.example:8443"}
			legacy := &userpb.User{Id: &userpb.UserId{OpaqueId: selector.OpaqueId, Idp: "https://PEER.example:8443/ocm"}}
			users := []*userpb.User{legacy}
			if ambiguous {
				users = append(users, &userpb.User{Id: selector})
			}
			data, err := json.Marshal(inviteModel{AcceptedUsers: map[string][]*userpb.User{owner.OpaqueId: users}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(file, data, 0600))
			repo, err := New(map[string]interface{}{"file": file})
			require.NoError(t, err)
			bound, err := repo.(invite.ContactIdentityRepository).GetContactIdentity(ctx, owner, selector)
			require.Nil(t, bound)
			remover := repo.(invite.ExactContactRepository)
			if ambiguous {
				require.ErrorIs(t, err, invite.ErrContactIdentityConflict)
				receipt, err := remover.DeleteRemoteUserWithReceipt(ctx, owner, selector)
				require.ErrorIs(t, err, invite.ErrContactIdentityConflict)
				require.Nil(t, receipt)
				after, err := os.ReadFile(file)
				require.NoError(t, err)
				require.Equal(t, data, after)
				return
			}

			require.ErrorIs(t, err, invite.ErrContactOwnerUnbound)
			receipt, err := remover.DeleteRemoteUserWithReceipt(ctx, owner, selector)
			require.NoError(t, err)
			require.True(t, receipt.Changed)
			require.True(t, proto.Equal(legacy.Id, receipt.RemoteUser))
			reopened, err := New(map[string]interface{}{"file": file})
			require.NoError(t, err)
			_, err = reopened.GetRemoteUser(ctx, owner, selector)
			require.Error(t, err)
		})
	}
}

func TestContactSaveFailureKeepsPair(t *testing.T) {
	ctx := t.Context()
	mgr := setupTestManager(t)
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory"}
	actor := &userpb.UserId{OpaqueId: "actor", Idp: "peer.example"}
	require.NoError(t, mgr.AddRemoteUser(ctx, owner, &userpb.User{Id: actor}))

	file := mgr.file
	before, err := os.ReadFile(file)
	require.NoError(t, err)
	receipt, err := func() (*invite.RemoteUserRemoval, error) {
		model, unlock, err := mgr.loadLocked(ctx)
		require.NoError(t, err)
		defer unlock()
		model.File = t.TempDir()
		return model.deleteRemoteUser(owner, actor, invite.ContactRemovalOptions{})
	}()
	require.Error(t, err)
	require.Nil(t, receipt)

	stored, err := mgr.GetContactIdentity(ctx, owner, actor)
	require.NoError(t, err)
	require.True(t, proto.Equal(owner, stored))
	after, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, before, after)

	receipt, err = mgr.DeleteRemoteUserWithReceipt(ctx, owner, actor)
	require.NoError(t, err)
	require.True(t, receipt.Changed)
}

func TestIndependentContactManagersShareWrites(t *testing.T) {
	file := filepath.Join(t.TempDir(), "contacts.json")
	conf := map[string]interface{}{"file": file}
	ctx := t.Context()
	first, err := New(conf)
	require.NoError(t, err)
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory"}
	actor := &userpb.UserId{OpaqueId: "actor", Idp: "peer.example"}
	remaining := &userpb.UserId{OpaqueId: "another-actor", Idp: "peer.example"}
	for _, id := range []*userpb.UserId{actor, remaining} {
		require.NoError(t, first.AddRemoteUser(ctx, owner, &userpb.User{Id: id}))
	}
	second, err := New(conf)
	require.NoError(t, err)

	type result struct {
		receipt *invite.RemoteUserRemoval
		err     error
	}
	results := make(chan result, 2)
	for _, repo := range []invite.Repository{first, second} {
		go func(repo invite.Repository) {
			receipt, err := repo.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt(ctx, owner, actor)
			results <- result{receipt, err}
		}(repo)
	}
	changed := 0
	for range 2 {
		res := <-results
		require.NoError(t, res.err)
		if res.receipt.Changed {
			changed++
		}
	}
	assert.Equal(t, 1, changed, "both managers acknowledged removal of the same pair")

	receipt, err := first.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt(ctx, owner, remaining)
	require.NoError(t, err)
	require.True(t, receipt.Changed)
	token := &invitepb.InviteToken{Token: "after-unlink", UserId: owner}
	require.NoError(t, second.AddToken(ctx, token))
	reopened, err := New(conf)
	require.NoError(t, err)
	_, err = reopened.GetRemoteUser(ctx, owner, remaining)
	assert.Error(t, err, "stale token save resurrected a removed contact")
	got, err := first.GetToken(ctx, token.Token)
	assert.NoError(t, err)
	assert.True(t, proto.Equal(token, got))
}

func TestContactFilePreservesDanglingAlias(t *testing.T) {
	dir := t.TempDir()
	target, alias := filepath.Join(dir, "contacts.json"), filepath.Join(dir, "contacts-link.json")
	require.NoError(t, os.Symlink(filepath.Base(target), alias))
	aliased, err := New(map[string]interface{}{"file": alias})
	require.NoError(t, err)
	direct, err := New(map[string]interface{}{"file": target})
	require.NoError(t, err)
	_, err = os.Stat(target + ".lock")
	require.NoError(t, err)
	_, err = os.Stat(alias + ".lock")
	require.ErrorIs(t, err, os.ErrNotExist)
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory"}
	actor := &userpb.UserId{OpaqueId: "actor", Idp: "peer.example"}
	require.NoError(t, aliased.AddRemoteUser(t.Context(), owner, &userpb.User{Id: actor}))

	link, err := os.Readlink(alias)
	assert.NoError(t, err)
	assert.Equal(t, filepath.Base(target), link)
	fromAlias, err := os.ReadFile(alias)
	require.NoError(t, err)
	fromTarget, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, fromAlias, fromTarget)
	got, err := direct.(invite.ContactIdentityRepository).GetContactIdentity(t.Context(), owner, actor)
	assert.NoError(t, err)
	assert.True(t, proto.Equal(owner, got))
}

func TestLocalUnlinkKeepsRawHistoricalProviderCompatibility(t *testing.T) {
	file := filepath.Join(t.TempDir(), "invites.json")
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory"}
	legacy := &userpb.UserId{OpaqueId: "actor", Idp: "peer.example/legacy"}
	data, err := json.Marshal(inviteModel{AcceptedUsers: map[string][]*userpb.User{owner.OpaqueId: {{Id: legacy}}}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, data, 0600))
	repo, err := New(map[string]interface{}{"file": file})
	require.NoError(t, err)
	remover := repo.(invite.ExactContactRepository)
	receipt, err := remover.DeleteRemoteUserWithReceipt(t.Context(), owner, &userpb.UserId{OpaqueId: legacy.OpaqueId, Idp: "peer.example"})
	require.NoError(t, err)
	require.False(t, receipt.Changed)
	_, err = repo.(invite.ContactIdentityRepository).GetContactIdentity(t.Context(), owner, legacy)
	require.ErrorIs(t, err, invite.ErrIncompletePair)
	receipt, err = remover.DeleteRemoteUserWithReceipt(t.Context(), owner, legacy)
	require.NoError(t, err)
	require.True(t, receipt.Changed)
}
