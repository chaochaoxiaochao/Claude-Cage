package host

import (
	"strings"
	"testing"
)

func TestHasQEMUNetdev(t *testing.T) {
	qemu62 := "Available netdev backend types:\nsocket\nhubport\ntap\nuser\n"
	qemu90 := "Available netdev backend types:\nsocket\nhubport\ntap\nuser\nstream\ndgram\n"
	if hasQEMUNetdev(qemu62, "dgram") {
		t.Fatal("QEMU 6.2 netdev list should not match dgram")
	}
	if !hasQEMUNetdev(qemu90, "dgram") {
		t.Fatal("QEMU 9.0 netdev list should match dgram")
	}
	if hasQEMUNetdev("Available netdev backend types:\nmy-dgram-custom\n", "dgram") {
		t.Fatal("substring match should not count as dgram netdev")
	}
}

func TestQemuExeFor(t *testing.T) {
	if got := qemuExeFor("amd64", ""); got != "qemu-system-x86_64" {
		t.Fatalf("default amd64 = %q", got)
	}
	if got := qemuExeFor("arm64", ""); got != "qemu-system-aarch64" {
		t.Fatalf("default arm64 = %q", got)
	}
	if got := qemuExeFor("amd64", "/opt/qemu/bin/qemu-system-x86_64 -foo"); got != "/opt/qemu/bin/qemu-system-x86_64" {
		t.Fatalf("env override = %q", got)
	}
}

func TestParseSysctlInt(t *testing.T) {
	if v, ok := parseSysctlInt("4194304\n"); !ok || v != 4194304 {
		t.Fatalf("got %d, %v", v, ok)
	}
	if _, ok := parseSysctlInt("-1"); ok {
		t.Fatal("negative sysctl should be rejected")
	}
	if _, ok := parseSysctlInt("not-a-number"); ok {
		t.Fatal("non-numeric sysctl should be rejected")
	}
}

func TestLinuxNetworkWarnings(t *testing.T) {
	qemu62 := "Available netdev backend types:\nsocket\ntap\nuser\n"
	qemu90 := "Available netdev backend types:\nsocket\ntap\nuser\ndgram\n"

	if got := linuxNetworkWarnings(qemu90, true, 4<<20, 4<<20, true, true); len(got) != 0 {
		t.Fatalf("expected no warnings on QEMU 9.0 with 4 MiB buffers, got %+v", got)
	}

	got := linuxNetworkWarnings(qemu62, true, 212992, 212992, true, true)
	if len(got) != 2 {
		t.Fatalf("expected 2 warnings on QEMU 6.2 with 208 KiB buffers, got %+v", got)
	}
	if got[0].Code != "qemu_no_dgram" || !strings.Contains(got[0].Hint, "canonical-server/server-backports") {
		t.Fatalf("unexpected qemu warning: %+v", got[0])
	}
	if got[1].Code != "linux_socket_buf_small" || !strings.Contains(got[1].Hint, "4194304") {
		t.Fatalf("unexpected sysctl warning: %+v", got[1])
	}

	// Only rmem_max below 4 MiB still triggers the buffer warning.
	got = linuxNetworkWarnings(qemu90, true, 2<<20, 2<<20, true, true)
	if len(got) != 1 || got[0].Code != "linux_socket_buf_small" {
		t.Fatalf("expected single buffer warning when rmem_max < 4 MiB, got %+v", got)
	}

	// Missing probe outputs produce no spurious warnings.
	if got := linuxNetworkWarnings("", false, 0, 0, false, false); len(got) != 0 {
		t.Fatalf("expected no warnings when probes unavailable, got %+v", got)
	}
}
