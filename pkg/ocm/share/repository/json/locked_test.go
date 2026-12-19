// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package json

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	appprovider "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/protobuf/field_mask"
	"google.golang.org/protobuf/proto"
)

var lockedOwner = &user.User{Id: &user.UserId{Idp: "local.example", OpaqueId: "owner"}}

type lockedFixture struct {
	file string
	repo share.LockingRepository
	full share.Repository
	sh   *ocm.Share
	ref  *ocm.ShareReference
}

func openLocked(t *testing.T, file string) (share.Repository, share.LockingRepository) {
	t.Helper()
	repo, err := New(map[string]any{"file": file})
	require.NoError(t, err)
	return repo, repo.(share.LockingRepository)
}

func storeLocked(t *testing.T, repo share.Repository, resource string) *ocm.Share {
	t.Helper()
	sh, err := repo.StoreShare(t.Context(), &ocm.Share{
		Owner: lockedOwner.GetId(), Creator: lockedOwner.GetId(), Token: "token-" + resource, Mtime: utils.TSNow(),
		ResourceId:    &provider.ResourceId{StorageId: "local", OpaqueId: resource},
		Expiration:    &types.Timestamp{Seconds: 100},
		AccessMethods: []*ocm.AccessMethod{rollbackAccess(false).GetAccessMethods()},
	})
	require.NoError(t, err)
	return sh
}

func newLockedFixture(t *testing.T) *lockedFixture {
	t.Helper()
	f := &lockedFixture{file: filepath.Join(t.TempDir(), "shares.json")}
	f.full, f.repo = openLocked(t, f.file)
	f.sh = storeLocked(t, f.full, "resource")
	f.ref = &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: f.sh.GetId()}}
	return f
}

func (f *lockedFixture) stage(t *testing.T) (share.LockedShare, *ocm.Share) {
	t.Helper()
	locked, err := f.repo.LockShare(t.Context(), lockedOwner, f.ref)
	require.NoError(t, err)
	candidate, err := locked.Candidate(rollbackAccess(true))
	require.NoError(t, err)
	require.NoError(t, locked.Stage(t.Context(), candidate))
	return locked, candidate
}

// interrupt leaves a staged update unresolved, like a writer that panics.
func (f *lockedFixture) interrupt(t *testing.T) {
	t.Helper()
	locked, _ := f.stage(t)
	locked.Unlock()
}

func (f *lockedFixture) byToken(repo share.Repository) (*ocm.Share, error) {
	return repo.GetShare(context.Background(), nil, &ocm.ShareReference{Spec: &ocm.ShareReference_Token{Token: f.sh.GetToken()}})
}

// requireStored reads through a new handle.
func (f *lockedFixture) requireStored(t *testing.T, want *ocm.Share, blocked bool) {
	t.Helper()
	repo, _ := openLocked(t, f.file)
	got, err := repo.GetShare(t.Context(), lockedOwner, f.ref)
	require.NoError(t, err)
	require.True(t, proto.Equal(want, got))
	got, err = f.byToken(repo)
	if blocked {
		require.Nil(t, got)
		interrupted := &share.InterruptedUpdateError{}
		require.ErrorAs(t, err, &interrupted)
		require.Equal(t, f.sh.GetId().GetOpaqueId(), interrupted.ShareID)
		require.NotContains(t, err.Error(), f.sh.GetToken())
		_, notFound := err.(errtypes.IsNotFound)
		require.False(t, notFound, "a blocked share must not look withdrawn")
		return
	}
	require.NoError(t, err)
	require.True(t, proto.Equal(want, got))
}

func (f *lockedFixture) edit(t *testing.T, change func(model map[string]map[string]json.RawMessage)) {
	t.Helper()
	data, err := os.ReadFile(f.file)
	require.NoError(t, err)
	model := map[string]map[string]json.RawMessage{}
	require.NoError(t, json.Unmarshal(data, &model))
	change(model)
	data, err = json.Marshal(model)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(f.file, data, 0600))
}

