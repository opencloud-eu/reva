// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appprovider "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	gatewayv1beta1 "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	directory "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	registry "github.com/cs3org/go-cs3apis/cs3/storage/registry/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/grpc/services/ocmshareprovider"
	"github.com/opencloud-eu/reva/v3/pkg/conversions"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/status"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	testhelpers "github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/testhelpers"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	cs3mocks "github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// ocmStorageFixture connects gateways to real share providers on one share file
// and to the grants of a real decomposedfs. Only the transport is in-process.
type ocmStorageFixture struct {
	env      *testhelpers.DecomposedTestEnv
	file     string
	ctx      context.Context
	resource *provider.ResourceId
	repo     share.Repository
	storage  *ocmStorageClient
	registry *cs3mocks.StorageRegistryAPIClient
	posts    atomic.Int32
	// resolve runs before an update leaves for the peer. An error is a definite non-send.
	resolve atomic.Pointer[func() error]
	dir     string
	peer    string
	nodes   int
}

type ocmDirectory struct {
	gatewayv1beta1.GatewayAPIClient
	f *ocmStorageFixture
}

func (f *ocmStorageFixture) peerInfo() *directory.ProviderInfo {
	return &directory.ProviderInfo{Services: []*directory.Service{{
		Endpoint: &directory.ServiceEndpoint{Type: &directory.ServiceType{Name: "OCM"}, Path: f.peer},
	}}}
}

func (d *ocmDirectory) Stat(context.Context, *provider.StatRequest, ...grpc.CallOption) (*provider.StatResponse, error) {
	return &provider.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Info: &provider.ResourceInfo{
		Type: provider.ResourceType_RESOURCE_TYPE_FILE, Path: "/dir1/file1", Owner: d.f.env.Owner.GetId(),
	}}, nil
}

func (d *ocmDirectory) GetInfoByDomain(context.Context, *directory.GetInfoByDomainRequest, ...grpc.CallOption) (*directory.GetInfoByDomainResponse, error) {
	if resolve := d.f.resolve.Load(); resolve != nil {
		if err := (*resolve)(); err != nil {
			return nil, err
		}
	}
	return &directory.GetInfoByDomainResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK}, ProviderInfo: d.f.peerInfo(),
	}, nil
}

// ocmStorageClient fails calls on a cancelled context, as a connection would.
type ocmStorageClient struct {
	provider.ProviderAPIClient
	env              *testhelpers.DecomposedTestEnv
	updates, removes atomic.Int32
	// before can replace the result of an update, after runs once it is stored.
	before func(update int, g *provider.Grant) (*rpc.Status, error)
	after  func(update int)
	remove func() error
}

func (c *ocmStorageClient) UpdateGrant(ctx context.Context, req *provider.UpdateGrantRequest, _ ...grpc.CallOption) (*provider.UpdateGrantResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	update := int(c.updates.Add(1))
	if c.before != nil {
		if st, err := c.before(update, req.GetGrant()); st != nil || err != nil {
			return &provider.UpdateGrantResponse{Status: st}, err
		}
	}
	err := c.env.Fs.UpdateGrant(ctx, req.GetRef(), req.GetGrant())
	if c.after != nil {
		c.after(update)
	}
	return &provider.UpdateGrantResponse{Status: status.NewStatusFromErrType(ctx, "update grant", err)}, nil
}

func (c *ocmStorageClient) AddGrant(ctx context.Context, req *provider.AddGrantRequest, _ ...grpc.CallOption) (*provider.AddGrantResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &provider.AddGrantResponse{Status: status.NewStatusFromErrType(ctx, "add grant", c.env.Fs.AddGrant(ctx, req.GetRef(), req.GetGrant()))}, nil
}

func (c *ocmStorageClient) RemoveGrant(ctx context.Context, req *provider.RemoveGrantRequest, _ ...grpc.CallOption) (*provider.RemoveGrantResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.removes.Add(1)
	if c.remove != nil {
		if err := c.remove(); err != nil {
			return nil, err
		}
	}
	return &provider.RemoveGrantResponse{Status: status.NewStatusFromErrType(ctx, "remove grant", c.env.Fs.RemoveGrant(ctx, req.GetRef(), req.GetGrant()))}, nil
}

// ocmShareClient calls a real share provider service.
type ocmShareClient struct {
	ocm.OcmAPIClient
	service ocm.OcmAPIServer
	reads   atomic.Int32
	updated func(*ocm.UpdateOCMShareResponse)
	removed func(*ocm.RemoveOCMShareResponse) *ocm.RemoveOCMShareResponse
	read    func(read int) error
}

