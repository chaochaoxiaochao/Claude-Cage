package guestos

import (
	"context"
	"runtime"

	"github.com/sylvinus/agent-vm/internal/host"
)

func Inspect(ctx context.Context) Inspection {
	return linuxInspection(runtime.GOARCH, host.LinuxPrereqs, func() []host.LinuxNetworkWarning {
		return host.LinuxNetworkWarnings(ctx)
	})
}