func (f *lockedFixture) entry(t *testing.T) string {
	t.Helper()
	var entry string
	f.edit(t, func(model map[string]map[string]json.RawMessage) {
		entry = string(model["pending"][f.sh.GetId().GetOpaqueId()])
	})
	return entry
}

func lockFiles(t *testing.T, file string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(filepath.Dir(file), "*.lock"))
	require.NoError(t, err)
	var grants []string
	for _, name := range found {
		if name != file+".lock" {
			grants = append(grants, name)
		}
	}
	return grants
}

func TestLockedShareStagedUpdateIsInvisible(t *testing.T) {
	f := newLockedFixture(t)
	before, err := os.ReadFile(f.file)
	require.NoError(t, err)
	locked, candidate := f.stage(t)
	require.True(t, candidate.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
	f.requireStored(t, f.sh, false)
	require.NoError(t, locked.Discard(t.Context()))
	locked.Unlock()
	locked.Unlock()
	after, err := os.ReadFile(f.file)
	require.NoError(t, err)
	require.JSONEq(t, string(before), string(after), "a discarded update leaves nothing behind")
	require.Empty(t, lockFiles(t, f.file))

	locked, candidate = f.stage(t)
	require.NoError(t, locked.Commit(t.Context()))
	locked.Unlock()
	f.requireStored(t, candidate, false)
	require.Empty(t, lockFiles(t, f.file))
}

func TestLockedShareKeepsInterruptedUpdateBlocked(t *testing.T) {
	f := newLockedFixture(t)
	f.interrupt(t)
	f.requireStored(t, f.sh, true)

	// A live repair must not make the old entry look live, nor resolve it
	// unless the peer may have the repair.
	locked, candidate := f.stage(t)
	require.True(t, locked.Interrupted())
	f.requireStored(t, f.sh, true)
	require.NoError(t, locked.Discard(t.Context()))
	locked.Unlock()
	f.requireStored(t, f.sh, true)

	locked, err := f.repo.LockShare(t.Context(), lockedOwner, f.ref)
	require.NoError(t, err)
	local, err := locked.Candidate(&ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{
		Expiration: &types.Timestamp{Seconds: 200},
	}})
	require.NoError(t, err)
	require.True(t, proto.Equal(f.sh.GetAccessMethods()[0], local.GetAccessMethods()[0]), "the unsent rights leaked into a new candidate")
	require.NoError(t, locked.Save(t.Context(), local))
	locked.Unlock()
	f.requireStored(t, local, true)

	locked, candidate = f.stage(t)
	require.EqualValues(t, 200, candidate.GetExpiration().GetSeconds())
	require.NoError(t, locked.Commit(t.Context()))
	require.False(t, locked.Interrupted())
	locked.Unlock()
	f.requireStored(t, candidate, false)

	f.interrupt(t)
	require.NoError(t, f.full.DeleteShare(t.Context(), lockedOwner, f.ref))
	require.Empty(t, f.entry(t))
	_, err = f.full.GetShare(t.Context(), lockedOwner, f.ref)
	require.Error(t, err)
}

func TestLockedShareKeepsIntermediateVersion(t *testing.T) {
	for _, tc := range []struct {
		name             string
		commit, deleted  bool
		blocked, earlier bool
	}{
		{name: "sent over a later version", commit: true, blocked: true},
		{name: "not sent over a later version"},
		{name: "not sent over a later version after an interruption", earlier: true, blocked: true},
		{name: "sent after deletion", commit: true, deleted: true},
		{name: "not sent after deletion", deleted: true, earlier: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLockedFixture(t)
			if tc.earlier {
				f.interrupt(t)
			}
			locked, _ := f.stage(t)
			later := proto.CloneOf(f.sh)
			later.Expiration = &types.Timestamp{Seconds: 300}
			later.Mtime = utils.TimeToTS(time.Now().Add(time.Hour))
			id := f.sh.GetId().GetOpaqueId()
			f.edit(t, func(model map[string]map[string]json.RawMessage) {
				if tc.deleted {
					delete(model["shares"], id)
					return
				}
				var err error
				model["shares"][id], err = utils.MarshalProtoV1ToJSON(later)
				require.NoError(t, err)
			})
			resolve, want := locked.Discard, share.ErrShareChanged
			if tc.commit {
				resolve = locked.Commit
			}
			err := resolve(t.Context())
			locked.Unlock()
			if tc.deleted {
				require.ErrorIs(t, err, share.ErrShareNotFound)
				require.Empty(t, f.entry(t))
				shares, err := f.full.ListShares(t.Context(), lockedOwner, nil)
				require.NoError(t, err)
				require.Empty(t, shares)
				return
			}
			require.ErrorIs(t, err, want)
			f.requireStored(t, later, tc.blocked)
		})
	}
}