func (c *ocmShareClient) UpdateOCMShare(ctx context.Context, req *ocm.UpdateOCMShareRequest, _ ...grpc.CallOption) (*ocm.UpdateOCMShareResponse, error) {
	res, err := c.service.UpdateOCMShare(ctx, req)
	if c.updated != nil && err == nil {
		c.updated(res)
	}
	return res, err
}

func (c *ocmShareClient) CreateOCMShare(ctx context.Context, req *ocm.CreateOCMShareRequest, _ ...grpc.CallOption) (*ocm.CreateOCMShareResponse, error) {
	return c.service.CreateOCMShare(ctx, req)
}

func (c *ocmShareClient) RemoveOCMShare(ctx context.Context, req *ocm.RemoveOCMShareRequest, _ ...grpc.CallOption) (*ocm.RemoveOCMShareResponse, error) {
	res, err := c.service.RemoveOCMShare(ctx, req)
	if c.removed != nil && err == nil {
		res = c.removed(res)
	}
	return res, err
}

func (c *ocmShareClient) GetOCMShare(ctx context.Context, req *ocm.GetOCMShareRequest, _ ...grpc.CallOption) (*ocm.GetOCMShareResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.read != nil {
		if err := c.read(int(c.reads.Add(1))); err != nil {
			return nil, err
		}
	}
	return c.service.GetOCMShare(ctx, req)
}

func newOCMStorageFixture(t *testing.T) *ocmStorageFixture {
	t.Helper()
	env, err := testhelpers.NewTestEnv(nil)
	require.NoError(t, err)
	t.Cleanup(env.Cleanup)
	node, err := env.Lookup.NodeFromResource(env.Ctx, &provider.Reference{ResourceId: env.SpaceRootRes, Path: "/dir1/file1"})
	require.NoError(t, err)
	require.True(t, node.Exists)
	f := &ocmStorageFixture{
		env: env, ctx: env.Ctx, file: filepath.Join(t.TempDir(), "shares.json"),
		resource: &provider.ResourceId{StorageId: "storageid", SpaceId: node.SpaceID, OpaqueId: node.ID},
		storage:  &ocmStorageClient{env: env}, registry: &cs3mocks.StorageRegistryAPIClient{},
	}
	f.repo, err = jsonrepo.New(map[string]any{"file": f.file})
	require.NoError(t, err)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.posts.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(peer.Close)
	f.peer = peer.URL + "/ocm"
	f.dir = fmt.Sprintf("passthrough:///ocm-directory-%p", f)
	pool.GetSelector("GatewaySelector", f.dir, func(grpc.ClientConnInterface) gatewayv1beta1.GatewayAPIClient {
		return &ocmDirectory{f: f}
	})
	info := providerInfoWithAddress()
	info.Address = fmt.Sprintf("passthrough:///ocm-storage-%p", f)
	f.registry.On("ListStorageProviders", mock.Anything, mock.Anything).Return(&registry.ListStorageProvidersResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Providers: []*registry.ProviderInfo{info},
	}, nil)
	pool.GetSelector("StorageProviderSelector", info.Address, func(grpc.ClientConnInterface) provider.ProviderAPIClient { return f.storage })
	t.Cleanup(func() {
		pool.RemoveSelector("GatewaySelector" + f.dir)
		pool.RemoveSelector("StorageProviderSelector" + info.Address)
	})
	return f
}

// gateway returns a gateway with its own share provider and repository handle.
func (f *ocmStorageFixture) gateway(t *testing.T) (*svc, *ocmShareClient) {
	t.Helper()
	log := zerolog.Nop()
	service, err := ocmshareprovider.New(map[string]any{
		"driver": "json", "drivers": map[string]any{"json": map[string]any{"file": f.file}},
		"gatewaysvc": f.dir, "provider_domain": "local.example", "webdav_endpoint": "https://local.example", "client_timeout": 5,
	}, nil, &log)
	require.NoError(t, err)
	shares := &ocmShareClient{service: service.(ocm.OcmAPIServer)}
	s := newTestSvc(f.registry, &cs3mocks.SpacesAPIClient{}, &cs3mocks.CollaborationAPIClient{})
	f.nodes++
	s.c.OCMShareProviderEndpoint = fmt.Sprintf("passthrough:///ocm-shares-%p-%d", f, f.nodes)
	pool.GetSelector("SharingOCMSelector", s.c.OCMShareProviderEndpoint, func(grpc.ClientConnInterface) ocm.OcmAPIClient { return shares })
	t.Cleanup(func() { pool.RemoveSelector("SharingOCMSelector" + s.c.OCMShareProviderEndpoint) })
	return s, shares
}

func ocmRights(editor bool) *provider.ResourcePermissions {
	if editor {
		return conversions.NewFileEditorRole().CS3ResourcePermissions()
	}
	return conversions.NewViewerRole().CS3ResourcePermissions()
}

