package grpctunnel

import (
	"go.uber.org/fx"
)

var Module = fx.Module("grpctunnel",
	fx.Provide(NewRegistration),
	fx.Invoke(NewTunnelClient),
)
