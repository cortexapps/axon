package main

import (
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/profiler"

	"github.com/cortexapps/axon-server/config"
)

// profilerTypes are what the Datadog profiler collects. CPU and heap are its
// defaults. Goroutines show how many streams and calls are parked where, and
// mutex contention is a prime suspect on a server that funnels each stream's
// writes through a lock. Block profiling stays off: it is costly, and Datadog
// recommends against it in production.
var profilerTypes = []profiler.ProfileType{
	profiler.CPUProfile,
	profiler.HeapProfile,
	profiler.GoroutineProfile,
}

// startProfiler starts the Datadog continuous profiler. Service, env and
// version come from DD_SERVICE, DD_ENV and DD_VERSION, which unified service
// tagging already sets on the pod; server_id is added so one pod's profile can
// be told from another's.
func startProfiler(cfg config.Config) error {
	return profiler.Start(
		profiler.WithProfileTypes(profilerTypes...),
		// Also adds MutexProfile. Shares its rate with pprof's.
		profiler.MutexProfileFraction(pprofMutexFraction),
		profiler.WithTags("server_id:"+cfg.ServerID),
	)
}

// startTracer starts the Datadog APM tracer, which also sends Go runtime
// metrics (GC, goroutines, heap) over DogStatsD. Service, env and version
// come from the DD_* unified-tagging variables, as for the profiler.
//
// What gets traced is up to the code: the HTTP adapter creates a span per
// dispatch and per connection-status probe. The gRPC tunnel streams are not
// traced, because each lives for hours and a span per stream would say
// nothing useful.
func startTracer(cfg config.Config) error {
	return tracer.Start(
		tracer.WithRuntimeMetrics(),
		tracer.WithGlobalTag("server_id", cfg.ServerID),
	)
}