func ocmExpiry(hour int) *types.Timestamp {
	return &types.Timestamp{Seconds: uint64(time.Date(2090, 1, 1, hour, 0, 0, 0, time.UTC).Unix())}
}

// share stores a share and its grant the way CreateOCMShare leaves them.
func (f *ocmStorageFixture) share(t *testing.T, editor bool) *ocm.Share {
	t.Helper()
	sh := f.record(t, f.env.Owner.GetId(), editor, 1)
	require.NoError(t, f.env.Fs.AddGrant(f.ctx, &provider.Reference{ResourceId: f.resource}, &provider.Grant{
		Grantee: sh.GetGrantee(), Permissions: ocmRights(editor), Expiration: sh.GetExpiration(), Creator: sh.GetCreator(),
	}))
	return sh
}

func (f *ocmStorageFixture) record(t *testing.T, creator *user.UserId, editor bool, expiry int) *ocm.Share {
	t.Helper()
	sh, err := f.repo.StoreShare(f.ctx, &ocm.Share{
		Owner: creator, Creator: creator, Token: fmt.Sprintf("token-%d", time.Now().UnixNano()), Mtime: utils.TSNow(), ResourceId: f.resource,
		Grantee: &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{
			UserId: &user.UserId{Idp: "peer.example", OpaqueId: "recipient", Type: user.UserType_USER_TYPE_FEDERATED},
		}},
		Expiration: ocmExpiry(expiry),
		AccessMethods: []*ocm.AccessMethod{{Term: &ocm.AccessMethod_WebdavOptions{
			WebdavOptions: &ocm.WebDAVAccessMethod{Permissions: ocmRights(editor)},
		}}},
	})
	require.NoError(t, err)
	return sh
}

func ocmByID(sh *ocm.Share) *ocm.ShareReference {
	return &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: sh.GetId()}}
}

func ocmEdit(sh *ocm.Share, editor bool, expiry int) *ocm.UpdateOCMShareRequest {
	return &ocm.UpdateOCMShareRequest{Ref: ocmByID(sh), Field: []*ocm.UpdateOCMShareRequest_UpdateField{
		{Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: &ocm.AccessMethod{Term: &ocm.AccessMethod_WebdavOptions{
			WebdavOptions: &ocm.WebDAVAccessMethod{Permissions: ocmRights(editor)},
		}}}},
		{Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{Expiration: ocmExpiry(expiry)}},
	}}
}

// grant returns what the storage holds for the recipient, or nil.
func (f *ocmStorageFixture) grant(t *testing.T) *provider.Grant {
	t.Helper()
	grants, err := f.env.Fs.ListGrants(f.env.Ctx, &provider.Reference{ResourceId: f.resource})
	require.NoError(t, err)
	for _, g := range grants {
		if g.GetGrantee().GetUserId().GetOpaqueId() == "recipient" {
			return g
		}
	}
	return nil
}

func (f *ocmStorageFixture) requireGrant(t *testing.T, editor bool, expiry int) {
	t.Helper()
	g := f.grant(t)
	require.NotNil(t, g)
	require.Equal(t, editor, g.GetPermissions().GetInitiateFileUpload(), "storage holds the wrong rights")
	require.Equal(t, ocmExpiry(expiry).GetSeconds(), g.GetExpiration().GetSeconds())
}

func (f *ocmStorageFixture) requireRecord(t *testing.T, sh *ocm.Share, editor bool, expiry int) {
	t.Helper()
	got, err := f.repo.GetShare(f.ctx, f.env.Owner, ocmByID(sh))
	require.NoError(t, err)
	require.Equal(t, editor, got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload())
	require.True(t, proto.Equal(ocmExpiry(expiry), got.GetExpiration()))
}

func requireOCMCode(t *testing.T, want rpc.Code, res interface{ GetStatus() *rpc.Status }, err error) {
	t.Helper()
	require.NoError(t, err)
	require.Equal(t, want, res.GetStatus().GetCode(), res.GetStatus().GetMessage())
}

// Writer B is on its way to the peer while writer A updates the storage grant.
func TestOCMUpdateStoresOnlyFinalizedRights(t *testing.T) {
	f := newOCMStorageFixture(t)
	sh := f.share(t, true)
	a, sharesA := f.gateway(t)
	b, _ := f.gateway(t)
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	done := make(chan *ocm.UpdateOCMShareResponse, 1)
	sharesA.updated = func(*ocm.UpdateOCMShareResponse) {
		hold := func() error {
			close(reached)
			<-release
			return errors.New("directory unavailable")
		}
		f.resolve.Store(&hold)
		go func() {
			res, _ := b.UpdateOCMShare(f.ctx, ocmEdit(sh, true, 3))
			done <- res
		}()
		// Without per-share ordering B would already be stored here.
		select {
		case <-reached:
		case <-time.After(10 * time.Second):
			t.Error("the second update did not reach its delivery")
		}
	}

	res, err := a.UpdateOCMShare(f.ctx, ocmEdit(sh, false, 2))
	requireOCMCode(t, rpc.Code_CODE_OK, res, err)
	once.Do(func() { close(release) })
	require.Equal(t, rpc.Code_CODE_INTERNAL, (<-done).GetStatus().GetCode())
	require.EqualValues(t, 1, f.posts.Load())
	f.requireRecord(t, sh, false, 2)
	f.requireGrant(t, false, 2)
}

