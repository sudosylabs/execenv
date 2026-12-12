//go:build linux

package isolated

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/sudosylabs/execenv"
)

// Serializes discovery and assignment of the host side of each link.
var networkSetup sync.Mutex

// setupAllowlist creates a host tap and a per-grant filter so only the
// operator dests are reachable from the guest. Fail closed if the
// filter cannot be installed; never boot an open NIC.
func setupAllowlist(att netAttach, dests []string) (*netAttach, error) {
	allow, err := parseAllow(dests)
	if err != nil {
		return nil, err
	}
	if len(allow) == 0 {
		return nil, execenv.ErrNetwork
	}
	networkSetup.Lock()
	defer networkSetup.Unlock()
	att.Allow = allow
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	if addressInUse(att, addrs) {
		return nil, subnetTaken
	}
	tap, err := createTap(runIP, att)
	if err != nil {
		if tap != nil {
			return failedAttach(&att, tap, err)
		}
		return nil, err
	}
	return guardAttach(att, allow, tap)
}

// createTap makes the host end of a grant's link and returns its removal.
// The kernel gives a new tap a random address, so the planned one is set
// before the link comes up: a guest restored from a suspended machine
// keeps its neighbour entry for the host and is never asked to re-resolve
// it. A nil removal means nothing was created.
func createTap(run func(...string) error, att netAttach) (func() error, error) {
	if err := run("tuntap", "add", "dev", att.Dev, "mode", "tap"); err != nil {
		return nil, err
	}
	tap := func() error { return deleteTap(run, att.Dev) }
	for _, args := range [][]string{
		{"link", "set", "dev", att.Dev, "address", att.HostMAC},
		{"addr", "add", fmt.Sprintf("%s/%d", att.HostIP, att.Prefix), "dev", att.Dev},
		{"link", "set", "dev", att.Dev, "up"},
	} {
		if err := run(args...); err != nil {
			return tap, err
		}
	}
	return tap, nil
}

func addressInUse(att netAttach, addrs []net.Addr) bool {
	hostIP := net.ParseIP(att.HostIP)
	guestIP := net.ParseIP(att.GuestIP)
	_, grantNet, err := net.ParseCIDR(fmt.Sprintf("%s/%d", att.HostIP, att.Prefix))
	if err != nil {
		return true
	}
	for _, addr := range addrs {
		if assigned, ok := addr.(*net.IPNet); ok &&
			(assigned.Contains(hostIP) || assigned.Contains(guestIP) || grantNet.Contains(assigned.IP)) {
			return true
		}
	}
	return false
}

// guardAttach installs the per-grant filter and NAT on the host end of a
// grant's link. Failure unwinds everything, including cleanup's steps.
func guardAttach(att netAttach, allow []net.IPNet, tap func() error) (*netAttach, error) {
	cleanup := func() error {
		if tap != nil {
			if err := tap(); err != nil {
				return err
			}
			tap = nil
		}
		return releaseRules(att)
	}
	fail := func(err error) (*netAttach, error) { return failedAttach(&att, cleanup, err) }
	if err := enableSysctl("/proc/sys/net/ipv6/conf/" + att.Dev + "/disable_ipv6"); err != nil {
		return fail(err)
	}
	if err := installFilter(att.Dev, filterChain(att.Dev), allow); err != nil {
		return fail(err)
	}
	if err := enableSysctl("/proc/sys/net/ipv4/ip_forward"); err != nil {
		return fail(err)
	}
	if err := installNAT(fmt.Sprintf("%s/%d", att.HostIP, att.Prefix), allow); err != nil {
		return fail(err)
	}
	att.cleanup = cleanup
	return &att, nil
}

func failedAttach(att *netAttach, cleanup func() error, cause error) (*netAttach, error) {
	att.cleanup = cleanup
	if err := att.close(); err != nil {
		return att, errors.Join(cause, err)
	}
	return nil, cause
}

func releaseRules(att netAttach) error {
	return errors.Join(
		removeFilter(att.Dev, filterChain(att.Dev)),
		removeNAT(fmt.Sprintf("%s/%d", att.HostIP, att.Prefix), att.Allow),
	)
}

// releaseAttach uses the same ownership boundaries for an adopted grant.
func releaseAttach(att *netAttach) error {
	if err := deleteTap(runIP, att.Dev); err != nil {
		return err
	}
	return releaseRules(*att)
}

func deleteTap(run func(...string) error, dev string) error {
	err := run("link", "delete", dev)
	if err != nil && strings.Contains(err.Error(), "Cannot find device") {
		return nil
	}
	return err
}

