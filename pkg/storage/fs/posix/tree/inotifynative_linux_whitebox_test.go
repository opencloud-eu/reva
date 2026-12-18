//go:build linux

// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"

	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/blobstore"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/ignore"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/lookup"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/options"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/watcher"
	decomposedoptions "github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/options"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/tree/propagator"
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

// scanned returns a function for Eventually and Consistently that reports whether a scan with a path that matches
// was passed on.
func (r *nativeRecorder) scanned(matches func(path string) bool) func() bool {
	return func() bool {
		return slices.ContainsFunc(r.all(), func(s nativeScan) bool { return matches(s.path) })
	}
}

func newTestInotifyNativeWatcher(rec *nativeRecorder) *inotifyNativeWatcher {
	logger := zerolog.New(GinkgoWriter)
	return &inotifyNativeWatcher{
		options:      &options.Options{},
		log:          &logger,
		scanFunc:     rec.scan,
		ignored:      func(string) bool { return false },
		pruned:       func(string) bool { return false },
		assimilate:   rec.assimilate,
		addWatchFunc: unix.InotifyAddWatch,
		metrics:      newInotifyNativeMetrics(promauto.With(nil)),
	}
}

// prunedByName is a pruned func that prunes every directory whose name starts with "pruned".
func prunedByName(path string) bool {
	return strings.HasPrefix(filepath.Base(path), "pruned")
}

// limitedAddWatch is an addWatchFunc that fails with ENOSPC, as at the limit of watches, for every directory whose
// name starts with "limited", and adds the others.
func limitedAddWatch(fd int, path string, mask uint32) (int, error) {
	if strings.HasPrefix(filepath.Base(path), "limited") {
		return -1, unix.ENOSPC
	}
	return unix.InotifyAddWatch(fd, path, mask)
}

// inotifyNativeLimitChildEnv is set in the environment of the test binary that TestInotifyNativeWatchLimitChild runs
// in, see the spec "with the real limit of watches".
const inotifyNativeLimitChildEnv = "REVA_INOTIFY_NATIVE_LIMIT_CHILD"