// The record is right even if the storage refuses, so repeating the edit has to
// write the storage again.
func TestOCMUpdateReportsFailedStorageGrant(t *testing.T) {
	for name, fail := range map[string]func() (*rpc.Status, error){
		"error":  func() (*rpc.Status, error) { return nil, errors.New("storage unavailable") },
		"status": func() (*rpc.Status, error) { return &rpc.Status{Code: rpc.Code_CODE_INTERNAL}, nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newOCMStorageFixture(t)
			sh := f.share(t, true)
			s, _ := f.gateway(t)
			f.storage.before = func(int, *provider.Grant) (*rpc.Status, error) { return fail() }
			ctx, logs := f.logged()
			res, err := s.UpdateOCMShare(ctx, ocmEdit(sh, false, 2))
			require.Contains(t, logs.String(), sh.GetId().GetOpaqueId())
			require.NotContains(t, logs.String(), sh.GetToken())
			if name == "status" {
				require.Contains(t, logs.String(), `"code":"CODE_INTERNAL"`)
			} else {
				require.Contains(t, logs.String(), "storage unavailable")
			}
			require.False(t, err == nil && res.GetStatus().GetCode() == rpc.Code_CODE_OK, "the failure was hidden")
			require.EqualValues(t, 1, f.posts.Load())
			f.requireRecord(t, sh, false, 2)
			f.requireGrant(t, true, 1)

			f.storage.before = nil
			res, err = s.UpdateOCMShare(f.ctx, ocmEdit(sh, false, 2))
			requireOCMCode(t, rpc.Code_CODE_OK, res, err)
			require.EqualValues(t, 2, f.posts.Load())
			f.requireGrant(t, false, 2)
		})
	}
}

func ocmWebapp(editor bool) *ocm.AccessMethod {
	mode := appprovider.ViewMode_VIEW_MODE_VIEW_ONLY
	if editor {
		mode = appprovider.ViewMode_VIEW_MODE_READ_WRITE
	}
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebappOptions{WebappOptions: &ocm.WebappAccessMethod{ViewMode: mode}}}
}

func ocmWebdav(editor bool) *ocm.AccessMethod {
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{Permissions: ocmRights(editor)}}}
}

// The storage grant takes its rights from the WebDAV method, wherever the
// share lists it. A share without a WebDAV method stores no grant at all.
func TestOCMStorageGrantFollowsTheWebdavMethod(t *testing.T) {
	for _, tc := range []struct {
		name    string
		methods []*ocm.AccessMethod
		grant   bool
		editor  bool
	}{
		{"WebDAV only", []*ocm.AccessMethod{ocmWebdav(false)}, true, false},
		{"WebDAV then Webapp", []*ocm.AccessMethod{ocmWebdav(false), ocmWebapp(true)}, true, false},
		{"Webapp then WebDAV", []*ocm.AccessMethod{ocmWebapp(true), ocmWebdav(false)}, true, false},
		{"Webapp editor then WebDAV editor", []*ocm.AccessMethod{ocmWebapp(false), ocmWebdav(true)}, true, true},
		{"Webapp only", []*ocm.AccessMethod{ocmWebapp(true)}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOCMStorageFixture(t)
			s, _ := f.gateway(t)
			grantee := &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{
				UserId: &user.UserId{Idp: "peer.example", OpaqueId: "recipient", Type: user.UserType_USER_TYPE_FEDERATED},
			}}
			created, err := s.CreateOCMShare(f.ctx, &ocm.CreateOCMShareRequest{
				ResourceId: f.resource, Grantee: grantee, Expiration: ocmExpiry(1),
				AccessMethods: tc.methods, RecipientMeshProvider: f.peerInfo(),
			})
			requireOCMCode(t, rpc.Code_CODE_OK, created, err)
			if !tc.grant {
				require.Nil(t, f.grant(t), "a share without WebDAV rights must not store a grant")
			} else {
				f.requireGrant(t, tc.editor, 1)
			}
			removed, err := s.RemoveOCMShare(f.ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(created.GetShare())})
			requireOCMCode(t, rpc.Code_CODE_OK, removed, err)
			require.Nil(t, f.grant(t), "removing the share removes its grant")
		})
	}
}
