// Copyright 2018-2021 CERN
// Copyright 2025 OpenCloud GmbH <mail@opencloud.eu>
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may obtain a copy of this license at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization.

package decomposedfs_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/storage"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/metadata/prefixes"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/node"
	helpers "github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/testhelpers"
	"github.com/stretchr/testify/mock"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("DeleteRevision", func() {
	var (
		env     *helpers.DecomposedTestEnv
		file    *node.Node
		fileRef *provider.Reference
	)

	// the 2024-01-01 revision captures "orig-blobid", the 2024-06-01 revision
	// captures "second-blobid" and the node is left with "bad-blobid",
	// simulating a stuck upload
	const (
		rev1 = "2024-01-01T00:00:00Z"
		rev2 = "2024-06-01T00:00:00Z"
	)

	BeforeEach(func() {
		var err error
		env, err = helpers.NewTestEnv(nil)
		Expect(err).ToNot(HaveOccurred())

		dir1, err := env.Lookup.NodeFromResource(env.Ctx, &provider.Reference{
			ResourceId: env.SpaceRootRes,
			Path:       "/dir1",
		})
		Expect(err).ToNot(HaveOccurred())

		file, err = env.CreateTestFile("delrev-file", "orig-blobid", dir1.ID, dir1.SpaceID, 1234)
		Expect(err).ToNot(HaveOccurred())
		fileRef = &provider.Reference{
			ResourceId: env.SpaceRootRes,
			Path:       "/dir1/delrev-file",
		}

		_, err = env.Tree.CreateRevision(env.Ctx, file, rev1)
		Expect(err).ToNot(HaveOccurred())

		file.BlobID = "second-blobid"
		file.Blobsize = 2000
		Expect(file.SetXattrs(file.NodeMetadata(env.Ctx))).To(Succeed())

		_, err = env.Tree.CreateRevision(env.Ctx, file, rev2)
		Expect(err).ToNot(HaveOccurred())

		file.BlobID = "bad-blobid"
		file.Blobsize = 42
		Expect(file.SetXattrs(file.NodeMetadata(env.Ctx))).To(Succeed())
	})

	AfterEach(func() {
		if env != nil {
			env.Cleanup()
		}
	})

	allowDeletePermissions := func() {
		env.Permissions.On("AssemblePermissions", mock.Anything, mock.Anything).Unset()
		env.Permissions.On("AssemblePermissions", mock.Anything, mock.Anything).Return(&provider.ResourcePermissions{
			Stat:               true,
			RestoreFileVersion: true,
		}, nil)
	}

	It("deletes the revision's own blob, not the node's current blob", func() {
		allowDeletePermissions()
		var deleted []string
		env.Blobstore.On("Delete", mock.Anything).Run(func(args mock.Arguments) {
			deleted = append(deleted, args.Get(0).(*node.Node).BlobID)
		}).Return(nil)

		err := env.Fs.DeleteRevision(env.Ctx, fileRef, file.ID+node.RevisionIDDelimiter+rev1)
		Expect(err).ToNot(HaveOccurred())

		// the deleted revision file is gone, the later revision survives
		_, statErr := os.Stat(env.Lookup.VersionPath(file.SpaceID, file.ID, rev1))
		Expect(os.IsNotExist(statErr)).To(BeTrue())
		_, statErr = os.Stat(env.Lookup.VersionPath(file.SpaceID, file.ID, rev2))
		Expect(statErr).ToNot(HaveOccurred())

		// the node's current content is untouched
		restored, err := env.Lookup.NodeFromResource(env.Ctx, fileRef)
		Expect(err).ToNot(HaveOccurred())
		Expect(restored.BlobID).To(Equal("bad-blobid"))
		Expect(restored.Blobsize).To(Equal(int64(42)))

		// only the revision's own blob was deleted
		Expect(deleted).To(Equal([]string{"orig-blobid"}))
	})

	It("is a no-op when the revision does not exist", func() {
		allowDeletePermissions()

		err := env.Fs.DeleteRevision(env.Ctx, fileRef, file.ID+node.RevisionIDDelimiter+"2023-01-01T00:00:00Z")
		Expect(err).ToNot(HaveOccurred())

		restored, err := env.Lookup.NodeFromResource(env.Ctx, fileRef)
		Expect(err).ToNot(HaveOccurred())
		Expect(restored.BlobID).To(Equal("bad-blobid"))
		_, statErr := os.Stat(env.Lookup.VersionPath(file.SpaceID, file.ID, rev1))
		Expect(statErr).ToNot(HaveOccurred())
		_, statErr = os.Stat(env.Lookup.VersionPath(file.SpaceID, file.ID, rev2))
		Expect(statErr).ToNot(HaveOccurred())
	})

	It("does not unmark a stuck node when deleting an older revision", func() {
		allowDeletePermissions()
		env.Blobstore.On("Delete", mock.Anything).Return(nil)

		Expect(file.SetXattr(env.Ctx, prefixes.StatusPrefix, []byte(node.ProcessingStatus+"upload-1"))).To(Succeed())
		Expect(file.IsProcessing(env.Ctx)).To(BeTrue())

		err := env.Fs.DeleteRevision(env.Ctx, fileRef, file.ID+node.RevisionIDDelimiter+rev1)
		Expect(err).ToNot(HaveOccurred())

		restored, err := env.Lookup.NodeFromResource(env.Ctx, fileRef)
		Expect(err).ToNot(HaveOccurred())
		Expect(restored.BlobID).To(Equal("bad-blobid"))
		Expect(restored.IsProcessing(env.Ctx)).To(BeTrue())
		_, statErr := os.Stat(env.Lookup.VersionPath(file.SpaceID, file.ID, rev2))
		Expect(statErr).ToNot(HaveOccurred())
	})
})

