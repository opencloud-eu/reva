// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package blobstore_test

import (
	"io"
	"os"
	"path/filepath"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	posixblobstore "github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/blobstore"
	posixhelpers "github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/testhelpers"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/node"
)

var _ = Describe("Blobstore with a file replaced by a symlink on disk", func() {
	var (
		env *posixhelpers.TestEnv
		bs  *posixblobstore.Blobstore
		n   *node.Node

		// a file outside of the storage tree that the service user can read, but no
		// user of the storage may reach
		secretPath string
		secretData = []byte("not for the users of the storage")
	)

	// swapInSymlink replaces the file of n, which the storage already knows, with a
	// symlink to secretPath, the way someone with write access to the tree on disk
	// could. The rename keeps the cached id -> path mapping valid.
	swapInSymlink := func() {
		staging := filepath.Join(filepath.Dir(n.InternalPath()), "staging")
		Expect(os.Symlink(secretPath, staging)).To(Succeed())
		Expect(os.Rename(staging, n.InternalPath())).To(Succeed())
	}

	BeforeEach(func() {
		var err error
		env, err = posixhelpers.NewTestEnv(map[string]interface{}{})
		Expect(err).ToNot(HaveOccurred())

		bs, err = posixblobstore.New(env.Root)
		Expect(err).ToNot(HaveOccurred())

		secretPath = filepath.Join(GinkgoT().TempDir(), "secret.txt")
		Expect(os.WriteFile(secretPath, secretData, 0600)).To(Succeed())

		n, err = env.CreateTestFile("blob.bin", "", env.SpaceRootRes.OpaqueId, env.SpaceRootRes.SpaceId, 0)
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		env.Cleanup()
	})

	It("reads a regular file", func() {
		Expect(os.WriteFile(n.InternalPath(), []byte("content"), 0600)).To(Succeed())

		reader, err := bs.Download(n)
		Expect(err).ToNot(HaveOccurred())
		defer func() {
			_ = reader.Close()
		}()
		Expect(io.ReadAll(reader)).To(Equal([]byte("content")))
	})

	It("does not read through the symlink", func() {
		swapInSymlink()

		reader, err := bs.Download(n)
		Expect(err).To(MatchError(syscall.ELOOP))
		Expect(reader).To(BeNil())
	})

	// Upload writes a temp file and renames it over the file, which replaces the symlink
	// instead of writing through it
	DescribeTable("replaces the symlink on upload instead of writing through it",
		func(canUseRenameForUpload bool) {
			bs.SetCanUseRenameForUpload(canUseRenameForUpload)
			swapInSymlink()

			source := filepath.Join(env.Root, "upload-source")
			Expect(os.WriteFile(source, []byte("new content"), 0600)).To(Succeed())
			Expect(bs.Upload(n, source, "")).To(Succeed())

			Expect(os.ReadFile(secretPath)).To(Equal(secretData))
			fi, err := os.Lstat(n.InternalPath())
			Expect(err).ToNot(HaveOccurred())
			Expect(fi.Mode().IsRegular()).To(BeTrue())
			Expect(os.ReadFile(n.InternalPath())).To(Equal([]byte("new content")))
		},
		Entry("when the source is renamed into place", true),
		Entry("when the source is copied into place", false),
	)
})
