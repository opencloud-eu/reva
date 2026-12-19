// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package share

import (
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
)

// WebDAVPermissions decodes the permission names of an OCM WebDAV protocol
// into the rights of a received share. The same rules apply when a share is
// created and when a notice edits it, for a file and for a folder:
//
//   - read: view and download.
//   - update: overwrite. On a file this is the only write right it grants.
//   - create: new children. Only a folder has any.
//   - write: the coarse right; on a folder it also moves and deletes.
//
// A folder upload can both create and overwrite files, so on a folder "create"
// and "update" are only accepted together (or as "write"). Any other name, and
// any set that the rights cannot represent, is errtypes.NotSupported. An empty
// list decodes to no rights.
func WebDAVPermissions(values []string, folder bool) (*ocm.SharePermissions, error) {
	p := &provider.ResourcePermissions{}
	var write, create, update bool
	for _, permission := range values {
		switch permission {
		case "read":
			p.GetPath = true
			p.GetQuota = true
			p.InitiateFileDownload = true
			p.ListContainer = true
			p.ListRecycle = true
			p.Stat = true
		case "write":
			write = true
		case "create":
			create = true
		case "update":
			update = true
		default:
			return nil, errtypes.NotSupported("OCM permission is not supported")
		}
	}
	if (!folder && create) || (folder && !write && create != update) {
		return nil, errtypes.NotSupported("OCM create and update rights are not representable")
	}
	p.InitiateFileUpload = write || update
	p.RestoreRecycleItem = write
	p.CreateContainer = folder && (write || create)
	p.Move = folder && write
	p.Delete = folder && write
	return &ocm.SharePermissions{Permissions: p}, nil
}
