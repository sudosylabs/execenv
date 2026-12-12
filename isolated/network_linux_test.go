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
