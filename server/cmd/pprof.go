package main

import (
	"net/http"
	"net/http/pprof"
	"runtime"
	"time"
)

// pprofMutexFraction samples 1 in this many mutex contention events while
// pprof is on. Lock contention is a prime suspect on a server that funnels
// every stream's writes through a mutex, and at 1/100 the cost is negligible.
// Block profiling stays off: it is far more expensive.
const pprofMutexFraction = 100

// newPprofServer serves the standard net/http/pprof handlers on addr, on a
// mux of its own so nothing else is reachable there. It also turns on mutex
// profiling, which is otherwise empty.
//
// Typical use against a pod, with PPROF_ADDR=127.0.0.1:6060:
//
//	kubectl port-forward pod/<pod> 6060:6060
//	go tool pprof -http=: 'http://localhost:6060/debug/pprof/profile?seconds=60'
func newPprofServer(addr string) *http.Server {
	runtime.SetMutexProfileFraction(pprofMutexFraction)
	return &http.Server{
		Addr:              addr,
		Handler:           newPprofMux(),
		ReadHeaderTimeout: 10 * time.Second,
	}
}

func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	// Index serves every named profile (heap, goroutine, mutex, allocs, ...)
	// under /debug/pprof/<name>; the rest need their own handlers.
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}
