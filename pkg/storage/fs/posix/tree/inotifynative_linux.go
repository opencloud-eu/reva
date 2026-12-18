//go:build linux

// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"

	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/ignore"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/options"
	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/watcher"
)

// inotifyNativeMask is what the inotify-native watcher watches on every directory: the events it passes on to
// Tree.Scan, the ones of the directory itself, which tell it that the root is gone, and IN_ONLYDIR | IN_DONT_FOLLOW,
// so that it never watches a file, or a directory through a symlink, that replaced a directory before the watch was
// added.
const inotifyNativeMask = unix.IN_CREATE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_CLOSE_WRITE | unix.IN_DELETE |
	unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_ONLYDIR | unix.IN_DONT_FOLLOW | unix.IN_EXCL_UNLINK

const (
	// inotifyMoveTimeout is how long the watcher waits for the IN_MOVED_TO of a directory that was moved away. The
	// kernel queues both events of a move together, so it only waits that long for a directory that left the tree:
	// then it removes the watches below it.
	inotifyMoveTimeout = 2 * time.Second
	// inotifyRescanMinInterval and inotifyRescanMaxInterval are the bounds of the backoff between two rescans, e.g.
	// after overflows of the event queue: a rescan reads the whole tree.
	inotifyRescanMinInterval = 10 * time.Second
	inotifyRescanMaxInterval = 10 * time.Minute
	// inotifyRetryInterval is how often the watcher tries again to watch the directories it couldn't watch because
	// the limit of inotify watches was reached.
	inotifyRetryInterval = 1 * time.Minute
	// inotifyRemovedTimeout is how long the watcher drops the events of a watch it removed: the kernel can queue an
	// event that was underway after the IN_IGNORED of its watch. inotify_handle_inode_event reads the watch descriptor
	// before it queues the event, and inotify_ignored_and_remove_idr queues IN_IGNORED before it invalidates the watch
	// descriptor, see https://github.com/torvalds/linux/commit/c915d8f5918b, which only keeps an invalid one out.
	inotifyRemovedTimeout = 2 * time.Second
	// inotifyReadBufferSize is the size of the buffer for reading events, room for at least one event with the
	// longest name, see inotify(7).
	inotifyReadBufferSize = 64 * 1024
)

// inotifyNativeWatcher watches a tree with inotify in this process, see
// https://github.com/opencloud-eu/reva/issues/1205
//
// inotify watches single directories, so the watcher walks the tree and watches every directory itself. It adds the
// watch of a directory before reading it: a directory created meanwhile is either in the listing or reported by an
// event, unlike with inotifywait, which reads a directory before watching it, see
// https://github.com/opencloud-eu/reva/issues/1181 and https://github.com/opencloud-eu/reva/issues/1007
//
// All fields below options are only used by the goroutine of Watch, in the order of the kernel's events.
type inotifyNativeWatcher struct {
	options *options.Options
	log     *zerolog.Logger
	// scanFunc is Tree.Scan, ignored is Ignorer.IsIgnored, and assimilate is Tree.WarmupIDCache with assimilation
	scanFunc   func(path string, action watcher.EventAction, isDir bool) error
	ignored    func(path string) bool
	assimilate func(root string) error
	// pruned reports whether everything at and below a path is ignored, see ignoredSubtrees: the watcher doesn't
	// watch such a directory, nor any directory below it.
	pruned func(path string) bool
	// addWatchFunc is unix.InotifyAddWatch; specs replace it to reach the limit of watches
	addWatchFunc func(fd int, path string, mask uint32) (int, error)
	// metrics is defaultInotifyNativeMetrics; specs use their own
	metrics *inotifyNativeMetrics

	fd     int
	root   string
	rootWD int32
	// paths holds the path of every watch descriptor, and wds the watch descriptor of every watched path.
	paths map[int32]string
	wds   map[string]int32
	// moves holds the directories that were moved away, by the cookie of their IN_MOVED_FROM, until their
	// IN_MOVED_TO arrives or inotifyMoveTimeout has passed.
	moves map[uint32]inotifyPendingMove
	// moving holds the watch descriptors of the subtrees in moves, with the cookie of their move, whose events are
	// dropped until the move is paired or has expired: until then, they still have their old paths in the tree, and
	// their events come from outside the tree unless the move is paired. A watch belongs to one move at most: the
	// subtree of a directory moved away later, found by path, can still contain it.
	moving map[int32]uint32
	// removed holds the watch descriptors the watcher removed, with the time of their removal: their late events are
	// dropped for inotifyRemovedTimeout, and don't trigger a rescan like the events of an unknown watch.
	removed map[int32]time.Time
	// unwatched holds the directories that could not be watched because of the limit of inotify watches, to retry.
	unwatched map[string]struct{}
	nextRetry time.Time
	// failures counts the directories the current walk could not watch, and firstFailure names the first of them.
	failures     int
	firstFailure string
	// seen holds the watch descriptors found by a rescan, to remove the ones of directories that are gone.
	seen map[int32]struct{}
	// kept counts the directories whose watches a rescan kept without renewing them, see keepInRescan, and firstKept
	// names the first of them.
	kept      int
	firstKept string

	rescanDue bool
	// rescanReason is the reason of the first lost events since the last rescan, see inotifyNativeMetrics.rescans
	rescanReason  string
	nextRescan    time.Time
	rescanBackoff time.Duration
	// reportedWatches and reportedUnwatched are this watcher's shares of the gauges watches and unwatched of its
	// metrics.
	reportedWatches   int
	reportedUnwatched int

	// rescanning is closed when the last id cache warmup of a rescan is done.
	rescanning chan struct{}
}