// TestInotifyNativeWatchLimitChild runs the watcher on a tree with more directories than the limit of watches allows.
// It only runs in a user namespace with a limit of 5 watches, started by the spec "with the real limit of watches",
// and skips otherwise.
func TestInotifyNativeWatchLimitChild(t *testing.T) {
	if os.Getenv(inotifyNativeLimitChildEnv) == "" {
		t.Skip("only runs in a user namespace with a low limit of watches, see the spec \"with the real limit of watches\"")
	}
	root := t.TempDir()
	for i := range 10 {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("dir%d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	rec := &nativeRecorder{}
	logger := zerolog.New(os.Stderr)
	w := &inotifyNativeWatcher{
		options:      &options.Options{},
		log:          &logger,
		scanFunc:     rec.scan,
		ignored:      func(string) bool { return false },
		pruned:       func(string) bool { return false },
		assimilate:   rec.assimilate,
		addWatchFunc: unix.InotifyAddWatch,
		metrics:      newInotifyNativeMetrics(promauto.With(nil)),
	}
	before := testutil.ToFloat64(inotifyWatchFailures)
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Watch(ctx, root, sync.OnceFunc(func() { close(ready) }))
	}()
	select {
	case <-ready:
	case <-done:
		t.Fatal("the watcher stopped before it was watching")
	case <-time.After(10 * time.Second):
		t.Fatal("the watcher did not start watching")
	}

	// the root is watched
	f := filepath.Join(root, "file")
	if err := os.WriteFile(f, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !rec.has(f, watcher.ActionUpdate)() {
		if time.Now().After(deadline) {
			t.Fatal("a file in the root was not reported")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if limit, err := inotifyWatchLimit(); err != nil || limit != 5 {
		t.Errorf("expected the limit of the user namespace, 5, got %d (%v)", limit, err)
	}
	if got := testutil.ToFloat64(w.metrics.watches); got != 5 {
		t.Errorf("expected 5 watches in the gauge, got %v", got)
	}
	if got := testutil.ToFloat64(w.metrics.unwatched); got != 6 {
		t.Errorf("expected 6 directories to retry in the gauge, got %v", got)
	}
	cancel()
	<-done

	// 1 watch for the root and 4 directories, the other 6 directories are left for a retry
	if got := len(w.paths); got != 5 {
		t.Errorf("expected 5 watches, got %d", got)
	}
	if got := len(w.unwatched); got != 6 {
		t.Errorf("expected 6 directories to retry, got %d", got)
	}
	if got := testutil.ToFloat64(inotifyWatchFailures) - before; got != 6 {
		t.Errorf("expected 6 counted failures, got %v", got)
	}
}

var _ = Describe("inotify-native watcher", func() {
	var (
		root string
		rec  *nativeRecorder
		done chan struct{}
	)

	// start runs the watcher on root until the spec ends, and waits until it is watching. configure changes the
	// watcher before it starts.
	start := func(configure ...func(w *inotifyNativeWatcher)) {
		w := newTestInotifyNativeWatcher(rec)
		for _, c := range configure {
			c(w)
		}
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

	Describe("the limit of watches", func() {
		var (
			w      *inotifyNativeWatcher
			logged *bytes.Buffer
		)

		// direct calls of the watcher's methods, without Watch: like Watch, they run in one goroutine
		BeforeEach(func() {
			fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(func() { _ = unix.Close(fd) })
			w = newTestInotifyNativeWatcher(rec)
			logged = &bytes.Buffer{}
			logger := zerolog.New(logged)
			w.log = &logger
			w.addWatchFunc = limitedAddWatch
			w.init(fd)
		})

		It("counts, remembers and logs the directories it can't watch, and goes on with the others", func() {
			Expect(os.MkdirAll(filepath.Join(root, "limited", "sub"), 0700)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(root, "other", "sub"), 0700)).To(Succeed())
			before := testutil.ToFloat64(inotifyWatchFailures)

			Expect(w.watchTree(context.Background(), root)).To(BeTrue())
			Expect(w.wds).To(HaveKey(filepath.Join(root, "other", "sub")))
			Expect(w.wds).ToNot(HaveKey(filepath.Join(root, "limited")))
			Expect(w.unwatched).To(Equal(map[string]struct{}{filepath.Join(root, "limited"): {}}))
			Expect(testutil.ToFloat64(inotifyWatchFailures) - before).To(Equal(1.0))

			w.reportFailures("could not watch directories")
			Expect(logged.String()).To(ContainSubstring(filepath.Join(root, "limited")))
			Expect(logged.String()).To(ContainSubstring("max_user_watches"))
			Expect(w.failures).To(BeZero())
		})

		It("watches and scans a directory once the limit allows it, at the retry interval", func() {
			limited := filepath.Join(root, "limited")
			Expect(os.MkdirAll(filepath.Join(limited, "sub"), 0700)).To(Succeed())
			Expect(w.watchTree(context.Background(), root)).To(BeTrue())
			Expect(w.unwatched).To(HaveKey(limited))

			now := time.Now()
			By("still at the limit")
			w.retryUnwatched(context.Background(), now)
			Expect(w.unwatched).To(HaveKey(limited))

			By("below the limit again, before the retry interval has passed")
			w.addWatchFunc = unix.InotifyAddWatch
			w.retryUnwatched(context.Background(), now.Add(inotifyRetryInterval/2))
			Expect(w.unwatched).To(HaveKey(limited))

			By("once it has passed")
			w.retryUnwatched(context.Background(), now.Add(inotifyRetryInterval))
			Expect(w.unwatched).To(BeEmpty())
			Expect(w.wds).To(HaveKey(filepath.Join(limited, "sub")))
			// changes in it were missed meanwhile
			Eventually(rec.has(limited, watcher.ActionCreate)).Should(BeTrue())
		})

		It("stops a retry at the first directory that still can't be watched", func() {
			for _, name := range []string{"limited1", "limited2", "limited3"} {
				Expect(os.Mkdir(filepath.Join(root, name), 0700)).To(Succeed())
			}
			Expect(w.watchTree(context.Background(), root)).To(BeTrue())
			Expect(w.unwatched).To(HaveLen(3))
			w.reportFailures("could not watch directories")

			attempts := 0
			w.addWatchFunc = func(fd int, path string, mask uint32) (int, error) {
				attempts++
				return limitedAddWatch(fd, path, mask)
			}
			before := testutil.ToFloat64(inotifyWatchFailures)
			w.retryUnwatched(context.Background(), time.Now())
			Expect(attempts).To(Equal(1))
			// every directory is counted once, when it can't be watched the first time
			Expect(testutil.ToFloat64(inotifyWatchFailures) - before).To(BeZero())
			Expect(w.unwatched).To(HaveLen(3))
			Expect(w.failures).To(BeZero())
		})

		It("forgets a directory that is no longer a directory, or can't be read, at the retry", func() {
			Expect(os.Mkdir(filepath.Join(root, "limited1"), 0700)).To(Succeed())
			Expect(os.Mkdir(filepath.Join(root, "limited2"), 0700)).To(Succeed())
			Expect(w.watchTree(context.Background(), root)).To(BeTrue())
			Expect(w.unwatched).To(HaveLen(2))
			Expect(os.Remove(filepath.Join(root, "limited1"))).To(Succeed())
			Expect(os.WriteFile(filepath.Join(root, "limited1"), []byte("x"), 0600)).To(Succeed())

			// below the limit again, a file is not a directory
			w.addWatchFunc = unix.InotifyAddWatch
			w.retryUnwatched(context.Background(), time.Now())
			Expect(w.unwatched).To(BeEmpty())
			Expect(w.wds).To(HaveKey(filepath.Join(root, "limited2")))
		})

		It("forgets a directory that is gone before the retry", func() {
			limited := filepath.Join(root, "limited")
			Expect(os.Mkdir(limited, 0700)).To(Succeed())
			Expect(w.watchTree(context.Background(), root)).To(BeTrue())
			Expect(os.Remove(limited)).To(Succeed())

			w.retryUnwatched(context.Background(), time.Now())
			Expect(w.unwatched).To(BeEmpty())
			Consistently(rec.all).WithTimeout(200 * time.Millisecond).Should(BeEmpty())
		})

		It("passes on a new directory it can't watch while it runs", func() {
			w := newTestInotifyNativeWatcher(rec)
			w.addWatchFunc = limitedAddWatch
			ctx, cancel := context.WithCancel(context.Background())
			ready := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.Watch(ctx, root, sync.OnceFunc(func() { close(ready) }))
			}()
			DeferCleanup(func() {
				cancel()
				Eventually(done).WithTimeout(5 * time.Second).Should(BeClosed())
			})
			Eventually(ready).WithTimeout(5 * time.Second).Should(BeClosed())

			before := testutil.ToFloat64(inotifyWatchFailures)
			limited := filepath.Join(root, "limited")
			Expect(os.Mkdir(limited, 0700)).To(Succeed())
			// Tree.Scan reads it, even though changes in it are not picked up until the retry
			Eventually(rec.has(limited, watcher.ActionCreate)).Should(BeTrue())
			Eventually(func() float64 { return testutil.ToFloat64(inotifyWatchFailures) - before }).Should(Equal(1.0))
		})

		// A user namespace can lower the limit for the processes in it, without root, see
		// https://github.com/opencloud-eu/reva/issues/1208. The watcher runs in this process, so the spec runs the
		// test binary again in a user namespace. Docker's default seccomp profile doesn't allow user namespaces, so
		// this skips in the CI, where the specs with limitedAddWatch above cover the same code.
		It("with the real limit of watches, watches what it can and leaves the rest for a retry", func() {
			if out, err := exec.Command("unshare", "--user", "--map-root-user", "sh", "-c", "echo 5 > /proc/sys/user/max_inotify_watches").CombinedOutput(); err != nil {
				Skip("cannot lower the limit of inotify watches in a user namespace: " + err.Error() + ": " + string(out))
			}
			test, err := os.Executable()
			Expect(err).ToNot(HaveOccurred())
			cmd := exec.Command("unshare", "--user", "--map-root-user", "sh", "-c",
				`echo 5 > /proc/sys/user/max_inotify_watches && exec "$0" "$@"`,
				test, "-test.run", "^TestInotifyNativeWatchLimitChild$", "-test.v")
			cmd.Env = append(os.Environ(), inotifyNativeLimitChildEnv+"=1")
			out, err := cmd.CombinedOutput()
			Expect(err).ToNot(HaveOccurred(), string(out))
			Expect(string(out)).To(ContainSubstring("--- PASS: TestInotifyNativeWatchLimitChild"))
		})
	})

	It("watches a root that is a symlink to a directory", func() {
		target := filepath.Join(GinkgoT().TempDir(), "target")
		Expect(os.MkdirAll(filepath.Join(target, "sub"), 0700)).To(Succeed())
		link := filepath.Join(root, "link")
		Expect(os.Symlink(target, link)).To(Succeed())
		root = link
		start()
		eventuallyWatched(filepath.Join(link, "sub"))
	})

	It("doesn't follow a symlink to a directory below the root", func() {
		target := GinkgoT().TempDir()
		Expect(os.Symlink(target, filepath.Join(root, "link"))).To(Succeed())
		start()
		writeFile(filepath.Join(target, "outside"))
		eventuallyWatched(root)
		Expect(rec.scanned(func(p string) bool { return strings.HasSuffix(p, "/outside") })()).To(BeFalse())
	})

	It("stops when its root is moved", func() {
		start()
		moved := root + "-moved"
		Expect(os.Rename(root, moved)).To(Succeed())
		DeferCleanup(func() { _ = os.Rename(moved, root) })
		Eventually(done).WithTimeout(5 * time.Second).Should(BeClosed())
	})

	It("passes nothing on from a directory that was moved out of the tree, also before the move timeout", func() {
		outside := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
		start()
		away := filepath.Join(outside, "a")
		Expect(os.Rename(filepath.Join(root, "a"), away)).To(Succeed())
		writeFile(filepath.Join(away, "f"))
		Expect(os.Mkdir(filepath.Join(away, "new"), 0700)).To(Succeed())
		eventuallyWatched(root)
		Consistently(rec.scanned(func(p string) bool { return strings.HasPrefix(p, filepath.Join(root, "a")+"/") })).
			WithTimeout(time.Second).Should(BeFalse())
	})

	It("stops during the walk at startup when it is shut down, without calling watching", func() {
		for i := range 10 {
			Expect(os.Mkdir(filepath.Join(root, fmt.Sprintf("dir%d", i)), 0700)).To(Succeed())
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var mu sync.Mutex
		added := 0
		w := newTestInotifyNativeWatcher(rec)
		w.addWatchFunc = func(fd int, path string, mask uint32) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			added++
			if added == 3 {
				cancel()
			}
			return unix.InotifyAddWatch(fd, path, mask)
		}
		watching := false
		w.Watch(ctx, root, func() { watching = true })
		Expect(watching).To(BeFalse())
		Expect(added).To(Equal(3))
	})

	It("stops when it is shut down while events pile up", func() {
		w := newTestInotifyNativeWatcher(rec)
		block := make(chan struct{})
		blocked := make(chan struct{})
		w.addWatchFunc = func(fd int, path string, mask uint32) (int, error) {
			if filepath.Base(path) == "slow" {
				close(blocked)
				<-block
			}
			return unix.InotifyAddWatch(fd, path, mask)
		}
		ctx, cancel := context.WithCancel(context.Background())
		ready := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.Watch(ctx, root, sync.OnceFunc(func() { close(ready) }))
		}()
		Eventually(ready).WithTimeout(5 * time.Second).Should(BeClosed())

		Expect(os.Mkdir(filepath.Join(root, "slow"), 0700)).To(Succeed())
		Eventually(blocked).Should(BeClosed())
		// more events than the reader can hand over while the event loop is busy
		for i := range 2000 {
			writeFile(filepath.Join(root, fmt.Sprintf("f%d", i)))
		}
		cancel()
		close(block)
		Eventually(done).WithTimeout(5 * time.Second).Should(BeClosed())
	})

	Describe("handling events", func() {
		var w *inotifyNativeWatcher
		ctx := context.Background()

		// direct calls of the watcher's methods, without Watch and without reading the events: the specs pass the
		// events themselves
		BeforeEach(func() {
			fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(func() { _ = unix.Close(fd) })
			w = newTestInotifyNativeWatcher(rec)
			w.init(fd)
			w.root = root
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			w.rootWD = w.wds[root]
		})

		It("keeps the watch of a directory created again at the same path when the old one's events come late", func() {
			a := filepath.Join(root, "a")
			Expect(os.Mkdir(a, 0700)).To(Succeed())
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_CREATE | unix.IN_ISDIR, name: "a"})).To(BeTrue())
			oldWD := w.wds[a]

			Expect(os.Remove(a)).To(Succeed())
			Expect(os.Mkdir(a, 0700)).To(Succeed())
			// a walk, e.g. of a rescan, watches the new directory before the old one's events are handled
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			newWD := w.wds[a]
			Expect(newWD).ToNot(Equal(oldWD))

			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_DELETE | unix.IN_ISDIR, name: "a"})).To(BeTrue())
			Expect(w.handle(ctx, inotifyEvent{wd: oldWD, mask: unix.IN_IGNORED})).To(BeTrue())
			Expect(w.wds[a]).To(Equal(newWD))
			Expect(w.paths).To(HaveKeyWithValue(newWD, a))
			Expect(w.paths).ToNot(HaveKey(oldWD))
		})

		It("pairs a move by its cookie, however late its IN_MOVED_TO comes before the timeout", func() {
			Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			subWD := w.wds[filepath.Join(root, "a", "sub")]
			Expect(os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b"))).To(Succeed())

			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 7, name: "a"})).To(BeTrue())
			// e.g. in the next read
			w.expireMoves(time.Now().Add(inotifyMoveTimeout / 2))
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_TO | unix.IN_ISDIR, cookie: 7, name: "b"})).To(BeTrue())
			Expect(w.moves).To(BeEmpty())
			Expect(w.moving).To(BeEmpty())
			Expect(w.paths).To(HaveKeyWithValue(subWD, filepath.Join(root, "b", "sub")))
			Expect(w.wds).ToNot(HaveKey(filepath.Join(root, "a", "sub")))

			w.expireMoves(time.Now().Add(2 * inotifyMoveTimeout))
			Expect(w.paths).To(HaveKey(subWD))
		})

		It("passes on the events of a directory moved into a new directory before that one is watched", func() {
			Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			subWD := w.wds[filepath.Join(root, "a", "sub")]
			Expect(os.Mkdir(filepath.Join(root, "c"), 0700)).To(Succeed())
			Expect(os.Rename(filepath.Join(root, "a"), filepath.Join(root, "c", "d"))).To(Succeed())

			// c wasn't watched when a was moved into it: no IN_MOVED_TO, the walk of c finds the directory instead
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 10, name: "a"})).To(BeTrue())
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_CREATE | unix.IN_ISDIR, name: "c"})).To(BeTrue())
			Expect(w.moving).To(BeEmpty())
			f := filepath.Join(root, "c", "d", "sub", "f")
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_CLOSE_WRITE, name: "f"})).To(BeTrue())
			Eventually(rec.has(f, watcher.ActionUpdate)).Should(BeTrue())

			w.expireMoves(time.Now().Add(2 * inotifyMoveTimeout))
			Expect(w.moves).To(BeEmpty())
			Expect(w.paths).To(HaveKeyWithValue(subWD, filepath.Join(root, "c", "d", "sub")))
		})

		It("removes the watches of a directory moved out of the tree after the timeout", func() {
			outside := GinkgoT().TempDir()
			Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			aWD, subWD := w.wds[filepath.Join(root, "a")], w.wds[filepath.Join(root, "a", "sub")]
			Expect(os.Rename(filepath.Join(root, "a"), filepath.Join(outside, "a"))).To(Succeed())

			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 8, name: "a"})).To(BeTrue())
			// events from the moved directory are dropped
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_CLOSE_WRITE, name: "f"})).To(BeTrue())
			Consistently(rec.scanned(func(p string) bool { return p == filepath.Join(root, "a", "sub", "f") })).
				WithTimeout(200 * time.Millisecond).Should(BeFalse())

			w.expireMoves(time.Now().Add(2 * inotifyMoveTimeout))
			Expect(w.moves).To(BeEmpty())
			Expect(w.moving).To(BeEmpty())
			Expect(w.paths).To(HaveLen(1))
			// the kernel confirms the removal with IN_IGNORED, and may queue an event that was underway after it
			Expect(w.handle(ctx, inotifyEvent{wd: aWD, mask: unix.IN_IGNORED})).To(BeTrue())
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_IGNORED})).To(BeTrue())
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_CLOSE_WRITE, name: "late"})).To(BeTrue())
			Consistently(rec.scanned(func(p string) bool { return strings.HasSuffix(p, "/late") })).
				WithTimeout(200 * time.Millisecond).Should(BeFalse())
			Expect(w.rescanDue).To(BeFalse())
			Expect(w.paths).To(HaveLen(1))

			By("only for a while")
			w.expireRemoved(time.Now().Add(2 * inotifyRemovedTimeout))
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_CLOSE_WRITE, name: "later"})).To(BeTrue())
			Expect(w.rescanDue).To(BeTrue())
		})

		It("moves the paths of a directory's subtree with it, also of a directory that moved on before the walk", func() {
			outside := GinkgoT().TempDir()
			Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			subWD := w.wds[filepath.Join(root, "a", "sub")]
			Expect(os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b"))).To(Succeed())
			Expect(os.Rename(filepath.Join(root, "b", "sub"), filepath.Join(outside, "sub"))).To(Succeed())

			// the walk of b after its IN_MOVED_TO doesn't find sub any more
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 13, name: "a"})).To(BeTrue())
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_TO | unix.IN_ISDIR, cookie: 13, name: "b"})).To(BeTrue())
			Expect(w.paths).To(HaveKeyWithValue(subWD, filepath.Join(root, "b", "sub")))
			Expect(w.wds).ToNot(HaveKey(filepath.Join(root, "a", "sub")))

			Expect(w.handle(ctx, inotifyEvent{wd: w.wds[filepath.Join(root, "b")], mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 14, name: "sub"})).To(BeTrue())
			Expect(w.moving).To(HaveKey(subWD))
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_CLOSE_WRITE, name: "f"})).To(BeTrue())
			w.expireMoves(time.Now().Add(2 * inotifyMoveTimeout))
			Expect(w.paths).ToNot(HaveKey(subWD))
			Consistently(rec.scanned(func(p string) bool { return strings.HasSuffix(p, "/f") })).
				WithTimeout(200 * time.Millisecond).Should(BeFalse())
		})

		It("keeps holding back the events of a directory moved out of the tree when its old parent is moved within the tree", func() {
			outside := GinkgoT().TempDir()
			Expect(os.MkdirAll(filepath.Join(root, "c", "a", "sub"), 0700)).To(Succeed())
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			aWD, subWD := w.wds[filepath.Join(root, "c", "a")], w.wds[filepath.Join(root, "c", "a", "sub")]
			Expect(os.Rename(filepath.Join(root, "c", "a"), filepath.Join(outside, "a"))).To(Succeed())
			Expect(os.Rename(filepath.Join(root, "c"), filepath.Join(root, "d"))).To(Succeed())

			Expect(w.handle(ctx, inotifyEvent{wd: w.wds[filepath.Join(root, "c")], mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 20, name: "a"})).To(BeTrue())
			// the subtree of c, found by path, still has a and sub in it
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 21, name: "c"})).To(BeTrue())
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_TO | unix.IN_ISDIR, cookie: 21, name: "d"})).To(BeTrue())
			Expect(w.moving).To(HaveKey(aWD))
			Expect(w.moving).To(HaveKey(subWD))
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_CLOSE_WRITE, name: "f"})).To(BeTrue())

			w.expireMoves(time.Now().Add(2 * inotifyMoveTimeout))
			Expect(w.paths).ToNot(HaveKey(aWD))
			Expect(w.paths).ToNot(HaveKey(subWD))
			Consistently(rec.scanned(func(p string) bool { return strings.HasSuffix(p, "/f") })).
				WithTimeout(200 * time.Millisecond).Should(BeFalse())
		})

		It("keeps watching a directory moved out of the tree and back to the same path before the move timeout", func() {
			outside := GinkgoT().TempDir()
			Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			aWD, subWD := w.wds[filepath.Join(root, "a")], w.wds[filepath.Join(root, "a", "sub")]
			Expect(os.Rename(filepath.Join(root, "a"), filepath.Join(outside, "a"))).To(Succeed())
			Expect(os.Rename(filepath.Join(outside, "a"), filepath.Join(root, "a"))).To(Succeed())

			// the move back has a cookie of its own: its IN_MOVED_FROM was outside the tree
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 11, name: "a"})).To(BeTrue())
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_TO | unix.IN_ISDIR, cookie: 12, name: "a"})).To(BeTrue())
			Expect(w.moving).To(BeEmpty())

			w.expireMoves(time.Now().Add(2 * inotifyMoveTimeout))
			Expect(w.moves).To(BeEmpty())
			Expect(w.paths).To(HaveKeyWithValue(aWD, filepath.Join(root, "a")))
			Expect(w.paths).To(HaveKeyWithValue(subWD, filepath.Join(root, "a", "sub")))
			f := filepath.Join(root, "a", "sub", "f")
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_CLOSE_WRITE, name: "f"})).To(BeTrue())
			Eventually(rec.has(f, watcher.ActionUpdate)).Should(BeTrue())
		})

		It("removes the watches of a directory moved into a pruned directory, and drops their events", func() {
			w.pruned = prunedByName
			Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			aWD, subWD := w.wds[filepath.Join(root, "a")], w.wds[filepath.Join(root, "a", "sub")]
			Expect(os.Rename(filepath.Join(root, "a"), filepath.Join(root, "pruned-a"))).To(Succeed())

			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 9, name: "a"})).To(BeTrue())
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_TO | unix.IN_ISDIR, cookie: 9, name: "pruned-a"})).To(BeTrue())
			Expect(w.moves).To(BeEmpty())
			Expect(w.moving).To(BeEmpty())
			Expect(w.paths).To(HaveLen(1))
			// queued before the removal of the watch
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_CLOSE_WRITE, name: "f"})).To(BeTrue())
			Consistently(rec.scanned(func(p string) bool { return strings.HasSuffix(p, "/f") })).
				WithTimeout(200 * time.Millisecond).Should(BeFalse())
			Expect(w.rescanDue).To(BeFalse())

			By("from its IN_IGNORED on, however late that comes")
			w.removed[subWD] = time.Now().Add(-2 * inotifyRemovedTimeout)
			Expect(w.handle(ctx, inotifyEvent{wd: aWD, mask: unix.IN_IGNORED})).To(BeTrue())
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_IGNORED})).To(BeTrue())
			Expect(w.paths).To(HaveLen(1))
			w.expireRemoved(time.Now())
			Expect(w.handle(ctx, inotifyEvent{wd: subWD, mask: unix.IN_CLOSE_WRITE, name: "g"})).To(BeTrue())
			Expect(w.rescanDue).To(BeFalse())
		})

		It("keeps a directory moved within the tree watched while a rescan is due, whose IN_MOVED_TO may be lost", func() {
			Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			aWD, subWD := w.wds[filepath.Join(root, "a")], w.wds[filepath.Join(root, "a", "sub")]
			Expect(os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b"))).To(Succeed())

			// the IN_MOVED_TO was lost in the overflow
			Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 30, name: "a"})).To(BeTrue())
			Expect(w.handle(ctx, inotifyEvent{wd: -1, mask: unix.IN_Q_OVERFLOW})).To(BeTrue())
			w.expireMoves(time.Now().Add(2 * inotifyMoveTimeout))
			Expect(w.paths).To(HaveKey(aWD))
			Expect(w.paths).To(HaveKey(subWD))

			w.rescanIfDue(ctx, time.Now())
			Expect(w.paths).To(HaveKeyWithValue(aWD, filepath.Join(root, "b")))
			Expect(w.paths).To(HaveKeyWithValue(subWD, filepath.Join(root, "b", "sub")))
			Expect(w.moving).To(BeEmpty())
			w.expireMoves(time.Now().Add(2 * inotifyMoveTimeout))
			Expect(w.moves).To(BeEmpty())
			Expect(w.paths).To(HaveKey(subWD))
		})

		DescribeTable("keeps the watches a rescan can't renew, e.g. of a directory that isn't readable for a while, and the ones below them",
			func(locked func(path string) bool, err error) {
				Expect(os.MkdirAll(filepath.Join(root, "locked", "sub"), 0700)).To(Succeed())
				Expect(os.MkdirAll(filepath.Join(root, "other"), 0700)).To(Succeed())
				Expect(w.watchTree(ctx, root)).To(BeTrue())
				before := maps.Clone(w.paths)
				w.addWatchFunc = func(fd int, path string, mask uint32) (int, error) {
					if locked(path) {
						return -1, err
					}
					return unix.InotifyAddWatch(fd, path, mask)
				}

				w.requestRescan("overflow")
				w.rescanIfDue(ctx, time.Now())
				Expect(w.paths).To(Equal(before))
				Expect(w.kept).To(BeZero())
			},
			Entry("a directory below the root", func(path string) bool { return filepath.Base(path) == "locked" }, unix.EACCES),
			Entry("the root", func(path string) bool { return path == root }, unix.EACCES),
			Entry("a directory below the root, with another error", func(path string) bool { return filepath.Base(path) == "locked" }, unix.EIO),
		)

		It("keeps the watches below a directory a rescan can watch but not read", func() {
			if os.Geteuid() == 0 {
				Skip("root reads every directory")
			}
			locked := filepath.Join(root, "locked")
			Expect(os.MkdirAll(filepath.Join(locked, "sub"), 0700)).To(Succeed())
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			before := maps.Clone(w.paths)
			DeferCleanup(os.Chmod, locked, os.FileMode(0700))
			w.addWatchFunc = func(fd int, path string, mask uint32) (int, error) {
				wd, err := unix.InotifyAddWatch(fd, path, mask)
				if path == locked {
					// not readable between the watch and the read
					Expect(os.Chmod(locked, 0)).To(Succeed())
				}
				return wd, err
			}

			w.requestRescan("overflow")
			w.rescanIfDue(ctx, time.Now())
			Expect(w.paths).To(Equal(before))
		})

		It("rescans after an event of an unknown watch", func() {
			Expect(w.handle(ctx, inotifyEvent{wd: 9999, mask: unix.IN_CREATE, name: "x"})).To(BeTrue())
			Expect(w.rescanDue).To(BeTrue())
		})

		DescribeTable("stops when its root is gone",
			func(mask uint32) {
				Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: mask})).To(BeFalse())
			},
			Entry("removed", uint32(unix.IN_DELETE_SELF)),
			Entry("moved", uint32(unix.IN_MOVE_SELF)),
			Entry("unmounted", uint32(unix.IN_UNMOUNT)),
			Entry("no longer watched", uint32(unix.IN_IGNORED)),
		)

		It("goes on when a directory below the root is removed, moved or unmounted", func() {
			Expect(os.Mkdir(filepath.Join(root, "a"), 0700)).To(Succeed())
			Expect(w.watchTree(ctx, root)).To(BeTrue())
			aWD := w.wds[filepath.Join(root, "a")]
			for _, mask := range []uint32{unix.IN_DELETE_SELF, unix.IN_MOVE_SELF, unix.IN_UNMOUNT} {
				Expect(w.handle(ctx, inotifyEvent{wd: aWD, mask: mask})).To(BeTrue())
			}
		})
	})

	Describe("pruned directories", func() {
		// nothing in a pruned directory is reported; the spec waits for a file written after it in the tree
		expectNothingBelow := func(dirs ...string) {
			marker := filepath.Join(root, "marker")
			writeFile(marker)
			Eventually(rec.has(marker, watcher.ActionUpdate)).Should(BeTrue())
			Consistently(rec.scanned(func(p string) bool {
				// the probes of eventuallyWatched were reported before
				return !strings.HasSuffix(p, "/probe") &&
					slices.ContainsFunc(dirs, func(dir string) bool { return strings.HasPrefix(p, dir+"/") })
			})).WithTimeout(500 * time.Millisecond).Should(BeFalse())
		}

		It("watches neither a pruned directory nor anything below it, at the start and when it is created", func() {
			old := filepath.Join(root, "pruned-old")
			Expect(os.MkdirAll(filepath.Join(old, "sub"), 0700)).To(Succeed())
			start(func(w *inotifyNativeWatcher) { w.pruned = prunedByName })
			created := filepath.Join(root, "pruned-new")
			Expect(os.MkdirAll(filepath.Join(created, "sub"), 0700)).To(Succeed())
			Eventually(rec.has(created, watcher.ActionCreate)).Should(BeTrue())
			for _, dir := range []string{old, filepath.Join(old, "sub"), created, filepath.Join(created, "sub")} {
				writeFile(filepath.Join(dir, "f"))
			}
			expectNothingBelow(old, created)
		})

		It("stops watching a directory moved into a pruned directory", func() {
			Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
			Expect(os.Mkdir(filepath.Join(root, "pruned"), 0700)).To(Succeed())
			start(func(w *inotifyNativeWatcher) { w.pruned = prunedByName })
			eventuallyWatched(filepath.Join(root, "a", "sub"))
			moved := filepath.Join(root, "pruned", "a")
			Expect(os.Rename(filepath.Join(root, "a"), moved)).To(Succeed())
			Eventually(rec.has(filepath.Join(root, "a"), watcher.ActionMoveFrom)).Should(BeTrue())
			writeFile(filepath.Join(moved, "sub", "f"))
			// after the move timeout, its watches are removed; until then, its events are dropped
			time.Sleep(inotifyMoveTimeout + 1500*time.Millisecond)
			writeFile(filepath.Join(moved, "sub", "g"))
			expectNothingBelow(filepath.Join(root, "a"), moved)
		})

		It("stops watching a directory moved to the place of a pruned directory", func() {
			Expect(os.MkdirAll(filepath.Join(root, "a", "sub"), 0700)).To(Succeed())
			start(func(w *inotifyNativeWatcher) { w.pruned = prunedByName })
			eventuallyWatched(filepath.Join(root, "a", "sub"))
			moved := filepath.Join(root, "pruned-a")
			Expect(os.Rename(filepath.Join(root, "a"), moved)).To(Succeed())
			writeFile(filepath.Join(moved, "sub", "f"))
			Eventually(rec.has(moved, watcher.ActionMove)).Should(BeTrue())
			writeFile(filepath.Join(moved, "sub", "g"))
			expectNothingBelow(filepath.Join(root, "a"), moved)
		})

		It("watches a directory moved out of a pruned directory into the tree", func() {
			Expect(os.MkdirAll(filepath.Join(root, "pruned", "a", "sub"), 0700)).To(Succeed())
			start(func(w *inotifyNativeWatcher) { w.pruned = prunedByName })
			restored := filepath.Join(root, "restored")
			Expect(os.Rename(filepath.Join(root, "pruned", "a"), restored)).To(Succeed())
			Eventually(rec.has(restored, watcher.ActionMove)).Should(BeTrue())
			eventuallyWatched(filepath.Join(restored, "sub"))
		})

		It("watches a pruned root", func() {
			root = filepath.Join(root, "pruned-root")
			Expect(os.Mkdir(root, 0700)).To(Succeed())
			start(func(w *inotifyNativeWatcher) { w.pruned = prunedByName })
			eventuallyWatched(root)
		})
	})

	Describe("ignoredSubtrees", func() {
		logger := zerolog.Nop()
		ignorer := ignore.NewIgnorer(&options.Options{
			Options: decomposedoptions.Options{
				Root:                      "/storage",
				PersonalSpacePathTemplate: "users/{{.User.Id.OpaqueId}}",
				GeneralSpacePathTemplate:  "spaces/{{.Space.Id.OpaqueId}}",
				UploadDirectory:           "/storage/uploads",
			},
		}, &logger)
		pruned := ignoredSubtrees(ignorer)

		DescribeTable("prunes only directories below which everything is ignored",
			func(path string, want bool) {
				Expect(pruned(path)).To(Equal(want))
				if want {
					for _, below := range []string{path, filepath.Join(path, "a"), filepath.Join(path, "a", "b")} {
						Expect(ignorer.IsIgnored(below)).To(BeTrue(), below)
					}
				}
			},
			Entry("the indexes", filepath.Join("/storage", lookup.IndexesDir), true),
			Entry("the changes", filepath.Join("/storage", propagator.ChangesDir), true),
			Entry("the uploads", "/storage/uploads", true),
			Entry("the trash of a space", filepath.Join("/storage/users/u1", lookup.TrashDir), true),
			Entry("the metadata of a space", filepath.Join("/storage/spaces/s1", lookup.MetadataDir), true),
			Entry("the temporary files of a space", filepath.Join("/storage/users/u1", blobstore.TMPDir), true),
			Entry("a space being purged", filepath.Join("/storage/spaces", lookup.PurgeDirPrefix+"s1-x"), true),
			Entry("not the root", "/storage", false),
			Entry("not a directory above the spaces", "/storage/users", false),
			Entry("not a space root", "/storage/users/u1", false),
			Entry("not a directory in a space", "/storage/users/u1/docs", false),
			Entry("not a trash directory deeper in a space", filepath.Join("/storage/users/u1/docs", lookup.TrashDir), false),
		)
	})

	Describe("a rescan", func() {
		It("watches the directories it missed, forgets the ones that are gone, and assimilates the tree", func() {
			Expect(os.MkdirAll(filepath.Join(root, "gone"), 0700)).To(Succeed())
			fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(func() { _ = unix.Close(fd) })

			w := newTestInotifyNativeWatcher(rec)
			w.init(fd)
			Expect(w.watchTree(context.Background(), root)).To(BeTrue())
			w.root = root
			w.rootWD = w.wds[root]
			goneWD := w.wds[filepath.Join(root, "gone")]

			// changes the watcher doesn't read, as with an overflow of the event queue; the IN_IGNORED of the
			// removed directory is never read either
			Expect(os.Remove(filepath.Join(root, "gone"))).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(root, "new", "sub"), 0700)).To(Succeed())

			Expect(w.handle(context.Background(), inotifyEvent{wd: -1, mask: unix.IN_Q_OVERFLOW})).To(BeTrue())
			w.rescanIfDue(context.Background(), time.Now())

			Expect(w.wds).To(HaveKey(filepath.Join(root, "new", "sub")))
			Expect(w.paths).ToNot(HaveKey(goneWD))
			Expect(w.paths).To(HaveLen(3))
			Eventually(func() []string {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				return slices.Clone(rec.assimilated)
			}).Should(Equal([]string{root}))

			By("not again before the backoff has passed")
			w.requestRescan("overflow")
			w.rescanIfDue(context.Background(), time.Now())
			Expect(w.rescanDue).To(BeTrue())
		})
	})

	Describe("metrics", func() {
		// run starts w on dir and returns a func that stops it
		run := func(w *inotifyNativeWatcher, dir string) (stop func()) {
			ctx, cancel := context.WithCancel(context.Background())
			ready := make(chan struct{})
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				w.Watch(ctx, dir, sync.OnceFunc(func() { close(ready) }))
			}()
			Eventually(ready).WithTimeout(5 * time.Second).Should(BeClosed())
			stop = sync.OnceFunc(func() {
				cancel()
				Eventually(stopped).WithTimeout(5 * time.Second).Should(BeClosed())
			})
			DeferCleanup(stop)
			return stop
		}

		It("reports its watches and the startup walk, and removes its share when it stops", func() {
			Expect(os.MkdirAll(filepath.Join(root, "a", "b"), 0700)).To(Succeed())
			Expect(os.Mkdir(filepath.Join(root, "c"), 0700)).To(Succeed())
			w := newTestInotifyNativeWatcher(rec)

			stop := run(w, root)
			Expect(testutil.ToFloat64(w.metrics.watches)).To(Equal(4.0))
			Expect(histogramCount(w.metrics.walkDuration, "startup")).To(Equal(uint64(1)))

			Expect(os.Remove(filepath.Join(root, "c"))).To(Succeed())
			// on the next tick
			Eventually(func() float64 { return testutil.ToFloat64(w.metrics.watches) }).WithTimeout(3 * time.Second).Should(Equal(3.0))

			stop()
			Expect(testutil.ToFloat64(w.metrics.watches)).To(BeZero())
		})

		It("adds up the shares of several watchers", func() {
			other := GinkgoT().TempDir()
			Expect(os.Mkdir(filepath.Join(root, "a"), 0700)).To(Succeed())
			Expect(os.Mkdir(filepath.Join(other, "b"), 0700)).To(Succeed())
			m := newInotifyNativeMetrics(promauto.With(nil))
			w1, w2 := newTestInotifyNativeWatcher(rec), newTestInotifyNativeWatcher(rec)
			w1.metrics, w2.metrics = m, m

			stop1 := run(w1, root)
			run(w2, other)
			Expect(testutil.ToFloat64(m.watches)).To(Equal(4.0))
			stop1()
			Expect(testutil.ToFloat64(m.watches)).To(Equal(2.0))
		})

		It("reports the limit of watches", func() {
			limit, err := inotifyWatchLimit()
			Expect(err).ToNot(HaveOccurred())
			Expect(testutil.ToFloat64(inotifyMaxUserWatches)).To(Equal(float64(limit)))
			fsLimit, err := readProcFile("sys/fs/inotify/max_user_watches")
			Expect(err).ToNot(HaveOccurred())
			Expect(limit).To(BeNumerically("<=", fsLimit))
		})

		Describe("of a watcher driven by the spec", func() {
			var w *inotifyNativeWatcher
			ctx := context.Background()

			BeforeEach(func() {
				fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
				Expect(err).ToNot(HaveOccurred())
				DeferCleanup(func() { _ = unix.Close(fd) })
				w = newTestInotifyNativeWatcher(rec)
				w.init(fd)
				w.root = root
			})

			It("reports the directories waiting for a retry, also during the walk, until a retry watches them or finds them gone", func() {
				Expect(os.MkdirAll(filepath.Join(root, "limited1"), 0700)).To(Succeed())
				Expect(os.MkdirAll(filepath.Join(root, "limited2"), 0700)).To(Succeed())
				w.addWatchFunc = limitedAddWatch
				Expect(w.watchTree(ctx, root)).To(BeTrue())
				Expect(testutil.ToFloat64(w.metrics.unwatched)).To(Equal(2.0))
				Expect(testutil.ToFloat64(w.metrics.watches)).To(Equal(1.0))

				// the limit is lifted: the retry watches limited2, and finds limited1 gone
				Expect(os.Remove(filepath.Join(root, "limited1"))).To(Succeed())
				w.addWatchFunc = unix.InotifyAddWatch
				w.retryUnwatched(ctx, time.Now())
				w.updateGauges()
				Expect(testutil.ToFloat64(w.metrics.unwatched)).To(BeZero())
				Expect(testutil.ToFloat64(w.metrics.watches)).To(Equal(2.0))

				w.clearGauges()
				Expect(testutil.ToFloat64(w.metrics.unwatched)).To(BeZero())
				Expect(testutil.ToFloat64(w.metrics.watches)).To(BeZero())
			})

			It("counts the events by type", func() {
				Expect(w.watchTree(ctx, root)).To(BeTrue())
				w.rootWD = w.wds[root]
				types := map[string]uint32{
					"create":      unix.IN_CREATE,
					"moved_from":  unix.IN_MOVED_FROM,
					"moved_to":    unix.IN_MOVED_TO,
					"close_write": unix.IN_CLOSE_WRITE,
					"delete":      unix.IN_DELETE,
				}
				for _, mask := range types {
					Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: mask, name: "f"})).To(BeTrue())
				}
				// not counted: the watch of a directory is gone
				Expect(w.handle(ctx, inotifyEvent{wd: w.rootWD, mask: unix.IN_DELETE_SELF})).To(BeFalse())
				for t := range types {
					Expect(testutil.ToFloat64(w.metrics.events.WithLabelValues(t))).To(Equal(1.0), t)
				}
				Expect(testutil.CollectAndCount(w.metrics.events)).To(Equal(len(types)))
			})

			It("counts overflows, and rescans by the reason of the first lost events", func() {
				Expect(w.watchTree(ctx, root)).To(BeTrue())
				w.rootWD = w.wds[root]
				Expect(w.handle(ctx, inotifyEvent{wd: -1, mask: unix.IN_Q_OVERFLOW})).To(BeTrue())
				Expect(w.handle(ctx, inotifyEvent{wd: -1, mask: unix.IN_Q_OVERFLOW})).To(BeTrue())
				Expect(w.handle(ctx, inotifyEvent{wd: 9999, mask: unix.IN_CREATE, name: "x"})).To(BeTrue())
				Expect(testutil.ToFloat64(w.metrics.overflows)).To(Equal(2.0))
				// one rescan covers them all
				w.rescanIfDue(ctx, time.Now())
				Expect(testutil.ToFloat64(w.metrics.rescans.WithLabelValues("overflow"))).To(Equal(1.0))
				Expect(testutil.ToFloat64(w.metrics.rescans.WithLabelValues("unknown_watch"))).To(BeZero())
				Expect(histogramCount(w.metrics.walkDuration, "rescan")).To(Equal(uint64(1)))

				Eventually(w.rescanning).Should(BeClosed())
				Expect(w.handle(ctx, inotifyEvent{wd: 9999, mask: unix.IN_CREATE, name: "x"})).To(BeTrue())
				w.rescanIfDue(ctx, time.Now().Add(inotifyRescanMaxInterval+inotifyRescanMinInterval))
				Expect(testutil.ToFloat64(w.metrics.rescans.WithLabelValues("unknown_watch"))).To(Equal(1.0))
			})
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

// histogramCount returns the number of observations of the histogram of h with the label value.
func histogramCount(h *prometheus.HistogramVec, label string) uint64 {
	var m dto.Metric
	Expect(h.WithLabelValues(label).(prometheus.Histogram).Write(&m)).To(Succeed())
	return m.GetHistogram().GetSampleCount()
}
