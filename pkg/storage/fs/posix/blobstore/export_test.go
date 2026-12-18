// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package blobstore

import "os"

// SetCanUseRenameForUpload is a test-only seam that forces the upload code path.
// When set to false, Upload uses the copy-with-periodic-sync fallback instead of
// renaming the source into place.
func (bs *Blobstore) SetCanUseRenameForUpload(v bool) {
	bs.canUseRenameForUpload = v
}

// SetChownForTest replaces how KeepFileAttributes sets the owner of the new file, e.g. to fail as
// it does for a service that may not give away files. It returns a function that restores it.
func SetChownForTest(f func(file *os.File, uid, gid int) error) func() {
	previous := chown
	chown = f
	return func() { chown = previous }
}

// SetFaccessat2ForTest replaces how KeepFileAttributes checks that the service may write to the
// file, e.g. to fail as on a kernel without faccessat2. It returns a function that restores it.
func SetFaccessat2ForTest(f func(dirfd int, path string, mode uint32, flags int) error) func() {
	previous := faccessat2
	faccessat2 = f
	return func() { faccessat2 = previous }
}

// SetFSetXattrForTest replaces how KeepFileAttributes sets an xattr on the new file, e.g. to fail
// for the ACL. It returns a function that restores it.
func SetFSetXattrForTest(f func(file *os.File, name string, value []byte) error) func() {
	previous := fsetXattr
	fsetXattr = f
	return func() { fsetXattr = previous }
}