// inotifyPendingMove is a directory that was moved away, with the watch descriptors of its subtree.
type inotifyPendingMove struct {
	from string
	wds  []int32
	at   time.Time
}

// inotifyEvent is an event read from inotify. name is empty for events of the watched directory itself.
type inotifyEvent struct {
	wd     int32
	mask   uint32
	cookie uint32
	name   string
}

// newInotifyNativeWatcher returns the watcher of the watch type inotify-native.
func newInotifyNativeWatcher(tree *Tree, o *options.Options, log *zerolog.Logger) (*inotifyNativeWatcher, error) {
	return &inotifyNativeWatcher{
		options:  o,
		log:      log,
		scanFunc: tree.Scan,
		ignored:  tree.Ignorer.IsIgnored,
		pruned:   ignoredSubtrees(tree.Ignorer),
		assimilate: func(root string) error {
			return tree.WarmupIDCache(root, true, false)
		},
		addWatchFunc: unix.InotifyAddWatch,
		metrics:      defaultInotifyNativeMetrics,
	}, nil
}

// Watch watches root recursively and passes every change to Tree.Scan, until ctx is done. It calls watching once it
// watches the whole tree, and returns early if root can't be watched, or is removed, moved or unmounted.
func (w *inotifyNativeWatcher) Watch(ctx context.Context, root string, watching func()) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		w.log.Error().Err(err).Msg("could not set up inotify, the watcher stops")
		return
	}
	// as a non-blocking file, reads go through the runtime's poller, and Close ends a pending Read
	f := os.NewFile(uintptr(fd), "inotify")
	w.init(fd)
	// also when it stops during the walk at startup
	defer w.clearGauges()
	root = filepath.Clean(root)
	w.root = root

	events := make(chan []inotifyEvent, 16)
	stop := make(chan struct{})
	readerDone := make(chan error, 1)
	go func() { readerDone <- readInotifyEvents(f, events, stop) }()
	readerRunning := true
	defer func() {
		close(stop)
		_ = f.Close()
		if readerRunning {
			if err := <-readerDone; err != nil && !errors.Is(err, os.ErrClosed) {
				w.log.Debug().Err(err).Msg("reading inotify events ended")
			}
		}
	}()

	start := time.Now()
	if !w.watchTree(ctx, root) {
		w.log.Error().Str("path", root).Msg("could not watch the root of the tree, the watcher stops")
		return
	}
	if ctx.Err() != nil {
		// stopped during the walk, which takes a while on a big tree
		return
	}
	w.rootWD = w.wds[root]
	w.metrics.walkDuration.WithLabelValues("startup").Observe(time.Since(start).Seconds())
	w.reportFailures("could not watch directories at startup, changes in them are not picked up until they can be watched")
	w.log.Info().Str("path", root).Int("watches", len(w.paths)).Dur("duration", time.Since(start)).Msg("watching")
	watching()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var stats <-chan time.Time
	if w.options.InotifyStatsFrequency > 0 {
		statsTicker := time.NewTicker(w.options.InotifyStatsFrequency)
		defer statsTicker.Stop()
		stats = statsTicker.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-readerDone:
			readerRunning = false
			w.log.Error().Err(err).Msg("could not read inotify events, the watcher stops")
			return
		case evs := <-events:
			for _, e := range evs {
				if !w.handle(ctx, e) {
					return
				}
			}
		case now := <-ticker.C:
			w.expireMoves(now)
			w.expireRemoved(now)
			w.retryUnwatched(ctx, now)
			w.rescanIfDue(ctx, now)
			w.updateGauges()
		case <-stats:
			w.logStats()
		}
	}
}

