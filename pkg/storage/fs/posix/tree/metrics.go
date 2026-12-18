package tree

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// constants for AssimilationCounter labels
	_labelFile    = "file"
	_labelDir     = "dir"
	_labelAdded   = "added"
	_labelUpdated = "updated"
	_labelDeleted = "deleted"
	_labelMoved   = "moved"

	// AssimilationCounter is a Prometheus counter that tracks the number of files and directories assimilated by posixfs.
	AssimilationCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "reva_assimilation_count",
		Help: "Number of files and directories assimilated by posixfs",
	},
		// type can be "file" or "dir"
		// action can be "added", "updated", "deleted", "moved"
		[]string{"type", "action"},
	)

	// AssimilationPendingTasks is a Prometheus gauge that tracks the number of active assimilation tasks.
	AssimilationPendingTasks = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "reva_assimilation_active_tasks",
		Help: "Number of active assimilation tasks in posixfs",
	})

	// inotifyWatchFailures counts how often the inotify watcher of posixfs could not watch a new directory while it
	// runs, e.g. because the limit of inotify watches is reached. Changes in such a directory are not picked up.
	inotifyWatchFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "reva_inotify_watch_failures_total",
		Help: "Number of times the inotify watcher of posixfs could not watch a new directory, changes in it are not picked up",
	})
)

// inotifyNativeMetrics are the metrics of the watch type inotify-native. All its watchers share
// defaultInotifyNativeMetrics, and each adds its own share to the gauges, so that several trees in one process add
// up. Specs give a watcher metrics of its own, which nothing else in the process changes.
type inotifyNativeMetrics struct {
	// watches is the number of inotify watches in use.
	watches prometheus.Gauge
	// unwatched is the number of directories that could not be watched because of the limit of inotify watches,
	// and wait for a retry.
	unwatched prometheus.Gauge
	// overflows counts the overflows of the kernel's inotify event queue, in which events were lost.
	overflows prometheus.Counter
	// rescans counts the rescans of the tree, by the reason of the first lost events: "overflow" or
	// "unknown_watch".
	rescans *prometheus.CounterVec
	// walkDuration is the time it takes to walk the tree and set up its watches, by kind: "startup" or "rescan".
	walkDuration *prometheus.HistogramVec
	// events counts the inotify events received, by type: "create", "moved_from", "moved_to", "close_write" or
	// "delete".
	events *prometheus.CounterVec
}

// defaultInotifyNativeMetrics are the metrics of the inotify-native watchers of the storage.
var defaultInotifyNativeMetrics = newInotifyNativeMetrics(promauto.With(prometheus.DefaultRegisterer))

// newInotifyNativeMetrics creates the metrics of the watch type inotify-native with factory, which registers them,
// unless it was created with a nil registerer.
func newInotifyNativeMetrics(factory promauto.Factory) *inotifyNativeMetrics {
	return &inotifyNativeMetrics{
		watches: factory.NewGauge(prometheus.GaugeOpts{
			Name: "reva_inotify_watches",
			Help: "Number of inotify watches the inotify-native watcher of posixfs uses, updated during its walks and every second",
		}),
		unwatched: factory.NewGauge(prometheus.GaugeOpts{
			Name: "reva_inotify_unwatched_directories",
			Help: "Number of directories the inotify-native watcher of posixfs could not watch because of the limit of inotify watches, changes in them are not picked up until a retry succeeds",
		}),
		overflows: factory.NewCounter(prometheus.CounterOpts{
			Name: "reva_inotify_queue_overflows_total",
			Help: "Number of times the inotify event queue of the inotify-native watcher of posixfs overflowed and events were lost",
		}),
		rescans: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "reva_inotify_rescans_total",
			Help: "Number of rescans of the tree by the inotify-native watcher of posixfs after lost events, by reason",
		}, []string{"reason"}),
		walkDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name: "reva_inotify_walk_duration_seconds",
			Help: "Time the inotify-native watcher of posixfs takes to walk the tree and set up its watches, by kind",
			// 10 ms to 11 min
			Buckets: prometheus.ExponentialBuckets(0.01, 4, 9),
		}, []string{"kind"}),
		events: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "reva_inotify_events_total",
			Help: "Number of inotify events the inotify-native watcher of posixfs received, by type",
		}, []string{"type"}),
	}
}
