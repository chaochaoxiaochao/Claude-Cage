package host

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// qemuBinary is QEMU's emulator for this host's architecture, and the
// way to install it: the command with apt-get's package, or dnf's where there
// is dnf and no apt-get; a general hint where there is neither (NixOS, Arch).
func qemuBinary() (bin, install string) {
	manager := ""
	if _, err := exec.LookPath("apt-get"); err == nil {
		manager = "apt-get"
	} else if _, err := exec.LookPath("dnf"); err == nil {
		manager = "dnf"
	}
	return qemuBinaryFor(runtime.GOARCH, manager)
}

func qemuBinaryFor(goarch, manager string) (bin, install string) {
	bin, deb, rpm := "qemu-system-"+goarch, "qemu-system", "qemu-system-"+goarch+"-core"
	switch goarch {
	case "amd64":
		bin, deb, rpm = "qemu-system-x86_64", "qemu-system-x86", "qemu-system-x86-core"
	case "arm64":
		bin, deb, rpm = "qemu-system-aarch64", "qemu-system-arm", "qemu-system-aarch64-core"
	}
	switch manager {
	case "dnf":
		return bin, "sudo dnf install " + rpm + " qemu-img"
	case "apt-get":
		return bin, "sudo apt-get install " + deb + " qemu-utils"
	}
	return bin, "your distribution's QEMU package (with Nix, 'nix run github:sylvinus/agent-vm' brings its own)"
}

// WSLVersion is 2 or 1 under WSL, from the kernel release, 0 elsewhere.
func WSLVersion() int {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	rel := string(b)
	switch {
	case err != nil:
		return 0
	case strings.Contains(rel, "WSL2"):
		return 2
	case strings.Contains(strings.ToLower(rel), "microsoft"):
		return 1
	}
	return 0
}

// LinuxPrereqs checks what Lima needs to run a QEMU VM on Linux, and says
// how to get it: without this, a failed start says only that it failed. True
// elsewhere.
func LinuxPrereqs(w io.Writer) bool {
	if runtime.GOOS != "linux" {
		return true
	}
	ok := true
	bin, install := qemuBinary()
	// Fedora packages qemu-img apart from the emulator, and Lima runs it on
	// the disk image.
	for _, b := range []string{bin, "qemu-img"} {
		if _, err := exec.LookPath(b); err != nil {
			fmt.Fprintf(w, "Error: Lima needs '%s' on PATH (not found).\n  Install with: %s\n", b, install)
			ok = false
		}
	}
	_, err := os.Stat("/dev/kvm")
	switch {
	case err != nil:
		fmt.Fprintln(w, "Error: /dev/kvm does not exist (KVM unavailable).")
		// Inside WSL the fix is on the Windows side: WSL1 can never run VMs,
		// and WSL2 needs the host to let KVM through.
		switch WSLVersion() {
		case 1:
			fmt.Fprintln(w, "  This looks like WSL1, which cannot run VMs.\n  Upgrade the distribution to WSL2: wsl --set-version <distro> 2")
		case 2:
			fmt.Fprintln(w, "  This looks like WSL2 without nested virtualization: KVM is not\n  passed through from the Windows host. Update WSL (wsl --update),\n  enable virtualization on the host, then retry.")
		default:
			fmt.Fprintln(w, "  Hardware virtualization may be disabled in BIOS, or the kernel\n  lacks KVM support (nested virt in a guest VM, etc.).")
		}
		ok = false
	case !canReadWrite("/dev/kvm"):
		fmt.Fprintln(w, "Error: /dev/kvm exists but you don't have read/write access.")
		if !inGroup("kvm") {
			fmt.Fprintln(w, "  Fix: sudo usermod -aG kvm \"$USER\"\n  Then log out and back in (or run 'newgrp kvm') so the new\n  group membership takes effect.")
		} else {
			fmt.Fprintln(w, "  You're already in the kvm group but /dev/kvm denies access.\n  Check ownership/mode: ls -l /dev/kvm")
		}
		ok = false
	}
	return ok
}

