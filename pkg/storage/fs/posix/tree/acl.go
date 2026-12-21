// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"encoding/binary"
	"os"
	"syscall"

	"github.com/pkg/errors"
	"github.com/rs/zerolog"

	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/sysxattr"
)

// keepFileAttributes is blobstore.KeepFileAttributes, other functions are only for tests
type keepFileAttributes func(target string, temp *os.File, log *zerolog.Logger) error

// checkACLs runs checkACLCopy on dir. With the option require_atomic_restore, a failure is
// returned, so that the service refuses to start, rather than failing every restore and every
// rollback of an upload. Without it, a failure is only logged.
func (t *Tree) checkACLs(dir string, set func(path, name string, value []byte) error, keep keepFileAttributes) error {
	err := t.checkACLCopy(dir, set, keep)
	if err == nil || t.options.RequireAtomicRestore {
		return err
	}
	t.log.Warn().Err(err).Str("path", dir).Msg("the ACL check failed, starting anyway as require_atomic_restore isn't set")
	return nil
}

// aclCopyFailureConsequences says what happens to a file whose ACL can't be copied
const aclCopyFailureConsequences = "restoring versions and rolling back uploads write into the files whose ACL can't be copied, which isn't atomic (with require_atomic_restore, they abort), and new versions uploaded of them are only accessible to their owner"

// checkACLCopy checks that the ACL of a file can be copied to another file, as the upload of a new
// version and the restore of a revision do when they replace a file with a new one: it copies it
// with blobstore.KeepFileAttributes, as they do. When they can't keep the ACL of the file, the
// restore writes into the file itself instead, which isn't atomic, or aborts with the option
// require_atomic_restore, and so does the rollback of an upload, whose node then stays marked as
// processing. The upload makes the new version accessible to its owner only.
//
// It only checks the dir, usually the root of the storage, not spaces on other mounts below it.
// And it can't catch the failures that depend on the ACL of the file itself, e.g. entries for
// users that an NFS server with ID mapping can't map anymore: for those, the restore aborts.
//
// set is xattr.Set, keep is blobstore.KeepFileAttributes, other functions are only for tests.
func (t *Tree) checkACLCopy(dir string, set func(path, name string, value []byte) error, keep keepFileAttributes) error {
	src, err := createACLCheckFile(dir, "posixfs-acl-check-src-")
	if err != nil {
		return err
	}
	defer t.removeACLCheckFile(src)
	dst, err := createACLCheckFile(dir, "posixfs-acl-check-dst-")
	if err != nil {
		return err
	}
	defer t.removeACLCheckFile(dst)

	// A POSIX ACL with more than the minimal entries, which only mirror the mode: an entry for a
	// named user (the service itself, as any user would do) and the mask that comes with it.
	// ENOTSUP: no POSIX ACLs on this file system, so there are none to copy. Another error only
	// says that this ACL can't be set, e.g. because the uid of the service isn't mapped in its user
	// namespace, not that the ACLs of files can't be copied: the check can't tell then. On an NFSv4
	// mount, the file has the NFSv4 ACL the NFS client shows on a new file, which is copied as well:
	// a named principal would need the server to map it, which depends on the setup rather than on
	// the file system.
	err = set(src, sysxattr.POSIXACLAccess, posixACLForUser(uint32(os.Geteuid())))
	switch {
	case errors.Is(err, syscall.ENOTSUP):
	case err != nil:
		t.log.Warn().Err(err).Str("path", dir).Msg("could not set a POSIX ACL on a test file, so it can't be checked whether ACLs can be copied: " + aclCopyFailureConsequences)
	}

	f, err := os.OpenFile(dst, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return errors.Wrap(err, "could not open the file to check the ACLs")
	}
	defer func() { _ = f.Close() }()
	if err := keep(src, f, t.log); err != nil {
		return errors.Wrap(err, "could not copy the ACL, mode and xattrs of a file to another, as restores and uploads do: "+aclCopyFailureConsequences)
	}
	return nil
}

func createACLCheckFile(dir, pattern string) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", errors.Wrap(err, "could not create a file to check the ACLs")
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", errors.Wrap(err, "could not close the file to check the ACLs")
	}
	return f.Name(), nil
}

func (t *Tree) removeACLCheckFile(path string) {
	if err := os.Remove(path); err != nil {
		t.log.Error().Err(err).Str("path", path).Msg("could not remove the file to check the ACLs")
	}
}

// posixACLForUser returns a POSIX ACL, in the format of the system.posix_acl_access xattr
// (version 2, then tag, permissions and id of each entry, sorted by tag): the owner rw, the user
// uid rw, the owning group nothing, the mask rw, others nothing.
func posixACLForUser(uid uint32) []byte {
	const (
		userObj  = 0x01
		user     = 0x02
		groupObj = 0x04
		mask     = 0x10
		other    = 0x20
		noID     = 0xffffffff
	)
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range []struct {
		tag, perm uint16
		id        uint32
	}{{userObj, 6, noID}, {user, 6, uid}, {groupObj, 0, noID}, {mask, 6, noID}, {other, 0, noID}} {
		acl = binary.LittleEndian.AppendUint16(acl, e.tag)
		acl = binary.LittleEndian.AppendUint16(acl, e.perm)
		acl = binary.LittleEndian.AppendUint32(acl, e.id)
	}
	return acl
}
