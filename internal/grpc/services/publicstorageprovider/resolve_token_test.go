// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package publicstorageprovider

import (
	"testing"

	appprovider "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	cs3mocks "github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
)

type fixedGateway struct{ gw gateway.GatewayAPIClient }

func (g fixedGateway) Next(...pool.Option) (gateway.GatewayAPIClient, error) { return g.gw, nil }

func davAccess(download, upload bool) *ocm.AccessMethod {
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{
		Permissions: &provider.ResourcePermissions{InitiateFileDownload: download, InitiateFileUpload: upload},
	}}}
}

func appAccess() *ocm.AccessMethod {
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebappOptions{WebappOptions: &ocm.WebappAccessMethod{
		ViewMode: appprovider.ViewMode_VIEW_MODE_READ_WRITE,
	}}}
}

// Live access to an OCM share is granted by the WebDAV method of the share, in
// whatever place the share lists it. A share without one grants no access.
func TestResolveTokenUsesTheWebdavMethod(t *testing.T) {
	for _, tc := range []struct {
		name    string
		methods []*ocm.AccessMethod
		want    string // "" means denied
	}{
		{"WebDAV only", []*ocm.AccessMethod{davAccess(true, false)}, "viewer"},
		{"WebDAV then Webapp", []*ocm.AccessMethod{davAccess(true, false), appAccess()}, "viewer"},
		{"Webapp then WebDAV viewer", []*ocm.AccessMethod{appAccess(), davAccess(true, false)}, "viewer"},
		{"Webapp then WebDAV editor", []*ocm.AccessMethod{appAccess(), davAccess(true, true)}, "editor"},
		{"Webapp only", []*ocm.AccessMethod{appAccess()}, ""},
		{"no methods", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := &cs3mocks.GatewayAPIClient{}
			gw.On("GetOCMShareByToken", mock.Anything, mock.Anything).Return(&ocm.GetOCMShareByTokenResponse{
				Status: &rpc.Status{Code: rpc.Code_CODE_OK},
				Share:  &ocm.Share{ResourceId: &provider.ResourceId{StorageId: "s", OpaqueId: "r"}, AccessMethods: tc.methods},
			}, nil)
			gw.On("Stat", mock.Anything, mock.Anything).Return(&provider.StatResponse{
				Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Info: &provider.ResourceInfo{Path: "/file"},
			}, nil).Maybe()
			s := &service{gatewaySelector: fixedGateway{gw}}

			info, _, err := s.resolveToken(t.Context(), &ocm.Share{Token: "secret"})
			if tc.want == "" {
				require.ErrorAs(t, err, new(errtypes.PermissionDenied))
				return
			}
			require.NoError(t, err)
			require.True(t, info.GetPermissionSet().GetInitiateFileDownload())
			require.Equal(t, tc.want == "editor", info.GetPermissionSet().GetInitiateFileUpload())
		})
	}
}