const (
	linuxRecommendedRmemMax = 4 << 20 // 4 MiB, matches dgramPair SO_RCVBUF
	linuxRecommendedWmemMax = 1 << 20 // 1 MiB, matches dgramPair SO_SNDBUF
	linuxNetdevProbeTimeout = 5 * time.Second
)

// LinuxNetworkWarning describes a non-fatal Linux VM networking limitation
// that can degrade stability under heavy traffic.
type LinuxNetworkWarning struct {
	Code    string
	Message string
	Hint    string
	Detail  string
}

func qemuExeFor(goarch, envValue string) string {
	if fields := strings.Fields(envValue); len(fields) > 0 {
		return strings.Trim(fields[0], `"'`)
	}
	bin, _ := qemuBinaryFor(goarch, "")
	return bin
}

func qemuEnvKeyFor(goarch string) string {
	switch goarch {
	case "amd64":
		return "QEMU_SYSTEM_X86_64"
	case "arm64":
		return "QEMU_SYSTEM_AARCH64"
	default:
		return "QEMU_SYSTEM_" + strings.ToUpper(goarch)
	}
}

func hasQEMUNetdev(helpOutput, name string) bool {
	for _, line := range strings.Split(helpOutput, "\n") {
		if strings.TrimSpace(line) == name {
			return true
		}
	}
	return false
}

func readSysctlInt(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	return parseSysctlInt(string(b))
}

