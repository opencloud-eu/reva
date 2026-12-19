// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package json

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/memory"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestLocalRemovalStoredIdentities(t *testing.T) {
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory", TenantId: "one", Type: userpb.UserType_USER_TYPE_PRIMARY}
	login := &userpb.UserId{OpaqueId: owner.OpaqueId, TenantId: owner.TenantId}
	const legacyURL = "https://PEER.example:8443/ocm"
	for driver, open := range map[string]func(map[string]any) (invite.Repository, error){
		"json": New, "memory": memory.New,
	} {
		for _, tc := range []struct {
			name, provider, selector string
			ambiguous                bool
		}{
			{name: "URL selected by authority", provider: legacyURL, selector: "peer.example:8443"},
			{name: "omitted sole URL", provider: legacyURL},
			{name: "omitted sole blank"},
			{name: "omitted blank and populated", provider: legacyURL, ambiguous: true},
		} {
			t.Run(driver+"/"+tc.name, func(t *testing.T) {
				ctx := t.Context()
				cfg := map[string]any{"file": filepath.Join(t.TempDir(), "contacts.json")}
				repo, err := open(cfg)
				require.NoError(t, err)
				actor := &userpb.UserId{OpaqueId: "actor", Idp: tc.provider, Type: userpb.UserType_USER_TYPE_FEDERATED}
				target := &userpb.UserId{OpaqueId: actor.OpaqueId, Idp: tc.selector, Type: actor.Type}
				require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: actor}))
				if tc.ambiguous {
					require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: target}))
				}
				remover := repo.(invite.VerifiedContactRepository)
				lookups := 0
				options := invite.ContactRemovalOptions{ResolveLocalOwner: func() (*userpb.UserId, error) {
					lookups++
					return proto.CloneOf(owner), nil
				}}
				signed := options
				signed.MatchActorAlias = true
				receipt, err := remover.DeleteVerifiedRemoteUser(ctx, login, target, signed)
				require.ErrorIs(t, err, invite.ErrContactIdentityConflict)
				require.Nil(t, receipt)
				require.Zero(t, lookups)

				receipt, err = remover.DeleteVerifiedRemoteUser(ctx, login, target, options)
				if tc.ambiguous {
					require.ErrorIs(t, err, invite.ErrContactIdentityConflict)
					require.Nil(t, receipt)
					require.Zero(t, lookups)
				} else {
					require.NoError(t, err)
					require.True(t, receipt.Changed)
					require.True(t, proto.Equal(owner, receipt.Initiator))
					require.True(t, proto.Equal(actor, receipt.RemoteUser))
					repeat, err := remover.DeleteVerifiedRemoteUser(ctx, login, target, options)
					require.NoError(t, err)
					require.False(t, repeat.Changed)
					require.Equal(t, 1, lookups)
				}
				if driver == "json" {
					repo, err = open(cfg)
					require.NoError(t, err)
				}
				rows, err := repo.FindRemoteUsers(ctx, owner, "")
				require.NoError(t, err)
				if tc.ambiguous {
					require.Len(t, rows, 2)
					require.True(t, proto.Equal(actor, rows[0].GetId()))
					require.True(t, proto.Equal(target, rows[1].GetId()))
				} else {
					require.Empty(t, rows)
				}
			})
		}
	}
}

func TestHistoricalURLAliasesCannotBeUnlinked(t *testing.T) {
	ctx := t.Context()
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "directory", Type: userpb.UserType_USER_TYPE_PRIMARY}
	bare := &userpb.User{Id: &userpb.UserId{OpaqueId: "actor", Idp: "peer.example:8443"}}
	legacy := &userpb.User{Id: &userpb.UserId{OpaqueId: "actor", Idp: "https://PEER.example:8443/ocm"}}
	for _, tc := range []struct {
		name string
		rows []*userpb.User
	}{
		{name: "URL first", rows: []*userpb.User{legacy, bare}},
		{name: "authority first", rows: []*userpb.User{bare, legacy}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "contacts.json")
			model := inviteModel{
				AcceptedUsers: map[string][]*userpb.User{owner.OpaqueId: tc.rows},
				ContactOwners: invite.ContactOwners{
					invite.ContactOwnerKey(owner.OpaqueId, bare.Id):   owner,
					invite.ContactOwnerKey(owner.OpaqueId, legacy.Id): owner,
				},
			}
			before, err := json.Marshal(model)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(file, before, 0600))
			repo, err := New(map[string]any{"file": file})
			require.NoError(t, err)
			for _, row := range tc.rows {
				got, err := repo.GetRemoteUser(ctx, owner, row.Id)
				require.NoError(t, err)
				require.True(t, proto.Equal(row, got))
				require.ErrorIs(t, repo.DeleteRemoteUser(ctx, owner, row.Id), invite.ErrContactIdentityConflict)
			}
			bound, err := repo.(invite.ContactIdentityRepository).GetContactIdentity(ctx, owner, bare.Id)
			require.ErrorIs(t, err, invite.ErrContactIdentityConflict)
			require.Nil(t, bound)
			signed := invite.ContactRemovalOptions{MatchActorAlias: true}
			receipt, err := repo.(invite.VerifiedContactRepository).DeleteVerifiedRemoteUser(ctx, owner, bare.Id, signed)
			require.ErrorIs(t, err, invite.ErrContactIdentityConflict)
			require.Nil(t, receipt)
			after, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}
