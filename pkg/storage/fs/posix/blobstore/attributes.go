// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package blobstore

import (
	"fmt"
	"os"
	"strings"
	"syscall"

	"github.com/pkg/errors"
	"github.com/pkg/xattr"
	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"

	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/sysxattr"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/metadata"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/metadata/prefixes"
)

// isContentBoundAttr tells whether the xattr was granted to, or computed from, the content of a
// file, and would be wrong for any other content.
func isContentBoundAttr(name string) bool {
	switch name {
	case sysxattr.Capability, sysxattr.IMA, sysxattr.EVM:
		return true
	}
	return false
}

// isACLAttr tells whether the xattr holds the ACL of a file, i.e. who may access it. The SACL of
// NFSv4.1 (system.nfs4_sacl) only controls auditing, so it isn't one of them.
func isACLAttr(name string) bool {
	switch name {
	case sysxattr.POSIXACLAccess, sysxattr.NFS4ACL, sysxattr.NFS4DACL:
		return true
	}
	return false
}

// ErrACLNotKept is returned by KeepFileAttributes when the new file didn't get the ACL of the
// target. Everything else is kept then. Check for it with errors.Is: the restore of a revision then
// writes into the target instead (see the option require_atomic_restore), and the upload of a new
// version makes the new file accessible to its owner only.
var ErrACLNotKept = errors.New("could not keep the ACL of the file")

// chown is (*os.File).Chown, replaced in tests
var chown = (*os.File).Chown

// fsetXattr is xattr.FSet, replaced in tests
var fsetXattr = xattr.FSet

// KeepFileAttributes gives the file temp what the file target has besides its content: its owner,
// its mode and all its xattrs, i.e. the node metadata, the ACL and the xattrs of other tools (e.g.
// Samba's user.DOSATTRIB). Call it before renaming temp over target, so that the new file only
// replaces the content of target, and who may access it through the file system stays the same.
// The node metadata (user.oc.*) temp has already is newer than the one of target and is kept: set
// it, and the times, before, as setting them can need the ownership of the file, which ends here.
//
// It refuses a target the service may not write to: it couldn't write the node metadata of the new
// file either. Only where the kernel has faccessat2: the check needs the ACL and the fsuid and fsgid.
//
// It doesn't keep what writing new content to target would drop: the setuid bit, the setgid bit
// where it makes the file run with its group, the file capabilities, and the IMA and EVM
// xattrs (which only root can set). Those were granted to, or computed from, the content target
// had, not the new one.
//
// target is opened without following a symlink: it can have been replaced on disk by one (renamed
// over it) while the id cache still maps the node to its path, and following it would copy the
// owner, the mode, the ACL and the node metadata of whatever it points to, possibly a file outside
// of the storage. It must be a regular file, as temp. When target doesn't exist, the error
// satisfies errors.Is(err, os.ErrNotExist).
//
// The POSIX ACL temp inherited from the default ACL of its directory is dropped first: a target
// without an ACL must not get one. It fails when it can't keep an xattr of the node metadata, or
// the ACL of target (ErrACLNotKept), and then leaves temp to the service; an owner or other xattrs
// it can't keep are only logged. When
// it can't keep the group of target, the group bits of the mode are cleared, as they would apply
// to another group. With a POSIX ACL, they are its mask, so its group and named entries then grant
// nothing either; on NFSv4, the server adapts the ACL to the mode the same way.
func KeepFileAttributes(target string, temp *os.File, log *zerolog.Logger) error {
	return keepFileAttributes(target, temp, log, true)
}

