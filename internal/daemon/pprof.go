package daemon

import (
	"net"
	"net/http"
	_ "net/http/pprof" // registers /debug/pprof handlers on http.DefaultServeMux
	"os"
	"runtime"
	"strings"
	"time"
)

// pprofEnv names the environment variable that, when set to a listen address
// (e.g. "127.0.0.1:6060"), exposes net/http/pprof and enables per-pass
// resource logging. Profiling is off when it is unset.
const pprofEnv = "ISESS_PPROF"

// startPprof starts the pprof HTTP server if ISESS_PPROF is set. It returns
// the address it listens on, or "" when profiling is disabled.
func startPprof(logf func(string, ...any)) string {
	addr := strings.TrimSpace(os.Getenv(pprofEnv))
	if addr == "" {
		return ""
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logf("pprof: listen %s: %v", addr, err)
		return ""
	}
	go func() { _ = http.Serve(ln, nil) }()
	logf("pprof listening on http://%s/debug/pprof/", ln.Addr())
	return ln.Addr().String()
}

// passStats measures one index/sync pass: wall time, bytes allocated and the
// live heap afterwards.
type passStats struct {
	start      time.Time
	totalAlloc uint64
}

func beginPass() passStats {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return passStats{start: time.Now(), totalAlloc: ms.TotalAlloc}
}

func (p passStats) end(logf func(string, ...any), name string) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	logf("pass %s: %dms alloc=%.1fMB heap_inuse=%.1fMB sys=%.1fMB",
		name, time.Since(p.start).Milliseconds(),
		float64(ms.TotalAlloc-p.totalAlloc)/(1<<20),
		float64(ms.HeapInuse)/(1<<20), float64(ms.Sys)/(1<<20))
}
