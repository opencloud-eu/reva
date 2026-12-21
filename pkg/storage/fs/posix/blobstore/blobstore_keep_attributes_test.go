// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package blobstore_test

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pkg/xattr"

	posixblobstore "github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/blobstore"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/sysxattr"
	posixhelpers "github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/testhelpers"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/metadata"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/node"
	"github.com/rs/zerolog"
)

// https://github.com/opencloud-eu/reva/issues/1153
var _ = Describe("Uploading a new version of a file", func() {
	var (
		env *posixhelpers.TestEnv
		bs  *posixblobstore.Blobstore
		n   *node.Node
	)

	BeforeEach(func() {
		var err error
		env, err = posixhelpers.NewTestEnv(map[string]any{"watch_fs": false})
		Expect(err).ToNot(HaveOccurred())
		logger := zerolog.New(GinkgoWriter)
		bs, err = posixblobstore.New(env.Root, &logger)
		Expect(err).ToNot(HaveOccurred())
		n, err = env.CreateTestFile("file.txt", "", env.SpaceRootRes.OpaqueId, env.SpaceRootRes.SpaceId, 11)
		Expect(err).ToNot(HaveOccurred())
		Expect(os.WriteFile(n.InternalPath(), []byte("old content"), 0600)).To(Succeed())
	})

	AfterEach(func() {
		env.Cleanup()
	})

	upload := func(content string) error {
		source := filepath.Join(env.Root, "upload-source")
		Expect(os.WriteFile(source, []byte(content), 0600)).To(Succeed())
		return bs.Upload(n, source, "")
	}

	DescribeTable("keeps the xattrs, the mode and the owner of the file",
		func(rename bool) {
			bs.SetCanUseRenameForUpload(rename)
			Expect(xattr.Set(n.InternalPath(), "user.custom", []byte("value"))).To(Succeed())
			Expect(os.Chmod(n.InternalPath(), 0640|os.ModeSetgid)).To(Succeed())
			before, err := os.Stat(n.InternalPath())
			Expect(err).ToNot(HaveOccurred())

			Expect(upload("new content")).To(Succeed())

			Expect(os.ReadFile(n.InternalPath())).To(Equal([]byte("new content")))
			Expect(xattr.Get(n.InternalPath(), "user.custom")).To(Equal([]byte("value")))
			after, err := os.Stat(n.InternalPath())
			Expect(err).ToNot(HaveOccurred())
			Expect(after.Mode() & (os.ModePerm | os.ModeSetgid)).To(Equal(0640 | os.ModeSetgid))
			Expect(after.Sys().(*syscall.Stat_t).Uid).To(Equal(before.Sys().(*syscall.Stat_t).Uid))
			Expect(after.Sys().(*syscall.Stat_t).Gid).To(Equal(before.Sys().(*syscall.Stat_t).Gid))
		},
		Entry("when the upload is renamed into place", true),
		Entry("when the upload is copied", false),
	)

	// The node metadata is written to the xattrs of the file, which needs write access to it.
	DescribeTable("refuses a file the service may not write to, before replacing it",
		func(rename bool) {
			if os.Geteuid() == 0 {
				Skip("root may write to any file")
			}
			bs.SetCanUseRenameForUpload(rename)
			Expect(os.Chmod(n.InternalPath(), 0444)).To(Succeed())
			source := filepath.Join(env.Root, "upload-source")

			Expect(upload("new content")).To(MatchError(ContainSubstring("may not write")))

			Expect(os.ReadFile(n.InternalPath())).To(Equal([]byte("old content")))
			Expect(os.ReadFile(source)).To(Equal([]byte("new content")))
		},
		Entry("when the upload is renamed into place", true),
		Entry("when the upload is copied", false),
	)

	// Without faccessat2, the check would only look at the mode bits, and refuse files the service
	// may write to through an ACL entry or its group.
	It("keeps the mode of the file where the kernel can't check write access", func() {
		DeferCleanup(posixblobstore.SetFaccessat2ForTest(func(int, string, uint32, int) error {
			return syscall.ENOSYS
		}))
		Expect(os.Chmod(n.InternalPath(), 0640)).To(Succeed())

		Expect(upload("new content")).To(Succeed())

		after, err := os.Stat(n.InternalPath())
		Expect(err).ToNot(HaveOccurred())
		Expect(after.Mode().Perm()).To(Equal(os.FileMode(0640)))
	})

	// an ACL in the format of the system.posix_acl_* xattrs (version 2, then tag, permissions
	// and id of each entry): the owner rw, the user 12345 rwx, the owning group nothing, the
	// mask rwx, others nothing. The group bits of the mode are then the mask, rwx.
	posixACLWithMask := func(mask uint16) []byte {
		acl := []byte{2, 0, 0, 0}
		for _, e := range []struct {
			tag, perm uint16
			id        uint32
		}{{0x01, 6, 0xffffffff}, {0x02, 7, 12345}, {0x04, 0, 0xffffffff}, {0x10, mask, 0xffffffff}, {0x20, 0, 0xffffffff}} {
			acl = binary.LittleEndian.AppendUint16(acl, e.tag)
			acl = binary.LittleEndian.AppendUint16(acl, e.perm)
			acl = binary.LittleEndian.AppendUint32(acl, e.id)
		}
		return acl
	}
	posixACL := func() []byte { return posixACLWithMask(7) }
	setACL := func(path, name string) {
		err := xattr.Set(path, name, posixACL())
		if errors.Is(err, syscall.ENOTSUP) {
			Skip("the file system doesn't support POSIX ACLs")
		}
		Expect(err).ToNot(HaveOccurred())
	}

	It("keeps the POSIX ACL of the file", func() {
		setACL(n.InternalPath(), sysxattr.POSIXACLAccess)
		before, err := os.Stat(n.InternalPath())
		Expect(err).ToNot(HaveOccurred())

		Expect(upload("new content")).To(Succeed())

		Expect(os.ReadFile(n.InternalPath())).To(Equal([]byte("new content")))
		Expect(xattr.Get(n.InternalPath(), sysxattr.POSIXACLAccess)).To(Equal(posixACL()))
		after, err := os.Stat(n.InternalPath())
		Expect(err).ToNot(HaveOccurred())
		Expect(after.Mode()).To(Equal(before.Mode()))
	})

	It("doesn't give the file the default ACL of the tmp dir", func() {
		bs.SetCanUseRenameForUpload(false)
		tmpDir := filepath.Join(n.SpaceRoot.InternalPath(), posixblobstore.TMPDir)
		Expect(os.MkdirAll(tmpDir, 0700)).To(Succeed())
		setACL(tmpDir, sysxattr.POSIXACLDefault)
		// group bits that would let the inherited entry of the user 12345 through
		Expect(os.Chmod(n.InternalPath(), 0750)).To(Succeed())
		before, err := os.Stat(n.InternalPath())
		Expect(err).ToNot(HaveOccurred())

		Expect(upload("new content")).To(Succeed())

		_, err = xattr.Get(n.InternalPath(), sysxattr.POSIXACLAccess)
		Expect(metadata.IsAttrUnset(err)).To(BeTrue(), "unexpected ACL or error: %v", err)
		after, err := os.Stat(n.InternalPath())
		Expect(err).ToNot(HaveOccurred())
		Expect(after.Mode()).To(Equal(before.Mode()))
	})

	// The id cache can still map the node to its path after a symlink was renamed over it.
	It("refuses to replace a file that was replaced by a symlink", func() {
		outside := filepath.Join(GinkgoT().TempDir(), "outside.txt")
		Expect(os.WriteFile(outside, []byte("outside"), 0600)).To(Succeed())
		Expect(os.Chmod(outside, 0640|os.ModeSetgid)).To(Succeed())
		link := n.InternalPath() + ".link"
		Expect(os.Symlink(outside, link)).To(Succeed())
		Expect(os.Rename(link, n.InternalPath())).To(Succeed())

		Expect(upload("new content")).To(MatchError(ContainSubstring("symlink")))

		target, err := os.Readlink(n.InternalPath())
		Expect(err).ToNot(HaveOccurred())
		Expect(target).To(Equal(outside))
		Expect(os.ReadFile(outside)).To(Equal([]byte("outside")))
	})

	DescribeTable("leaves the upload in place when it fails, to be retried",
		func(rename bool) {
			bs.SetCanUseRenameForUpload(rename)
			outside := filepath.Join(GinkgoT().TempDir(), "outside.txt")
			Expect(os.WriteFile(outside, []byte("outside"), 0600)).To(Succeed())
			link := n.InternalPath() + ".link"
			Expect(os.Symlink(outside, link)).To(Succeed())
			Expect(os.Rename(link, n.InternalPath())).To(Succeed())
			source := filepath.Join(env.Root, "upload-source")

			Expect(upload("new content")).To(MatchError(ContainSubstring("symlink")))

			Expect(os.ReadFile(source)).To(Equal([]byte("new content")))
			Expect(filepath.Join(n.SpaceRoot.InternalPath(), posixblobstore.TMPDir, "upload-source")).ToNot(BeAnExistingFile())
		},
		Entry("when the upload is renamed into place", true),
		Entry("when the upload is copied", false),
	)

	It("doesn't write through a symlink in the tmp dir", func() {
		bs.SetCanUseRenameForUpload(false)
		victim := filepath.Join(GinkgoT().TempDir(), "victim.txt")
		Expect(os.WriteFile(victim, []byte("victim"), 0600)).To(Succeed())
		tmpDir := filepath.Join(n.SpaceRoot.InternalPath(), posixblobstore.TMPDir)
		Expect(os.MkdirAll(tmpDir, 0700)).To(Succeed())
		Expect(os.Symlink(victim, filepath.Join(tmpDir, "upload-source"))).To(Succeed())

		Expect(upload("new content")).ToNot(Succeed())

		Expect(os.ReadFile(victim)).To(Equal([]byte("victim")))
		Expect(os.ReadFile(n.InternalPath())).To(Equal([]byte("old content")))
	})

	Context("when the service may not give the file to its owner", func() {
		var chowns [][2]int

		BeforeEach(func() {
			chowns = nil
		})

		// the owner can't be set, the group can if groupKept
		denyOwner := func(groupKept bool) {
			DeferCleanup(posixblobstore.SetChownForTest(func(f *os.File, uid, gid int) error {
				chowns = append(chowns, [2]int{uid, gid})
				if uid == -1 && groupKept {
					return f.Chown(uid, gid)
				}
				return &os.PathError{Op: "fchown", Path: f.Name(), Err: syscall.EPERM}
			}))
		}

		It("keeps the group of the file", func() {
			denyOwner(true)
			Expect(os.Chmod(n.InternalPath(), 0660)).To(Succeed())
			before, err := os.Stat(n.InternalPath())
			Expect(err).ToNot(HaveOccurred())

			Expect(upload("new content")).To(Succeed())

			after, err := os.Stat(n.InternalPath())
			Expect(err).ToNot(HaveOccurred())
			Expect(after.Mode().Perm()).To(Equal(os.FileMode(0660)))
			Expect(chowns).To(HaveLen(2))
			Expect(chowns[1]).To(Equal([2]int{-1, int(before.Sys().(*syscall.Stat_t).Gid)}))
		})

		It("gives the group no access when it can't keep the group either", func() {
			denyOwner(false)
			Expect(os.Chmod(n.InternalPath(), 0664)).To(Succeed())

			Expect(upload("new content")).To(Succeed())

			after, err := os.Stat(n.InternalPath())
			Expect(err).ToNot(HaveOccurred())
			Expect(after.Mode().Perm()).To(Equal(os.FileMode(0604)))
		})

		// Writing to the file would drop them as well: they were granted to the old content. A
		// chown drops them too, so they could only stay where the file can't be given to its owner
		// or group.
		DescribeTable("drops the bits that make the new content run with other privileges",
			func(mode, kept os.FileMode) {
				denyOwner(false)
				Expect(os.Chmod(n.InternalPath(), mode)).To(Succeed())

				Expect(upload("new content")).To(Succeed())

				after, err := os.Stat(n.InternalPath())
				Expect(err).ToNot(HaveOccurred())
				Expect(after.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)).To(Equal(kept))
			},
			Entry("setuid", 0755|os.ModeSetuid, os.FileMode(0705)),
			Entry("setgid with the execute bit of the group", 0750|os.ModeSetgid, os.FileMode(0700)),
			Entry("not setgid without the execute bit of the group, which marks it for mandatory locking", 0640|os.ModeSetgid, 0600|os.ModeSetgid),
		)

		// The group bits of the mode are the mask of the ACL: clearing them lets no group or named
		// entry grant anything.
		It("keeps the ACL, but lets it grant nothing beyond the owner, when it can't keep the group", func() {
			denyOwner(false)
			setACL(n.InternalPath(), sysxattr.POSIXACLAccess)

			Expect(upload("new content")).To(Succeed())

			Expect(os.ReadFile(n.InternalPath())).To(Equal([]byte("new content")))
			Expect(xattr.Get(n.InternalPath(), sysxattr.POSIXACLAccess)).To(Equal(posixACLWithMask(0)))
			after, err := os.Stat(n.InternalPath())
			Expect(err).ToNot(HaveOccurred())
			Expect(after.Mode().Perm()).To(Equal(os.FileMode(0600)))
		})
	})

	It("leaves the file to its owner only when it can't keep the ACL", func() {
		setACL(n.InternalPath(), sysxattr.POSIXACLAccess)
		DeferCleanup(posixblobstore.SetFSetXattrForTest(func(f *os.File, name string, value []byte) error {
			if name == sysxattr.POSIXACLAccess {
				return &os.PathError{Op: "fsetxattr", Path: f.Name(), Err: syscall.EPERM}
			}
			return xattr.FSet(f, name, value)
		}))

		Expect(upload("new content")).To(Succeed())

		Expect(os.ReadFile(n.InternalPath())).To(Equal([]byte("new content")))
		_, err := xattr.Get(n.InternalPath(), sysxattr.POSIXACLAccess)
		Expect(metadata.IsAttrUnset(err)).To(BeTrue(), "unexpected ACL or error: %v", err)
		after, err := os.Stat(n.InternalPath())
		Expect(err).ToNot(HaveOccurred())
		Expect(after.Mode().Perm()).To(Equal(os.FileMode(0600)))
	})

	// The owner bits of the file it replaces then apply to the service, which needs to write the node
	// metadata after the rename: it may write to the file, but e.g. through its group.
	It("lets the service write to the file it leaves to its owner only", func() {
		setACL(n.InternalPath(), sysxattr.POSIXACLAccess)
		DeferCleanup(posixblobstore.SetFSetXattrForTest(func(f *os.File, name string, value []byte) error {
			if name == sysxattr.POSIXACLAccess {
				return &os.PathError{Op: "fsetxattr", Path: f.Name(), Err: syscall.EPERM}
			}
			return xattr.FSet(f, name, value)
		}))
		// as for a file of someone else, which the service may write to through its group
		DeferCleanup(posixblobstore.SetFaccessat2ForTest(func(int, string, uint32, int) error { return nil }))
		Expect(os.Chmod(n.InternalPath(), 0460)).To(Succeed())

		Expect(upload("new content")).To(Succeed())

		after, err := os.Stat(n.InternalPath())
		Expect(err).ToNot(HaveOccurred())
		Expect(after.Mode().Perm()).To(Equal(os.FileMode(0600)))
	})

	// Once the file belonged to someone else, leaving it to its owner only could take privileges
	// the service doesn't have.
	It("doesn't give the file to its owner when it can't keep the ACL", func() {
		setACL(n.InternalPath(), sysxattr.POSIXACLAccess)
		DeferCleanup(posixblobstore.SetFSetXattrForTest(func(f *os.File, name string, value []byte) error {
			if name == sysxattr.POSIXACLAccess {
				return &os.PathError{Op: "fsetxattr", Path: f.Name(), Err: syscall.EPERM}
			}
			return xattr.FSet(f, name, value)
		}))
		chowned := false
		DeferCleanup(posixblobstore.SetChownForTest(func(f *os.File, uid, gid int) error {
			chowned = true
			return f.Chown(uid, gid)
		}))

		Expect(upload("new content")).To(Succeed())

		Expect(chowned).To(BeFalse())
	})
})
