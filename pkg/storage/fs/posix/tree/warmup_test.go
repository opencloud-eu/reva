package tree_test

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pkg/xattr"
	microevents "go-micro.dev/v4/events"

	"github.com/opencloud-eu/reva/v3/pkg/events"

	posixhelpers "github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/testhelpers"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/metadata/prefixes"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/node"
)

var _ = Describe("WarmupIDCache", func() {
	var (
		env       *posixhelpers.TestEnv
		tmpDir    string
		spaceRoot string
	)

	BeforeEach(func() {
		var err error
		env, err = posixhelpers.NewTestEnv(map[string]interface{}{})
		Expect(err).ToNot(HaveOccurred())
		tmpDir = env.Root
		spaceRoot = filepath.Join(tmpDir, "users", "username")
	})

	AfterEach(func() {
		env.Cleanup()
	})

	It("returns nil for an empty directory", func() {
		err := env.Tree.WarmupIDCache(spaceRoot, false, false)
		Expect(err).ToNot(HaveOccurred())
	})

	It("picks up new files and directories", func() {
		subDir := filepath.Join(spaceRoot, "sub")
		err := os.MkdirAll(subDir, 0755)
		Expect(err).ToNot(HaveOccurred())

		filePath := filepath.Join(subDir, "test.txt")
		err = os.WriteFile(filePath, []byte("hello world"), 0644)
		Expect(err).ToNot(HaveOccurred())

		err = env.Tree.WarmupIDCache(spaceRoot, false, false)
		Expect(err).ToNot(HaveOccurred())
	})

	It("picks up a file that was renamed on disk", func() {
		filePath := filepath.Join(spaceRoot, "original.txt")
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		b, err := xattr.Get(filePath, "user.oc.name")
		Expect(err).ToNot(HaveOccurred())
		Expect(string(b)).To(Equal("original.txt"))

		renamedPath := filepath.Join(spaceRoot, "renamed.txt")
		Expect(os.Rename(filePath, renamedPath)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		b, err = xattr.Get(renamedPath, "user.oc.name")
		Expect(err).ToNot(HaveOccurred())
		Expect(string(b)).To(Equal("renamed.txt"))
	})

	It("picks up a file that was moved into a new directory on disk", func() {
		filePath := filepath.Join(spaceRoot, "moved.txt")
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		// the directory is new, so it has no id until this scan assimilates it
		newDir := filepath.Join(spaceRoot, "newdir")
		Expect(os.Mkdir(newDir, 0755)).To(Succeed())
		movedPath := filepath.Join(newDir, "moved.txt")
		Expect(os.Rename(filePath, movedPath)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		dirID, err := xattr.Get(newDir, "user.oc.id")
		Expect(err).ToNot(HaveOccurred())
		parentID, err := xattr.Get(movedPath, "user.oc.parentid")
		Expect(err).ToNot(HaveOccurred())
		Expect(string(parentID)).To(Equal(string(dirID)))
	})

	It("picks up a rename on disk that the id cache already knows about", func() {
		filePath := filepath.Join(spaceRoot, "old-name.txt")
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		id, err := xattr.Get(filePath, "user.oc.id")
		Expect(err).ToNot(HaveOccurred())

		// the id cache already has the new path, but the name in the metadata is still the old one
		renamedPath := filepath.Join(spaceRoot, "new-name.txt")
		Expect(os.Rename(filePath, renamedPath)).To(Succeed())
		Expect(env.Lookup.CacheID(env.Ctx, env.SpaceRootRes.SpaceId, string(id), renamedPath)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		b, err := xattr.Get(renamedPath, "user.oc.name")
		Expect(err).ToNot(HaveOccurred())
		Expect(string(b)).To(Equal("new-name.txt"))
	})

	It("picks up a move on disk that the id cache already knows about", func() {
		from := filepath.Join(spaceRoot, "from")
		to := filepath.Join(spaceRoot, "to")
		Expect(os.MkdirAll(from, 0755)).To(Succeed())
		Expect(os.MkdirAll(to, 0755)).To(Succeed())
		filePath := filepath.Join(from, "moved.txt")
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		id, err := xattr.Get(filePath, "user.oc.id")
		Expect(err).ToNot(HaveOccurred())

		// same name, other parent. The id cache already has the new path, the metadata still has the old parent
		movedPath := filepath.Join(to, "moved.txt")
		Expect(os.Rename(filePath, movedPath)).To(Succeed())
		Expect(env.Lookup.CacheID(env.Ctx, env.SpaceRootRes.SpaceId, string(id), movedPath)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		toID, err := xattr.Get(to, "user.oc.id")
		Expect(err).ToNot(HaveOccurred())
		parentID, err := xattr.Get(movedPath, "user.oc.parentid")
		Expect(err).ToNot(HaveOccurred())
		Expect(string(parentID)).To(Equal(string(toID)))
	})

	It("doesn't read an unchanged file in the space root again", func() {
		filePath := filepath.Join(spaceRoot, "unchanged.txt")
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())
		blobID, err := xattr.Get(filePath, "user.oc.blobid")
		Expect(err).ToNot(HaveOccurred())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())
		b, err := xattr.Get(filePath, "user.oc.blobid")
		Expect(err).ToNot(HaveOccurred())
		Expect(b).To(Equal(blobID))
	})

	It("doesn't re-assimilate a file whose mtime an upload is still writing", func() {
		filePath := filepath.Join(spaceRoot, "upload.txt")
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())
		id, err := xattr.Get(filePath, "user.oc.id")
		Expect(err).ToNot(HaveOccurred())
		blobID, err := xattr.Get(filePath, "user.oc.blobid")
		Expect(err).ToNot(HaveOccurred())

		// do what an upload does: take the lock, set the mtime on disk, then write the mtime attribute
		n := node.NewBaseNode(env.SpaceRootRes.SpaceId, string(id), env.Lookup)
		unlock, err := env.Lookup.MetadataBackend().Lock(n)
		Expect(err).ToNot(HaveOccurred())
		n.SetLockHeld(true)
		mtime := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
		Expect(os.Chtimes(filePath, mtime, mtime)).To(Succeed())

		// the scan sees the new mtime on disk and waits for the lock
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())
		}()
		Consistently(done, 500*time.Millisecond).ShouldNot(BeClosed())

		Expect(env.Lookup.MetadataBackend().Set(env.Ctx, n, prefixes.MTimeAttr, []byte(mtime.UTC().Format(time.RFC3339Nano)))).To(Succeed())
		Expect(unlock()).To(Succeed())
		Eventually(done).Should(BeClosed())

		b, err := xattr.Get(filePath, "user.oc.blobid")
		Expect(err).ToNot(HaveOccurred())
		Expect(b).To(Equal(blobID))
	})

	It("leaves the children of a renamed directory alone", func() {
		dir := filepath.Join(spaceRoot, "dir")
		Expect(os.MkdirAll(dir, 0755)).To(Succeed())
		filePath := filepath.Join(dir, "child.txt")
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		blobID, err := xattr.Get(filePath, "user.oc.blobid")
		Expect(err).ToNot(HaveOccurred())

		renamedDir := filepath.Join(spaceRoot, "renamed")
		Expect(os.Rename(dir, renamedDir)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		// the directory itself is renamed
		b, err := xattr.Get(renamedDir, "user.oc.name")
		Expect(err).ToNot(HaveOccurred())
		Expect(string(b)).To(Equal("renamed"))

		// the file in it did not change, so it keeps its blob id and is not read again
		b, err = xattr.Get(filepath.Join(renamedDir, "child.txt"), "user.oc.blobid")
		Expect(err).ToNot(HaveOccurred())
		Expect(b).To(Equal(blobID))
	})

	It("picks up a file that changed on disk", func() {
		filePath := filepath.Join(spaceRoot, "changed.txt")
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		mtime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
		Expect(os.Chtimes(filePath, mtime, mtime)).To(Succeed())

		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

		b, err := xattr.Get(filePath, "user.oc.mtime")
		Expect(err).ToNot(HaveOccurred())
		stored, err := time.Parse(time.RFC3339Nano, string(b))
		Expect(err).ToNot(HaveOccurred())
		Expect(stored.UTC()).To(Equal(mtime.UTC()))
	})

	It("verifies tree sizes and recursion", func() {
		subDir := filepath.Join(spaceRoot, "sub2")
		err := os.MkdirAll(subDir, 0755)
		Expect(err).ToNot(HaveOccurred())

		nestedDir := filepath.Join(subDir, "nested")
		err = os.MkdirAll(nestedDir, 0755)
		Expect(err).ToNot(HaveOccurred())

		filePath := filepath.Join(nestedDir, "test.txt")
		err = os.WriteFile(filePath, []byte("hello world"), 0644) // 11 bytes
		Expect(err).ToNot(HaveOccurred())

		err = env.Tree.WarmupIDCache(spaceRoot, true, false)
		Expect(err).ToNot(HaveOccurred())

		// verify that tree sizes are updated
		// Since we used assimilate=true, the treesize xattr on sub2 and nested should be 11.
		b, err := xattr.Get(subDir, "user.oc.treesize")
		Expect(err).ToNot(HaveOccurred())
		Expect(string(b)).To(Equal("11"))

		b, err = xattr.Get(nestedDir, "user.oc.treesize")
		Expect(err).ToNot(HaveOccurred())
		Expect(string(b)).To(Equal("11"))
	})

	treesize := func(path string) int64 {
		b, err := xattr.Get(path, "user.oc.treesize")
		Expect(err).ToNot(HaveOccurred())
		size, err := strconv.ParseInt(string(b), 10, 64)
		Expect(err).ToNot(HaveOccurred())
		return size
	}

	Context("with onlyDirty", func() {
		var (
			clean, dirty string
			rootSize     int64
		)

		BeforeEach(func() {
			clean = filepath.Join(spaceRoot, "clean")
			dirty = filepath.Join(spaceRoot, "dirty")
			Expect(os.MkdirAll(filepath.Join(clean, "nested"), 0755)).To(Succeed())
			Expect(os.MkdirAll(dirty, 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(clean, "nested", "a.txt"), []byte("hello world"), 0644)).To(Succeed()) // 11 bytes
			Expect(os.WriteFile(filepath.Join(dirty, "b.txt"), []byte("hello"), 0644)).To(Succeed())                 // 5 bytes
			Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())
			rootSize = treesize(spaceRoot)
		})

		It("keeps the tree size of clean directories it skips", func() {
			Expect(os.Remove(filepath.Join(dirty, "b.txt"))).To(Succeed())
			Expect(xattr.Set(dirty, "user.oc.dirty", []byte("true"))).To(Succeed())
			Expect(xattr.Set(spaceRoot, "user.oc.dirty", []byte("true"))).To(Succeed())

			Expect(env.Tree.WarmupIDCache(spaceRoot, true, true)).To(Succeed())

			Expect(treesize(clean)).To(Equal(int64(11)))
			Expect(treesize(filepath.Join(clean, "nested"))).To(Equal(int64(11)))
			Expect(treesize(dirty)).To(Equal(int64(0)))
			Expect(treesize(spaceRoot)).To(Equal(rootSize - 5))
		})

		It("walks a clean directory without a valid tree size", func() {
			Expect(xattr.Set(clean, "user.oc.treesize", []byte("-1"))).To(Succeed())
			Expect(xattr.Set(spaceRoot, "user.oc.dirty", []byte("true"))).To(Succeed())

			Expect(env.Tree.WarmupIDCache(spaceRoot, true, true)).To(Succeed())

			Expect(treesize(clean)).To(Equal(int64(11)))
			Expect(treesize(spaceRoot)).To(Equal(rootSize))
		})

		It("does not change anything when the root is clean", func() {
			Expect(env.Tree.WarmupIDCache(clean, false, true)).To(Succeed())

			Expect(treesize(clean)).To(Equal(int64(11)))
			Expect(treesize(spaceRoot)).To(Equal(rootSize))
		})
	})
})

