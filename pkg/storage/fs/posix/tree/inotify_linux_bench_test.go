//go:build linux

// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"

	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/options"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/watcher"
)

// BenchmarkWatchStartup compares the startup of the watch types inotifywait and inotify-native on trees of different
// sizes: the time until the watcher reports that it watches the whole tree, and the memory it holds then (MB). For
// inotifywait, that is the resident memory of its process; for inotify-native, the live Go heap it adds to the
// process. The kernel memory of the watches is the same for both, and not counted. B/op and allocs/op only count the
// allocations in this process, not the ones of inotifywait.
//
// The page cache is warm after the first iteration, as on a server that has been running for a while. Run it with
//
//	go test -run '^$' -bench BenchmarkWatchStartup -benchtime 5x ./pkg/storage/fs/posix/tree/
func BenchmarkWatchStartup(b *testing.B) {
	maxWatches, err := readProcFile("sys/fs/inotify/max_user_watches")
	if err != nil {
		b.Fatal(err)
	}
	// fan-out 10: 1,111, 11,111 and 111,111 directories, with 2 files in each
	for _, depth := range []int{3, 4, 5} {
		root := filepath.Join(b.TempDir(), "root")
		dirs := makeBenchTree(b, root, 10, depth, 2)
		b.Run(fmt.Sprintf("dirs=%d", dirs), func(b *testing.B) {
			if dirs+1000 > maxWatches {
				b.Skipf("needs %d watches, fs.inotify.max_user_watches is %d", dirs, maxWatches)
			}
			b.Run("inotifywait", func(b *testing.B) {
				if _, err := exec.LookPath(inotifywaitBinary); err != nil {
					b.Skip("inotifywait is not installed")
				}
				benchWatchStartup(b, root, func() benchWatcher {
					log := zerolog.Nop()
					return &InotifyWatcher{options: &options.Options{}, log: &log}
				}, inotifywaitRSS)
			})
			b.Run("inotify-native", func(b *testing.B) {
				benchWatchStartup(b, root, func() benchWatcher {
					log := zerolog.Nop()
					return &inotifyNativeWatcher{
						options:      &options.Options{},
						log:          &log,
						scanFunc:     func(string, watcher.EventAction, bool) error { return nil },
						ignored:      func(string) bool { return false },
						pruned:       func(string) bool { return false },
						assimilate:   func(string) error { return nil },
						addWatchFunc: unix.InotifyAddWatch,
						metrics:      newInotifyNativeMetrics(promauto.With(nil)),
					}
				}, goHeap)
			})
		})
	}
}

// benchWatcher is what BenchmarkWatchStartup needs of a watcher.
type benchWatcher interface {
	Watch(ctx context.Context, path string, watching func())
}

// benchWatchStartup starts a new watcher on root b.N times, and stops it again once it watches the whole tree. It
// reports how much the memory that mem measures grew while the last one watches, in MB.
func benchWatchStartup(b *testing.B, root string, newWatcher func() benchWatcher, mem func(b *testing.B) float64) {
	var used float64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		w := newWatcher()
		before := mem(b)
		ctx, cancel := context.WithCancel(context.Background())
		watching := make(chan struct{})
		done := make(chan struct{})
		b.StartTimer()
		go func() {
			defer close(done)
			w.Watch(ctx, root, func() { close(watching) })
		}()
		select {
		case <-watching:
		case <-done:
			b.Fatal("the watcher stopped before it watched the tree")
		case <-time.After(5 * time.Minute):
			b.Fatal("the watcher didn't watch the tree within 5 minutes")
		}
		b.StopTimer()
		used = mem(b) - before
		cancel()
		<-done
		b.StartTimer()
	}
	b.StopTimer()
	b.ReportMetric(used/(1<<20), "MB")
}

// goHeap returns the live Go heap of this process, in bytes.
func goHeap(*testing.B) float64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	return float64(m.HeapAlloc)
}

// inotifywaitRSS returns the resident memory of the inotifywait process this process started, in bytes, or 0 if
// there is none.
func inotifywaitRSS(b *testing.B) float64 {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		b.Fatal(err)
	}
	self := os.Getpid()
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		dir := filepath.Join("/proc", e.Name())
		if ppid, ok := parentOf(dir); !ok || ppid != self {
			continue
		}
		if comm, err := os.ReadFile(filepath.Join(dir, "comm")); err != nil || string(bytes.TrimSpace(comm)) != inotifywaitBinary {
			continue
		}
		status, err := os.ReadFile(filepath.Join(dir, "status"))
		if err != nil {
			b.Fatal(err)
		}
		for line := range bytes.SplitSeq(status, []byte("\n")) {
			if rest, ok := bytes.CutPrefix(line, []byte("VmRSS:")); ok {
				kb, err := strconv.Atoi(string(bytes.TrimSuffix(bytes.TrimSpace(rest), []byte(" kB"))))
				if err != nil {
					b.Fatal(err)
				}
				return float64(kb) * 1024
			}
		}
	}
	// before the start
	return 0
}

// makeBenchTree creates a tree below root with fanout directories in each directory down to depth levels, and files
// files in each directory. It returns the number of directories below root.
func makeBenchTree(b *testing.B, root string, fanout, depth, files int) int {
	b.Helper()
	dirs := 0
	var mk func(dir string, level int)
	mk = func(dir string, level int) {
		if err := os.Mkdir(dir, 0o700); err != nil {
			b.Fatal(err)
		}
		for f := range files {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file%d", f)), nil, 0o600); err != nil {
				b.Fatal(err)
			}
		}
		if level == depth {
			return
		}
		for d := range fanout {
			dirs++
			mk(filepath.Join(dir, fmt.Sprintf("dir%d", d)), level+1)
		}
	}
	mk(root, 0)
	return dirs
}
