// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package share

import (
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
)

// WebdavPermissions returns the rights of the first WebDAV access method, or
// nil when the share has none. The position of the method in the list does not
// matter: only the WebDAV method grants WebDAV rights.
func WebdavPermissions(ams []*ocm.AccessMethod) *provider.ResourcePermissions {
	for _, am := range ams {
		if perms := am.GetWebdavOptions().GetPermissions(); perms != nil {
			return perms
		}
	}
	return nil
}
