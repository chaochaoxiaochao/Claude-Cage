package guestos

import (
	"io"
	"strings"
	"testing"

	"github.com/sylvinus/agent-vm/internal/host"
)

func TestLinuxInspection(t *testing.T) {
	pass := func(io.Writer) bool { return true }
	fail := func(w io.Writer) bool {
		_, _ = io.WriteString(w, "Error: /dev/kvm does not exist\n")
		return false
	}
	noWarn := func() []host.LinuxNetworkWarning { return nil }

	ready := linuxInspection("amd64", pass, noWarn)
	if ready.Guest != Debian13 || ready.WorkbenchSupport != "supported" || !ready.HostCheckPassed {
		t.Fatalf("amd64 pass = %+v", ready)
	}
	if ready.Detail != "已检测到 Debian 工作台所需的 Linux 虚拟化组件。" {
		t.Fatalf("unexpected detail without warnings: %q", ready.Detail)
	}

	warned := linuxInspection("amd64", pass, func() []host.LinuxNetworkWarning {
		return []host.LinuxNetworkWarning{{Code: "qemu_no_dgram", Detail: "当前 QEMU 不支持 dgram"}}
	})
	if !warned.HostCheckPassed || warned.WorkbenchSupport != "supported" {
		t.Fatalf("warnings must not block HostCheckPassed: %+v", warned)
	}
	if !strings.Contains(warned.Detail, "当前 QEMU 不支持 dgram") {
		t.Fatalf("warning detail missing: %q", warned.Detail)
	}

	missing := linuxInspection("amd64", fail, noWarn)
	if missing.HostCheckPassed || !strings.Contains(missing.Detail, "/dev/kvm") {
		t.Fatalf("amd64 fail = %+v", missing)
	}

	arm := linuxInspection("arm64", pass, noWarn)
	if arm.WorkbenchSupport != "unsupported-host" || arm.HostCheckPassed {
		t.Fatalf("arm64 = %+v", arm)
	}
}
