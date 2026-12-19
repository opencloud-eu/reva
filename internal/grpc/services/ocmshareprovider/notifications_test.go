// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type testNotificationDirectory struct {
	gateway.GatewayAPIClient
	resolve func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error)
}

func (d testNotificationDirectory) GetInfoByDomain(ctx context.Context, _ *ocmprovider.GetInfoByDomainRequest, _ ...grpc.CallOption) (*ocmprovider.GetInfoByDomainResponse, error) {
	return d.resolve(ctx)
}

func notificationPeer(endpoint string) *ocmprovider.GetInfoByDomainResponse {
	return &ocmprovider.GetInfoByDomainResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		ProviderInfo: &ocmprovider.ProviderInfo{Services: []*ocmprovider.Service{{
			Endpoint: &ocmprovider.ServiceEndpoint{Type: &ocmprovider.ServiceType{Name: "OCM"}, Path: endpoint},
		}}},
	}
}

func notificationService(t *testing.T, resolve func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error)) (*service, context.Context, *ocm.Share) {
	t.Helper()
	return notificationServiceAt(t, filepath.Join(t.TempDir(), "shares.json"), resolve)
}

func notificationServiceAt(t *testing.T, file string, resolve func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error)) (*service, context.Context, *ocm.Share) {
	t.Helper()
	repo, err := jsonrepo.New(map[string]any{"file": file})
	require.NoError(t, err)
	id := fmt.Sprintf("passthrough:///r3-directory-%p", t)
	selector := pool.GetSelector("GatewaySelector", id, func(grpc.ClientConnInterface) gateway.GatewayAPIClient {
		return testNotificationDirectory{resolve: resolve}
	})
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + id) })

	owner := &user.User{Id: &user.UserId{Idp: "local.example", OpaqueId: "owner"}}
	ctx := ctxpkg.ContextSetUser(t.Context(), owner)
	grantee := &user.UserId{Idp: "peer.example", OpaqueId: "recipient@peer.example"}
	created, err := repo.StoreShare(ctx, &ocm.Share{
		Owner: owner.GetId(), Creator: owner.GetId(), Token: "test-private-share-token",
		ResourceId: &provider.ResourceId{StorageId: "local", OpaqueId: "resource"},
		Grantee: &provider.Grantee{
			Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: grantee},
		},
		AccessMethods: []*ocm.AccessMethod{notificationAccess(false)},
	})
	require.NoError(t, err)
	return &service{
		conf: &config{WebDAVEndpoint: "https://local.example"}, repo: repo,
		client: client.New(&client.Config{Timeout: time.Second}), gatewaySelector: selector,
	}, ctx, created
}

func notificationAccess(write bool) *ocm.AccessMethod {
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{
		Permissions: &provider.ResourcePermissions{InitiateFileDownload: true, InitiateFileUpload: write},
	}}}
}

func notificationUpdate(ref *ocm.ShareReference, write bool) *ocm.UpdateOCMShareRequest {
	return &ocm.UpdateOCMShareRequest{Ref: ref, Field: []*ocm.UpdateOCMShareRequest_UpdateField{{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: notificationAccess(write)},
	}}}
}

// updateAndReadPermission requests upload permission with requestCtx and reads
// the share back with the owner's context. beforeRead runs between the two.
func updateAndReadPermission(t *testing.T, s *service, requestCtx, ownerCtx context.Context, ref *ocm.ShareReference, want rpc.Code, beforeRead func()) (*ocm.UpdateOCMShareResponse, *ocm.Share) {
	t.Helper()
	res, err := s.UpdateOCMShare(requestCtx, notificationUpdate(ref, true))
	require.NoError(t, err)
	if beforeRead != nil {
		beforeRead()
	}
	require.Equal(t, want, res.GetStatus().GetCode())
	got, err := s.repo.GetShare(ownerCtx, ctxpkg.ContextMustGetUser(ownerCtx), ref)
	require.NoError(t, err)
	return res, got
}

