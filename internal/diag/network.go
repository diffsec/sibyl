package diag

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Match the affected onboard Gigabyte RTL8168h, not every r8169 device.
const onboardRTL = "pci:v000010ECd00008168sv00001458sd0000E000bc02sc00i00"

var (
	pciAddress = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	profileID  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

type bootNIC struct {
	driver, device, name string
}

func attribute(dir, name string) string {
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return strings.TrimSpace(string(b))
}

func (d *Diag) onboardNIC() (bootNIC, bool) {
	driver := d.path("sys/bus/pci/drivers/r8169")
	entries, err := os.ReadDir(driver)
	if err != nil {
		return bootNIC{}, false
	}
	var nic bootNIC
	for _, e := range entries {
		if !pciAddress.MatchString(e.Name()) {
			continue
		}
		dev, err := filepath.EvalSymlinks(filepath.Join(driver, e.Name()))
		if err != nil || attribute(dev, "modalias") != onboardRTL || attribute(dev, "revision") != "0x15" {
			continue
		}
		ports, err := os.ReadDir(filepath.Join(dev, "net"))
		if err != nil || len(ports) != 1 || nic.name != "" {
			return bootNIC{}, false
		}
		nic = bootNIC{driver, dev, ports[0].Name()}
	}
	return nic, nic.name != ""
}

func (n bootNIC) port() string { return filepath.Join(n.device, "net", n.name) }

// A secondary bus reset is safe only behind a dedicated bridge. The kernel's
// PCI reset attribute performs its own isolation checks as well.
func (n bootNIC) isolated() bool {
	if attribute(n.device, "reset_method") != "bus" || !pciAddress.MatchString(filepath.Base(filepath.Dir(n.device))) {
		return false
	}
	entries, err := os.ReadDir(filepath.Dir(n.device))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if pciAddress.MatchString(entry.Name()) && entry.Name() != filepath.Base(n.device) {
			return false
		}
	}
	ports, err := os.ReadDir(n.port())
	if err != nil {
		return false
	}
	for _, entry := range ports {
		if entry.Name() == "master" || strings.HasPrefix(entry.Name(), "upper_") {
			return false
		}
	}
	_, err = os.Stat(filepath.Join(n.device, "reset"))
	return err == nil
}

type txSample struct {
	timeouts, packets uint64
}

func (n bootNIC) sample() (txSample, bool) {
	q, qerr := strconv.ParseUint(attribute(n.port(), "queues/tx-0/tx_timeout"), 10, 64)
	p, perr := strconv.ParseUint(attribute(n.port(), "statistics/tx_packets"), 10, 64)
	return txSample{q, p}, qerr == nil && perr == nil && attribute(n.port(), "carrier") == "1"
}

func (d *Diag) earlyBoot() bool {
	seconds, _, _ := strings.Cut(attribute(d.Root, "proc/uptime"), " ")
	up, err := strconv.ParseFloat(seconds, 64)
	return err == nil && up >= 0 && up < 60
}

// NetworkBoot runs alongside NetworkManager-wait-online. Never take down a
// working connection, or mistake slow DHCP or an unplugged cable for a stall.
func (d *Diag) NetworkBoot(ctx context.Context) error {
	n, ok := d.onboardNIC()
	if !ok || !d.earlyBoot() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	var prev txSample
	for range 16 {
		// Stop immediately on normal NetworkManager startup, even on an
		// intentionally offline host. Only hardware evidence can trigger repair.
		if _, err := d.Run(ctx, "nm-online", "-s", "-q", "-t", "3"); err == nil || ctx.Err() != nil || !d.earlyBoot() {
			return ctx.Err()
		}
		curr, linked := n.sample()
		if !linked {
			prev = txSample{}
			continue
		}
		if prev.timeouts > 0 && curr.timeouts >= 3 && curr.timeouts > prev.timeouts && curr.packets == prev.packets {
			return d.txStall(ctx, n, curr)
		}
		prev = curr
	}
	return nil
}

