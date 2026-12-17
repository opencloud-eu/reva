//go:build linux

// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"

	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/options"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/watcher"
)

// nativeScan is a change the inotify-native watcher passed on.
type nativeScan struct {
	path   string
	action watcher.EventAction
	isDir  bool
}

// nativeRecorder records what the inotify-native watcher passes on.
type nativeRecorder struct {
	mu          sync.Mutex
	scans       []nativeScan
	assimilated []string
}

func (r *nativeRecorder) scan(path string, action watcher.EventAction, isDir bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scans = append(r.scans, nativeScan{path, action, isDir})
	return nil
}

func (r *nativeRecorder) assimilate(root string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.assimilated = append(r.assimilated, root)
	return nil
}

func (r *nativeRecorder) all() []nativeScan {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.scans)
}

// has returns a function for Eventually that reports whether a scan of path with action was passed on.
func (r *nativeRecorder) has(path string, action watcher.EventAction) func() bool {
	return func() bool {
		return slices.ContainsFunc(r.all(), func(s nativeScan) bool { return s.path == path && s.action == action })
	}
}

// covered reports whether a change of path was passed on, either for path itself or as a new or moved directory
// above it, which Tree.Scan reads recursively.
func (r *nativeRecorder) covered(path string) bool {
	return slices.ContainsFunc(r.all(), func(s nativeScan) bool {
		if s.path == path {
			return true
		}
		return s.isDir && (s.action == watcher.ActionCreate || s.action == watcher.ActionMove) &&
			strings.HasPrefix(path, s.path+"/")
	})
}

func newTestInotifyNativeWatcher(rec *nativeRecorder) *inotifyNativeWatcher {
	logger := zerolog.New(GinkgoWriter)
	return &inotifyNativeWatcher{
		options:    &options.Options{},
		log:        &logger,
		scanFunc:   rec.scan,
		ignored:    func(string) bool { return false },
		assimilate: rec.assimilate,
	}
}

