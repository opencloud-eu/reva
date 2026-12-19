// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package share

import (
	"testing"

	appprovider "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/stretchr/testify/require"
)

func dav(upload bool) *ocm.AccessMethod {
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{
		Permissions: &provider.ResourcePermissions{InitiateFileDownload: true, InitiateFileUpload: upload},
	}}}
}

func webapp(mode appprovider.ViewMode) *ocm.AccessMethod {
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebappOptions{WebappOptions: &ocm.WebappAccessMethod{ViewMode: mode}}}
}

// The rights of the WebDAV method do not depend on where it sits in the list.
func TestWebdavPermissionsSelectsByType(t *testing.T) {
	for _, tc := range []struct {
		name    string
		methods []*ocm.AccessMethod
		upload  bool
		found   bool
	}{
		{"only WebDAV", []*ocm.AccessMethod{dav(false)}, false, true},
		{"WebDAV first", []*ocm.AccessMethod{dav(true), webapp(appprovider.ViewMode_VIEW_MODE_VIEW_ONLY)}, true, true},
		{"Webapp first", []*ocm.AccessMethod{webapp(appprovider.ViewMode_VIEW_MODE_READ_WRITE), dav(false)}, false, true},
		{"no WebDAV", []*ocm.AccessMethod{webapp(appprovider.ViewMode_VIEW_MODE_READ_WRITE)}, false, false},
		{"no methods", nil, false, false},
		{"empty method", []*ocm.AccessMethod{{}, dav(true)}, true, true},
		{"nil method", []*ocm.AccessMethod{nil, dav(true)}, true, true},
		{"WebDAV without rights", []*ocm.AccessMethod{{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{}}}}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			perms := WebdavPermissions(tc.methods)
			require.Equal(t, tc.found, perms != nil)
			require.Equal(t, tc.upload, perms.GetInitiateFileUpload())
		})
	}
}