func parseSysctlInt(raw string) (int, bool) {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func linuxNetworkWarnings(netdevHelp string, hasNetdevHelp bool, rmemMax, wmemMax int, hasRmem, hasWmem bool) []LinuxNetworkWarning {
	var warnings []LinuxNetworkWarning
	if hasNetdevHelp && !hasQEMUNetdev(netdevHelp, "dgram") {
		warnings = append(warnings, LinuxNetworkWarning{
			Code:    "qemu_no_dgram",
			Message: "QEMU does not support the 'dgram' netdev (requires QEMU 7.2+); falling back to legacy 'socket' netdev, which can stall virtio-net TX under heavy traffic",
			Hint:    "Upgrade QEMU to 7.2+ (on Ubuntu 22.04: sudo add-apt-repository -y ppa:canonical-server/server-backports && sudo apt update && sudo apt install --only-upgrade -y qemu-system-x86 qemu-utils).",
			Detail:  "当前 QEMU 不支持 dgram 网卡后端（需 QEMU 7.2+），将回退到旧版 socket 后端，大流量下可能触发虚拟网卡卡死；Ubuntu 22.04 可通过 ppa:canonical-server/server-backports 升级 qemu-system-x86。",
		})
	}
	if (hasRmem && rmemMax < linuxRecommendedRmemMax) || (hasWmem && wmemMax < linuxRecommendedWmemMax) {
		warnings = append(warnings, LinuxNetworkWarning{
			Code:    "linux_socket_buf_small",
			Message: fmt.Sprintf("Linux socket buffer limits are smaller than Cage's dgram targets (rmem_max=%d, wmem_max=%d; recommended >= %d / %d)", rmemMax, wmemMax, linuxRecommendedRmemMax, linuxRecommendedWmemMax),
			Hint:    "Raise limits in /etc/sysctl.d/99-cage-dgram.conf (net.core.rmem_max = 4194304, net.core.wmem_max = 4194304) and run: sudo sysctl --system",
			Detail:  fmt.Sprintf("宿主机 socket 缓冲区上限偏小（rmem_max=%d、wmem_max=%d），会截断 dgram 缓冲区；建议将 net.core.rmem_max 与 net.core.wmem_max 调至 4194304。", rmemMax, wmemMax),
		})
	}
	return warnings
}

// LinuxNetworkWarnings checks non-fatal Linux QEMU and kernel socket buffer
// conditions that affect VM networking stability. Returns nil outside Linux.
func LinuxNetworkWarnings(ctx context.Context) []LinuxNetworkWarning {
	if runtime.GOOS != "linux" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var netdevHelp string
	var hasNetdevHelp bool
	qemuBin := qemuExeFor(runtime.GOARCH, os.Getenv(qemuEnvKeyFor(runtime.GOARCH)))
	if path, err := exec.LookPath(qemuBin); err == nil {
		probeCtx, cancel := context.WithTimeout(ctx, linuxNetdevProbeTimeout)
		out, err := exec.CommandContext(probeCtx, path, "-netdev", "help").CombinedOutput()
		cancel()
		if err == nil {
			netdevHelp = string(out)
			hasNetdevHelp = true
		}
	}
	rmemMax, hasRmem := readSysctlInt("/proc/sys/net/core/rmem_max")
	wmemMax, hasWmem := readSysctlInt("/proc/sys/net/core/wmem_max")
	return linuxNetworkWarnings(netdevHelp, hasNetdevHelp, rmemMax, wmemMax, hasRmem, hasWmem)
}

// canReadWrite: opening it, which /dev/kvm allows without doing anything.
func canReadWrite(p string) bool {
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

func inGroup(name string) bool {
	u, err := user.Current()
	if err != nil {
		return false
	}
	ids, _ := u.GroupIds()
	g, err := user.LookupGroup(name)
	return err == nil && slices.Contains(ids, g.Gid)
}

// Windows hypervisor preflight failures, printed by setup. The workbench
// recognizes them in the operation log, so keep both texts in sync there.
const (
	HypervisorPlatformMissing = "请启用 Windows Hypervisor Platform（Windows 虚拟机监控程序平台）并重启后再启动环境"
	HypervisorNotReady        = "Windows 虚拟化尚未就绪：请在固件中启用 CPU 虚拟化，启用 Windows Hypervisor Platform 并重启"
)

// WindowsPrereqs checks for QEMU and queries the Windows Hypervisor Platform
// capability without elevation.
// winget's QEMU does not add itself to PATH:
// its default folder goes on PATH for this process. True elsewhere.
func WindowsPrereqs(out, w io.Writer) bool {
	if runtime.GOOS != "windows" {
		return true
	}
	if err := ConfigureWindowsRuntime(); err != nil {
		fmt.Fprintln(w, err)
		return false
	}
	if err := windowsHypervisorReady(); err != nil {
		fmt.Fprintln(w, err)
		return false
	}
	bin, _ := qemuBinary()
	_, imageErr := exec.LookPath("qemu-img")
	if _, err := exec.LookPath(bin); err == nil && imageErr == nil {
		return true
	}
	dir := os.Getenv("AGENT_VM_QEMU_DIR")
	if dir == "" {
		dir = `C:\Program Files\qemu`
	}
	if _, err := os.Stat(filepath.Join(dir, bin+".exe")); err == nil {
		if _, err := os.Stat(filepath.Join(dir, "qemu-img.exe")); err == nil {
			os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			return true
		}
	}
	fmt.Fprintf(w, "Error: Lima needs '%s' on PATH (not found).\n  Install QEMU with: winget install -e --id SoftwareFreedomConservancy.QEMU\n  QEMU also needs the 'Windows Hypervisor Platform' Windows feature (see 'agent-vm doctor').\n", bin)
	return false
}

// WHPXOn is what an administrator runs, once, then reboots, for QEMU to use
// WHPX.
const WHPXOn = "DISM /Online /Enable-Feature /FeatureName:HypervisorPlatform /All"

// WindowsStartHint distinguishes an unavailable hypervisor from a QEMU
// initialization failure on a host where WHPX is already enabled.
func WindowsStartHint(w io.Writer, logs ...string) {
	if runtime.GOOS != "windows" {
		return
	}
	for _, l := range logs {
		if b, err := os.ReadFile(l); err == nil && strings.Contains(strings.ToLower(string(b)), "whpx") {
			if windowsHypervisorReady() == nil {
				fmt.Fprintln(w, "Windows Hypervisor Platform is enabled, but QEMU could not initialize WHPX. Check the original QEMU error and any custom QEMU arguments; Cage uses kernel-irqchip=off for WHPX compatibility.")
				return
			}
			fmt.Fprintf(w, `QEMU could not use the Windows hypervisor. It needs the "Windows Hypervisor
Platform" Windows feature, which an administrator turns on once, followed by
a reboot: in Windows Features, or from an administrator terminal:
  %s
On a managed laptop, that is a request to your IT department.
`, WHPXOn)
			return
		}
	}
}