var _ = Describe("inotify-native watcher", func() {
	var (
		root string
		rec  *nativeRecorder
		done chan struct{}
	)

	// start runs the watcher on root until the spec ends, and waits until it is watching
	start := func() {
		w := newTestInotifyNativeWatcher(rec)
		ctx, cancel := context.WithCancel(context.Background())
		ready := make(chan struct{})
		done = make(chan struct{})
		go func() {
			defer close(done)
			w.Watch(ctx, root, sync.OnceFunc(func() { close(ready) }))
		}()
		DeferCleanup(func() {
			cancel()
			Eventually(done).WithTimeout(5 * time.Second).Should(BeClosed())
		})
		Eventually(ready).WithTimeout(5 * time.Second).Should(BeClosed())
	}

	writeFile := func(path string) {
		Expect(os.WriteFile(path, []byte("x"), 0600)).To(Succeed())
	}

	// eventuallyWatched writes a file into dir until the watcher reports it: a file written before the watcher has
	// handled the creation of dir is covered by the scan of dir instead, without an event of its own
	eventuallyWatched := func(dir string) {
		probe := filepath.Join(dir, "probe")
		Eventually(func() bool {
			if err := os.WriteFile(probe, []byte("x"), 0600); err != nil {
				return false
			}
			return rec.has(probe, watcher.ActionUpdate)()
		}).Should(BeTrue(), dir)
	}

	BeforeEach(func() {
		root = GinkgoT().TempDir()
		rec = &nativeRecorder{}
	})

	It("passes on new, written, moved and deleted files", func() {
		start()
		f := filepath.Join(root, "file")
		writeFile(f)
		Eventually(rec.has(f, watcher.ActionCreate)).Should(BeTrue())
		Eventually(rec.has(f, watcher.ActionUpdate)).Should(BeTrue())

		g := filepath.Join(root, "renamed")
		Expect(os.Rename(f, g)).To(Succeed())
		Eventually(rec.has(f, watcher.ActionMoveFrom)).Should(BeTrue())
		Eventually(rec.has(g, watcher.ActionMove)).Should(BeTrue())

		Expect(os.Remove(g)).To(Succeed())
		Eventually(rec.has(g, watcher.ActionDelete)).Should(BeTrue())
	})

	It("watches the directories that exist when it starts", func() {
		deep := filepath.Join(root, "a", "b", "c")
		Expect(os.MkdirAll(deep, 0700)).To(Succeed())
		start()
		writeFile(filepath.Join(deep, "file"))
		Eventually(rec.has(filepath.Join(deep, "file"), watcher.ActionUpdate)).Should(BeTrue())
	})

	// https://github.com/opencloud-eu/reva/issues/1181 and https://github.com/opencloud-eu/reva/issues/1007
	It("watches every directory created in a burst, and misses no file in them", func() {
		start()
		var deepest, files []string
		for i := range 30 {
			dir := filepath.Join(root, fmt.Sprintf("burst%d", i))
			for j := range 10 {
				dir = filepath.Join(dir, fmt.Sprintf("level%d", j))
			}
			Expect(os.MkdirAll(dir, 0700)).To(Succeed())
			f := filepath.Join(dir, "early")
			writeFile(f)
			deepest = append(deepest, dir)
			files = append(files, f)
		}
		for _, f := range files {
			Eventually(func() bool { return rec.covered(f) }).Should(BeTrue(), f)
		}
		// every directory is watched: a file written now is reported itself
		for _, dir := range deepest {
			f := filepath.Join(dir, "late")
			writeFile(f)
			Eventually(rec.has(f, watcher.ActionUpdate)).Should(BeTrue(), f)
		}
	})

	It("follows chains of directory renames", func() {
		Expect(os.MkdirAll(filepath.Join(root, "a", "sub", "subsub"), 0700)).To(Succeed())
		start()
		Expect(os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b"))).To(Succeed())
		Expect(os.Mkdir(filepath.Join(root, "c"), 0700)).To(Succeed())
		Expect(os.Rename(filepath.Join(root, "b"), filepath.Join(root, "c", "d"))).To(Succeed())
		Expect(os.Rename(filepath.Join(root, "c"), filepath.Join(root, "e"))).To(Succeed())

		eventuallyWatched(filepath.Join(root, "e", "d", "sub", "subsub"))
		for _, s := range rec.all() {
			if strings.HasSuffix(s.path, "/probe") {
				Expect(s.path).To(Equal(filepath.Join(root, "e", "d", "sub", "subsub", "probe")), "a stale path")
			}
		}
	})

	It("stops watching a directory moved out of the tree, and watches it again when it is moved back", func() {
		outside := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
		start()
		away := filepath.Join(outside, "a")
		Expect(os.Rename(filepath.Join(root, "a"), away)).To(Succeed())
		Eventually(rec.has(filepath.Join(root, "a"), watcher.ActionMoveFrom)).Should(BeTrue())

		// after the move timeout, its watches are removed
		time.Sleep(inotifyMoveTimeout + 1500*time.Millisecond)
		writeFile(filepath.Join(away, "sub", "while-away"))
		Consistently(func() bool {
			return slices.ContainsFunc(rec.all(), func(s nativeScan) bool { return strings.HasSuffix(s.path, "/while-away") })
		}).WithTimeout(time.Second).Should(BeFalse())

		back := filepath.Join(root, "back")
		Expect(os.Rename(away, back)).To(Succeed())
		Eventually(rec.has(back, watcher.ActionMove)).Should(BeTrue())
		eventuallyWatched(filepath.Join(back, "sub"))
	})

	It("watches a directory that is removed and created again at the same path", func() {
		Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
		start()
		for range 5 {
			Expect(os.RemoveAll(filepath.Join(root, "a"))).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
		}
		eventuallyWatched(filepath.Join(root, "a", "sub"))
	})

	It("passes names on as they are, with newlines and invalid UTF-8", func() {
		start()
		for _, name := range []string{"new\nline", "carriage\r\nreturn", "invalid\xff\xfeutf8", "comma,\"quote\""} {
			f := filepath.Join(root, name)
			writeFile(f)
			Eventually(rec.has(f, watcher.ActionUpdate)).Should(BeTrue(), "%q", name)
		}
	})

	It("stops when its root is removed", func() {
		start()
		Expect(os.RemoveAll(root)).To(Succeed())
		Eventually(done).WithTimeout(5 * time.Second).Should(BeClosed())
	})

	Describe("a rescan", func() {
		It("watches the directories it missed, forgets the ones that are gone, and assimilates the tree", func() {
			Expect(os.MkdirAll(filepath.Join(root, "gone"), 0700)).To(Succeed())
			fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(func() { _ = unix.Close(fd) })

			w := newTestInotifyNativeWatcher(rec)
			w.init(fd)
			Expect(w.watchTree(root)).To(BeTrue())
			w.rootWD = w.wds[root]
			goneWD := w.wds[filepath.Join(root, "gone")]

			// changes the watcher doesn't read, as with an overflow of the event queue; the IN_IGNORED of the
			// removed directory is never read either
			Expect(os.Remove(filepath.Join(root, "gone"))).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(root, "new", "sub"), 0700)).To(Succeed())

			Expect(w.handle(inotifyEvent{wd: -1, mask: unix.IN_Q_OVERFLOW})).To(BeTrue())
			w.rescanIfDue(time.Now())

			Expect(w.wds).To(HaveKey(filepath.Join(root, "new", "sub")))
			Expect(w.paths).ToNot(HaveKey(goneWD))
			Expect(w.paths).To(HaveLen(3))
			Eventually(func() []string {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				return slices.Clone(rec.assimilated)
			}).Should(Equal([]string{root}))

			By("not again before the backoff has passed")
			w.rescanDue = true
			w.rescanIfDue(time.Now())
			Expect(w.rescanDue).To(BeTrue())
		})
	})

	Describe("parseInotifyEvents", func() {
		event := func(wd int32, mask uint32, cookie uint32, name string, padded int) []byte {
			b := make([]byte, unix.SizeofInotifyEvent+padded)
			binary.NativeEndian.PutUint32(b[0:4], uint32(wd))
			binary.NativeEndian.PutUint32(b[4:8], mask)
			binary.NativeEndian.PutUint32(b[8:12], cookie)
			binary.NativeEndian.PutUint32(b[12:16], uint32(padded))
			copy(b[unix.SizeofInotifyEvent:], name)
			return b
		}

		It("parses several events with padded names", func() {
			b := append(event(1, unix.IN_CREATE|unix.IN_ISDIR, 0, "dir", 16), event(2, unix.IN_MOVED_FROM, 7, "a\nb\xff", 16)...)
			b = append(b, event(-1, unix.IN_Q_OVERFLOW, 0, "", 0)...)
			evs, err := parseInotifyEvents(b)
			Expect(err).ToNot(HaveOccurred())
			Expect(evs).To(Equal([]inotifyEvent{
				{wd: 1, mask: unix.IN_CREATE | unix.IN_ISDIR, name: "dir"},
				{wd: 2, mask: unix.IN_MOVED_FROM, cookie: 7, name: "a\nb\xff"},
				{wd: -1, mask: unix.IN_Q_OVERFLOW},
			}))
		})

		It("fails on a truncated event", func() {
			b := event(1, unix.IN_CREATE, 0, "name", 16)
			_, err := parseInotifyEvents(b[:len(b)-1])
			Expect(err).To(HaveOccurred())
			_, err = parseInotifyEvents(b[:10])
			Expect(err).To(HaveOccurred())
		})
	})
})
