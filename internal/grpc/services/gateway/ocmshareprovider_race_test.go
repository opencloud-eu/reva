// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// overtake runs change after writer A has checked the share and before its
// storage write, which is then the stale one.
func (f *ocmStorageFixture) overtake(change func()) {
	f.storage.before = func(update int, _ *provider.Grant) (*rpc.Status, error) {
		if update == 1 {
			change()
		}
		return nil, nil
	}
}

func (f *ocmStorageFixture) downgrade(t *testing.T, sh *ocm.Share, expiry int) func() {
	b, _ := f.gateway(t)
	return func() {
		res, err := b.UpdateOCMShare(f.ctx, ocmEdit(sh, false, expiry))
		requireOCMCode(t, rpc.Code_CODE_OK, res, err)
	}
}

func (f *ocmStorageFixture) logged() (context.Context, *bytes.Buffer) {
	logs := &bytes.Buffer{}
	log := zerolog.New(logs)
	return appctx.WithLogger(f.ctx, &log), logs
}

func requireOCMFailure(t *testing.T, res *ocm.UpdateOCMShareResponse, err error) {
	t.Helper()
	require.False(t, err == nil && res.GetStatus().GetCode() == rpc.Code_CODE_OK, "the failure was hidden")
}

func TestOCMUpdateRepairsOvertakenGrant(t *testing.T) {
	f := newOCMStorageFixture(t)
	sh := f.share(t, false)
	a, _ := f.gateway(t)
	f.overtake(f.downgrade(t, sh, 3))
	res, err := a.UpdateOCMShare(f.ctx, ocmEdit(sh, true, 2))
	requireOCMCode(t, rpc.Code_CODE_OK, res, err)
	f.requireRecord(t, sh, false, 3)
	f.requireGrant(t, false, 3)
}

