package diag

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testProfile = "d95e1629-da5d-4629-a947-5129f0e69e07"

type networkFixture struct {
	t                         *testing.T
	d                         *Diag
	n                         bootNIC
	samples                   []string
	state, config, addr       string
	progress, retry, noAnswer bool
	cancel                    context.CancelFunc
}

func (f *networkFixture) put(dir, file, text string) {
	f.t.Helper()
	path := filepath.Join(dir, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func newNetwork(t *testing.T) *networkFixture {
	t.Helper()
	d, _ := newDiag(t, "")
	// Resolve macOS's /var symlink the same way as the sysfs driver link.
	root, err := filepath.EvalSymlinks(d.Root)
	if err != nil {
		t.Fatal(err)
	}
	d.Root = root
	n := bootNIC{d.path("sys/bus/pci/drivers/r8169"), d.path("sys/devices/pci0000:00/0000:02:09.0/0000:05:00.0"), "enp5s0"}
	f := &networkFixture{t: t, d: d, n: n, samples: []string{"0", "1", "1", "2", "2", "3"},
		state: "70 (connecting (getting IP configuration))\n" + testProfile + "\nyes\n", config: "yes\nauto\n"}
	d.Run = f.run
	f.put(root, "proc/uptime", "32.12 42.01\n")
	f.put(root, "proc/sys/kernel/random/boot_id", "test-boot\n")
	f.put(root, "run/sibyl-diag-network/fixture", "")
	f.put(n.driver, "bind", "")
	f.put(n.driver, "unbind", "")
	f.put(n.device, "modalias", "pci:v000010ECd00008168sv00001458sd0000E000bc02sc00i00\n")
	f.put(n.device, "revision", "0x15\n")
	f.put(n.device, "reset_method", "bus\n")
	f.put(n.device, "reset", "")
	f.put(n.port(), "carrier", "1\n")
	f.put(n.port(), "statistics/tx_packets", "0\n")
	if err := os.Symlink(n.device, filepath.Join(n.driver, filepath.Base(n.device))); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *networkFixture) run(_ context.Context, command string, args ...string) (string, error) {
	switch command + " " + strings.Join(args, " ") {
	case "nm-online -s -q -t 3":
		if len(f.samples) == 0 {
			return "", nil
		}
		f.put(f.n.port(), "queues/tx-0/tx_timeout", f.samples[0])
		if f.progress {
			f.put(f.n.port(), "statistics/tx_packets", f.samples[0])
		}
		f.samples = f.samples[1:]
		return "", errors.New("startup pending")
	case "nmcli -g GENERAL.STATE,GENERAL.CON-UUID,GENERAL.AUTOCONNECT device show enp5s0":
		return f.state, nil
	case "nmcli -g connection.autoconnect,ipv4.method connection show uuid " + testProfile:
		return f.config, nil
	case "ip -o address show dev enp5s0 scope global":
		return f.addr, nil
	case "udevadm settle --timeout=5":
		if attribute(f.n.driver, "bind") != "0000:05:00.0" || attribute(f.n.driver, "unbind") != "0000:05:00.0" {
			f.t.Fatal("wrong device or missing rebind")
		}
		f.put(f.n.port(), "queues/tx-0/tx_timeout", "0")
	case "nmcli -g GENERAL.STATE device show enp5s0":
		return "30 (disconnected)\n", nil
	case "nmcli -w 15 connection up uuid " + testProfile + " ifname enp5s0":
		f.retry = true
	case "ip -4 -o address show dev enp5s0 scope global":
		if f.noAnswer {
			f.cancel()
			return "", nil
		}
		return "2: enp5s0 inet 192.0.2.15/24 scope global dynamic enp5s0", nil
	default:
		f.t.Fatalf("unexpected command %s %v", command, args)
	}
	return "", nil
}

func (f *networkFixture) outcome() string {
	f.t.Helper()
	names := f.d.Incidents()
	if len(names) != 1 || !strings.HasSuffix(names[0], "-network-tx-stall") {
		f.t.Fatalf("missing network incident: %v", names)
	}
	raw := attribute(f.d.IncidentDir(), filepath.Join(names[0], "incident.json"))
	var record struct {
		Boot    string `json:"boot_id"`
		Details struct {
			Timeouts int    `json:"tx_timeouts"`
			Recovery string `json:"recovery"`
		} `json:"details"`
	}
	if json.Unmarshal([]byte(raw), &record) != nil || record.Boot != "test-boot" || record.Details.Timeouts != 3 || strings.Contains(raw, testProfile) || strings.Contains(raw, "192.0.2.") {
		f.t.Fatalf("incomplete or sensitive incident: %s", raw)
	}
	return record.Details.Recovery
}

func TestNetworkBootRecoversOnce(t *testing.T) {
	f := newNetwork(t)
	if err := f.d.NetworkBoot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !f.retry || attribute(f.n.device, "reset") != "1" || f.outcome() != "address-restored" {
		t.Fatal("did not restore the stalled interface with the original profile")
	}
	f.put(f.n.driver, "unbind", "")
	f.samples = []string{"2", "3"}
	if err := f.d.NetworkBoot(t.Context()); err != nil || attribute(f.n.driver, "unbind") != "" || f.outcome() != "already-attempted" {
		t.Fatalf("second recovery not suppressed: %v", err)
	}
}

func TestNetworkBootRefusesUnsafeResets(t *testing.T) {
	for name, alter := range map[string]func(*networkFixture){
		"healthy":            func(f *networkFixture) { f.samples = nil },
		"slow DHCP":          func(f *networkFixture) { f.samples = []string{"0", "0", "0"} },
		"old timeouts":       func(f *networkFixture) { f.samples = []string{"4", "4"} },
		"single timeout":     func(f *networkFixture) { f.samples = []string{"0", "1"} },
		"unreadable counter": func(f *networkFixture) { f.samples = []string{"2", "unknown"} },
		"transmitting":       func(f *networkFixture) { f.progress = true },
		"unplugged":          func(f *networkFixture) { f.put(f.n.port(), "carrier", "0") },
		"other adapter":      func(f *networkFixture) { f.put(f.n.device, "revision", "0x12") },
		"late start":         func(f *networkFixture) { f.put(f.d.Root, "proc/uptime", "60.0 0") },
		"unmanaged":          func(f *networkFixture) { f.state = "10 (unmanaged)\n--\nno" },
		"manual profile":     func(f *networkFixture) { f.config = "yes\nmanual" },
		"already addressed":  func(f *networkFixture) { f.addr = "2: enp5s0 inet6 2001:db8::1/64" },
		"bond member":        func(f *networkFixture) { f.put(f.n.port(), "master", "") },
		"other PCI function": func(f *networkFixture) { f.put(filepath.Dir(f.n.device), "0000:05:00.1/vendor", "0x10ec") },
		"unknown reset":      func(f *networkFixture) { f.put(f.n.device, "reset_method", "pm bus") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newNetwork(t)
			alter(f)
			if err := f.d.NetworkBoot(t.Context()); err != nil || attribute(f.n.driver, "unbind") != "" || attribute(f.n.device, "reset") != "" || f.retry {
				t.Fatalf("unsafe recovery: %v", err)
			}
		})
	}
}

func TestNetworkBootRebindsOnResetError(t *testing.T) {
	f := newNetwork(t)
	path := filepath.Join(f.n.device, "reset")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.d.NetworkBoot(t.Context()); err == nil || !f.retry || f.outcome() != "address-restored-after-rebind" {
		t.Fatalf("reset failure lost or rebind skipped: %v", err)
	}
}

func TestNetworkBootDoesNotClaimRecoveryWithoutAddress(t *testing.T) {
	f := newNetwork(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.cancel, f.noAnswer = cancel, true
	if err := f.d.NetworkBoot(ctx); !errors.Is(err, context.Canceled) || f.outcome() != "verification-interrupted" {
		t.Fatalf("missing interrupted verification: %v", err)
	}
}