// cleanStaleLinks removes what a crashed daemon's allowlist grants left on
// the host: grant taps, per-grant filter chains with their FORWARD and
// INPUT jumps, and grant MASQUERADE rules. NAT rules are found by listing,
// not rebuilt from configuration, so they are removed even if the operator
// allowlist changed across the restart. Only names and rules in exactly the
// shape this package creates are touched. An identified deletion failure
// stops recovery so the daemon can retry before admitting new grants.
func cleanStaleLinks(adopted []*netAttach) error {
	var result error
	keep := map[string]bool{}
	var keepNets []string
	for _, att := range adopted {
		keep[att.Dev] = true
		keepNets = append(keepNets, strings.TrimSuffix(att.HostIP, ".1")+".")
	}
	devs := map[string]bool{}
	if entries, err := os.ReadDir("/sys/class/net"); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			// tun_flags marks a tun/tap device.
			if _, err := os.Stat("/sys/class/net/" + name + "/tun_flags"); err == nil && staleGrantDev(name) && !keep[name] {
				devs[name] = true
			}
		}
	}
	// Never leave a stale tap connected after removing its filter.
	for dev := range devs {
		if err := deleteTap(runIP, dev); err != nil {
			return err
		}
	}
	if out, err := exec.Command("iptables", "-S").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if dev, ok := staleGrantChain(line); ok && !keep[dev] {
				result = errors.Join(result, removeFilter(dev, filterChain(dev)))
			}
		}
	}
	if out, err := exec.Command("iptables", "-t", "nat", "-S", "POSTROUTING").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if args, ok := staleGrantNAT(line); ok && !mentionsAny(line, keepNets) {
				result = errors.Join(result, deleteRule(runIPTables, args...))
			}
		}
	}
	for dev := range devs {
		result = errors.Join(result, removeFilter(dev, filterChain(dev)))
	}
	return result
}

func mentionsAny(line string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.Contains(line, p) {
			return true
		}
	}
	return false
}

func installFilter(iface, chain string, allow []net.IPNet) error {
	if err := runIPTables("-N", chain); err != nil {
		return err
	}
	for _, n := range allow {
		if err := runIPTables("-A", chain, "-d", n.String(), "-j", "ACCEPT"); err != nil {
			_ = removeFilter(iface, chain)
			return err
		}
	}
	if err := runIPTables("-A", chain, "-j", "DROP"); err != nil {
		_ = removeFilter(iface, chain)
		return err
	}
	if err := runIPTables("-I", "FORWARD", "1", "-i", iface, "-j", chain); err != nil {
		_ = removeFilter(iface, chain)
		return err
	}
	if err := runIPTables("-I", "FORWARD", "1", "-o", iface, "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT"); err != nil {
		_ = removeFilter(iface, chain)
		return err
	}
	if err := runIPTables("-I", "INPUT", "1", "-i", iface, "-j", chain); err != nil {
		_ = removeFilter(iface, chain)
		return err
	}
	return nil
}

func installNAT(guestNet string, allow []net.IPNet) error {
	for _, n := range allow {
		if err := runIPTables("-t", "nat", "-A", "POSTROUTING", "-s", guestNet, "-d", n.String(), "-j", "MASQUERADE"); err != nil {
			_ = removeNAT(guestNet, allow)
			return err
		}
	}
	return nil
}

func removeNAT(guestNet string, allow []net.IPNet) error {
	var result error
	for _, n := range allow {
		result = errors.Join(result, deleteRule(runIPTables, "-t", "nat", "-D", "POSTROUTING", "-s", guestNet, "-d", n.String(), "-j", "MASQUERADE"))
	}
	return result
}

func enableSysctl(path string) error {
	if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) == "1" {
		return nil
	}
	return os.WriteFile(path, []byte("1"), 0)
}

func removeFilter(iface, chain string) error {
	return removeFilterWith(runIPTables, iface, chain)
}

func removeFilterWith(run func(...string) error, iface, chain string) error {
	return errors.Join(
		deleteRule(run, "-D", "FORWARD", "-i", iface, "-j", chain),
		deleteRule(run, "-D", "FORWARD", "-o", iface, "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT"),
		deleteRule(run, "-D", "INPUT", "-i", iface, "-j", chain),
		deleteRule(run, "-F", chain),
		deleteRule(run, "-X", chain),
	)
}

func deleteRule(run func(...string) error, args ...string) error {
	err := run(args...)
	if err == nil {
		return nil
	}
	for _, absent := range []string{"Bad rule (does a matching rule exist", "No chain/target/match by that name", "Chain '"} {
		message := err.Error()
		if strings.Contains(message, absent) && (absent != "Chain '" || strings.Contains(message, "does not exist")) {
			return nil
		}
	}
	return err
}

func runIP(args ...string) error {
	cmd := exec.Command("ip", args...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ip %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return nil
}

func runIPTables(args ...string) error {
	cmd := exec.Command("iptables", args...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("iptables %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return nil
}
