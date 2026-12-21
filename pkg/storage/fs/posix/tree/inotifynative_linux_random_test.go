//go:build linux

// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"golang.org/x/sys/unix"

	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/watcher"
)

const (
	// inotifyNativeRandomSeedEnv sets the seed of the spec with random changes, e.g. to repeat a failed run; the
	// default is the seed of the suite.
	inotifyNativeRandomSeedEnv = "REVA_INOTIFY_NATIVE_RANDOM_SEED"
	// inotifyNativeRandomRoundsEnv sets the number of rounds of the spec with random changes, e.g. to run it longer
	// locally.
	inotifyNativeRandomRoundsEnv = "REVA_INOTIFY_NATIVE_RANDOM_ROUNDS"
)

// envInt returns the integer in the environment variable name, or def if it isn't set.
func envInt(name string, def int64) int64 {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	i, err := strconv.ParseInt(v, 10, 64)
	Expect(err).ToNot(HaveOccurred(), name)
	return i
}

// randomTree changes a tree at random, as users and other programs do: it creates, writes, moves, renames and removes
// files and directories, moves directories out of the tree and back in, and replaces directories by files and
// symlinks. It ignores the errors of changes that aren't possible, e.g. a move onto a directory that isn't empty.
type randomTree struct {
	rng     *rand.Rand
	root    string
	outside string
	n       int
	// movedOut holds the paths in the tree of the directories that were moved out, by their path outside
	movedOut map[string]string
	// markersInTree holds the paths at which a file of a check written outside the tree or in a pruned directory was
	// in the tree after a change, as the directory it is in was moved in
	markersInTree map[string]struct{}
	// log holds the changes made, for the failure message
	log []string
}

// logf adds a change to the log.
func (t *randomTree) logf(format string, args ...any) {
	t.log = append(t.log, fmt.Sprintf(format, args...))
}

// name returns a new name, mostly unique, sometimes one that may exist already, one with a newline or invalid
// UTF-8, or one of a pruned directory.
func (t *randomTree) name(prefix string) string {
	t.n++
	switch t.rng.IntN(20) {
	case 0:
		return []string{"a", "b", "c"}[t.rng.IntN(3)]
	case 1:
		return fmt.Sprintf("%s\n%d", prefix, t.n)
	case 2:
		return fmt.Sprintf("%s\xff%d", prefix, t.n)
	case 3:
		return fmt.Sprintf("pruned-%s%d", prefix, t.n)
	default:
		return fmt.Sprintf("%s%d", prefix, t.n)
	}
}

// walk returns the directories, below dir and dir itself, and the files below dir. Symlinks are neither.
func walk(dir string) (dirs, files []string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case d.IsDir():
			dirs = append(dirs, p)
		case d.Type().IsRegular() && !isMarker(d.Name()):
			// the files of the checks are never changed again
			files = append(files, p)
		}
		return nil
	})
	return dirs, files
}

func pick[T any](rng *rand.Rand, s []T) T {
	return s[rng.IntN(len(s))]
}