var _ = Describe("a revision deleted by another process", func() {
	var (
		env     *helpers.DecomposedTestEnv
		file    *node.Node
		fileRef *provider.Reference
	)

	// the 2024-01-01 revision captures "orig-blobid", the 2024-06-01 revision
	// captures "second-blobid", and the node holds "current-blobid"
	const (
		rev1 = "2024-01-01T00:00:00Z"
		rev2 = "2024-06-01T00:00:00Z"
	)

	BeforeEach(func() {
		var err error
		env, err = helpers.NewTestEnv(nil)
		Expect(err).ToNot(HaveOccurred())

		dir1, err := env.Lookup.NodeFromResource(env.Ctx, &provider.Reference{
			ResourceId: env.SpaceRootRes,
			Path:       "/dir1",
		})
		Expect(err).ToNot(HaveOccurred())

		file, err = env.CreateTestFile("stalerev-file", "orig-blobid", dir1.ID, dir1.SpaceID, 1234)
		Expect(err).ToNot(HaveOccurred())
		fileRef = &provider.Reference{
			ResourceId: env.SpaceRootRes,
			Path:       "/dir1/stalerev-file",
		}

		_, err = env.Tree.CreateRevision(env.Ctx, file, rev1)
		Expect(err).ToNot(HaveOccurred())

		file.BlobID = "second-blobid"
		file.Blobsize = 2000
		Expect(file.SetXattrs(file.NodeMetadata(env.Ctx))).To(Succeed())

		_, err = env.Tree.CreateRevision(env.Ctx, file, rev2)
		Expect(err).ToNot(HaveOccurred())

		file.BlobID = "current-blobid"
		file.Blobsize = 3000
		Expect(file.SetXattrs(file.NodeMetadata(env.Ctx))).To(Succeed())

		env.Permissions.On("AssemblePermissions", mock.Anything, mock.Anything).Unset()
		env.Permissions.On("AssemblePermissions", mock.Anything, mock.Anything).Return(&provider.ResourcePermissions{
			Stat:                 true,
			ListFileVersions:     true,
			InitiateFileDownload: true,
			RestoreFileVersion:   true,
		}, nil)

		// Delete rev1 the way another process does, e.g. `opencloud storage-users
		// revisions cleanup`: its files are gone, but this process's metadata cache
		// still has its entry, from reading it before (as listing the versions does).
		revNode := node.NewBaseNode(file.SpaceID, file.ID+node.RevisionIDDelimiter+rev1, env.Lookup)
		_, err = env.Lookup.MetadataBackend().All(env.Ctx, revNode)
		Expect(err).ToNot(HaveOccurred())
		Expect(os.Remove(revNode.InternalPath())).To(Succeed())
		Expect(os.Remove(env.Lookup.MetadataBackend().MetadataPath(revNode))).To(Succeed())
	})

	AfterEach(func() {
		if env != nil {
			env.Cleanup()
		}
	})

	revisionFiles := func() []string {
		paths, err := filepath.Glob(env.Lookup.VersionPath(file.SpaceID, file.ID, "*"))
		Expect(err).ToNot(HaveOccurred())
		var revisions []string
		for _, p := range paths {
			if !strings.HasSuffix(p, ".mpk") && !strings.HasSuffix(p, ".mlock") {
				revisions = append(revisions, filepath.Base(p))
			}
		}
		return revisions
	}

	It("is not restored, and the node keeps its content", func() {
		_, err := env.Fs.RestoreRevision(env.Ctx, fileRef, file.ID+node.RevisionIDDelimiter+rev1)
		_, notFound := err.(errtypes.IsNotFound)
		Expect(notFound).To(BeTrue(), "expected a not found error, got %v", err)

		// the node still points to its own blob, not to the deleted revision's
		restored, err := env.Lookup.NodeFromResource(env.Ctx, fileRef)
		Expect(err).ToNot(HaveOccurred())
		Expect(restored.BlobID).To(Equal("current-blobid"))
		Expect(restored.Blobsize).To(Equal(int64(3000)))

		// and the failed restore left no revision of the current content behind
		Expect(revisionFiles()).To(ConsistOf(filepath.Base(env.Lookup.VersionPath(file.SpaceID, file.ID, rev2))))
	})

	It("is not downloaded", func() {
		env.Blobstore.On("Download", mock.Anything).Return(nil, errors.New("the blob was deleted")).Maybe()

		_, _, err := env.Fs.DownloadRevision(env.Ctx, fileRef, file.ID+node.RevisionIDDelimiter+rev1,
			func(*provider.ResourceInfo) bool { return true })
		_, notFound := err.(errtypes.IsNotFound)
		Expect(notFound).To(BeTrue(), "expected a not found error, got %v", err)
	})
})

