// Package network gives each VM its own network namespace.
//
// Clones keep their parent's IP and MAC (they're in guest memory), so each VM
// gets its own namespace where that address doesn't clash:
//
//	guest eth0 172.16.0.2 ── tap0 172.16.0.1   (inside netns dupe-<id>)
//	                          veth0 10.200.X.2  ── SNAT/DNAT to 172.16.0.2
//	                            │
//	host  dupe<slot> 10.200.X.1 ── MASQUERADE ── internet
//
// The host reaches each VM at its own 10.200.X.2. Needs root.
package network

import (
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strings"
)

// What the guest sees. The same in every VM.
const (
	GuestIP   = "172.16.0.2"
	GatewayIP = "172.16.0.1"
	GuestMAC  = "06:00:ac:10:00:02"
	TapDevice = "tap0"
	Prefix    = "dupe-"

	subnet = "10.200.0.0/16"
	// /30 per VM in 10.200.0.0/16, slot 0 unused
	MaxSlot = 16383
)

// KernelArgs configures the guest's eth0 at boot without any userspace tooling.
func KernelArgs() string {
	return fmt.Sprintf("ip=%s::%s:255.255.255.252::eth0:off", GuestIP, GatewayIP)
}

func Namespace(vmID string) string { return Prefix + vmID }

func hostVeth(slot int) string { return fmt.Sprintf("dupe%d", slot) }

// HostIP is the host end of a VM's veth; VMIP is where the host reaches the VM.
func HostIP(slot int) netip.Addr { return slotAddr(slot, 1) }
func VMIP(slot int) netip.Addr   { return slotAddr(slot, 2) }

func slotAddr(slot, n int) netip.Addr {
	v := slot*4 + n
	return netip.AddrFrom4([4]byte{10, 200, byte(v >> 8), byte(v)})
}

// Available reports whether we can set up networking at all.
func Available() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("networking needs root (run the daemon with sudo)")
	}
	for _, bin := range []string{"ip", "iptables"} {
		if _, err := exec.LookPath(bin); err != nil {
			return fmt.Errorf("networking needs %s: %w", bin, err)
		}
	}
	return nil
}

// SetupHost installs the host-wide rules once: forwarding, NAT for the
// whole 10.200/16 range, and a drop rule so VMs can't talk to each other.
// Everything lives in DUPE-* chains so TeardownHost removes exactly what we
// added and nothing else (Docker shares these tables).
func SetupHost() error {
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644); err != nil {
		return fmt.Errorf("enable ip_forward: %w", err)
	}
	TeardownHost()
	cmds := [][]string{
		{"iptables", "-t", "nat", "-N", "DUPE-POSTROUTING"},
		{"iptables", "-t", "nat", "-A", "DUPE-POSTROUTING", "-s", subnet, "!", "-d", subnet, "-j", "MASQUERADE"},
		{"iptables", "-t", "nat", "-I", "POSTROUTING", "1", "-j", "DUPE-POSTROUTING"},

		{"iptables", "-N", "DUPE-FORWARD"},
		{"iptables", "-A", "DUPE-FORWARD", "-s", subnet, "-d", subnet, "-j", "DROP"},
		{"iptables", "-A", "DUPE-FORWARD", "-s", subnet, "-j", "ACCEPT"},
		{"iptables", "-A", "DUPE-FORWARD", "-d", subnet, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"},
		{"iptables", "-I", "FORWARD", "1", "-j", "DUPE-FORWARD"},
	}
	return run(cmds...)
}

// TeardownHost removes the host rules. Safe to call when they don't exist.
func TeardownHost() {
	quiet(
		[]string{"iptables", "-t", "nat", "-D", "POSTROUTING", "-j", "DUPE-POSTROUTING"},
		[]string{"iptables", "-t", "nat", "-F", "DUPE-POSTROUTING"},
		[]string{"iptables", "-t", "nat", "-X", "DUPE-POSTROUTING"},
		[]string{"iptables", "-D", "FORWARD", "-j", "DUPE-FORWARD"},
		[]string{"iptables", "-F", "DUPE-FORWARD"},
		[]string{"iptables", "-X", "DUPE-FORWARD"},
	)
}

// Setup creates the namespace, tap and veth pair for one VM.
func Setup(vmID string, slot int) error {
	if slot < 1 || slot > MaxSlot {
		return fmt.Errorf("slot %d out of range", slot)
	}
	ns := Namespace(vmID)
	host, vmAddr := HostIP(slot).String(), VMIP(slot).String()
	in := func(args ...string) []string { return append([]string{"ip", "netns", "exec", ns}, args...) }

	cmds := [][]string{
		{"ip", "netns", "add", ns},
		in("ip", "link", "set", "lo", "up"),
		in("ip", "tuntap", "add", "dev", TapDevice, "mode", "tap"),
		in("ip", "addr", "add", GatewayIP+"/30", "dev", TapDevice),
		in("ip", "link", "set", TapDevice, "up"),

		{"ip", "link", "add", hostVeth(slot), "type", "veth", "peer", "name", "veth0", "netns", ns},
		{"ip", "addr", "add", host + "/30", "dev", hostVeth(slot)},
		{"ip", "link", "set", hostVeth(slot), "up"},
		in("ip", "addr", "add", vmAddr+"/30", "dev", "veth0"),
		in("ip", "link", "set", "veth0", "up"),
		in("ip", "route", "add", "default", "via", host),

		// forwarding and NAT are per namespace, so these only touch this VM
		in("sysctl", "-qw", "net.ipv4.ip_forward=1"),
		in("iptables", "-t", "nat", "-A", "POSTROUTING", "-o", "veth0", "-s", GuestIP, "-j", "SNAT", "--to", vmAddr),
		in("iptables", "-t", "nat", "-A", "PREROUTING", "-i", "veth0", "-d", vmAddr, "-j", "DNAT", "--to", GuestIP),
	}
	if err := run(cmds...); err != nil {
		Teardown(vmID, slot)
		return err
	}
	return nil
}

// Teardown removes a VM's namespace. Deleting the namespace takes the tap,
// both veth ends and its iptables rules with it. Idempotent.
func Teardown(vmID string, slot int) {
	quiet([]string{"ip", "netns", "delete", Namespace(vmID)})
	if slot > 0 {
		quiet([]string{"ip", "link", "delete", hostVeth(slot)})
	}
}

// ListNamespaces returns every dupe-* namespace, so the reconciler can find
// ones that belong to no VM.
func ListNamespaces() []string {
	entries, _ := os.ReadDir("/run/netns")
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), Prefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

func run(cmds ...[]string) error {
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %v: %s", strings.Join(c, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func quiet(cmds ...[]string) {
	for _, c := range cmds {
		exec.Command(c[0], c[1:]...).Run()
	}
}