// step makes one random change.
func (t *randomTree) step() {
	defer t.findMarkersInTree()
	dirs, files := walk(t.root)
	subdirs := dirs[1:]
	switch op := t.rng.IntN(100); {
	case op < 15:
		p := filepath.Join(pick(t.rng, dirs), t.name("d"))
		t.logf("mkdir %q: %v", p, os.Mkdir(p, 0700))
	case op < 22:
		p := pick(t.rng, dirs)
		for range 1 + t.rng.IntN(4) {
			p = filepath.Join(p, t.name("d"))
		}
		t.logf("mkdir -p %q: %v", p, os.MkdirAll(p, 0700))
	case op < 42:
		_ = os.WriteFile(filepath.Join(pick(t.rng, dirs), t.name("f")), []byte("x"), 0600)
	case op < 47 && len(files) > 0:
		from, to := pick(t.rng, files), filepath.Join(pick(t.rng, dirs), t.name("f"))
		t.logf("mv %q %q: %v", from, to, os.Rename(from, to))
	case op < 62 && len(subdirs) > 0:
		// within the tree, also onto an existing empty directory, never into itself
		d := pick(t.rng, subdirs)
		to := pick(t.rng, dirs)
		if !isSubtreeOf(to, d) {
			to = filepath.Join(to, t.name("d"))
			t.logf("mv %q %q: %v", d, to, os.Rename(d, to))
		}
	case op < 68 && len(subdirs) > 0:
		d := pick(t.rng, subdirs)
		out := filepath.Join(t.outside, fmt.Sprintf("out%d", t.n))
		t.n++
		err := os.Rename(d, out)
		t.logf("mv %q %q: %v", d, out, err)
		if err == nil {
			t.movedOut[out] = d
		}
	case op < 75:
		t.moveIn(dirs)
	case op < 79:
		// changes outside the tree, in directories that were in it, must never be passed on
		outDirs, _ := walk(t.outside)
		p := filepath.Join(pick(t.rng, outDirs), fmt.Sprintf("outside-write%d", t.n))
		t.logf("write %q: %v", p, os.WriteFile(p, []byte("x"), 0600))
		t.n++
	case op < 87 && len(subdirs) > 0:
		d := pick(t.rng, subdirs)
		t.logf("rm -r %q: %v", d, os.RemoveAll(d))
	case op < 90 && len(subdirs) > 0:
		d := pick(t.rng, subdirs)
		t.logf("rm -r %q: %v", d, os.RemoveAll(d))
		t.logf("write %q: %v", d, os.WriteFile(d, []byte("x"), 0600))
	case op < 93 && len(files) > 0:
		f := pick(t.rng, files)
		t.logf("rm %q: %v", f, os.Remove(f))
		t.logf("mkdir %q: %v", f, os.Mkdir(f, 0700))
	case op < 96:
		// a symlink to a directory, which must not be followed
		to, l := pick(t.rng, dirs), filepath.Join(pick(t.rng, dirs), t.name("l"))
		t.logf("ln -s %q %q: %v", to, l, os.Symlink(to, l))
	default:
		// a directory moved away and straight back, as some tools do
		if len(subdirs) > 0 {
			d := pick(t.rng, subdirs)
			tmp := filepath.Join(t.outside, fmt.Sprintf("tmp%d", t.n))
			t.n++
			err := os.Rename(d, tmp)
			t.logf("mv %q %q: %v", d, tmp, err)
			if err == nil {
				t.logf("mv %q %q: %v", tmp, d, os.Rename(tmp, d))
			}
		}
	}
}

// findMarkersInTree adds the paths of the files of checks outside the tree and in pruned directories that are in the
// tree now to markersInTree.
func (t *randomTree) findMarkersInTree() {
	_ = filepath.WalkDir(t.root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case d.IsDir() && p != t.root && prunedByName(p):
			return filepath.SkipDir
		case d.Type().IsRegular() && (strings.HasPrefix(d.Name(), "inpruned") || strings.HasPrefix(d.Name(), "outside-write")):
			t.markersInTree[p] = struct{}{}
		}
		return nil
	})
}

// moveIn moves a directory into the tree: one that was moved out, often back to where it was, or a new tree.
func (t *randomTree) moveIn(dirs []string) {
	for out, was := range t.movedOut {
		delete(t.movedOut, out)
		to := was
		if t.rng.IntN(2) == 0 {
			to = filepath.Join(pick(t.rng, dirs), t.name("d"))
		}
		t.logf("mv %q %q: %v", out, to, os.Rename(out, to))
		return
	}
	src := filepath.Join(t.outside, fmt.Sprintf("new%d", t.n))
	t.n++
	p := src
	for range 1 + t.rng.IntN(3) {
		p = filepath.Join(p, t.name("d"))
		_ = os.MkdirAll(p, 0700)
		_ = os.WriteFile(filepath.Join(p, t.name("f")), []byte("x"), 0600)
	}
	to := filepath.Join(pick(t.rng, dirs), t.name("d"))
	t.logf("mv %q %q: %v (new tree)", src, to, os.Rename(src, to))
}

