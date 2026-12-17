// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"errors"
	"os"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pkg/xattr"
	"github.com/rs/zerolog"

	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/blobstore"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/options"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/sysxattr"
)

// keepFails fails to keep the ACL, as KeepFileAttributes does where it can't be copied
func keepFails(_ string, temp *os.File, _ *zerolog.Logger) error {
	return &xattr.Error{Op: "xattr.fsetxattr", Path: temp.Name(), Name: sysxattr.POSIXACLAccess, Err: syscall.EPERM}
}

// aclCheckFailure is part of the error of a failed ACL check
const aclCheckFailure = "could not copy the ACL, mode and xattrs of a file to another"

var _ = Describe("checkACLCopy", func() {
	var (
		dir string
		t   *Tree
	)

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		nop := zerolog.Nop()
		t = &Tree{log: &nop}
	})

	// the files the check creates, which it must remove again
	leftovers := func() []string {
		entries, err := os.ReadDir(dir)
		Expect(err).ToNot(HaveOccurred())
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}

	posixACLSupported := func() bool {
		f, err := os.CreateTemp(dir, "probe-")
		Expect(err).ToNot(HaveOccurred())
		Expect(f.Close()).To(Succeed())
		defer func() { _ = os.Remove(f.Name()) }()
		err = xattr.Set(f.Name(), sysxattr.POSIXACLAccess, posixACLForUser(uint32(os.Geteuid())))
		if errors.Is(err, syscall.ENOTSUP) {
			return false
		}
		Expect(err).ToNot(HaveOccurred())
		return true
	}

	It("passes where ACLs can be copied", func() {
		if !posixACLSupported() {
			Skip("the file system doesn't support POSIX ACLs")
		}
		Expect(t.checkACLCopy(dir, xattr.Set, blobstore.KeepFileAttributes)).To(Succeed())
		Expect(leftovers()).To(BeEmpty())
	})

	It("passes where the file system has no ACLs", func() {
		noACLs := func(path, name string, value []byte) error {
			if name == sysxattr.POSIXACLAccess {
				return &xattr.Error{Op: "xattr.set", Path: path, Name: name, Err: syscall.ENOTSUP}
			}
			return xattr.Set(path, name, value)
		}
		Expect(t.checkACLCopy(dir, noACLs, blobstore.KeepFileAttributes)).To(Succeed())
		Expect(leftovers()).To(BeEmpty())
	})

	It("fails where an ACL can't be copied", func() {
		if !posixACLSupported() {
			Skip("the file system doesn't support POSIX ACLs")
		}
		err := t.checkACLCopy(dir, xattr.Set, keepFails)
		Expect(err).To(MatchError(ContainSubstring(aclCheckFailure)))
		Expect(errors.Is(err, syscall.EPERM)).To(BeTrue())
		Expect(leftovers()).To(BeEmpty())
	})

	It("passes where the test ACL can't be set, as it can't tell then", func() {
		setFails := func(path, name string, value []byte) error {
			if name == sysxattr.POSIXACLAccess {
				return &xattr.Error{Op: "xattr.set", Path: path, Name: name, Err: syscall.EINVAL}
			}
			return xattr.Set(path, name, value)
		}
		Expect(t.checkACLCopy(dir, setFails, blobstore.KeepFileAttributes)).To(Succeed())
		Expect(leftovers()).To(BeEmpty())
	})
})

var _ = Describe("checkACLs", func() {
	var (
		dir  string
		logs *bytes.Buffer
		t    *Tree
		// the test ACL on the source "can be set" even where the file system has none
		aclSet = func(path, name string, value []byte) error {
			if name == sysxattr.POSIXACLAccess {
				return nil
			}
			return xattr.Set(path, name, value)
		}
	)

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		logs = &bytes.Buffer{}
		log := zerolog.New(logs)
		t = &Tree{log: &log, options: &options.Options{}}
	})

	It("refuses to start where the ACL check fails, with require_atomic_restore", func() {
		t.options.RequireAtomicRestore = true
		err := t.checkACLs(dir, aclSet, keepFails)
		Expect(err).To(MatchError(ContainSubstring(aclCheckFailure)))
		Expect(logs.String()).To(BeEmpty())
	})

	It("only logs a warning where the ACL check fails", func() {
		Expect(t.checkACLs(dir, aclSet, keepFails)).To(Succeed())
		Expect(logs.String()).To(ContainSubstring(`"level":"warn"`))
		Expect(logs.String()).To(ContainSubstring(aclCheckFailure))
	})

	It("logs nothing where the ACL check passes", func() {
		noACLs := func(path, name string, value []byte) error {
			return &xattr.Error{Op: "xattr.set", Path: path, Name: name, Err: syscall.ENOTSUP}
		}
		Expect(t.checkACLs(dir, noACLs, blobstore.KeepFileAttributes)).To(Succeed())
		Expect(logs.String()).To(BeEmpty())
	})
})
