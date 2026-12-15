// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package metadata

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rogpeppe/go-internal/lockedfile"
	"github.com/rs/zerolog/log"
)

// lockWaitWarning is how long lockFile waits for a lock before it logs a warning with the path of the lock
// file. Locks have no timeout: flock blocks until the lock is free, so the warning is what tells which lock
// a request or the watcher hangs on. Once the lock is taken after such a warning, the total wait is logged.
var lockWaitWarning = 10 * time.Second

// lockFile opens and locks the lock file of a node like lockedfile.OpenFile, recording in lm how long it waits
// for the lock and, once the returned lock is closed, how long the lock has been held
func lockFile(path string, flag int, lm lockMetrics) (*heldLock, error) {
	lm.waiting.Inc()
	start := time.Now()
	warning := time.AfterFunc(lockWaitWarning, func() {
		log.Warn().Str("path", path).Dur("waiting", time.Since(start)).Msg("still waiting for a lock")
	})
	f, err := lockedfile.OpenFile(path, flag, 0600)
	warned := !warning.Stop()
	lm.waiting.Dec()
	if err != nil {
		return nil, err
	}
	locked := time.Now()
	lm.wait.Observe(locked.Sub(start).Seconds())
	if warned {
		log.Warn().Str("path", path).Dur("waited", locked.Sub(start)).Msg("got a lock after a long wait")
	}
	return &heldLock{f: f, held: lm.held, since: locked}, nil
}

// heldLock is a locked lock file
type heldLock struct {
	f      *lockedfile.File
	held   prometheus.Observer
	since  time.Time
	closed bool
}

// Close unlocks and closes the lock file. Only the first call records how long the lock has been held: callers
// may unlock explicitly and again in a defer, and the lock is no longer held by then.
func (l *heldLock) Close() error {
	if !l.closed {
		l.closed = true
		l.held.Observe(time.Since(l.since).Seconds())
	}
	return l.f.Close()
}