var _ = Describe("WarmupIDCache with actions in the space path template", func() {
	DescribeTable("does not assimilate the internal directories of a space",
		func(template, glob string) {
			env, err := posixhelpers.NewTestEnv(map[string]interface{}{
				"generalspacepath_template": template,
			})
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(env.Cleanup)
			space, err := env.CreateTestStorageSpace("project", nil)
			Expect(err).ToNot(HaveOccurred())
			matches, err := filepath.Glob(filepath.Join(env.Root, glob+space.SpaceId))
			Expect(err).ToNot(HaveOccurred())
			Expect(matches).To(HaveLen(1))
			spaceRoot := matches[0]

			Expect(os.MkdirAll(filepath.Join(spaceRoot, "sub"), 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(spaceRoot, "sub", "test.txt"), []byte("hello world"), 0644)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(spaceRoot, ".Trash", "files"), 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(spaceRoot, ".Trash", "files", "deleted.txt"), []byte("hello"), 0644)).To(Succeed())
			name, err := xattr.Get(spaceRoot, "user.oc.name")
			Expect(err).ToNot(HaveOccurred())

			Expect(env.Tree.WarmupIDCache(env.Root, true, false)).To(Succeed())

			_, err = xattr.Get(filepath.Join(spaceRoot, "sub", "test.txt"), "user.oc.id")
			Expect(err).ToNot(HaveOccurred())
			for _, p := range []string{".Trash", ".Trash/files", ".Trash/files/deleted.txt", ".oc-nodes"} {
				_, err = xattr.Get(filepath.Join(spaceRoot, p), "user.oc.id")
				Expect(err).To(HaveOccurred(), p)
			}
			// the space root keeps its name and the directories above it are not nodes
			Expect(xattr.Get(spaceRoot, "user.oc.name")).To(Equal(name))
			for p := filepath.Dir(spaceRoot); p != env.Root; p = filepath.Dir(p) {
				_, err = xattr.Get(p, "user.oc.id")
				Expect(err).To(HaveOccurred(), p)
			}
			// file1 of the test env (1234 bytes) and test.txt (11 bytes), without the trash
			Expect(xattr.Get(spaceRoot, "user.oc.treesize")).To(Equal([]byte("1245")))
		},
		Entry("after a fixed directory", "spaces/{{.SpaceType}}/{{.SpaceId}}", "spaces/project/"),
		// deprecated, like the templates in opencloud-eu/opencloud#3434. The
		// test space has no name, so {{.SpaceName}} would render empty.
		Entry("at the start", "{{.SpaceType}}/{{.SpaceId}}", "project/"),
	)
})