// keepFileAttributes is KeepFileAttributes, which keeps the xattrs of other tools only with
// otherXattrs. Uploads don't keep them yet.
func keepFileAttributes(target string, temp *os.File, log *zerolog.Logger, otherXattrs bool) error {
	tempInfo, err := temp.Stat()
	if err != nil {
		return err
	}
	if !tempInfo.Mode().IsRegular() {
		return errors.Errorf("the temp file %s is not a regular file but %s", temp.Name(), tempInfo.Mode().Type())
	}

	// O_NOFOLLOW refuses a symlink, O_NONBLOCK keeps a FIFO in its place from blocking the open
	// (it doesn't change anything for a regular file). Everything is read through this handle,
	// all from the same file.
	tf, err := os.OpenFile(target, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return errors.Wrap(err, "the file was replaced by a symlink")
	}
	if err != nil {
		return err
	}
	defer func() { _ = tf.Close() }()
	fi, err := tf.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.Errorf("%s is not a regular file but %s", target, fi.Mode().Type())
	}

	// The node metadata of the new file is written to its xattrs after the rename, which needs
	// write access to it, as the new file gets the mode, the ACL and the owner of target. A target
	// the service may not write is not supported by posix: refuse it before it is replaced, rather
	// than failing once it is.
	// Only faccessat2 checks it as the kernel does when writing, with the ACL and the fsuid and fsgid
	// the service writes with. Where it's missing (Linux before 5.8, or a seccomp profile that
	// doesn't allow it, which returns EPERM), unix.Faccessat would check the mode bits only and
	// refuse files the service may write to through an ACL entry or its group: skip the check
	// there, a target the service may not write to then fails after the rename, as it did before.
	switch err := faccessat2(unix.AT_FDCWD, target, unix.W_OK, unix.AT_EACCESS|unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
	case errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EPERM):
		log.Debug().Err(err).Str("target", target).Msg("could not check whether the service may write to the file")
	default:
		return errors.Wrapf(err, "the service may not write to %s, which it needs to for the metadata of the file", target)
	}

	if err := xattr.FRemove(temp, sysxattr.POSIXACLAccess); err != nil &&
		!metadata.IsAttrUnset(err) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}

	tempNames, err := xattr.FList(temp)
	if err != nil {
		return err
	}
	newer := map[string]bool{}
	for _, name := range tempNames {
		if strings.HasPrefix(name, prefixes.OcPrefix) {
			newer[name] = true
		}
	}
	names, err := xattr.FList(tf)
	if err != nil {
		return err
	}
	// The xattrs before the mode: setting a user.* xattr needs write permission, which the mode of
	// a read-only target doesn't give, while temp is still writable by the service that created
	// it. Then the mode, then the ACL, which updates the group bits of the mode the same way it did
	// on the target. The owner last: once the file belongs to someone else, changing it can need
	// privileges the service doesn't have.
	var aclNames []string
	for _, name := range names {
		switch {
		case isContentBoundAttr(name) || newer[name]:
		case isACLAttr(name):
			aclNames = append(aclNames, name)
		case !otherXattrs && !strings.HasPrefix(name, prefixes.OcPrefix):
		default:
			if err := keepXattr(tf, temp, target, name, log); err != nil {
				return err
			}
		}
	}

	mode := keptMode(fi.Mode())
	if err := temp.Chmod(mode); err != nil {
		return err
	}

	var aclErr error
	for _, name := range aclNames {
		value, err := xattr.FGet(tf, name)
		if metadata.IsAttrUnset(err) {
			// removed since the list was read, e.g. by a concurrent setfacl -b: nothing to keep
			continue
		}
		if err == nil {
			err = fsetXattr(temp, name, value)
		}
		if err != nil {
			// Without its ACL, the new file would have the mode of the target, and on NFS the ACL
			// it inherited from its directory, which can grant more than the ACL of the target did
			// (for a POSIX ACL, the group bits of the mode hold its mask).
			aclErr = errors.Wrapf(err, "could not set %s", name)
		}
	}

	// Without its ACL, the new file stays the service's: an upload then leaves it to its owner
	// only, which takes privileges once it belongs to someone else, and a restore throws it away.
	if aclErr != nil {
		return fmt.Errorf("%w: %w", ErrACLNotKept, aclErr)
	}

	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if err := keepOwner(temp, int(st.Uid), int(st.Gid), mode, log); err != nil {
			return err
		}
	}
	return nil
}

// keepXattr gives temp the xattr name of target, read from tf. It fails only for the node metadata
// (user.oc.*): other xattrs it can't keep are only logged.
func keepXattr(tf, temp *os.File, target, name string, log *zerolog.Logger) error {
	value, err := xattr.FGet(tf, name)
	if metadata.IsAttrUnset(err) {
		// removed since the list was read: nothing to keep
		return nil
	}
	if err == nil {
		err = fsetXattr(temp, name, value)
	}
	switch {
	case err == nil:
		return nil
	case strings.HasPrefix(name, prefixes.OcPrefix):
		return err
	default:
		// e.g. security.*, trusted.* or system.nfs4_sacl can need privileges we don't have
		log.Warn().Err(err).Str("target", target).Str("xattr", name).Msg("could not keep an xattr of the file")
		return nil
	}
}

// keptMode is the mode of target that the new file gets: without what writing new content to
// target drops, the setuid bit, and the setgid bit where the execute bit of the group makes the
// file run with its group (without it, it marks the file for mandatory locking).
func keptMode(m os.FileMode) os.FileMode {
	kept := m & (os.ModePerm | os.ModeSetgid | os.ModeSticky)
	if kept&0o010 != 0 {
		kept &^= os.ModeSetgid
	}
	return kept
}

// keepOwner gives temp the owner uid and the group gid. A service that may not give away files
// still may set a group it is a member of. When it can't keep the group either, the group bits of
// mode are cleared: they would apply to the group of the service.
//
// When it can't keep the owner, the service stays the owner of the new file, and the owner bits of
// mode apply to it instead of the group, other or ACL entries that let it write to the target:
// they get read and write access, which the service needs for the node metadata, and which it had
// already (KeepFileAttributes refuses a target the service may not write to).
func keepOwner(temp *os.File, uid, gid int, mode os.FileMode, log *zerolog.Logger) error {
	err := chown(temp, uid, gid)
	if err == nil {
		return nil
	}
	log.Warn().Err(err).Str("file", temp.Name()).Msg("could not keep the owner of the file")
	mode |= 0o600
	err = chown(temp, -1, gid)
	if err == nil {
		return temp.Chmod(mode)
	}
	log.Warn().Err(err).Str("file", temp.Name()).Msg("could not keep the group of the file, it gets no access")
	return temp.Chmod(mode &^ 0o070)
}

// restrictToOwner leaves only the owner of temp access to it, for a new file that couldn't keep
// the ACL of the file it replaces: it then has the ACL temp inherited from its directory, or none,
// and the group bits of the mode would no longer be the mask of the ACL. temp belongs to the
// service then, which gets read and write access: it needs it for the node metadata, and could
// write to the file it replaces, through its group or the ACL, where the owner bits of the mode
// it kept don't allow it.
func restrictToOwner(temp *os.File) error {
	if err := xattr.FRemove(temp, sysxattr.POSIXACLAccess); err != nil &&
		!metadata.IsAttrUnset(err) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	fi, err := temp.Stat()
	if err != nil {
		return err
	}
	// on NFSv4, the server adapts the ACL to the new mode
	return temp.Chmod(fi.Mode()&0o700 | 0o600)
}
