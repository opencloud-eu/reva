// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"testing"

	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	registry "github.com/cs3org/go-cs3apis/cs3/storage/registry/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	cs3mocks "github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type ocmUpdateClient struct {
	ocm.OcmAPIClient
	response *ocm.UpdateOCMShareResponse
	latest   *ocm.Share
	read     bool
}

func (c *ocmUpdateClient) UpdateOCMShare(context.Context, *ocm.UpdateOCMShareRequest, ...grpc.CallOption) (*ocm.UpdateOCMShareResponse, error) {
	return c.response, nil
}

func (c *ocmUpdateClient) GetOCMShare(context.Context, *ocm.GetOCMShareRequest, ...grpc.CallOption) (*ocm.GetOCMShareResponse, error) {
	c.read = true
	return &ocm.GetOCMShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Share: c.latest}, nil
}

type ocmGrantClient struct {
	provider.ProviderAPIClient
	last *provider.UpdateGrantRequest
}

func (c *ocmGrantClient) UpdateGrant(_ context.Context, req *provider.UpdateGrantRequest, _ ...grpc.CallOption) (*provider.UpdateGrantResponse, error) {
	c.last = req
	return &provider.UpdateGrantResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func TestOCMLocalSuccessWarningStillUpdatesStorageGrant(t *testing.T) {
	owner := &user.User{Id: &user.UserId{Idp: "local.example", OpaqueId: "owner"}}
	ctx := ctxpkg.ContextSetUser(t.Context(), owner)
	resource := &provider.ResourceId{StorageId: "storageid", SpaceId: "spaceid", OpaqueId: "item"}
	const warning = "remote delivery unconfirmed"
	updates := &ocmUpdateClient{
		response: &ocm.UpdateOCMShareResponse{
			Status: &rpc.Status{Code: rpc.Code_CODE_OK},
			Opaque: utils.AppendPlainToOpaque(&types.Opaque{}, client.NotificationWarningKey, warning),
		},
		latest: &ocm.Share{
			ResourceId: resource,
			AccessMethods: []*ocm.AccessMethod{{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{
				Permissions: &provider.ResourcePermissions{InitiateFileUpload: true},
			}}}},
		},
	}
	store := &ocmGrantClient{}
	reg := &cs3mocks.StorageRegistryAPIClient{}
	s := newTestSvc(reg, &cs3mocks.SpacesAPIClient{}, &cs3mocks.CollaborationAPIClient{})
	s.c.OCMShareProviderEndpoint = "passthrough:///r3-ocm-share-test"
	info := providerInfoWithAddress()
	info.Address = "passthrough:///r3-storage-test"
	reg.On("ListStorageProviders", mock.Anything, mock.Anything).Return(&registry.ListStorageProvidersResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Providers: []*registry.ProviderInfo{info},
	}, nil).Once()
	pool.GetSelector("SharingOCMSelector", s.c.OCMShareProviderEndpoint, func(grpc.ClientConnInterface) ocm.OcmAPIClient { return updates })
	pool.GetSelector("StorageProviderSelector", info.Address, func(grpc.ClientConnInterface) provider.ProviderAPIClient { return store })
	t.Cleanup(func() {
		pool.RemoveSelector("SharingOCMSelector" + s.c.OCMShareProviderEndpoint)
		pool.RemoveSelector("StorageProviderSelector" + info.Address)
	})
	req := &ocm.UpdateOCMShareRequest{Ref: &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: &ocm.ShareId{OpaqueId: "share"}}}}

	response, err := s.UpdateOCMShare(ctx, req)
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_OK, response.GetStatus().GetCode())
	require.Equal(t, warning, utils.ReadPlainFromOpaque(response.GetOpaque(), client.NotificationWarningKey))
	require.True(t, updates.read)
	require.NotNil(t, store.last)
	require.Equal(t, resource, store.last.GetRef().GetResourceId())
	require.True(t, store.last.GetGrant().GetPermissions().GetInitiateFileUpload())
	require.Equal(t, owner.GetId(), store.last.GetGrant().GetCreator())

	updates.response = &ocm.UpdateOCMShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_INTERNAL}}
	updates.read, store.last = false, nil
	response, err = s.UpdateOCMShare(ctx, req)
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INTERNAL, response.GetStatus().GetCode())
	require.False(t, updates.read)
	require.Nil(t, store.last)
	reg.AssertExpectations(t)
}