// init resets the state of the watcher for the inotify file descriptor fd.
func (w *inotifyNativeWatcher) init(fd int) {
	w.fd = fd
	w.paths = map[int32]string{}
	w.wds = map[string]int32{}
	w.moves = map[uint32]inotifyPendingMove{}
	w.moving = map[int32]uint32{}
	w.removed = map[int32]time.Time{}
	w.unwatched = map[string]struct{}{}
	w.rescanBackoff = inotifyRescanMinInterval
}

// readInotifyEvents reads events from f and sends them to events until reading fails, e.g. because f was closed, or
// stop is closed.
func readInotifyEvents(f *os.File, events chan<- []inotifyEvent, stop <-chan struct{}) error {
	buf := make([]byte, inotifyReadBufferSize)
	for {
		n, err := f.Read(buf)
		if err != nil {
			return err
		}
		evs, err := parseInotifyEvents(buf[:n])
		if err != nil {
			return err
		}
		select {
		case events <- evs:
		case <-stop:
			return nil
		}
	}
}

// parseInotifyEvents parses the events in b, as read from an inotify file descriptor, see inotify(7). Names are
// taken as they are, without any decoding: they are bytes, not necessarily valid UTF-8, and may contain newlines.
func parseInotifyEvents(b []byte) ([]inotifyEvent, error) {
	var evs []inotifyEvent
	for len(b) > 0 {
		if len(b) < unix.SizeofInotifyEvent {
			return evs, fmt.Errorf("incomplete inotify event of %d bytes", len(b))
		}
		end := unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(b[12:16]))
		if end > len(b) {
			return evs, fmt.Errorf("inotify event of %d bytes, only %d read", end, len(b))
		}
		name := b[unix.SizeofInotifyEvent:end]
		// the name is padded with NUL bytes
		if i := bytes.IndexByte(name, 0); i >= 0 {
			name = name[:i]
		}
		evs = append(evs, inotifyEvent{
			wd:     int32(binary.NativeEndian.Uint32(b[0:4])),
			mask:   binary.NativeEndian.Uint32(b[4:8]),
			cookie: binary.NativeEndian.Uint32(b[8:12]),
			name:   string(name),
		})
		b = b[end:]
	}
	return evs, nil
}

