// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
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
	repo, err := jsonrepo.New(map[string]any{"file": filepath.Join(t.TempDir(), "shares.json")})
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

func TestPermissionNotificationDefiniteFailureRestoresShare(t *testing.T) {
	s, ctx, before := notificationService(t, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		return nil, fmt.Errorf("directory diagnostic: test-directory-secret")
	})
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	res, err := s.UpdateOCMShare(ctx, notificationUpdate(ref, true))
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
	got, err := s.repo.GetShare(ctx, ctxpkg.ContextMustGetUser(ctx), ref)
	require.NoError(t, err)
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
	res, err := s.UpdateOCMShare(ctx, notificationUpdate(ref, true))
	require.NoError(t, err)
	require.True(t, applied.Load())
	require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
	require.NotEmpty(t, utils.ReadPlainFromOpaque(res.GetOpaque(), "ocm-notification-warning"))
	got, err := s.repo.GetShare(ctx, ctxpkg.ContextMustGetUser(ctx), ref)
	require.NoError(t, err)
	require.True(t, got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
}

func TestPermissionNotificationDoesNotRestoreOverLaterEdit(t *testing.T) {
	var edit func()
	s, ctx, before := notificationService(t, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		edit()
		return nil, errors.New("directory unavailable")
	})
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	var later *ocm.Share
	edit = func() {
		var err error
		later, err = s.repo.UpdateShare(ctx, ctxpkg.ContextMustGetUser(ctx), ref, notificationUpdate(ref, true).GetField()...)
		require.NoError(t, err)
	}
	res, err := s.UpdateOCMShare(ctx, notificationUpdate(ref, true))
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
	got, err := s.repo.GetShare(ctx, ctxpkg.ContextMustGetUser(ctx), ref)
	require.NoError(t, err)
	require.True(t, proto.Equal(later, got))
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
	res, err := s.UpdateOCMShare(requestCtx, notificationUpdate(ref, true))
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
	got, err := s.repo.GetShare(ctx, ctxpkg.ContextMustGetUser(ctx), ref)
	require.NoError(t, err)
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
	res, err := s.UpdateOCMShare(ctx, notificationUpdate(ref, true))
	require.NoError(t, err)
	select {
	case <-bodyRead:
	default:
		t.Fatal("peer did not read the notification")
	}
	require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
	require.NotEmpty(t, utils.ReadPlainFromOpaque(res.GetOpaque(), client.NotificationWarningKey))
	got, err := s.repo.GetShare(ctx, ctxpkg.ContextMustGetUser(ctx), ref)
	require.NoError(t, err)
	require.True(t, got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
}

func TestPermissionNotificationDefinitiveContractRejection(t *testing.T) {
	s, ctx, before := notificationService(t, nil)
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	owner := ctxpkg.ContextMustGetUser(ctx)
	versioned := s.repo.(share.VersionedRepository)
	previous, written, err := versioned.UpdateShareWithPrevious(ctx, owner, ref, notificationUpdate(ref, true).GetField()...)
	require.NoError(t, err)
	// An explicit contract rejection is tested at the disposition boundary.
	// The legacy HTTP client cannot produce this result from a bare status.
	res := finishVersionedShareUpdate(ctx, owner, versioned, written, previous, client.DeliveryRejected)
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
	res, err := s.UpdateOCMShare(ctx, notificationUpdate(ref, true))
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
	got, err := s.repo.GetShare(ctx, ctxpkg.ContextMustGetUser(ctx), ref)
	require.NoError(t, err)
	require.False(t, got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
}

func TestPermissionNotificationDoesNotReviveDeletedShare(t *testing.T) {
	var deleteShare func()
	s, ctx, before := notificationService(t, func(context.Context) (*ocmprovider.GetInfoByDomainResponse, error) {
		deleteShare()
		return nil, errors.New("directory unavailable")
	})
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: before.GetId()}}
	deleteShare = func() {
		require.NoError(t, s.repo.DeleteShare(ctx, ctxpkg.ContextMustGetUser(ctx), ref))
	}
	res, err := s.UpdateOCMShare(ctx, notificationUpdate(ref, true))
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
	shares, err := s.repo.ListShares(ctx, ctxpkg.ContextMustGetUser(ctx), nil)
	require.NoError(t, err)
	require.Empty(t, shares)
}