func TestLockedShareFailedSaveStaysInterrupted(t *testing.T) {
	for _, commit := range []bool{true, false} {
		f := newLockedFixture(t)
		locked, _ := f.stage(t)
		dir := filepath.Dir(f.file)
		t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
		require.NoError(t, os.Chmod(dir, 0500))
		if commit {
			require.Error(t, locked.Commit(t.Context()))
		} else {
			require.Error(t, locked.Discard(t.Context()))
		}
		locked.Unlock()
		require.NoError(t, os.Chmod(dir, 0700))
		f.requireStored(t, f.sh, true)
	}
}

func TestLockedShareOtherWritesKeepEntry(t *testing.T) {
	f := newLockedFixture(t)
	neighbour := storeLocked(t, f.full, "neighbour")
	f.interrupt(t)
	entry := f.entry(t)
	require.NotEmpty(t, entry)
	other, _ := openLocked(t, f.file)
	ctx := t.Context()
	neighbourRef := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: neighbour.GetId()}}
	recipient := &user.User{Id: &user.UserId{Idp: "local.example", OpaqueId: "recipient"}}
	receive := func(remote string) *ocm.ReceivedShare {
		received, err := other.StoreReceivedShare(ctx, &ocm.ReceivedShare{
			RemoteShareId: remote, Owner: &user.UserId{Idp: "peer.example", OpaqueId: "a"}, Creator: &user.UserId{Idp: "peer.example", OpaqueId: "a"},
			ResourceType: provider.ResourceType_RESOURCE_TYPE_FILE, ShareType: ocm.ShareType_SHARE_TYPE_USER,
			Grantee: &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: recipient.GetId()}},
		})
		require.NoError(t, err)
		return received
	}
	first := receive("remote-1")
	receive("remote-2")
	remote := share.RemoteShare{SenderDomain: "peer.example", ProviderID: "remote-2", ResourceType: provider.ResourceType_RESOURCE_TYPE_FILE}
	receivedRef := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: first.GetId()}}
	for name, write := range map[string]func() error{
		"update": func() error {
			_, err := other.UpdateShare(ctx, lockedOwner, neighbourRef, rollbackAccess(true))
			return err
		},
		"store": func() error { storeLocked(t, other, "new"); return nil },
		"update received": func() error {
			first.State = ocm.ShareState_SHARE_STATE_ACCEPTED
			_, err := other.UpdateReceivedShare(ctx, recipient, first, &field_mask.FieldMask{Paths: []string{"state"}})
			return err
		},
		"update remote": func() error {
			return other.(share.RemoteRepository).UpdateReceivedShareByRemote(ctx, remote, func(*ocm.ReceivedShare) ([]*ocm.Protocol, error) { return []*ocm.Protocol{}, nil })
		},
	} {
		require.NoError(t, write(), name)
		require.Equal(t, entry, f.entry(t), name)
	}
	require.NoError(t, other.DeleteReceivedShare(ctx, recipient, receivedRef))
	_, err := other.(share.RemoteRepository).DeleteReceivedShareByRemote(ctx, remote)
	require.NoError(t, err)
	require.NoError(t, other.DeleteShare(ctx, lockedOwner, neighbourRef))
	require.Equal(t, entry, f.entry(t))
	f.requireStored(t, f.sh, true)
}