// Require an existing, autoconnecting DHCP profile still acquiring an IP.
// Do not use `nmcli device connect`: that can create a new profile.
func (d *Diag) stalledProfile(ctx context.Context, n bootNIC) string {
	out, err := d.Run(ctx, "nmcli", "-g", "GENERAL.STATE,GENERAL.CON-UUID,GENERAL.AUTOCONNECT", "device", "show", n.name)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if err != nil || len(lines) != 3 || !strings.HasPrefix(lines[0], "70 ") || !profileID.MatchString(lines[1]) || lines[2] != "yes" {
		return ""
	}
	profile := lines[1]
	out, err = d.Run(ctx, "nmcli", "-g", "connection.autoconnect,ipv4.method", "connection", "show", "uuid", profile)
	if err != nil || strings.TrimSpace(out) != "yes\nauto" {
		return ""
	}
	out, err = d.Run(ctx, "ip", "-o", "address", "show", "dev", n.name, "scope", "global")
	if err != nil || strings.TrimSpace(out) != "" {
		return ""
	}
	return profile
}

func (d *Diag) txStall(ctx context.Context, n bootNIC, sample txSample) error {
	// This runs before the user manager. Capture only network facts, not a
	// full GPU/Podman incident that would wait on services ordered after us.
	const reason = "network-tx-stall"
	now := d.Now().UTC()
	path := filepath.Join(d.IncidentDir(), now.Format("20060102T150405Z")+"-"+reason, "incident.json")
	details := map[string]any{"driver": "r8169", "pci": filepath.Base(n.device), "interface": n.name,
		"carrier": true, "tx_timeouts": sample.timeouts, "tx_packets": sample.packets}
	record := d.incidentMetadata(now, reason, details)
	save := func(stage string) error {
		details["recovery"] = stage
		d.Log.Warn(reason, "interface", n.name, "timeouts", sample.timeouts, "recovery", stage)
		return d.writeJSON(path, record, 0o640)
	}
	if err := save("detected"); err != nil {
		return err
	}
	defer d.PruneIncidents()
	profile := d.stalledProfile(ctx, n)
	if profile == "" || !n.isolated() {
		return save("ineligible")
	}
	if err := os.Mkdir(d.path("run/sibyl-diag-network/attempted"), 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return save("already-attempted")
		}
		return err
	}
	current, ok := d.onboardNIC()
	last, linked := n.sample()
	if !ok || current != n || !linked || last != sample || !d.earlyBoot() || ctx.Err() != nil {
		return save("state-changed")
	}
	if err := save("resetting"); err != nil {
		return err
	}
	stage, err := d.resetNIC(ctx, n, profile)
	return errors.Join(err, save(stage))
}

func writeAttribute(dir, name, value string) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(value)
	return errors.Join(err, f.Close())
}

func (d *Diag) resetNIC(ctx context.Context, n bootNIC, profile string) (string, error) {
	bdf := filepath.Base(n.device)
	if err := writeAttribute(n.driver, "unbind", bdf); err != nil {
		return "unbind-failed", err
	}
	// No early returns between unbinding and rebinding, even on reset error.
	resetErr := writeAttribute(n.device, "reset", "1")
	if err := writeAttribute(n.driver, "bind", bdf); err != nil {
		return "rebind-failed", errors.Join(resetErr, err)
	}
	if _, err := d.Run(ctx, "udevadm", "settle", "--timeout=5"); err != nil {
		return "udev-failed", err
	}
	if current, ok := d.onboardNIC(); !ok || current != n {
		return "device-changed", errors.New("rebound Ethernet device not found under original name")
	}
	// NetworkManager normally autoconnects on hotplug. Retry only the
	// original profile and only if the device is still disconnected.
	state, err := d.Run(ctx, "nmcli", "-g", "GENERAL.STATE", "device", "show", n.name)
	if err == nil && strings.HasPrefix(state, "30 ") {
		_, err = d.Run(ctx, "nmcli", "-w", "15", "connection", "up", "uuid", profile, "ifname", n.name)
		if err != nil {
			d.Log.Warn("Ethernet profile activation failed", "interface", n.name)
		}
	}
	for range 15 {
		addr, err := d.Run(ctx, "ip", "-4", "-o", "address", "show", "dev", n.name, "scope", "global")
		if sample, linked := n.sample(); linked && sample.timeouts == 0 && err == nil && strings.TrimSpace(addr) != "" {
			if resetErr != nil {
				return "address-restored-after-rebind", resetErr
			}
			return "address-restored", nil
		}
		select {
		case <-ctx.Done():
			return "verification-interrupted", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return "no-healthy-address", errors.Join(resetErr, fmt.Errorf("%s did not recover after rebind", n.name))
}