var _ = Describe("RestoreRevision", func() {
	var env *helpers.DecomposedTestEnv

	BeforeEach(func() {
		var err error
		env, err = helpers.NewTestEnv(nil)
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		if env != nil {
			env.Cleanup()
		}
	})

	// Removing it would let the next writer lock a new lock file, while whoever waited for
	// the lock of the restore locks the removed one: both would change the node at once,
	// see https://github.com/opencloud-eu/opencloud/issues/1793
	It("keeps the lock file of the node", func() {
		fileRef := &provider.Reference{ResourceId: env.SpaceRootRes, Path: "/dir1/file1"}
		n, err := env.Lookup.NodeFromResource(env.Ctx, fileRef)
		Expect(err).ToNot(HaveOccurred())
		_, err = env.Tree.CreateRevision(env.Ctx, n, "2024-01-01T00:00:00Z")
		Expect(err).ToNot(HaveOccurred())
		env.Blobstore.On("Delete", mock.Anything).Return(nil).Maybe()

		_, err = env.Fs.RestoreRevision(env.Ctx, fileRef, n.ID+node.RevisionIDDelimiter+"2024-01-01T00:00:00Z")
		Expect(err).ToNot(HaveOccurred())

		Expect(env.Lookup.MetadataBackend().LockfilePath(n)).To(BeAnExistingFile())
	})
})

