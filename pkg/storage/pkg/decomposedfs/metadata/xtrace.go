package metadata

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"
)

// XTrace is throwaway instrumentation for opencloud-eu/reva#1167. Never merge.
func XTrace(what, path string, attribs map[string][]byte) {
	v, ok := attribs["user.oc.treesize"]
	if !ok || !strings.Contains(path, "/users/") {
		return
	}
	pcs := make([]uintptr, 20)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	var st []string
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, "reva") {
			fn := f.Function[strings.LastIndex(f.Function, "/")+1:]
			st = append(st, fmt.Sprintf("%s:%d", fn, f.Line))
		}
		if !more {
			break
		}
	}
	fmt.Fprintf(os.Stderr, "XTRACE %s %s %s treesize=%s stack=%s\n", time.Now().Format("15:04:05.000000"), what, path, v, strings.Join(st, " < "))
}
