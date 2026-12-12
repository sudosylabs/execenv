//go:build linux

package isolated

import (
	"errors"
	"net"
	"strings"
	"testing"
)

func TestGrantLinkRejectsAnOverlappingHostSubnet(t *testing.T) {
	att := planAttach("grant", nil)
	hostIP, localNet, err := net.ParseCIDR(att.HostIP + "/16")
	if err != nil {
		t.Fatal(err)
	}
	if !addressInUse(att, []net.Addr{&net.IPNet{IP: hostIP, Mask: localNet.Mask}}) {
		t.Fatal("overlapping route was accepted")
	}
	_, other, err := net.ParseCIDR("198.51.100.0/24")
	if err != nil {
		t.Fatal(err)
	}
	if addressInUse(att, []net.Addr{other}) {
		t.Fatal("unrelated subnet prevented assignment")
	}
}

// Resume recreates a grant's tap while the restored guest still holds the
// host's address in its neighbour table, so the tap must come up with the
// planned address every time, not the random one the kernel picks.
func TestRecreatedTapKeepsItsPlannedAddress(t *testing.T) {
	att := planSubnet("grant", firstSubnet, nil)
	other := planSubnet("other", firstSubnet+1, nil)
	if att.HostMAC == "" || att.HostMAC == att.MAC || att.HostMAC == other.HostMAC {
		t.Fatalf("host addresses not distinct: %q, guest %q, other %q", att.HostMAC, att.MAC, other.HostMAC)
	}
	if _, err := net.ParseMAC(att.HostMAC); err != nil {
		t.Fatal(err)
	}
	create := func() []string {
		var ops []string
		run := func(args ...string) error {
			ops = append(ops, strings.Join(args, " "))
			return nil
		}
		if _, err := createTap(run, att); err != nil {
			t.Fatal(err)
		}
		return ops
	}
	first, again := create(), create()
	if strings.Join(first, "\n") != strings.Join(again, "\n") {
		t.Fatalf("recreated tap differs:\n%v\n%v", first, again)
	}
	set, up := -1, -1
	for i, op := range first {
		switch op {
		case "link set dev " + att.Dev + " address " + att.HostMAC:
			set = i
		case "link set dev " + att.Dev + " up":
			up = i
		}
	}
	if set < 0 || up < set {
		t.Fatalf("tap is not given its address before it comes up: %v", first)
	}
}

func TestTapIsRemovedWhenItsAddressCannotBeSet(t *testing.T) {
	att := planSubnet("grant", firstSubnet, nil)
	var deleted bool
	run := func(args ...string) error {
		switch strings.Join(args, " ") {
		case "link set dev " + att.Dev + " address " + att.HostMAC:
			return errors.New("injected failure")
		case "link delete " + att.Dev:
			deleted = true
		}
		return nil
	}
	tap, err := createTap(run, att)
	if err == nil || tap == nil {
		t.Fatalf("createTap = %v", err)
	}
	if err := tap(); err != nil || !deleted {
		t.Fatalf("tap not removed: %v", err)
	}
}

func TestOwnedFirewallCleanupRetriesFailedDeletion(t *testing.T) {
	owned := "fixture"
	chain := "Efixture"
	neighbor := "neighbor"
	remaining := map[string]bool{
		"-D FORWARD -i fixture -j Efixture":                                          true,
		"-D FORWARD -o fixture -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT": true,
		"-D INPUT -i fixture -j Efixture":                                            true,
		"-F Efixture":                                                                true,
		"-X Efixture":                                                                true,
		neighbor:                                                                     true,
	}
	failed := false
	deny := "-D INPUT -i fixture -j Efixture"
	run := func(args ...string) error {
		op := strings.Join(args, " ")
		if op == deny && !failed {
			failed = true
			return errors.New("injected command failure")
		}
		if !remaining[op] {
			return errors.New("Bad rule (does a matching rule exist in that chain?)")
		}
		delete(remaining, op)
		return nil
	}
	att := &netAttach{cleanup: func() error { return removeFilterWith(run, owned, chain) }}
	if err := att.close(); err == nil || !remaining[deny] || !remaining[neighbor] {
		t.Fatalf("partial cleanup = %v, resources %v", err, remaining)
	}
	if err := att.close(); err != nil || len(remaining) != 1 || !remaining[neighbor] {
		t.Fatalf("retried cleanup = %v, resources %v", err, remaining)
	}
	if att.cleanup != nil {
		t.Fatal("successful cleanup remained pending")
	}
}