var _ = Describe("a revision of an upload that is still processing", func() {
	var (
		env *helpers.DecomposedTestEnv
		ref *provider.Reference
		key string
	)

	BeforeEach(func() {
		var err error
		env, err = helpers.NewTestEnv(nil)
		Expect(err).ToNot(HaveOccurred())
		env.Permissions.On("AssemblePermissions", mock.Anything, mock.Anything).Unset()
		env.Permissions.On("AssemblePermissions", mock.Anything, mock.Anything).Return(&provider.ResourcePermissions{
			Stat:                 true,
			InitiateFileUpload:   true,
			InitiateFileDownload: true,
			ListFileVersions:     true,
			RestoreFileVersion:   true,
		}, nil)

		ref = &provider.Reference{ResourceId: env.SpaceRootRes, Path: "/dir1/processing-file"}
		_, err = env.Fs.TouchFile(env.Ctx, ref, false, "")
		Expect(err).ToNot(HaveOccurred())

		// upload-2 overwrites the file while upload-1 is still processing: the revision
		// it keeps of upload-1 points to the blob upload-1 writes once it finished
		_, err = env.Fs.PrepareUpload(env.Ctx, ref, "upload-1", storage.UploadInfo{NodeExisted: false, Size: 10})
		Expect(err).ToNot(HaveOccurred())
		_, err = env.Fs.PrepareUpload(env.Ctx, ref, "upload-2", storage.UploadInfo{NodeExisted: true, Size: 20})
		Expect(err).ToNot(HaveOccurred())

		n, err := env.Lookup.NodeFromResource(env.Ctx, ref)
		Expect(err).ToNot(HaveOccurred())
		revisions, err := env.Tree.ListRevisions(env.Ctx, n)
		Expect(err).ToNot(HaveOccurred())
		Expect(revisions).To(HaveLen(1))
		key = revisions[0].Key
	})

	AfterEach(func() {
		if env != nil {
			env.Cleanup()
		}
	})

	It("is not downloaded before the upload finished processing", func() {
		_, _, err := env.Fs.DownloadRevision(env.Ctx, ref, key, func(*provider.ResourceInfo) bool { return true })
		Expect(err).To(BeAssignableToTypeOf(errtypes.TooEarly("")))
		env.Blobstore.AssertNotCalled(GinkgoT(), "Download", mock.Anything)
	})

	It("is downloaded once the upload finished processing", func() {
		env.Blobstore.On("Upload", mock.Anything, "/staged/upload-1", "").Return(nil)
		Expect(env.Fs.CommitUpload(env.Ctx, ref, "upload-1", storage.UploadSource{Path: "/staged/upload-1"})).To(Succeed())
		env.Blobstore.On("Download", mock.MatchedBy(func(n *node.Node) bool { return n.BlobID == "upload-1" })).
			Return(io.NopCloser(strings.NewReader("content of upload-1")), nil)

		_, reader, err := env.Fs.DownloadRevision(env.Ctx, ref, key, func(*provider.ResourceInfo) bool { return true })
		Expect(err).ToNot(HaveOccurred())
		defer reader.Close()
		Expect(io.ReadAll(reader)).To(Equal([]byte("content of upload-1")))
	})

	// upload-2 finishes first, so the file is no longer in processing, but the revision is
	finishUpload2 := func() {
		env.Blobstore.On("Upload", mock.Anything, "/staged/upload-2", "").Return(nil)
		env.Blobstore.On("Delete", mock.Anything).Return(nil).Maybe()
		Expect(env.Fs.CommitUpload(env.Ctx, ref, "upload-2", storage.UploadSource{Path: "/staged/upload-2"})).To(Succeed())
		Expect(env.Fs.MarkProcessing(env.Ctx, ref, false, "upload-2")).To(Succeed())
	}

	It("is not restored before the upload finished processing", func() {
		finishUpload2()

		_, err := env.Fs.RestoreRevision(env.Ctx, ref, key)
		Expect(err).To(BeAssignableToTypeOf(errtypes.TooEarly("")))

		// the file keeps the content of upload-2, the revision stays for upload-1
		n, err := env.Lookup.NodeFromResource(env.Ctx, ref)
		Expect(err).ToNot(HaveOccurred())
		Expect(n.BlobID).To(Equal("upload-2"))
		revisions, err := env.Tree.ListRevisions(env.Ctx, n)
		Expect(err).ToNot(HaveOccurred())
		Expect(revisions).To(HaveLen(1))
		Expect(revisions[0].Key).To(Equal(key))
	})

	It("is restored once the upload finished processing", func() {
		finishUpload2()
		env.Blobstore.On("Upload", mock.Anything, "/staged/upload-1", "").Return(nil)
		Expect(env.Fs.CommitUpload(env.Ctx, ref, "upload-1", storage.UploadSource{Path: "/staged/upload-1"})).To(Succeed())

		_, err := env.Fs.RestoreRevision(env.Ctx, ref, key)
		Expect(err).ToNot(HaveOccurred())

		n, err := env.Lookup.NodeFromResource(env.Ctx, ref)
		Expect(err).ToNot(HaveOccurred())
		Expect(n.BlobID).To(Equal("upload-1"))
	})
})