func TestOCMUpdateRepairsOvertakenGrantWithoutCaller(t *testing.T) {
	f := newOCMStorageFixture(t)
	sh := f.share(t, false)
	a, _ := f.gateway(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	downgrade := f.downgrade(t, sh, 3)
	f.overtake(func() {
		downgrade()
		f.storage.after = func(int) { cancel() }
	})
	_, _ = a.UpdateOCMShare(ctx, ocmEdit(sh, true, 2))
	f.requireGrant(t, false, 3)
}

func TestOCMUpdateReportsUnsettledGrant(t *testing.T) {
	t.Run("change on every attempt", func(t *testing.T) {
		f := newOCMStorageFixture(t)
		sh := f.share(t, false)
		a, _ := f.gateway(t)
		f.storage.after = func(update int) {
			_, err := f.repo.UpdateShare(f.ctx, f.env.Owner, ocmByID(sh), &ocm.UpdateOCMShareRequest_UpdateField{
				Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{Expiration: ocmExpiry(update + 3)},
			})
			require.NoError(t, err)
		}
		ctx, logs := f.logged()
		res, err := a.UpdateOCMShare(ctx, ocmEdit(sh, true, 2))
		requireOCMFailure(t, res, err)
		require.EqualValues(t, 5, f.storage.updates.Load())
		require.Contains(t, logs.String(), sh.GetId().GetOpaqueId())
	})
	t.Run("failed correction", func(t *testing.T) {
		f := newOCMStorageFixture(t)
		sh := f.share(t, false)
		a, _ := f.gateway(t)
		downgrade := f.downgrade(t, sh, 3)
		f.storage.before = func(update int, _ *provider.Grant) (*rpc.Status, error) {
			switch update {
			case 1:
				downgrade()
			case 3:
				return &rpc.Status{Code: rpc.Code_CODE_INTERNAL}, nil
			}
			return nil, nil
		}
		res, err := a.UpdateOCMShare(f.ctx, ocmEdit(sh, true, 2))
		requireOCMFailure(t, res, err)
		require.EqualValues(t, 3, f.storage.updates.Load())
	})
	for name, failed := range map[string]int{"failed read before the write": 1, "failed read after the write": 2} {
		t.Run(name, func(t *testing.T) {
			f := newOCMStorageFixture(t)
			sh := f.share(t, false)
			a, shares := f.gateway(t)
			shares.read = func(read int) error {
				if read == failed {
					return errors.New("share provider unavailable")
				}
				return nil
			}
			res, err := a.UpdateOCMShare(f.ctx, ocmEdit(sh, true, 2))
			requireOCMFailure(t, res, err)
			require.EqualValues(t, failed-1, f.storage.updates.Load())
		})
	}
}

func TestOCMUpdateLeavesLaterVersionToItsWriter(t *testing.T) {
	f := newOCMStorageFixture(t)
	sh := f.share(t, true)
	a, shares := f.gateway(t)
	b, _ := f.gateway(t)
	f.storage.before = func(int, *provider.Grant) (*rpc.Status, error) { return nil, errors.New("storage unavailable") }
	shares.updated = func(*ocm.UpdateOCMShareResponse) {
		res, err := b.UpdateOCMShare(f.ctx, ocmEdit(sh, false, 3))
		requireOCMFailure(t, res, err)
		f.storage.before = nil
	}
	res, err := a.UpdateOCMShare(f.ctx, ocmEdit(sh, true, 2))
	requireOCMCode(t, rpc.Code_CODE_OK, res, err)
	require.EqualValues(t, 1, f.storage.updates.Load())
	f.requireRecord(t, sh, false, 3)
	f.requireGrant(t, true, 1)
}

func TestOCMUpdateOfDeletedShare(t *testing.T) {
	for _, when := range []string{"before the check", "before the write", "after the write"} {
		t.Run(when, func(t *testing.T) {
			f := newOCMStorageFixture(t)
			sh := f.share(t, false)
			a, shares := f.gateway(t)
			b, _ := f.gateway(t)
			remove := func() {
				res, err := b.RemoveOCMShare(f.ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
				requireOCMCode(t, rpc.Code_CODE_OK, res, err)
			}
			switch when {
			case "before the check":
				shares.updated = func(*ocm.UpdateOCMShareResponse) { remove() }
			case "before the write":
				f.overtake(remove)
			case "after the write":
				f.storage.after = func(int) { remove() }
			}
			ctx, logs := f.logged()
			res, err := a.UpdateOCMShare(ctx, ocmEdit(sh, true, 2))
			requireOCMCode(t, rpc.Code_CODE_NOT_FOUND, res, err)
			require.Contains(t, logs.String(), sh.GetId().GetOpaqueId())
			require.EqualValues(t, 1, f.storage.removes.Load(), "the update removed a grant")
			require.Nil(t, f.grant(t))
		})
	}
}

func TestOCMUpdateKeepsNewerShareOfSameRecipient(t *testing.T) {
	for _, visible := range []bool{true, false} {
		name := "visible"
		if !visible {
			name = "not visible"
		}
		t.Run(name, func(t *testing.T) {
			f := newOCMStorageFixture(t)
			sh := f.share(t, false)
			a, _ := f.gateway(t)
			b, _ := f.gateway(t)
			other := f.env.SpaceManager.GetId()
			f.overtake(func() {
				res, err := b.RemoveOCMShare(f.ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
				requireOCMCode(t, rpc.Code_CODE_OK, res, err)
				owner := other
				if visible {
					owner = f.env.Owner.GetId()
				}
				newer := &ocm.Share{
					Owner: owner, Creator: other, Token: "newer", Mtime: utils.TSNow(), ResourceId: f.resource,
					Grantee: sh.GetGrantee(), Expiration: ocmExpiry(7), AccessMethods: sh.GetAccessMethods(),
				}
				_, err = f.repo.StoreShare(f.ctx, newer)
				require.NoError(t, err)
				require.NoError(t, f.env.Fs.AddGrant(f.ctx, &provider.Reference{ResourceId: f.resource}, &provider.Grant{
					Grantee: sh.GetGrantee(), Permissions: ocmRights(false), Expiration: ocmExpiry(7), Creator: other,
				}))
			})
			ctx, logs := f.logged()
			res, err := a.UpdateOCMShare(ctx, ocmEdit(sh, true, 2))
			requireOCMFailure(t, res, err)
			require.Contains(t, logs.String(), sh.GetId().GetOpaqueId())
			require.NotNil(t, f.grant(t), "the newer share lost its grant")
			if visible {
				f.requireGrant(t, false, 7)
				require.Equal(t, other.GetOpaqueId(), f.grant(t).GetCreator().GetOpaqueId())
			}
		})
	}
}

func TestOCMUpdateHidesFinalizedVersion(t *testing.T) {
	const entry = "ocm-finalized-version"
	for _, tc := range []struct {
		name          string
		warn, without bool
		fail          bool
	}{{name: "success"}, {name: "warning", warn: true}, {name: "failed grant", warn: true, fail: true}, {name: "older provider", warn: true, without: true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOCMStorageFixture(t)
			sh := f.share(t, true)
			s, shares := f.gateway(t)
			var provided *ocm.UpdateOCMShareResponse
			shares.updated = func(res *ocm.UpdateOCMShareResponse) {
				require.Contains(t, res.GetOpaque().GetMap(), entry)
				require.NotContains(t, string(res.GetOpaque().GetMap()[entry].GetValue()), sh.GetToken())
				if tc.without {
					delete(res.Opaque.Map, entry)
				}
				if tc.warn {
					res.Opaque = utils.AppendPlainToOpaque(res.Opaque, client.NotificationWarningKey, "unconfirmed")
				}
				provided = res
			}
			if tc.fail {
				f.storage.before = func(int, *provider.Grant) (*rpc.Status, error) { return nil, errors.New("storage unavailable") }
			}
			ctx, logs := f.logged()
			res, err := s.UpdateOCMShare(ctx, ocmEdit(sh, false, 2))
			require.NotContains(t, provided.GetOpaque().GetMap(), entry)
			require.NotContains(t, logs.String(), entry)
			if tc.fail {
				requireOCMFailure(t, res, err)
				require.NotContains(t, res.GetOpaque().GetMap(), entry)
				return
			}
			requireOCMCode(t, rpc.Code_CODE_OK, res, err)
			if tc.warn {
				require.Equal(t, "unconfirmed", utils.ReadPlainFromOpaque(res.GetOpaque(), client.NotificationWarningKey))
			} else {
				require.Nil(t, res.GetOpaque())
			}
			f.requireGrant(t, false, 2)
		})
	}
}

func TestOCMRemoveTimesOutBehindUpdate(t *testing.T) {
	f := newOCMStorageFixture(t)
	sh := f.share(t, true)
	a, _ := f.gateway(t)
	b, _ := f.gateway(t)
	reached, release := make(chan struct{}), make(chan struct{})
	hold := func() error {
		close(reached)
		<-release
		return errors.New("directory unavailable")
	}
	f.resolve.Store(&hold)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.UpdateOCMShare(f.ctx, ocmEdit(sh, false, 2))
	}()
	<-reached
	// Only the provider's own wait for the share ends this delete.
	began := time.Now()
	res, err := b.RemoveOCMShare(f.ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
	requireOCMCode(t, rpc.Code_CODE_INTERNAL, res, err)
	require.InDelta(t, 15, time.Since(began).Seconds(), 2)
	require.Zero(t, f.storage.removes.Load())
	f.requireGrant(t, true, 1)
	close(release)
	<-done
	f.resolve.Store(nil)
	f.requireRecord(t, sh, true, 1)
	f.requireGrant(t, true, 1)
	res, err = b.RemoveOCMShare(f.ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
	requireOCMCode(t, rpc.Code_CODE_OK, res, err)
	require.Nil(t, f.grant(t))
}

// stop ends a call where the process would have crashed.
func stop(call func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		call()
	}()
	<-done
}

// These are known limits: a crash leaves storage behind the record until someone
// acts. The tests record what is left and what repairs it.
func TestOCMStorageGrantAfterCrash(t *testing.T) {
	t.Run("live share", func(t *testing.T) {
		f := newOCMStorageFixture(t)
		sh := f.share(t, false)
		a, _ := f.gateway(t)
		downgrade := f.downgrade(t, sh, 3)
		f.overtake(func() {
			downgrade()
			f.storage.after = func(int) { runtime.Goexit() }
		})
		stop(func() { _, _ = a.UpdateOCMShare(f.ctx, ocmEdit(sh, true, 2)) })
		f.requireRecord(t, sh, false, 3)
		f.requireGrant(t, true, 2)

		f.storage.before, f.storage.after = nil, nil
		restarted, _ := f.gateway(t)
		res, err := restarted.UpdateOCMShare(f.ctx, ocmEdit(sh, false, 3))
		requireOCMCode(t, rpc.Code_CODE_OK, res, err)
		f.requireGrant(t, false, 3)
	})
	t.Run("deleted share", func(t *testing.T) {
		f := newOCMStorageFixture(t)
		sh := f.share(t, true)
		a, shares := f.gateway(t)
		shares.removed = func(*ocm.RemoveOCMShareResponse) *ocm.RemoveOCMShareResponse {
			runtime.Goexit()
			return nil
		}
		stop(func() { _, _ = a.RemoveOCMShare(f.ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)}) })
		f.requireGrant(t, true, 1)
		restarted, _ := f.gateway(t)
		res, err := restarted.UpdateOCMShare(f.ctx, ocmEdit(sh, false, 2))
		require.NoError(t, err)
		require.Equal(t, rpc.Code_CODE_NOT_FOUND, res.GetStatus().GetCode())
		removed, err := restarted.RemoveOCMShare(f.ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
		require.NoError(t, err)
		require.NotEqual(t, rpc.Code_CODE_OK, removed.GetStatus().GetCode())
		f.requireGrant(t, true, 1)

		// A new Viewer share reaches the peer, but storage keeps the old rights.
		posts := f.posts.Load()
		created, err := restarted.CreateOCMShare(f.ctx, &ocm.CreateOCMShareRequest{
			ResourceId: f.resource, Grantee: sh.GetGrantee(), Expiration: ocmExpiry(5),
			AccessMethods:         []*ocm.AccessMethod{ocmEdit(sh, false, 5).GetField()[0].GetAccessMethods()},
			RecipientMeshProvider: f.peerInfo(),
		})
		require.NoError(t, err)
		require.Equal(t, rpc.Code_CODE_ALREADY_EXISTS, created.GetStatus().GetCode(), created.GetStatus().GetMessage())
		require.Greater(t, f.posts.Load(), posts, "the peer was told about the new share")
		list, err := f.repo.ListShares(f.ctx, f.env.Owner, nil)
		require.NoError(t, err)
		require.Len(t, list, 1)
		f.requireRecord(t, list[0], false, 5)
		f.requireGrant(t, true, 1)
	})
}