// handle updates the watches for e and passes it on to Tree.Scan. It returns false if the watcher has to stop.
func (w *inotifyNativeWatcher) handle(ctx context.Context, e inotifyEvent) bool {
	if e.mask&unix.IN_Q_OVERFLOW != 0 {
		w.log.Warn().Msg("the inotify event queue overflowed, events were lost, the tree will be rescanned")
		w.metrics.overflows.Inc()
		w.requestRescan("overflow")
		return true
	}
	w.metrics.countEvent(e.mask)
	dir, known := w.paths[e.wd]
	if e.mask&unix.IN_IGNORED != 0 {
		// the watch is gone: the directory was removed, unmounted, or the watch was removed by the watcher
		if known {
			w.forget(e.wd, dir)
		} else if _, ok := w.removed[e.wd]; ok {
			// a watch the watcher removed: the late events come after this in the queue, so its timeout starts now,
			// however long the events before took
			w.removed[e.wd] = time.Now()
		}
		if e.wd == w.rootWD {
			w.log.Error().Str("path", dir).Msg("the root of the tree is no longer watched, the watcher stops")
			return false
		}
		return true
	}
	if _, ok := w.removed[e.wd]; !known && ok {
		return true
	}
	if !known {
		w.log.Warn().Int32("wd", e.wd).Uint32("mask", e.mask).Str("name", e.name).
			Msg("inotify event of an unknown watch, the tree will be rescanned")
		w.requestRescan("unknown_watch")
		return true
	}
	if e.mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_UNMOUNT) != 0 {
		if e.wd == w.rootWD {
			w.log.Error().Str("path", dir).Uint32("mask", e.mask).
				Msg("the root of the tree was removed, moved or unmounted, the watcher stops")
			return false
		}
		// the events of the parent cover it
		return true
	}
	if _, ok := w.moving[e.wd]; ok {
		// a directory that was moved away, and has left the tree unless its IN_MOVED_TO comes. The kernel queues
		// IN_MOVED_FROM and IN_MOVED_TO of a move together, so these events come from outside the tree, and its old
		// path in the tree is wrong for them. Watching new directories in it would add watches outside the tree too.
		return true
	}

	path := filepath.Join(dir, e.name)
	isDir := e.mask&unix.IN_ISDIR != 0
	switch {
	case e.mask&unix.IN_CREATE != 0:
		if isDir {
			// before Tree.Scan reads it, so that whatever is created in it from now on is either read or reported
			w.watchNewTree(ctx, path)
		}
		w.scan(path, watcher.ActionCreate, isDir)
	case e.mask&unix.IN_MOVED_FROM != 0:
		if isDir {
			m := inotifyPendingMove{from: path, at: time.Now()}
			for _, wd := range w.subtree(path) {
				// a watch of an earlier move left the tree with it: its path is out of date
				if _, ok := w.moving[wd]; !ok {
					m.wds = append(m.wds, wd)
					w.moving[wd] = e.cookie
				}
			}
			w.moves[e.cookie] = m
		}
		w.scan(path, watcher.ActionMoveFrom, isDir)
	case e.mask&unix.IN_MOVED_TO != 0:
		if isDir {
			if m, ok := w.moves[e.cookie]; ok {
				if w.pruned(path) {
					// e.g. a space root renamed for purging: it left the watched tree. A directory moved into the
					// trash of a space has no IN_MOVED_TO, as the trash isn't watched, and leaves by the move timeout.
					w.dropMove(e.cookie, m)
				} else {
					w.moveWatches(e.cookie, m, path)
					w.endMove(e.cookie, m)
				}
			}
			// a directory moved in from outside the tree is new. For one moved within the tree, moveWatches has moved
			// the paths of its watches already, and the walk finds them again: the kernel returns the existing watch
			// descriptor of a watched directory, see addWatch. It also watches directories that were never watched,
			// e.g. at the limit of watches.
			w.watchNewTree(ctx, path)
		}
		w.scan(path, watcher.ActionMove, isDir)
	case e.mask&unix.IN_CLOSE_WRITE != 0:
		w.scan(path, watcher.ActionUpdate, isDir)
	case e.mask&unix.IN_DELETE != 0:
		// the watch of a directory is removed by its IN_IGNORED, never here: a new directory may have the same
		// path already
		w.scan(path, watcher.ActionDelete, isDir)
	}
	return true
}

// scan passes a change to scanFunc in the background, unless path is ignored.
func (w *inotifyNativeWatcher) scan(path string, action watcher.EventAction, isDir bool) {
	if w.ignored(path) {
		return
	}
	go func() {
		if err := w.scanFunc(path, action, isDir); err != nil {
			w.log.Error().Err(err).Str("path", path).Msg("error scanning file")
		}
	}()
}

