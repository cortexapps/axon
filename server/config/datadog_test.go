package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPprofAddrFromEnv(t *testing.T) {
	t.Run("off by default", func(t *testing.T) {
		t.Setenv("PPROF_ADDR", "")
		require.Empty(t, NewConfigFromEnv().PprofAddr)
	})

	t.Run("set from PPROF_ADDR", func(t *testing.T) {
		t.Setenv("PPROF_ADDR", "127.0.0.1:6060")
		cfg := NewConfigFromEnv()
		require.Equal(t, "127.0.0.1:6060", cfg.PprofAddr)

		// Whether profiling is on belongs in the startup config line.
		var logged string
		for _, f := range cfg.Fields() {
			if f.Key == "pprof_addr" {
				logged = f.String
			}
		}
		require.Equal(t, "127.0.0.1:6060", logged)
	})
}

func TestProfilingEnabledFromEnv(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"", false},
		{"false", false},
		// Datadog's "auto" mode is not supported here; it stays off.
		{"auto", false},
		{"nonsense", false},
		{"true", true},
		{"1", true},
	} {
		t.Run("DD_PROFILING_ENABLED="+tc.val, func(t *testing.T) {
			t.Setenv("DD_PROFILING_ENABLED", tc.val)
			require.Equal(t, tc.want, NewConfigFromEnv().ProfilingEnabled)
		})
	}
}

func TestTracingEnabledFromEnv(t *testing.T) {
	for val, want := range map[string]bool{"": false, "false": false, "auto": false, "true": true} {
		t.Run("DD_TRACE_ENABLED="+val, func(t *testing.T) {
			t.Setenv("DD_TRACE_ENABLED", val)
			require.Equal(t, want, NewConfigFromEnv().TracingEnabled)
		})
	}
}