func TestLockedShareEntryFormats(t *testing.T) {
	f := newLockedFixture(t)
	for _, entry := range []string{`null`, `{}`, `7`, `"sending"`, `{"state":7}`, `{"state":"unknown"}`, `{"state":"interrupted"}`, `{"state":"sending"}`} {
		f.edit(t, func(model map[string]map[string]json.RawMessage) {
			model["pending"] = map[string]json.RawMessage{f.sh.GetId().GetOpaqueId(): json.RawMessage(entry), "missing share": json.RawMessage(entry)}
		})
		f.requireStored(t, f.sh, true)
		storeLocked(t, f.full, "after "+entry)
		require.Equal(t, entry, f.entry(t))
	}
	locked, _ := f.stage(t)
	require.True(t, locked.Interrupted())
	require.NoError(t, locked.Commit(t.Context()))
	locked.Unlock()
	_, err := f.byToken(f.full)
	require.NoError(t, err)

	data, err := os.ReadFile(f.file)
	require.NoError(t, err)
	for _, pending := range []string{`7`, `["share"]`, `"share"`} {
		file := filepath.Join(t.TempDir(), "shares.json")
		broken := strings.Replace(string(data), "{", `{"pending":`+pending+",", 1)
		broken = strings.Replace(broken, `"pending":{`, `"other":{`, 1)
		require.NoError(t, os.WriteFile(file, []byte(broken), 0600))
		_, err := New(map[string]any{"file": file})
		require.ErrorContains(t, err, "pending", "entries whose share is unknown must not be dropped")
	}
}

func TestLockedShareLockFileNames(t *testing.T) {
	f := newLockedFixture(t)
	m := f.full.(*mgr)
	seen := map[string]bool{}
	for _, id := range []string{"", "../../escape", "/etc/passwd", "a\x00b", "share", "SHARE", strings.Repeat("x", 5000)} {
		name := m.grantLockFile(id)
		require.Equal(t, filepath.Dir(f.file), filepath.Dir(name))
		require.Less(t, len(filepath.Base(name)), 255)
		require.False(t, seen[strings.ToLower(name)])
		seen[strings.ToLower(name)] = true
	}
}

func TestLockedShareUnusableLockFile(t *testing.T) {
	f := newLockedFixture(t)
	// A directory cannot be opened as a lock file.
	path := f.full.(*mgr).grantLockFile(f.sh.GetId().GetOpaqueId())
	require.NoError(t, os.Mkdir(path, 0000))
	before, err := os.ReadFile(f.file)
	require.NoError(t, err)
	if locked, err := f.repo.LockShare(t.Context(), lockedOwner, f.ref); err == nil {
		locked.Unlock()
		t.Fatal("locked a share without a lock file")
	}
	after, err := os.ReadFile(f.file)
	require.NoError(t, err)
	require.Equal(t, before, after)
	f.requireStored(t, f.sh, false)
	f.edit(t, func(model map[string]map[string]json.RawMessage) {
		model["pending"] = map[string]json.RawMessage{f.sh.GetId().GetOpaqueId(): pendingEntry(pendingSending)}
	})
	f.requireStored(t, f.sh, true)
}

// Waiters must never lock a file that another holder has already unlinked.
func TestLockedShareHasOneHolder(t *testing.T) {
	f := newLockedFixture(t)
	var holders, acquired atomic.Int32
	var writers sync.WaitGroup
	for range 4 {
		_, repo := openLocked(t, f.file)
		writers.Go(func() {
			for range 15 {
				locked, err := repo.LockShare(context.Background(), lockedOwner, f.ref)
				if err != nil {
					t.Error(err)
					return
				}
				if holders.Add(1) != 1 {
					t.Error("two writers hold one share")
				}
				acquired.Add(1)
				time.Sleep(time.Millisecond)
				holders.Add(-1)
				locked.Unlock()
			}
		})
	}
	writers.Wait()
	require.EqualValues(t, 60, acquired.Load())
	require.Empty(t, lockFiles(t, f.file))
}

