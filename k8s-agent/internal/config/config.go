// Package config reads the agent's settings from the environment.
//
// The variable names and defaults are the Kotlin agent's, so the existing Helm
// chart values keep meaning the same thing.
package config

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/cortexapps/axon/k8s-agent/internal/trim"
)

const (
	// EnvCluster names this cluster in Cortex. Unset sends "", exactly as the
	// Kotlin agent did; Cortex treats "" and null as the same, unnamed cluster.
	EnvCluster = "CORTEX_CLUSTER"
	// EnvNamespace restricts listing to one namespace. Unset lists all.
	EnvNamespace = "SELECTED_NAMESPACE"

	EnvTrimManagedFields     = "CORTEX_TRIM_MANAGED_FIELDS"
	EnvTrimLastApplied       = "CORTEX_TRIM_LAST_APPLIED_CONFIGURATION"
	EnvTrimEnvValueMaxLength = "CORTEX_TRIM_ENV_VALUE_MAX_LENGTH"

	// EnvAgentHTTPPort is the Axon agent's HTTP port, the same variable the
	// agent itself reads. The snapshot goes to its /cortex-api passthrough.
	EnvAgentHTTPPort = "HTTP_PORT"

	defaultAgentHTTPPort = 80
)

// Config is the agent's configuration.
type Config struct {
	Cluster       string
	Namespace     string
	Trim          trim.Options
	AgentHTTPPort int
}

// Load reads Config through getenv (os.Getenv outside tests). It fails on a
// value that doesn't parse, as the Kotlin agent failed to start.
func Load(getenv func(string) string) (Config, error) {
	c := Config{
		// Not trimmed: the Kotlin agent sent the value exactly as configured.
		Cluster:       getenv(EnvCluster),
		Namespace:     getenv(EnvNamespace),
		Trim:          trim.Defaults(),
		AgentHTTPPort: defaultAgentHTTPPort,
	}

	var err error
	if c.Trim.ManagedFields, err = boolVar(getenv, EnvTrimManagedFields, c.Trim.ManagedFields); err != nil {
		return Config{}, err
	}
	if c.Trim.LastAppliedConfiguration, err = boolVar(getenv, EnvTrimLastApplied, c.Trim.LastAppliedConfiguration); err != nil {
		return Config{}, err
	}
	if c.Trim.EnvValueMaxLength, err = intVar(getenv, EnvTrimEnvValueMaxLength, c.Trim.EnvValueMaxLength); err != nil {
		return Config{}, err
	}
	if c.AgentHTTPPort, err = intVar(getenv, EnvAgentHTTPPort, c.AgentHTTPPort); err != nil {
		return Config{}, err
	}
	if c.AgentHTTPPort <= 0 || c.AgentHTTPPort > 65535 {
		return Config{}, fmt.Errorf("%s must be a port number, but is %d", EnvAgentHTTPPort, c.AgentHTTPPort)
	}
	return c, nil
}

// boolVar accepts what Spring's boolean conversion accepted, so a value that
// worked for the Kotlin agent works here: true/on/yes/1 and false/off/no/0,
// case-insensitive. Empty means the default.
func boolVar(getenv func(string) string, name string, def bool) (bool, error) {
	v := strings.ToLower(strings.TrimSpace(getenv(name)))
	switch v {
	case "":
		return def, nil
	case "true", "on", "yes", "1":
		return true, nil
	case "false", "off", "no", "0":
		return false, nil
	}
	return false, fmt.Errorf("%s must be true or false, but is %q", name, getenv(name))
}

func intVar(getenv func(string) string, name string, def int) (int, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s must be a whole number, but is %q", name, getenv(name))
	}
	return n, nil
}