// injectStoredShare replaces one stored share, or removes it when change
// returns nil. It edits the file directly, without taking any repository lock,
// so it can stand in for a version that a guarded writer could not save here.
func injectStoredShare(t *testing.T, file string, id *ocm.ShareId, change func(*ocm.Share) *ocm.Share) {
	t.Helper()
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var stored, shares map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &stored))
	require.NoError(t, json.Unmarshal(stored["shares"], &shares))
	require.Contains(t, shares, id.GetOpaqueId())
	current := &ocm.Share{}
	require.NoError(t, utils.UnmarshalJSONToProtoV1(shares[id.GetOpaqueId()], current))
	if next := change(current); next == nil {
		delete(shares, id.GetOpaqueId())
	} else {
		shares[id.GetOpaqueId()], err = utils.MarshalProtoV1ToJSON(next)
		require.NoError(t, err)
	}
	stored["shares"], err = json.Marshal(shares)
	require.NoError(t, err)
	data, err = json.Marshal(stored)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, data, 0600))
}

func TestPermissionNotificationDefiniteFailureRestoresShare(t *testing.T) {
	s, ctx, before := notificationService(t, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		return nil, fmt.Errorf("directory diagnostic: test-directory-secret")
	})
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	res, got := updateAndReadPermission(t, s, ctx, ctx, ref, rpc.Code_CODE_INTERNAL, nil)
	require.False(t, got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
	require.Equal(t, before.GetToken(), got.GetToken())
	require.Equal(t, before.GetId(), got.GetId())
	require.NotContains(t, res.GetStatus().GetMessage(), "test-directory-secret")
}

func TestPermissionNotificationBareHTTPFailureKeepsShare(t *testing.T) {
	var applied atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err == nil {
			applied.Store(true)
		}
		http.Error(w, "test-remote-secret", http.StatusForbidden)
	}))
	defer server.Close()
	s, ctx, before := notificationService(t, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		return notificationPeer(server.URL), nil
	})
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	var logs bytes.Buffer
	log := zerolog.New(&logs)
	res, got := updateAndReadPermission(t, s, appctx.WithLogger(ctx, &log), ctx, ref, rpc.Code_CODE_OK, func() { require.True(t, applied.Load()) })
	require.Contains(t, logs.String(), client.ErrServiceNotTrusted.Error())
	require.NotContains(t, logs.String(), "test-remote-secret")
	require.NotContains(t, logs.String(), before.GetToken())
	require.NotEmpty(t, utils.ReadPlainFromOpaque(res.GetOpaque(), "ocm-notification-warning"))
	require.True(t, got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
}

func TestPermissionNotificationDoesNotRestoreOverLaterEdit(t *testing.T) {
	var edit func()
	file := filepath.Join(t.TempDir(), "shares.json")
	s, ctx, before := notificationServiceAt(t, file, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		edit()
		return nil, errors.New("directory unavailable")
	})
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	var later *ocm.Share
	edit = func() {
		injectStoredShare(t, file, before.GetId(), func(current *ocm.Share) *ocm.Share {
			later = proto.CloneOf(current)
			later.AccessMethods = []*ocm.AccessMethod{notificationAccess(true)}
			later.Mtime = utils.TimeToTS(utils.TSToTime(current.GetMtime()).Add(time.Second))
			return later
		})
	}
	var logs bytes.Buffer
	log := zerolog.New(&logs)
	res, got := updateAndReadPermission(t, s, appctx.WithLogger(ctx, &log), ctx, ref, rpc.Code_CODE_INTERNAL, func() { require.NotNil(t, later) })
	require.True(t, proto.Equal(later, got))
	require.Contains(t, logs.String(), "directory unavailable")
	require.Contains(t, logs.String(), `"peer":"peer.example"`)
	require.Contains(t, logs.String(), `"share_id":"`+before.GetId().GetOpaqueId()+`"`)
	require.Contains(t, logs.String(), share.ErrShareChanged.Error())
	require.NotContains(t, logs.String(), before.GetToken())
	require.NotContains(t, res.GetStatus().GetMessage(), "directory unavailable")

	t.Run("both writers fail", testBothPendingWritersFail)
	t.Run("ordered dispatch", testPendingWritersAreOrdered)
}