func TestLockedShareWaitIsBounded(t *testing.T) {
	file := filepath.Join(t.TempDir(), "shares.json")
	synctest.Test(t, func(t *testing.T) {
		f := &lockedFixture{file: file}
		f.full, f.repo = openLocked(t, file)
		f.sh = storeLocked(t, f.full, "resource")
		f.ref = &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: f.sh.GetId()}}
		other, locking := openLocked(t, file)
		locked, _ := f.stage(t)
		defer locked.Unlock()
		before, err := os.ReadFile(file)
		require.NoError(t, err)
		for name, write := range map[string]func(context.Context) error{
			"lock": func(ctx context.Context) error { _, err := locking.LockShare(ctx, lockedOwner, f.ref); return err },
			"update": func(ctx context.Context) error {
				_, err := other.UpdateShare(ctx, lockedOwner, f.ref, rollbackAccess(true))
				return err
			},
			"delete": func(ctx context.Context) error { return other.DeleteShare(ctx, lockedOwner, f.ref) },
		} {
			for _, limit := range []time.Duration{time.Second, time.Hour} {
				ctx, cancel := context.WithTimeout(context.Background(), limit)
				began := time.Now()
				err := write(ctx)
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("%s returned %v", name, err)
				}
				require.InDelta(t, min(limit, grantWait).Seconds(), time.Since(began).Seconds(), 0.1, name)
			}
		}
		after, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, before, after)
	})
}

func davMethod(write bool) *ocm.AccessMethod {
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{
		Permissions: &provider.ResourcePermissions{InitiateFileDownload: true, InitiateFileUpload: write},
	}}}
}

func webappMethod(mode appprovider.ViewMode) *ocm.AccessMethod {
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebappOptions{WebappOptions: &ocm.WebappAccessMethod{ViewMode: mode}}}
}

func accessEdit(methods ...*ocm.AccessMethod) []*ocm.UpdateOCMShareRequest_UpdateField {
	var fields []*ocm.UpdateOCMShareRequest_UpdateField
	for _, m := range methods {
		fields = append(fields, &ocm.UpdateOCMShareRequest_UpdateField{
			Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: m},
		})
	}
	return fields
}

// requireAccess checks the methods by kind, as their order is not part of the share.
func requireAccess(t *testing.T, got *ocm.Share, dav, webapp *ocm.AccessMethod) {
	t.Helper()
	require.Len(t, got.GetAccessMethods(), 2)
	var gotDAV, gotWebapp *ocm.AccessMethod
	for _, m := range got.GetAccessMethods() {
		switch m.GetTerm().(type) {
		case *ocm.AccessMethod_WebdavOptions:
			gotDAV = m
		case *ocm.AccessMethod_WebappOptions:
			gotWebapp = m
		}
	}
	require.True(t, proto.Equal(dav, gotDAV), "WebDAV method: %v", gotDAV)
	require.True(t, proto.Equal(webapp, gotWebapp), "Webapp method: %v", gotWebapp)
}

func TestApplyShareFieldsKeepsUntouchedAccessMethod(t *testing.T) {
	oldDAV, newDAV := davMethod(false), davMethod(true)
	oldWebapp, newWebapp := webappMethod(appprovider.ViewMode_VIEW_MODE_READ_ONLY), webappMethod(appprovider.ViewMode_VIEW_MODE_READ_WRITE)
	for _, order := range []string{"WebDAV first", "Webapp first"} {
		for _, tc := range []struct {
			name        string
			edit        []*ocm.AccessMethod
			dav, webapp *ocm.AccessMethod
		}{
			{"edit WebDAV", []*ocm.AccessMethod{newDAV}, newDAV, oldWebapp},
			{"edit Webapp", []*ocm.AccessMethod{newWebapp}, oldDAV, newWebapp},
			{"edit both in one field", []*ocm.AccessMethod{newDAV, newWebapp}, newDAV, newWebapp},
		} {
			t.Run(order+"/"+tc.name, func(t *testing.T) {
				methods := []*ocm.AccessMethod{proto.CloneOf(oldDAV), proto.CloneOf(oldWebapp)}
				if order == "Webapp first" {
					methods[0], methods[1] = methods[1], methods[0]
				}
				s := &ocm.Share{AccessMethods: methods}
				applyShareFields(s, accessEdit(tc.edit...))
				requireAccess(t, s, tc.dav, tc.webapp)
			})
		}
	}
}

