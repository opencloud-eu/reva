// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package share

import (
	"testing"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/stretchr/testify/require"
)

func TestWebDAVPermissions(t *testing.T) {
	view := provider.ResourcePermissions{GetPath: true, GetQuota: true, InitiateFileDownload: true, ListContainer: true, ListRecycle: true, Stat: true}
	with := func(f func(*provider.ResourcePermissions)) *provider.ResourcePermissions {
		p := &provider.ResourcePermissions{GetPath: true, GetQuota: true, InitiateFileDownload: true, ListContainer: true, ListRecycle: true, Stat: true}
		f(p)
		return p
	}
	overwrite := with(func(p *provider.ResourcePermissions) { p.InitiateFileUpload = true })
	for _, tc := range []struct {
		name   string
		values []string
		folder bool
		want   *provider.ResourcePermissions // nil means not supported
	}{
		{"file read", []string{"read"}, false, &view},
		{"file read and update overwrites only", []string{"read", "update"}, false, overwrite},
		{"file read and write", []string{"read", "write"}, false, with(func(p *provider.ResourcePermissions) {
			p.InitiateFileUpload, p.RestoreRecycleItem = true, true
		})},
		{"file write without read", []string{"write"}, false, &provider.ResourcePermissions{InitiateFileUpload: true, RestoreRecycleItem: true}},
		{"file update with write", []string{"read", "write", "update"}, false, with(func(p *provider.ResourcePermissions) {
			p.InitiateFileUpload, p.RestoreRecycleItem = true, true
		})},
		{"file cannot create", []string{"read", "create"}, false, nil},
		{"file cannot create and update", []string{"read", "create", "update"}, false, nil},
		{"folder read", []string{"read"}, true, &view},
		{"folder write moves and deletes", []string{"read", "write"}, true, with(func(p *provider.ResourcePermissions) {
			p.InitiateFileUpload, p.RestoreRecycleItem, p.CreateContainer, p.Move, p.Delete = true, true, true, true, true
		})},
		{"folder create and update does not delete", []string{"read", "create", "update"}, true, with(func(p *provider.ResourcePermissions) {
			p.InitiateFileUpload, p.CreateContainer = true, true
		})},
		{"folder write covers create", []string{"read", "create", "write"}, true, with(func(p *provider.ResourcePermissions) {
			p.InitiateFileUpload, p.RestoreRecycleItem, p.CreateContainer, p.Move, p.Delete = true, true, true, true, true
		})},
		{"folder update alone", []string{"read", "update"}, true, nil},
		{"folder create alone", []string{"read", "create"}, true, nil},
		{"no rights from an empty list", []string{}, false, &provider.ResourcePermissions{}},
		{"no rights from an omitted list", nil, true, &provider.ResourcePermissions{}},
		{"share is not a right here", []string{"read", "share"}, true, nil},
		{"delete is not a right here", []string{"read", "delete"}, true, nil},
		{"unknown name", []string{"read", "teleport"}, false, nil},
		{"empty name", []string{""}, false, nil},
		{"names are case sensitive", []string{"Read"}, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := WebDAVPermissions(tc.values, tc.folder)
			if tc.want == nil {
				require.ErrorAs(t, err, new(errtypes.NotSupported))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want.String(), got.GetPermissions().String())
		})
	}
}
