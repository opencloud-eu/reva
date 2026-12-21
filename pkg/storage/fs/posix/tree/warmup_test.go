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

	posixhelpers "github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/testhelpers"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/tree"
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

		It("keeps the tree sizes when the root is clean", func() {
			Expect(env.Tree.WarmupIDCache(clean, false, true)).To(Succeed())

			Expect(treesize(clean)).To(Equal(int64(11)))
			Expect(treesize(spaceRoot)).To(Equal(rootSize))
		})
	})

	// https://github.com/opencloud-eu/reva/issues/1167
	Describe("racing with a change", func() {
		var sub, file string

		nodeOf := func(p string) *node.Node {
			rel, err := filepath.Rel(spaceRoot, p)
			Expect(err).ToNot(HaveOccurred())
			n, err := env.Lookup.NodeFromResource(env.Ctx, &provider.Reference{ResourceId: env.SpaceRootRes, Path: "./" + rel})
			Expect(err).ToNot(HaveOccurred())
			return n
		}

		// setTreeSize stores a wrong tree size through the metadata backend: an xattr set behind its back would not
		// be seen through its cache
		setTreeSize := func(p, size string) {
			Expect(env.Lookup.MetadataBackend().Set(env.Ctx, nodeOf(p), prefixes.TreesizeAttr, []byte(size))).To(Succeed())
		}

		// treeSizes returns the tree sizes of sub/nested and sub
		treeSizes := func() []uint64 {
			var sizes []uint64
			for _, p := range []string{filepath.Join(sub, "nested"), sub} {
				size, err := nodeOf(p).GetTreeSize(env.Ctx)
				Expect(err).ToNot(HaveOccurred())
				sizes = append(sizes, size)
			}
			return sizes
		}

		BeforeEach(func() {
			sub = filepath.Join(spaceRoot, "sub")
			file = filepath.Join(sub, "nested", "file.txt")
			Expect(os.MkdirAll(filepath.Dir(file), 0700)).To(Succeed())
			Expect(os.WriteFile(file, []byte("hello"), 0600)).To(Succeed())
			Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())
			Expect(treeSizes()).To(Equal([]uint64{5, 5}))
		})

		It("keeps the tree sizes of a change that propagated after the walk counted the file", func() {
			walked, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			releaseWalk := func() { releaseOnce.Do(func() { close(release) }) }
			DeferCleanup(releaseWalk) // a failing assertion before the release must not leave the walk blocked
			env.Tree.SetWarmupWalkedForTest(func(root string) {
				if root == sub {
					close(walked)
					<-release
				}
			})
			rootSize, err := nodeOf(spaceRoot).GetTreeSize(env.Ctx)
			Expect(err).ToNot(HaveOccurred())
			done := make(chan error)
			go func() { done <- env.Tree.WarmupIDCache(sub, true, false) }()
			Eventually(walked).Should(BeClosed())

			// the walk counted 5 bytes, now the file changes before the walk stores the tree sizes
			Expect(os.WriteFile(file, []byte("hello, changed world"), 0600)).To(Succeed())
			Expect(env.Tree.AssimilateForTest(file)).To(Succeed())
			Expect(treeSizes()).To(Equal([]uint64{20, 20}))
			Expect(nodeOf(spaceRoot).GetTreeSize(env.Ctx)).To(Equal(rootSize + 15))

			releaseWalk()
			Eventually(done).Should(Receive(BeNil()))
			Expect(treeSizes()).To(Equal([]uint64{20, 20}))
			// sub is the root of the walk: no size difference of a stale count must reach the directories above it
			Expect(nodeOf(spaceRoot).GetTreeSize(env.Ctx)).To(Equal(rootSize + 15))

			By("counting the directories again in the recount the walk queued")
			env.Tree.SetWarmupWalkedForTest(nil)
			setTreeSize(sub, "0")
			Expect(treeSizes()).To(Equal([]uint64{20, 0}))
			// sub is known and didn't change: assimilating it skips it, the recount walks it anyway
			Expect(env.Tree.AssimilateForTest(sub)).To(MatchError(tree.ErrSkipAlreadyKnownForTest))
			env.Tree.RecountForTest(sub)
			Expect(treeSizes()).To(Equal([]uint64{20, 20}))
		})

		It("keeps a change that propagated before one of its own assimilations", func() {
			// the walk visits sub before z, and assimilates z/new.txt after the change to sub/nested/file.txt
			newFile := filepath.Join(spaceRoot, "z", "new.txt")
			Expect(os.MkdirAll(filepath.Dir(newFile), 0700)).To(Succeed())
			Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())
			Expect(os.WriteFile(newFile, []byte("abc"), 0600)).To(Succeed())
			rootSize, err := nodeOf(spaceRoot).GetTreeSize(env.Ctx)
			Expect(err).ToNot(HaveOccurred())

			env.Tree.SetWarmupAssimilatingForTest(func(path string) {
				if path == newFile {
					Expect(os.WriteFile(file, []byte("hello, changed world"), 0600)).To(Succeed())
					Expect(env.Tree.AssimilateForTest(file)).To(Succeed())
				}
			})
			Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

			// taking over the tree attributes of the space root after assimilating z/new.txt must not hide the
			// change to file.txt: the walk counted file.txt with 5 bytes
			Expect(nodeOf(spaceRoot).GetTreeSize(env.Ctx)).To(Equal(rootSize + 15 + 3))
			Expect(treeSizes()).To(Equal([]uint64{20, 20}))
		})

		// https://github.com/opencloud-eu/reva/pull/1177#issuecomment-7739081895
		It("assimilates a file created in a directory while the walk is at that directory", func() {
			dir := filepath.Join(spaceRoot, "new")
			Expect(os.Mkdir(dir, 0700)).To(Succeed())
			created := filepath.Join(dir, "created.txt")
			env.Tree.SetWarmupAssimilatingForTest(func(path string) {
				if path == dir {
					// what the watcher does for a file created in a directory that a walk is about to work on: the
					// walk will work on it, so it only marks the directory as dirty
					Expect(os.WriteFile(created, []byte("abc"), 0600)).To(Succeed())
					Expect(xattr.Set(dir, "user.oc.dirty", []byte("true"))).To(Succeed())
				}
			})

			Expect(env.Tree.WarmupIDCache(spaceRoot, true, true)).To(Succeed())

			id, err := xattr.Get(created, prefixes.IDAttr)
			Expect(err).ToNot(HaveOccurred(), "the walk did not assimilate the file")
			Expect(id).ToNot(BeEmpty())
		})

		It("goes on when a directory is removed after its parent was listed", func() {
			dir := filepath.Join(spaceRoot, "r")
			Expect(os.MkdirAll(filepath.Join(dir, "b"), 0700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "c.txt"), []byte("0123456789"), 0600)).To(Succeed())
			Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())
			Expect(treesize(dir)).To(Equal(int64(10)))
			// the walk lists r, assimilates the new a.txt, and then comes to b
			newFile := filepath.Join(dir, "a.txt")
			Expect(os.WriteFile(newFile, []byte("a"), 0600)).To(Succeed())
			env.Tree.SetWarmupAssimilatingForTest(func(path string) {
				if path == newFile {
					Expect(os.Remove(filepath.Join(dir, "b"))).To(Succeed())
				}
			})

			Expect(env.Tree.WarmupIDCache(dir, true, false)).To(Succeed())

			Expect(treesize(dir)).To(Equal(int64(11)))
		})

		It("walks the root even when it is clean", func() {
			// a Recurse item exists because its directory changed, whatever its dirty flag says
			created := filepath.Join(sub, "nested", "created.txt")
			Expect(os.WriteFile(created, []byte("abc"), 0600)).To(Succeed())
			Expect(xattr.Set(filepath.Join(sub, "nested"), "user.oc.dirty", []byte("false"))).To(Succeed())

			Expect(env.Tree.WarmupIDCache(filepath.Join(sub, "nested"), true, true)).To(Succeed())

			id, err := xattr.Get(created, prefixes.IDAttr)
			Expect(err).ToNot(HaveOccurred(), "the walk did not assimilate the file")
			Expect(id).ToNot(BeEmpty())
			Expect(treeSizes()).To(Equal([]uint64{8, 8}))
		})

		It("keeps the tree sizes of directories it changed itself by assimilating", func() {
			// a wrong tree size the walk corrects, and a new file the walk assimilates, which propagates to sub
			setTreeSize(sub, "100")
			Expect(os.WriteFile(filepath.Join(sub, "b.txt"), []byte("abc"), 0600)).To(Succeed())

			Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

			Expect(treeSizes()).To(Equal([]uint64{5, 8}))
		})
	})

	Describe("with a directory it can't work on", func() {
		var (
			dir, later string
			recounted  []string
		)

		expectAssimilated := func(path string) {
			id, err := xattr.Get(path, prefixes.IDAttr)
			Expect(err).ToNot(HaveOccurred(), "the walk did not go on")
			Expect(id).ToNot(BeEmpty())
		}

		BeforeEach(func() {
			dir = filepath.Join(spaceRoot, "r")
			Expect(os.MkdirAll(filepath.Join(dir, "a"), 0700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "a", "x.txt"), []byte("1234567"), 0600)).To(Succeed()) // 7 bytes
			Expect(os.WriteFile(filepath.Join(dir, "y.txt"), []byte("abc"), 0600)).To(Succeed())          // 3 bytes
			Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())
			Expect(treesize(dir)).To(Equal(int64(10)))
			// a new file, which the walk comes to after the directories a and b
			later = filepath.Join(dir, "z.txt")
			Expect(os.WriteFile(later, []byte("wxyz"), 0600)).To(Succeed()) // 4 bytes
			recounted = nil
			env.Tree.SetRecountingLaterForTest(func(d string) { recounted = append(recounted, d) })
		})

		// https://github.com/opencloud-eu/reva/pull/1177#discussion_r4960292067
		// The directory is removed after the call for it began, before it is listed. Removing it between the end of the
		// call and the listing would need a hook in WalkDir: that case ends in the same dirGone.
		It("goes on when a directory is removed during the call for it, and counts the directories above it again", func() {
			gone := filepath.Join(dir, "b")
			Expect(os.Mkdir(gone, 0700)).To(Succeed())
			env.Tree.SetWarmupAssimilatingForTest(func(path string) {
				if path == gone {
					Expect(os.Remove(gone)).To(Succeed())
				}
			})

			Expect(env.Tree.WarmupIDCache(spaceRoot, true, false)).To(Succeed())

			expectAssimilated(later)
			Expect(recounted).To(ConsistOf(dir, spaceRoot))
			// the assimilation of z.txt propagated its 4 bytes
			Expect(treesize(dir)).To(Equal(int64(14)))
		})

		DescribeTable("goes on without a recount when it can't work on a directory",
			func(mode os.FileMode) {
				if os.Geteuid() == 0 {
					Skip("root can read and write any directory")
				}
				locked := filepath.Join(dir, "a")
				rootSize := treesize(spaceRoot)
				// walk runs a walk with a locked, and gives it its mode back right after, also when the walk fails:
				// env.Cleanup couldn't remove it otherwise
				walk := func(onlyDirty bool) error {
					Expect(os.Chmod(locked, mode)).To(Succeed())
					defer func() { Expect(os.Chmod(locked, 0700)).To(Succeed()) }()
					return env.Tree.WarmupIDCache(spaceRoot, true, onlyDirty)
				}
				expectKept := func() {
					// counting them again would fail the same way, and queue the next recount
					Expect(recounted).To(BeEmpty())
					// the walk couldn't count the 7 bytes in a: it keeps the tree sizes, with the 4 bytes of z.txt that
					// the assimilation propagated
					Expect(treesize(dir)).To(Equal(int64(14)))
					Expect(treesize(spaceRoot)).To(Equal(rootSize + 4))
					Expect(xattr.Get(dir, "user.oc.dirty")).To(Equal([]byte("true")))
					Expect(xattr.Get(spaceRoot, "user.oc.dirty")).To(Equal([]byte("true")))
				}

				err := walk(false)
				expectAssimilated(later)
				expectKept()
				Expect(err).To(MatchError(os.ErrPermission))

				By("walking the dirty directories again")
				// a new file after a: the walk goes on past a
				after := filepath.Join(dir, "zz.txt")
				Expect(os.WriteFile(after, nil, 0600)).To(Succeed())
				Expect(walk(true)).To(MatchError(os.ErrPermission))
				expectAssimilated(after)
				expectKept()

				By("counting a once it can be read again")
				Expect(env.Tree.WarmupIDCache(spaceRoot, true, true)).To(Succeed())
				Expect(recounted).To(BeEmpty())
				Expect(treesize(dir)).To(Equal(int64(14)))
				Expect(treesize(spaceRoot)).To(Equal(rootSize + 4))
				// stored by this walk: the walks never clear the flag of the space root
				Expect(xattr.Get(dir, "user.oc.dirty")).To(Equal([]byte("false")))
			},
			Entry("without read permission, so that listing it fails", os.FileMode(0300)),
			Entry("without any permission, so that marking and listing it fail", os.FileMode(0000)),
			Entry("without search permission, so that it can be listed, but its entries can't be read", os.FileMode(0600)),
		)

		It("counts a directory that it can't mark", func() {
			if os.Geteuid() == 0 {
				Skip("root can write any directory")
			}
			locked := filepath.Join(dir, "a")
			Expect(os.WriteFile(filepath.Join(locked, "x.txt"), []byte("123456789012"), 0600)).To(Succeed()) // 12 bytes
			// read-only: the walk can't clear its dirty flag or store its tree size, but it can list it and count its
			// entries for the directories above it
			err := func() error {
				Expect(os.Chmod(locked, 0500)).To(Succeed())
				defer func() { Expect(os.Chmod(locked, 0700)).To(Succeed()) }()
				return env.Tree.WarmupIDCache(spaceRoot, true, false)
			}()

			Expect(err).ToNot(HaveOccurred())
			expectAssimilated(later)
			Expect(recounted).To(BeEmpty())
			Expect(treesize(dir)).To(Equal(int64(12 + 3 + 4)))
			Expect(treesize(locked)).To(Equal(int64(7)))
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