func TestUpdatedShareKeepsUntouchedAccessMethodAfterReopen(t *testing.T) {
	oldDAV, oldWebapp := davMethod(false), webappMethod(appprovider.ViewMode_VIEW_MODE_READ_ONLY)
	newDAV, newWebapp := davMethod(true), webappMethod(appprovider.ViewMode_VIEW_MODE_READ_WRITE)
	store := func(t *testing.T, file string, methods ...*ocm.AccessMethod) (share.Repository, *ocm.ShareReference) {
		t.Helper()
		repo, _ := openLocked(t, file)
		sh, err := repo.StoreShare(t.Context(), &ocm.Share{
			Owner: lockedOwner.GetId(), Creator: lockedOwner.GetId(), Token: "token-methods", Mtime: utils.TSNow(),
			ResourceId:    &provider.ResourceId{StorageId: "local", OpaqueId: "resource"},
			AccessMethods: methods,
		})
		require.NoError(t, err)
		return repo, &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: sh.GetId()}}
	}
	read := func(t *testing.T, file string, ref *ocm.ShareReference) *ocm.Share {
		t.Helper()
		repo, _ := openLocked(t, file)
		got, err := repo.GetShare(t.Context(), lockedOwner, ref)
		require.NoError(t, err)
		return got
	}

	for _, order := range []string{"WebDAV first", "Webapp first"} {
		methods := []*ocm.AccessMethod{proto.CloneOf(oldDAV), proto.CloneOf(oldWebapp)}
		if order == "Webapp first" {
			methods[0], methods[1] = methods[1], methods[0]
		}
		t.Run(order+"/update", func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "shares.json")
			repo, ref := store(t, file, methods...)
			_, err := repo.UpdateShare(t.Context(), lockedOwner, ref, accessEdit(newWebapp)...)
			require.NoError(t, err)
			requireAccess(t, read(t, file, ref), oldDAV, newWebapp)
			_, err = repo.UpdateShare(t.Context(), lockedOwner, ref, accessEdit(newDAV)...)
			require.NoError(t, err)
			requireAccess(t, read(t, file, ref), newDAV, newWebapp)
		})
		t.Run(order+"/stage and discard", func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "shares.json")
			repo, ref := store(t, file, methods...)
			locked, err := repo.(share.LockingRepository).LockShare(t.Context(), lockedOwner, ref)
			require.NoError(t, err)
			defer locked.Unlock()
			candidate, err := locked.Candidate(accessEdit(newWebapp)...)
			require.NoError(t, err)
			requireAccess(t, candidate, oldDAV, newWebapp)
			require.NoError(t, locked.Stage(t.Context(), candidate))
			require.NoError(t, locked.Discard(t.Context()))
			requireAccess(t, read(t, file, ref), oldDAV, oldWebapp)
		})
		t.Run(order+"/stage and commit", func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "shares.json")
			repo, ref := store(t, file, methods...)
			locked, err := repo.(share.LockingRepository).LockShare(t.Context(), lockedOwner, ref)
			require.NoError(t, err)
			defer locked.Unlock()
			candidate, err := locked.Candidate(accessEdit(newWebapp)...)
			require.NoError(t, err)
			require.NoError(t, locked.Stage(t.Context(), candidate))
			require.NoError(t, locked.Commit(t.Context()))
			requireAccess(t, read(t, file, ref), oldDAV, newWebapp)
			requireAccess(t, locked.Current(), oldDAV, newWebapp)
		})
	}
}