// watchTree watches dir and every directory below it, except for the pruned ones. It watches each directory before
// reading it, so that every directory created in it meanwhile is either read or reported by an event. It returns
// whether it watches dir: not if it can't, or if dir is pruned.
func (w *inotifyNativeWatcher) watchTree(ctx context.Context, dir string) bool {
	if ctx.Err() != nil || (dir != w.root && w.pruned(dir)) {
		return false
	}
	watched := w.addWatch(dir)
	w.updateGauges()
	if !watched {
		return false
	}
	// on an error, ReadDir returns the entries it read before
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// e.g. not readable since the watch was added: the walk doesn't reach what is below it
		w.keepInRescan(dir)
		w.log.Debug().Err(err).Str("path", dir).Msg("could not read a watched directory")
	}
	for _, e := range entries {
		// Type comes from the directory entry, and is a symlink for a symlink to a directory
		if ctx.Err() != nil {
			break
		}
		if e.IsDir() {
			w.watchTree(ctx, filepath.Join(dir, e.Name()))
		}
	}
	return true
}

// watchNewTree watches a directory that was created or moved into the tree, see watchTree, and reports the
// directories it couldn't watch.
func (w *inotifyNativeWatcher) watchNewTree(ctx context.Context, dir string) {
	w.watchTree(ctx, dir)
	w.reportFailures("could not watch new directories, changes in them are not picked up until they can be watched")
}

// addWatch watches dir. It returns false if dir can't be watched, e.g. because it is gone already, or because the
// limit of inotify watches is reached: then it remembers dir for a retry.
func (w *inotifyNativeWatcher) addWatch(dir string) bool {
	mask := uint32(inotifyNativeMask)
	if dir == w.root {
		// the root may be a symlink to a directory, which the storage accepts, as inotifywait does
		mask &^= unix.IN_DONT_FOLLOW
	}
	wd, err := w.addWatchFunc(w.fd, dir, mask)
	switch {
	case err == nil:
		// the same directory has the same watch descriptor, also after a move the watcher didn't see
		if old, ok := w.paths[int32(wd)]; ok && old != dir && w.wds[old] == int32(wd) {
			delete(w.wds, old)
		}
		w.paths[int32(wd)] = dir
		w.wds[dir] = int32(wd)
		// a directory moved away is back in the tree, also without an IN_MOVED_TO: e.g. moved into a directory that
		// wasn't watched yet, whose walk finds it
		delete(w.moving, int32(wd))
		delete(w.unwatched, dir)
		if w.seen != nil {
			w.seen[int32(wd)] = struct{}{}
		}
		return true
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.ENOMEM):
		// ENOSPC: the limit of watches (max_user_watches) is reached. Every directory is counted once, not on
		// every retry.
		if _, ok := w.unwatched[dir]; !ok {
			inotifyWatchFailures.Inc()
			w.unwatched[dir] = struct{}{}
		}
		if w.failures == 0 {
			w.firstFailure = dir
		}
		w.failures++
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		// gone again, or replaced by a file or a symlink: nothing to watch, also not in a retry
		delete(w.unwatched, dir)
		w.log.Debug().Err(err).Str("path", dir).Msg("not watching a directory")
	case errors.Is(err, unix.EACCES):
		// not readable: nothing to watch, also not in a retry
		delete(w.unwatched, dir)
		w.keepInRescan(dir)
		w.log.Debug().Err(err).Str("path", dir).Msg("not watching a directory")
	default:
		w.keepInRescan(dir)
		w.log.Warn().Err(err).Str("path", dir).Msg("could not watch a directory")
	}
	return false
}

// keepInRescan keeps the watches of dir and below it in a rescan whose walk couldn't renew the watch of dir or couldn't
// read dir, e.g. as dir isn't readable for a while: the watch still works, dir is still there, and the walk doesn't
// reach what is below it. The rescan logs the directories it kept.
func (w *inotifyNativeWatcher) keepInRescan(dir string) {
	if w.seen == nil {
		return
	}
	wds := w.subtree(dir)
	if len(wds) == 0 {
		return
	}
	for _, wd := range wds {
		w.seen[wd] = struct{}{}
	}
	if w.kept == 0 {
		w.firstKept = dir
	}
	w.kept++
}

