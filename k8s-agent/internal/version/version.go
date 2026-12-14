// Package version holds the version the agent reports to Cortex.
package version

// Version is sent to Cortex as the snapshot's agentVersion. The Kotlin agent
// it replaces always reported "0.0.2", so any 2.x value identifies this one.
//
// Release builds set it with:
//
//	-ldflags "-X github.com/cortexapps/axon/k8s-agent/internal/version.Version=2.0.0"
var Version = "2.0.0-dev"
