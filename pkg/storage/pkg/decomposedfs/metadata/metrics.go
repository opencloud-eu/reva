// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package metadata

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// the metrics of the backends, by the name of the backend, see backendMetrics. A read or write of the
// metadata of a node counts once, however many attributes or files it involves.
var (
	reads = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "reva_metadata_reads_total",
		Help: "Number of times the metadata of a node has been read from the filesystem",
	}, []string{"backend"})
	writes = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "reva_metadata_writes_total",
		Help: "Number of times the metadata of a node has been written to the filesystem",
	}, []string{"backend"})
	cacheLookups = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "reva_metadata_cache_lookups_total",
		Help: "Number of times the metadata of a node has been looked up in the cache, by whether it has been found (result hit) or not (result miss)",
	}, []string{"backend", "result"})
	locksWaiting = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "reva_metadata_lock_waiting",
		Help: "Number of metadata locks being waited for, by the kind of lock",
	}, []string{"backend", "kind"})
	lockWait = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "reva_metadata_lock_wait_seconds",
		Help:    "Time spent waiting for metadata locks, by the kind of lock and whether the node is a space root",
		Buckets: prometheus.ExponentialBuckets(.0001, 4, 10),
	}, []string{"backend", "kind", "space_root"})
	lockHeld = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "reva_metadata_lock_held_seconds",
		Help:    "Time metadata locks have been held, by the kind of lock and whether the node is a space root",
		Buckets: prometheus.ExponentialBuckets(.0001, 4, 10),
	}, []string{"backend", "kind", "space_root"})
)

// lockKind is the kind of a lock, the value of the kind label of the lock metrics
type lockKind string

const (
	// nodeLock is the metadata lock of a node, see Backend.Lock
	nodeLock lockKind = "node"
	// namesLock is the lock on the names in a folder, see NamesLocker
	namesLock lockKind = "names"
)

// backendMetrics are the metrics of a backend
type backendMetrics struct {
	reads       prometheus.Counter
	writes      prometheus.Counter
	cacheHits   prometheus.Counter
	cacheMisses prometheus.Counter
	nodeLocks   lockKindMetrics
	namesLocks  lockKindMetrics
}

// lockKindMetrics are the metrics of one kind of lock. The locks of space roots are the ones every propagation
// in a space ends at, so they are recorded separately.
type lockKindMetrics struct {
	spaceRoot lockMetrics
	other     lockMetrics
}

type lockMetrics struct {
	waiting prometheus.Gauge
	wait    prometheus.Observer
	held    prometheus.Observer
}

func newLockKindMetrics(backend string, kind lockKind) lockKindMetrics {
	waiting := locksWaiting.WithLabelValues(backend, string(kind))
	return lockKindMetrics{
		spaceRoot: lockMetrics{
			waiting: waiting,
			wait:    lockWait.WithLabelValues(backend, string(kind), "true"),
			held:    lockHeld.WithLabelValues(backend, string(kind), "true"),
		},
		other: lockMetrics{
			waiting: waiting,
			wait:    lockWait.WithLabelValues(backend, string(kind), "false"),
			held:    lockHeld.WithLabelValues(backend, string(kind), "false"),
		},
	}
}

func newBackendMetrics(backend string) *backendMetrics {
	return &backendMetrics{
		reads:       reads.WithLabelValues(backend),
		writes:      writes.WithLabelValues(backend),
		cacheHits:   cacheLookups.WithLabelValues(backend, "hit"),
		cacheMisses: cacheLookups.WithLabelValues(backend, "miss"),
		nodeLocks:   newLockKindMetrics(backend, nodeLock),
		namesLocks:  newLockKindMetrics(backend, namesLock),
	}
}

// cacheLookup counts a lookup in the cache
func (m *backendMetrics) cacheLookup(found bool) {
	if found {
		m.cacheHits.Inc()
	} else {
		m.cacheMisses.Inc()
	}
}

// locks returns the metrics for a lock of the given kind on a node
func (m *backendMetrics) locks(n MetadataNode, kind lockKind) lockMetrics {
	km := m.nodeLocks
	if kind == namesLock {
		km = m.namesLocks
	}
	if id := n.GetID(); id != "" && id == n.GetSpaceID() {
		return km.spaceRoot
	}
	return km.other
}