func TestPermissionNotificationRestoresWhenCallerCancelsBeforeSend(t *testing.T) {
	var cancel context.CancelFunc
	s, ctx, before := notificationService(t, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		cancel()
		return nil, context.Canceled
	})
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	_, got := updateAndReadPermission(t, s, requestCtx, ctx, ref, rpc.Code_CODE_INTERNAL, nil)
	require.False(t, got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
}

func TestPermissionNotificationTimeoutAfterRemoteReadsBody(t *testing.T) {
	bodyRead := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err == nil {
			close(bodyRead)
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	s, ctx, before := notificationService(t, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		return notificationPeer(server.URL), nil
	})
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	res, got := updateAndReadPermission(t, s, ctx, ctx, ref, rpc.Code_CODE_OK, func() {
		select {
		case <-bodyRead:
		default:
			t.Fatal("peer did not read the notification")
		}
	})
	require.NotEmpty(t, utils.ReadPlainFromOpaque(res.GetOpaque(), client.NotificationWarningKey))
	require.True(t, got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
}

func TestPermissionNotificationUnsentChangeIsDiscarded(t *testing.T) {
	s, ctx, before := notificationService(t, nil)
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	owner := ctxpkg.ContextMustGetUser(ctx)
	locked, err := s.repo.(share.LockingRepository).LockShare(ctx, owner, ref)
	require.NoError(t, err)
	candidate, err := locked.Candidate(notificationUpdate(ref, true).GetField()...)
	require.NoError(t, err)
	require.NoError(t, locked.Stage(ctx, candidate))
	res := finishLockedShareUpdate(ctx, locked, candidate, client.DeliveryNotSent)
	locked.Unlock()
	require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
	got, err := s.repo.GetShare(ctx, owner, ref)
	require.NoError(t, err)
	require.False(t, got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
}

type legacyNotificationRepository struct {
	share.Repository
	stores int
}

func (r *legacyNotificationRepository) StoreShare(ctx context.Context, data *ocm.Share) (*ocm.Share, error) {
	r.stores++
	return r.Repository.StoreShare(ctx, data)
}

func TestPermissionNotificationKeepsLegacyRepositoryRoute(t *testing.T) {
	var code atomic.Int32
	code.Store(http.StatusCreated)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(int(code.Load()))
	}))
	defer server.Close()
	s, ctx, before := notificationService(t, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		return notificationPeer(server.URL), nil
	})
	legacy := &legacyNotificationRepository{Repository: s.repo}
	s.repo = legacy
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	res, err := s.UpdateOCMShare(ctx, notificationUpdate(ref, true))
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())

	code.Store(http.StatusForbidden)
	res, err = s.UpdateOCMShare(ctx, notificationUpdate(ref, false))
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
	require.Zero(t, legacy.stores)
}

func TestPermissionNotificationDialRefusalRestoresShare(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	endpoint := "http://" + listener.Addr().String()
	require.NoError(t, listener.Close())
	s, ctx, before := notificationService(t, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		return notificationPeer(endpoint), nil
	})
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	_, got := updateAndReadPermission(t, s, ctx, ctx, ref, rpc.Code_CODE_INTERNAL, nil)
	require.False(t, got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
}

func TestPermissionNotificationDoesNotReviveDeletedShare(t *testing.T) {
	var deleteShare func()
	file := filepath.Join(t.TempDir(), "shares.json")
	s, ctx, before := notificationServiceAt(t, file, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		deleteShare()
		return nil, errors.New("directory unavailable")
	})
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	deleteShare = func() {
		injectStoredShare(t, file, before.GetId(), func(*ocm.Share) *ocm.Share { return nil })
	}
	res, err := s.UpdateOCMShare(ctx, notificationUpdate(ref, true))
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
	shares, err := s.repo.ListShares(ctx, ctxpkg.ContextMustGetUser(ctx), nil)
	require.NoError(t, err)
	require.Empty(t, shares)
}