// recordingStream records the events published to it
type recordingStream struct {
	mu        sync.Mutex
	published []interface{}
}

func (s *recordingStream) Publish(_ string, msg interface{}, _ ...microevents.PublishOption) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.published = append(s.published, msg)
	return nil
}

func (s *recordingStream) Consume(string, ...microevents.ConsumeOption) (<-chan microevents.Event, error) {
	return nil, nil
}

// trashedIDs returns the ids of the items of the ItemTrashed events published so far
func (s *recordingStream) trashedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, msg := range s.published {
		if ev, ok := msg.(events.ItemTrashed); ok {
			ids = append(ids, ev.ID.GetOpaqueId())
		}
	}
	return ids
}

var _ = Describe("HandleUnseenDeletes", func() {
	var (
		env       *posixhelpers.TestEnv
		spaceRoot string
		stream    *recordingStream
	)

	BeforeEach(func() {
		var err error
		env, err = posixhelpers.NewTestEnv(map[string]interface{}{})
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(env.Cleanup)
		spaceRoot = filepath.Join(env.Root, "users", "username")
		stream = &recordingStream{}
		env.Tree.SetEventStreamForTest(stream)
	})

	// scan does what the startup scan does
	scan := func(root string) {
		Expect(env.Tree.WarmupIDCache(root, true, false)).To(Succeed())
		Expect(env.Tree.HandleUnseenDeletes(root)).To(Succeed())
	}

	// idOf returns the id the walk gave to the item at path
	idOf := func(path string) string {
		id, err := xattr.Get(path, "user.oc.id")
		Expect(err).ToNot(HaveOccurred())
		return string(id)
	}

	expectForgotten := func(path, id string) {
		_, _, err := env.Lookup.IDsForPath(env.Ctx, path)
		Expect(err).To(HaveOccurred(), "the path of %s is still cached", path)
		_, err = env.Lookup.GetCachedID(env.Ctx, env.SpaceRootRes.SpaceId, id)
		Expect(err).To(HaveOccurred(), "the id of %s is still cached", path)
	}

	It("forgets a file that was deleted on disk", func() {
		filePath := filepath.Join(spaceRoot, "deleted.txt")
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())
		scan(spaceRoot)
		id := idOf(filePath)

		Expect(os.Remove(filePath)).To(Succeed())
		scan(spaceRoot)

		expectForgotten(filePath, id)
		Expect(stream.trashedIDs()).To(ConsistOf(id))
		n, err := env.Lookup.NodeFromID(env.Ctx, &provider.ResourceId{SpaceId: env.SpaceRootRes.SpaceId, OpaqueId: id})
		if err == nil {
			Expect(n.Exists).To(BeFalse())
		}
	})

	It("forgets a directory and its contents that were deleted on disk", func() {
		dir := filepath.Join(spaceRoot, "deleted")
		filePath := filepath.Join(dir, "child.txt")
		Expect(os.MkdirAll(dir, 0755)).To(Succeed())
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())
		scan(spaceRoot)
		dirID, fileID := idOf(dir), idOf(filePath)

		Expect(os.RemoveAll(dir)).To(Succeed())
		scan(spaceRoot)

		expectForgotten(dir, dirID)
		expectForgotten(filePath, fileID)
		// the directory takes its contents along: one event for it
		Expect(stream.trashedIDs()).To(ConsistOf(dirID))
	})

	It("finds deletes below directories that a walk of only the dirty ones skips", func() {
		filePath := filepath.Join(spaceRoot, "clean", "deleted.txt")
		Expect(os.MkdirAll(filepath.Dir(filePath), 0755)).To(Succeed())
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())
		scan(spaceRoot)
		id := idOf(filePath)

		Expect(os.Remove(filePath)).To(Succeed())
		Expect(env.Tree.WarmupIDCache(spaceRoot, true, true)).To(Succeed())
		Expect(env.Tree.HandleUnseenDeletes(spaceRoot)).To(Succeed())

		expectForgotten(filePath, id)
		Expect(stream.trashedIDs()).To(ConsistOf(id))
	})

	It("handles only the deletes below its root", func() {
		inside := filepath.Join(spaceRoot, "sub", "inside.txt")
		outside := filepath.Join(spaceRoot, "outside.txt")
		Expect(os.MkdirAll(filepath.Dir(inside), 0755)).To(Succeed())
		Expect(os.WriteFile(inside, []byte("hello world"), 0644)).To(Succeed())
		Expect(os.WriteFile(outside, []byte("hello world"), 0644)).To(Succeed())
		scan(spaceRoot)
		insideID, outsideID := idOf(inside), idOf(outside)

		Expect(os.Remove(inside)).To(Succeed())
		Expect(os.Remove(outside)).To(Succeed())
		scan(filepath.Dir(inside))

		expectForgotten(inside, insideID)
		Expect(env.Lookup.GetCachedID(env.Ctx, env.SpaceRootRes.SpaceId, outsideID)).To(Equal(outside))
		Expect(stream.trashedIDs()).To(ConsistOf(insideID))
	})

	It("forgets the children of a directory that was replaced by a file", func() {
		dir := filepath.Join(spaceRoot, "replaced")
		filePath := filepath.Join(dir, "child.txt")
		Expect(os.MkdirAll(dir, 0755)).To(Succeed())
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())
		scan(spaceRoot)
		fileID := idOf(filePath)

		Expect(os.RemoveAll(dir)).To(Succeed())
		Expect(os.WriteFile(dir, []byte("now a file"), 0644)).To(Succeed())
		scan(spaceRoot)

		expectForgotten(filePath, fileID)
		Expect(stream.trashedIDs()).To(ContainElement(fileID))
	})

	It("keeps a file that was moved on disk into a directory the walk visits later", func() {
		// the walk visits "a" before "b": the file is missing from "a" before the walk finds it in "b"
		from := filepath.Join(spaceRoot, "a", "moved.txt")
		to := filepath.Join(spaceRoot, "b", "moved.txt")
		Expect(os.MkdirAll(filepath.Dir(from), 0755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Dir(to), 0755)).To(Succeed())
		Expect(os.WriteFile(from, []byte("hello world"), 0644)).To(Succeed())
		scan(spaceRoot)
		id := idOf(from)

		Expect(os.Rename(from, to)).To(Succeed())
		scan(spaceRoot)

		Expect(idOf(to)).To(Equal(id))
		Expect(env.Lookup.GetCachedID(env.Ctx, env.SpaceRootRes.SpaceId, id)).To(Equal(to))
		_, _, err := env.Lookup.IDsForPath(env.Ctx, from)
		Expect(err).To(HaveOccurred())
		Expect(stream.trashedIDs()).To(BeEmpty())
	})

	It("drops the stale path of an item the id cache already knows at its new path", func() {
		from := filepath.Join(spaceRoot, "old-name.txt")
		to := filepath.Join(spaceRoot, "new-name.txt")
		Expect(os.WriteFile(from, []byte("hello world"), 0644)).To(Succeed())
		scan(spaceRoot)
		id := idOf(from)

		// the id points to the new path already, the old path still has its entry
		Expect(os.Rename(from, to)).To(Succeed())
		Expect(env.Lookup.CacheID(env.Ctx, env.SpaceRootRes.SpaceId, id, to)).To(Succeed())
		scan(spaceRoot)

		_, _, err := env.Lookup.IDsForPath(env.Ctx, from)
		Expect(err).To(HaveOccurred())
		Expect(env.Lookup.GetCachedID(env.Ctx, env.SpaceRootRes.SpaceId, id)).To(Equal(to))
		Expect(stream.trashedIDs()).To(BeEmpty())
	})

	It("drops the stale paths of the contents of a renamed directory", func() {
		from := filepath.Join(spaceRoot, "olddir")
		to := filepath.Join(spaceRoot, "newdir")
		Expect(os.MkdirAll(filepath.Join(from, "sub"), 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(from, "sub", "c.txt"), []byte("hello world"), 0644)).To(Succeed())
		scan(spaceRoot)
		id := idOf(filepath.Join(from, "sub", "c.txt"))

		Expect(os.Rename(from, to)).To(Succeed())
		scan(spaceRoot)

		for _, stale := range []string{from, filepath.Join(from, "sub"), filepath.Join(from, "sub", "c.txt")} {
			_, _, err := env.Lookup.IDsForPath(env.Ctx, stale)
			Expect(err).To(HaveOccurred(), "%s is still cached", stale)
		}
		Expect(env.Lookup.GetCachedID(env.Ctx, env.SpaceRootRes.SpaceId, id)).To(Equal(filepath.Join(to, "sub", "c.txt")))
		Expect(stream.trashedIDs()).To(BeEmpty())
	})

	It("leaves a space root deleted on disk alone, with everything that was in it", func() {
		filePath := filepath.Join(spaceRoot, "in-space.txt")
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())
		scan(env.Root)
		id := idOf(filePath)

		// deleting a space is more than deleting its files, it's not for a scan to do
		Expect(os.RemoveAll(spaceRoot)).To(Succeed())
		scan(env.Root)

		Expect(env.Lookup.GetCachedID(env.Ctx, env.SpaceRootRes.SpaceId, id)).To(Equal(filePath))
		Expect(stream.trashedIDs()).To(BeEmpty())
	})

	It("isn't part of WarmupIDCache, which the watcher uses for its refreshes", func() {
		filePath := filepath.Join(spaceRoot, "sub", "deleted.txt")
		Expect(os.MkdirAll(filepath.Dir(filePath), 0755)).To(Succeed())
		Expect(os.WriteFile(filePath, []byte("hello world"), 0644)).To(Succeed())
		scan(spaceRoot)
		id := idOf(filePath)

		Expect(os.Remove(filePath)).To(Succeed())
		Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())
		Expect(env.Tree.WarmupIDCache(spaceRoot, true, true)).To(Succeed())

		Expect(env.Lookup.GetCachedID(env.Ctx, env.SpaceRootRes.SpaceId, id)).To(Equal(filePath))
		Expect(stream.trashedIDs()).To(BeEmpty())
	})
})