var _ = Describe("inotify-native watcher", func() {
	Describe("with random changes", func() {
		It("watches every directory of the tree and nothing else, and passes on changes with their current paths", func() {
			seed := envInt(inotifyNativeRandomSeedEnv, GinkgoRandomSeed())
			rounds := envInt(inotifyNativeRandomRoundsEnv, 2)
			repeat := fmt.Sprintf("seed %d, repeat with %s=%d", seed, inotifyNativeRandomSeedEnv, seed)
			By(repeat)
			rng := rand.New(rand.NewPCG(uint64(seed), 0))

			root := GinkgoT().TempDir()
			t := &randomTree{rng: rng, root: root, outside: GinkgoT().TempDir(), movedOut: map[string]string{}, markersInTree: map[string]struct{}{}}
			rec := &nativeRecorder{}
			w := newTestInotifyNativeWatcher(rec)
			w.pruned = prunedByName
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

			// expected returns the directories that must be watched: all but the pruned ones and those below them
			expected := func() []string {
				dirs := walkUnpruned(root)
				slices.Sort(dirs)
				return dirs
			}

			probes := map[string]string{}
			for round := range rounds {
				By(fmt.Sprintf("round %d", round))
				for range 150 {
					t.step()
					switch r := rng.IntN(100); {
					case r < 25:
						time.Sleep(time.Duration(rng.IntN(2000)) * time.Microsecond)
					case r < 28:
						time.Sleep(time.Duration(5+rng.IntN(25)) * time.Millisecond)
					}
				}
				// pending moves expire at the tick after inotifyMoveTimeout
				time.Sleep(inotifyMoveTimeout + 1500*time.Millisecond)

				// a file in a pruned directory, written before the probes, would be passed on before them
				allDirs, _ := walk(root)
				for _, d := range allDirs {
					if isBelowPruned(root, d) {
						_ = os.WriteFile(filepath.Join(d, fmt.Sprintf("inpruned%d", t.n)), []byte("x"), 0600)
						t.n++
					}
				}
				want := expected()
				for _, d := range want {
					p := filepath.Join(d, fmt.Sprintf("probe%d", t.n))
					t.n++
					probes[filepath.Base(p)] = p
					Expect(os.WriteFile(p, []byte("x"), 0600)).To(Succeed())
				}
				var missing []string
				Eventually(func() []string {
					missing = nil
					for _, p := range probes {
						if !rec.has(p, watcher.ActionUpdate)() {
							missing = append(missing, p)
						}
					}
					slices.Sort(missing)
					return missing
				}).WithTimeout(10*time.Second).Should(BeEmpty(), func() string {
					// the watcher's state, which only its goroutine touches until it ends
					cancel()
					<-done
					var b strings.Builder
					fmt.Fprintf(&b, "files written in directories of the tree were not passed on, %s\n", repeat)
					for _, p := range missing {
						d := filepath.Dir(p)
						wd, ok := w.wds[d]
						_, moving := w.moving[wd]
						_, unwatched := w.unwatched[d]
						fmt.Fprintf(&b, "%q: watched %v (wd %d, path of wd %q), moving %v, unwatched %v\n", d, ok, wd, w.paths[wd], moving, unwatched)
					}
					fmt.Fprintf(&b, "pending moves: %v\nchanges:\n%s\n", w.moves, strings.Join(t.log, "\n"))
					return b.String()
				})

				// the changes of the round: every file in the tree, as a file or in a directory that was created or moved
				_, files := walk(root)
				var uncovered []string
				Eventually(func() []string {
					uncovered = nil
					for _, f := range files {
						if !isBelowPruned(root, filepath.Dir(f)) && !rec.covered(f) {
							uncovered = append(uncovered, f)
						}
					}
					return uncovered
				}).WithTimeout(5*time.Second).Should(BeEmpty(), func() string {
					return fmt.Sprintf("files of the tree were not passed on, %s\nchanges:\n%s", repeat, strings.Join(t.log, "\n"))
				})

				for _, s := range rec.all() {
					base := filepath.Base(s.path)
					if s.action != watcher.ActionCreate && s.action != watcher.ActionUpdate {
						// e.g. the removal of a directory with a file of a check in it, at the file's current path
						continue
					}
					// a file of a check outside the tree or in a pruned directory is in the tree when the directory it is in was
					// moved in since: a watcher that lags behind may have walked the directory before it handles the event of
					// the file, and passes it on at a path it had in the tree, which is right
					_, inTree := t.markersInTree[s.path]
					switch {
					case strings.HasPrefix(base, "probe"):
						Expect(s.path).To(Equal(probes[base]), "a change passed on with a wrong path, "+repeat)
					case strings.HasPrefix(base, "inpruned") && !inTree:
						Fail(fmt.Sprintf("a change in a pruned directory was passed on: %q, %s", s.path, repeat))
					case strings.HasPrefix(base, "outside-write") && !inTree:
						Fail(fmt.Sprintf("a change outside the tree was passed on: %+v, %s\nchanges:\n%s", s, repeat, strings.Join(t.log, "\n")))
					}
				}
			}

			// the watcher has handled every change, up to the probes: the moves out of the tree it handled late expire
			// now, at the tick after inotifyMoveTimeout
			time.Sleep(inotifyMoveTimeout + 1500*time.Millisecond)
			cancel()
			Eventually(done).WithTimeout(5 * time.Second).Should(BeClosed())
			// the watcher's state, which only its goroutine touches until it ends
			var watched []string
			for wd, p := range w.paths {
				Expect(w.wds).To(HaveKeyWithValue(p, wd), repeat)
				watched = append(watched, p)
			}
			slices.Sort(watched)
			Expect(watched).To(Equal(expected()), "the watched directories differ from the directories of the tree, "+repeat)
			Expect(w.wds).To(HaveLen(len(w.paths)), repeat)
			Expect(w.moves).To(BeEmpty(), repeat)
			Expect(w.moving).To(BeEmpty(), repeat)
			Expect(w.unwatched).To(BeEmpty(), repeat)
			Expect(testutil.CollectAndCount(w.metrics.rescans)).To(BeZero(), "rescans after lost events, "+repeat)
		})
	})

	Describe("with a real overflow of the event queue", func() {
		It("rescans: watches the directories created meanwhile, forgets the removed ones, and assimilates the tree", func() {
			maxQueued, err := readProcFile("sys/fs/inotify/max_queued_events")
			Expect(err).ToNot(HaveOccurred())
			root := GinkgoT().TempDir()
			Expect(os.Mkdir(filepath.Join(root, "removed"), 0700)).To(Succeed())
			rec := &nativeRecorder{}
			w := newTestInotifyNativeWatcher(rec)
			// the watcher blocks in the watch of "gate", until the spec opens it: meanwhile, the events pile up in the
			// kernel's queue
			blocked := make(chan struct{})
			var blockOnce sync.Once
			gate := make(chan struct{})
			w.addWatchFunc = func(fd int, path string, mask uint32) (int, error) {
				if filepath.Base(path) == "gate" {
					blockOnce.Do(func() { close(blocked) })
					<-gate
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
			var once sync.Once
			openGate := func() { once.Do(func() { close(gate) }) }
			DeferCleanup(func() {
				openGate()
				cancel()
				Eventually(done).WithTimeout(10 * time.Second).Should(BeClosed())
			})
			Eventually(ready).WithTimeout(5 * time.Second).Should(BeClosed())

			Expect(os.Mkdir(filepath.Join(root, "gate"), 0700)).To(Succeed())
			Eventually(blocked).WithTimeout(5 * time.Second).Should(BeClosed())

			// more events than the queue, the reader's buffer and the channel to the watcher hold: two files in turn,
			// as the kernel merges an event with the same one before it
			a, b := filepath.Join(root, "x"), filepath.Join(root, "y")
			for range maxQueued + 60000 {
				Expect(os.WriteFile(a, nil, 0600)).To(Succeed())
				a, b = b, a
			}
			// changes whose events are lost
			Expect(os.MkdirAll(filepath.Join(root, "lost", "sub"), 0700)).To(Succeed())
			Expect(os.Remove(filepath.Join(root, "removed"))).To(Succeed())

			openGate()
			Eventually(func() float64 { return testutil.ToFloat64(w.metrics.overflows) }).
				WithTimeout(30 * time.Second).Should(BeNumerically(">=", 1))
			Eventually(func() []string {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				return slices.Clone(rec.assimilated)
			}).WithTimeout(10 * time.Second).Should(ContainElement(root))
			probe := filepath.Join(root, "lost", "sub", "probe")
			Eventually(func() bool {
				_ = os.WriteFile(probe, []byte("x"), 0600)
				return rec.has(probe, watcher.ActionUpdate)()
			}).WithTimeout(10 * time.Second).Should(BeTrue())

			cancel()
			Eventually(done).WithTimeout(10 * time.Second).Should(BeClosed())
			Expect(slices.Sorted(func(yield func(string) bool) {
				for _, p := range w.paths {
					if !yield(p) {
						return
					}
				}
			})).To(Equal([]string{root, filepath.Join(root, "gate"), filepath.Join(root, "lost"), filepath.Join(root, "lost", "sub")}))
		})
	})
})

// isMarker returns whether name is the name of a file the spec with random changes writes for its checks.
func isMarker(name string) bool {
	return strings.HasPrefix(name, "probe") || strings.HasPrefix(name, "inpruned") || strings.HasPrefix(name, "outside-write")
}

// walkUnpruned returns root and the directories below it that the watcher must watch: all but the pruned ones, see
// prunedByName, and the ones below them.
func walkUnpruned(root string) []string {
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case !d.IsDir():
			return nil
		case p != root && prunedByName(p):
			return filepath.SkipDir
		}
		dirs = append(dirs, p)
		return nil
	})
	return dirs
}

// isBelowPruned returns whether dir is a pruned directory, see prunedByName, or below one.
func isBelowPruned(root, dir string) bool {
	for d := dir; d != root && d != "/" && d != "."; d = filepath.Dir(d) {
		if prunedByName(d) {
			return true
		}
	}
	return false
}