// reportFailures logs the directories the last walk could not watch, if any, with msg.
func (w *inotifyNativeWatcher) reportFailures(msg string) {
	if w.failures == 0 {
		return
	}
	w.log.Error().Int("directories", w.failures).Str("first", w.firstFailure).Int("watches", len(w.paths)).
		Msg(msg + ": the limit of inotify watches (fs.inotify.max_user_watches) is reached")
	w.failures = 0
	w.firstFailure = ""
}

// forget removes the watch descriptor wd of dir from the maps.
func (w *inotifyNativeWatcher) forget(wd int32, dir string) {
	delete(w.paths, wd)
	delete(w.moving, wd)
	if w.wds[dir] == wd {
		delete(w.wds, dir)
	}
}

// subtree returns the watch descriptors of dir and of the directories below it.
func (w *inotifyNativeWatcher) subtree(dir string) []int32 {
	var wds []int32
	for wd, p := range w.paths {
		if isSubtreeOf(p, dir) {
			wds = append(wds, wd)
		}
	}
	return wds
}

// isSubtreeOf returns whether path is dir or below it.
func isSubtreeOf(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// endMove ends the pending move with cookie: its events are no longer dropped.
func (w *inotifyNativeWatcher) endMove(cookie uint32, m inotifyPendingMove) {
	delete(w.moves, cookie)
	for _, wd := range m.wds {
		if c, ok := w.moving[wd]; ok && c == cookie {
			delete(w.moving, wd)
		}
	}
}

// moveWatches moves the paths of the watches of the pending move with cookie from m.from to to, where its IN_MOVED_TO
// put the directory. The walk of to after it finds them again, see addWatch, but not those of directories that were
// moved on meanwhile, whose IN_MOVED_FROM must find them by their new paths.
func (w *inotifyNativeWatcher) moveWatches(cookie uint32, m inotifyPendingMove, to string) {
	for _, wd := range m.wds {
		old, ok := w.paths[wd]
		if c, moving := w.moving[wd]; !ok || !moving || c != cookie || !isSubtreeOf(old, m.from) {
			continue
		}
		p := to + strings.TrimPrefix(old, m.from)
		if w.wds[old] == wd {
			delete(w.wds, old)
		}
		w.paths[wd] = p
		w.wds[p] = wd
	}
}

// dropMove ends the pending move with cookie of a directory that left the watched tree, and removes the watches of
// its subtree that are still moving: a walk may have found some of them in the tree again, see addWatch, e.g. after
// the directory was moved out and back, which has an IN_MOVED_TO with a cookie of its own, at the same path too.
func (w *inotifyNativeWatcher) dropMove(cookie uint32, m inotifyPendingMove) {
	var gone []int32
	for _, wd := range m.wds {
		if c, ok := w.moving[wd]; ok && c == cookie {
			gone = append(gone, wd)
		}
	}
	w.endMove(cookie, m)
	for _, wd := range gone {
		if p, ok := w.paths[wd]; ok {
			w.removeWatch(wd, p)
		}
	}
}

// expireMoves drops the moves of the directories that were moved away more than inotifyMoveTimeout ago without an
// IN_MOVED_TO: they left the tree. Not while a rescan is due: the IN_MOVED_TO may have been lost, and the walk of the
// rescan finds the directories that are still in the tree, see addWatch.
func (w *inotifyNativeWatcher) expireMoves(now time.Time) {
	if w.rescanDue {
		return
	}
	for cookie, m := range w.moves {
		if now.Sub(m.at) >= inotifyMoveTimeout {
			w.dropMove(cookie, m)
		}
	}
}

// ignoredSubtrees returns a function that reports whether everything at and below path is ignored, see
// Ignorer.IsIgnored: the internal directories of the storage and of its spaces, e.g. the trash, the metadata and the
// uploads, and the spaces that are being purged. The space roots and the directories above them are ignored too, but
// not what is below them.
func ignoredSubtrees(i *ignore.Ignorer) func(path string) bool {
	return func(path string) bool {
		return i.IsChanges(path) || i.IsIndex(path) || i.IsUpload(path) || i.IsTrash(path) || i.IsMetadata(path) ||
			i.IsTemporary(path) || i.IsPurging(path)
	}
}

// removeWatch removes the watch wd of dir. Its events from now on are dropped, also the ones already queued, see
// removed.
func (w *inotifyNativeWatcher) removeWatch(wd int32, dir string) {
	// EINVAL: the watch is gone already, and its IN_IGNORED is still queued
	_, _ = unix.InotifyRmWatch(w.fd, uint32(wd))
	w.forget(wd, dir)
	w.removed[wd] = time.Now()
}

// expireRemoved forgets the watches removed more than inotifyRemovedTimeout ago.
func (w *inotifyNativeWatcher) expireRemoved(now time.Time) {
	for wd, at := range w.removed {
		if now.Sub(at) >= inotifyRemovedTimeout {
			delete(w.removed, wd)
		}
	}
}

// retryUnwatched tries again to watch the directories that couldn't be watched because of the limit of watches, and
// scans the ones it can watch now, as changes in them were missed.
func (w *inotifyNativeWatcher) retryUnwatched(ctx context.Context, now time.Time) {
	if len(w.unwatched) == 0 || now.Before(w.nextRetry) {
		return
	}
	w.nextRetry = now.Add(inotifyRetryInterval)
	dirs := make([]string, 0, len(w.unwatched))
	for dir := range w.unwatched {
		dirs = append(dirs, dir)
	}
	failures := w.failures
	for _, dir := range dirs {
		if _, err := os.Lstat(dir); err != nil {
			delete(w.unwatched, dir)
			continue
		}
		if w.watchTree(ctx, dir) {
			w.scan(dir, watcher.ActionCreate, true)
		}
		if w.failures > failures || ctx.Err() != nil {
			// still at the limit, no use trying the others now
			break
		}
	}
	w.failures = 0
	w.firstFailure = ""
}

// rescanIfDue rescans the tree if events were lost, at most once per backoff interval: it watches every directory
// that isn't watched, removes the watches of directories that are gone, and assimilates the whole tree.
func (w *inotifyNativeWatcher) rescanIfDue(ctx context.Context, now time.Time) {
	if !w.rescanDue || now.Before(w.nextRescan) {
		return
	}
	if w.rescanning != nil {
		select {
		case <-w.rescanning:
		default:
			// the last one is still assimilating
			return
		}
	}
	if !w.nextRescan.IsZero() && now.Sub(w.nextRescan) > inotifyRescanMaxInterval {
		// quiet for a while
		w.rescanBackoff = inotifyRescanMinInterval
	}
	w.metrics.rescans.WithLabelValues(w.rescanReason).Inc()
	w.rescanDue = false
	w.rescanReason = ""
	w.nextRescan = now.Add(w.rescanBackoff)
	w.rescanBackoff = min(2*w.rescanBackoff, inotifyRescanMaxInterval)

	root := w.root
	start := time.Now()
	w.seen = map[int32]struct{}{}
	w.watchTree(ctx, root)
	if ctx.Err() != nil {
		// stopped during the walk: what it hasn't seen isn't gone
		w.seen = nil
		w.kept = 0
		w.firstKept = ""
		return
	}
	for wd, p := range w.paths {
		if _, ok := w.seen[wd]; !ok {
			w.removeWatch(wd, p)
		}
	}
	w.seen = nil
	if w.kept > 0 {
		// not a new rescan: a directory that stays unreadable would make one every inotifyRescanMaxInterval
		w.log.Warn().Int("directories", w.kept).Str("first", w.firstKept).
			Msg("could not renew the watches of directories in a rescan, kept them: directories created below them while events were lost are not watched")
		w.kept = 0
		w.firstKept = ""
	}
	w.reportFailures("could not watch directories in a rescan, changes in them are not picked up until they can be watched")
	w.metrics.walkDuration.WithLabelValues("rescan").Observe(time.Since(start).Seconds())
	w.log.Info().Int("watches", len(w.paths)).Dur("duration", time.Since(start)).Msg("rescanned the watches")

	done := make(chan struct{})
	w.rescanning = done
	go func() {
		defer close(done)
		if err := w.assimilate(root); err != nil {
			w.log.Error().Err(err).Msg("could not assimilate the tree after lost events")
		}
	}()
}

// requestRescan makes the next tick rescan the tree, as events were lost for reason, see
// inotifyNativeMetrics.rescans.
func (w *inotifyNativeWatcher) requestRescan(reason string) {
	if !w.rescanDue {
		w.rescanReason = reason
	}
	w.rescanDue = true
}

// updateGauges brings this watcher's shares of the gauges up to date. It runs for every directory of a walk, so that
// the gauges also grow during a long walk at startup, and on every tick.
func (w *inotifyNativeWatcher) updateGauges() {
	w.metrics.watches.Add(float64(len(w.paths) - w.reportedWatches))
	w.reportedWatches = len(w.paths)
	w.metrics.unwatched.Add(float64(len(w.unwatched) - w.reportedUnwatched))
	w.reportedUnwatched = len(w.unwatched)
}

// clearGauges removes this watcher's shares from the gauges, when it stops.
func (w *inotifyNativeWatcher) clearGauges() {
	w.metrics.watches.Sub(float64(w.reportedWatches))
	w.metrics.unwatched.Sub(float64(w.reportedUnwatched))
	w.reportedWatches, w.reportedUnwatched = 0, 0
}

// countEvent counts an event with mask in events, if it is of one of the types the watcher asks for.
func (m *inotifyNativeMetrics) countEvent(mask uint32) {
	var t string
	switch {
	case mask&unix.IN_CREATE != 0:
		t = "create"
	case mask&unix.IN_MOVED_FROM != 0:
		t = "moved_from"
	case mask&unix.IN_MOVED_TO != 0:
		t = "moved_to"
	case mask&unix.IN_CLOSE_WRITE != 0:
		t = "close_write"
	case mask&unix.IN_DELETE != 0:
		t = "delete"
	default:
		return
	}
	m.events.WithLabelValues(t).Inc()
}

// inotifyWatchLimit returns the limit of inotify watches for the user of this process: the lower of
// fs.inotify.max_user_watches, the limit of the initial user namespace, and user.max_inotify_watches, the one of the
// user namespace of the process, e.g. of a container, which can only be lower. Watches of all processes of the user
// count against it.
func inotifyWatchLimit() (int, error) {
	limit, err := readProcFile("sys/fs/inotify/max_user_watches")
	if err != nil {
		return 0, err
	}
	if ns, err := readProcFile("sys/user/max_inotify_watches"); err == nil && ns < limit {
		limit = ns
	}
	return limit, nil
}

// inotifyMaxUserWatches is the limit of inotify watches, see inotifyWatchLimit, read when the metrics are collected.
// It is linux-only, unlike the other metrics of the watcher in metrics.go.
var inotifyMaxUserWatches = promauto.NewGaugeFunc(prometheus.GaugeOpts{
	Name: "reva_inotify_max_user_watches",
	Help: "The limit of inotify watches of the user of this process, shared by all its processes: the lower of fs.inotify.max_user_watches and user.max_inotify_watches of its user namespace",
}, func() float64 {
	limit, err := inotifyWatchLimit()
	if err != nil {
		return math.NaN()
	}
	return float64(limit)
})

// logStats logs the number of watches in use.
func (w *inotifyNativeWatcher) logStats() {
	ev := w.log.Info().Int("watches", len(w.paths)).Int("unwatched", len(w.unwatched))
	if limit, err := inotifyWatchLimit(); err == nil {
		ev = ev.Int("max_user_watches", limit)
	}
	ev.Msg("Inotify usage stats")
}
