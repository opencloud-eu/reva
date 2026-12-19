// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshares_test

import (
	"context"
	"testing"

	appprovider "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	storage "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/opencloud-eu/reva/v3/pkg/auth/manager/ocmshares"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	cs3mocks "github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
)

func davMethod(download, upload bool) *ocm.AccessMethod {
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{
		Permissions: &storage.ResourcePermissions{InitiateFileDownload: download, InitiateFileUpload: upload},
	}}}
}

func appMethod(mode appprovider.ViewMode) *ocm.AccessMethod {
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebappOptions{WebappOptions: &ocm.WebappAccessMethod{ViewMode: mode}}}
}

// The rights of a WebDAV login come from the WebDAV method of the share, in
// whatever place the share lists it. The Webapp view mode only decides for a
// share that has no WebDAV method.
func TestAuthenticateRoleFollowsTheWebdavMethod(t *testing.T) {
	const view, write = appprovider.ViewMode_VIEW_MODE_VIEW_ONLY, appprovider.ViewMode_VIEW_MODE_READ_WRITE
	for _, tc := range []struct {
		name    string
		methods []*ocm.AccessMethod
		want    authpb.Role
	}{
		{"WebDAV viewer", []*ocm.AccessMethod{davMethod(true, false)}, authpb.Role_ROLE_VIEWER},
		{"WebDAV editor", []*ocm.AccessMethod{davMethod(true, true)}, authpb.Role_ROLE_EDITOR},
		{"WebDAV viewer then Webapp editor", []*ocm.AccessMethod{davMethod(true, false), appMethod(write)}, authpb.Role_ROLE_VIEWER},
		{"Webapp editor then WebDAV viewer", []*ocm.AccessMethod{appMethod(write), davMethod(true, false)}, authpb.Role_ROLE_VIEWER},
		{"Webapp viewer then WebDAV editor", []*ocm.AccessMethod{appMethod(view), davMethod(true, true)}, authpb.Role_ROLE_EDITOR},
		{"WebDAV viewer then Webapp viewer", []*ocm.AccessMethod{davMethod(true, false), appMethod(view)}, authpb.Role_ROLE_VIEWER},
		{"WebDAV without rights does not borrow the Webapp role", []*ocm.AccessMethod{davMethod(false, false), appMethod(write)}, authpb.Role_ROLE_INVALID},
		{"Webapp editor without WebDAV", []*ocm.AccessMethod{appMethod(write)}, authpb.Role_ROLE_EDITOR},
		{"Webapp viewer without WebDAV", []*ocm.AccessMethod{appMethod(view)}, authpb.Role_ROLE_VIEWER},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			sh := &ocm.Share{
				Id: &ocm.ShareId{OpaqueId: "share-id"}, Token: "secret",
				Creator:    &userpb.UserId{Idp: "local.example", OpaqueId: "alice"},
				ResourceId: &storage.ResourceId{StorageId: "storage", OpaqueId: "file"},
				Grantee: &storage.Grantee{Type: storage.GranteeType_GRANTEE_TYPE_USER, Id: &storage.Grantee_UserId{
					UserId: &userpb.UserId{Idp: "peer.example", OpaqueId: "bob", Type: userpb.UserType_USER_TYPE_FEDERATED},
				}},
				AccessMethods: tc.methods,
			}
			gw := &cs3mocks.GatewayAPIClient{}
			gw.On("GetOCMShareByToken", mock.Anything, mock.Anything).
				Return(&ocm.GetOCMShareByTokenResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Share: sh}, nil)
			svc := "ocmshares-role-" + tc.name
			pool.RemoveSelector("GatewaySelector" + svc)
			pool.GetSelector("GatewaySelector", svc, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return gw })
			t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + svc) })

			mgr, err := ocmshares.New(map[string]any{"gatewaysvc": svc}, nil)
			require.NoError(t, err)
			_, scopes, err := mgr.Authenticate(ctx, "share-id", "secret")
			if tc.want == authpb.Role_ROLE_INVALID {
				require.ErrorAs(t, err, new(errtypes.InvalidCredentials))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, scopes["ocmshare:share-id"].GetRole())
		})
	}
}
