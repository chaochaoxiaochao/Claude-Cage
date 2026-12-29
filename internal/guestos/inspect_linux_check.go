package guestos

import (
	"bytes"
	"io"
	"strings"

	"github.com/sylvinus/agent-vm/internal/host"
)

// linuxInspection reports the Debian workbench prerequisites of a Linux host.
// It has no build constraint so the decision is testable on every platform.
func linuxInspection(goarch string, check func(io.Writer) bool, warnings func() []host.LinuxNetworkWarning) Inspection {
	r := Inspection{Guest: Debian13, WorkbenchSupport: "supported"}
	if goarch != "amd64" {
		r.WorkbenchSupport = "unsupported-host"
		r.Detail = "Linux 桌面发行包面向 x86_64 主机。"
		return r
	}
	var details bytes.Buffer
	r.HostCheckPassed = check(&details)
	r.Detail = strings.TrimSpace(details.String())
	if r.HostCheckPassed {
		r.Detail = "已检测到 Debian 工作台所需的 Linux 虚拟化组件。"
		if warnings != nil {
			var notes []string
			for _, w := range warnings() {
				if w.Detail != "" {
					notes = append(notes, w.Detail)
				}
			}
			if len(notes) > 0 {
				r.Detail += " 注意：" + strings.Join(notes, " ")
			}
		}
	}
	return r
}
