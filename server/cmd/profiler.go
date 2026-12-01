package main

import (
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
