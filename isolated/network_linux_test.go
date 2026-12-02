//go:build linux

package isolated

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/execenvtest"
)

// TestDeniedDestinationUnreachableFromGuestSide applies the same host
// filter a grant uses and dials from the guest-side namespace. A host
// process remaining able to reach the dest is not enough.
func TestDeniedDestinationUnreachableFromGuestSide(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("filter proof needs root")
	}
	if _, err := exec.LookPath("ip"); err != nil {
		t.Skip("ip not available")
	}
	if _, err := exec.LookPath("iptables"); err != nil {
		t.Skip("iptables not available")
	}

	ns := fmt.Sprintf("et%x", time.Now().UnixNano()&0xffffff)
	hostVeth := "ec" + ns[len(ns)-6:]
	guestVeth := "eg" + ns[len(ns)-6:]
	if err := runIP("netns", "add", ns); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = runIP("netns", "delete", ns) })

	if err := runIP("link", "add", hostVeth, "type", "veth", "peer", "name", guestVeth); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runIP("link", "delete", hostVeth) })
	if err := runIP("link", "set", guestVeth, "netns", ns); err != nil {
		t.Fatal(err)
	}
	if err := runIP("addr", "add", "10.230.7.1/24", "dev", hostVeth); err != nil {
		t.Fatal(err)
	}
	if err := runIP("addr", "add", "10.230.7.99/32", "dev", hostVeth); err != nil {
		t.Fatal(err)
	}
	if err := runIP("link", "set", hostVeth, "up"); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("ip", "netns", "exec", ns, "ip", "addr", "add", "10.230.7.2/24", "dev", guestVeth).Run(); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("ip", "netns", "exec", ns, "ip", "link", "set", guestVeth, "up").Run(); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("ip", "netns", "exec", ns, "ip", "route", "add", "default", "via", "10.230.7.1").Run(); err != nil {
		t.Fatal(err)
	}

	allowLn, err := net.Listen("tcp", "10.230.7.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = allowLn.Close() })
	go func() {
		for {
			c, err := allowLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	denyLn, err := net.Listen("tcp", "10.230.7.99:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = denyLn.Close() })
	go func() {
		for {
			c, err := denyLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	allowPort := strconv.Itoa(allowLn.Addr().(*net.TCPAddr).Port)
	denyPort := strconv.Itoa(denyLn.Addr().(*net.TCPAddr).Port)

	// Host process can still reach the denied dest. The guest must not.
	if c, err := net.DialTimeout("tcp", "10.230.7.99:"+denyPort, time.Second); err != nil {
		t.Fatalf("host cannot reach denied dest (setup): %v", err)
	} else {
		_ = c.Close()
	}

	allow, err := parseAllow([]string{"10.230.7.1"})
	if err != nil {
		t.Fatal(err)
	}
	att, err := guardAttach(netAttach{Dev: hostVeth, HostIP: "10.230.7.1", Prefix: 24, Allow: allow}, allow, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := att.close(); err != nil {
			t.Error(err)
		}
	})

	if err := guestDial(ns, "10.230.7.1", allowPort); err != nil {
		t.Fatalf("guest cannot reach allowed dest: %v", err)
	}
	if err := guestDial(ns, "10.230.7.99", denyPort); err == nil {
		t.Fatal("guest reached a dest that is not on the host allowlist")
	}
}

func guestDial(ns, host, port string) error {
	cmd := exec.Command("ip", "netns", "exec", ns, "nc", "-z", "-w", "1", host, port)
	if _, err := exec.LookPath("nc"); err != nil {
		cmd = exec.Command("ip", "netns", "exec", ns, "timeout", "1", "bash", "-c",
			"echo >/dev/tcp/"+host+"/"+port)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func TestLiveAllowlistDeniesFromGuest(t *testing.T) {
	if os.Getenv("EXECENV_ISOLATION") != "1" {
		t.Skip("set EXECENV_ISOLATION=1 on a machine with isolation hardware")
	}
	kernel := os.Getenv("EXECENV_FIXTURE_KERNEL")
	rootfs := os.Getenv("EXECENV_FIXTURE_ROOTFS")
	if kernel == "" || rootfs == "" {
		t.Skip("set EXECENV_FIXTURE_KERNEL and EXECENV_FIXTURE_ROOTFS")
	}
	hash, err := Digest(kernel, rootfs)
	if err != nil {
		t.Fatal(err)
	}
	link := planAttach("net-1", nil)
	const deniedIP = "198.18.253.1"
	host, err := New(Config{
		WorkDir:  t.TempDir(),
		Capacity: execenv.DefaultGrant.Times(1),
		Allow:    []string{link.HostIP},
		Images: []Image{{
			ID:     "fixture",
			Kernel: kernel,
			Rootfs: rootfs,
			Hash:   hash,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.lock.Close() })
	env, err := host.Ensure(t.Context(), execenv.Spec{
		ID:      "net-1",
		Image:   "fixture",
		Network: execenv.NetworkAllowlist,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		if err := env.Revoke(ctx); err != nil {
			t.Errorf("revoke guest during cleanup: %v", err)
		}
	})
	if err := runIP("addr", "add", deniedIP+"/32", "dev", link.Dev); err != nil {
		t.Fatal(err)
	}
	allowedURL := localHTTP(t, link.HostIP)
	deniedURL := localHTTP(t, deniedIP)
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	resp, err := client.Get(deniedURL)
	if err != nil {
		t.Fatalf("host could not reach the denied test listener: %v", err)
	}
	_ = resp.Body.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	fence := runningFence(t, env)
	command := fmt.Sprintf("command -v wget >/dev/null || { echo NO_WGET; exit 0; }; "+
		"wget -q -T 2 -O /dev/null %s || { echo ALLOW_FAILED; exit 0; }; "+
		"wget -q -T 2 -O /dev/null %s && echo LEAKED || echo DENIED", allowedURL, deniedURL)
	if _, err := env.Start(ctx, fence, execenv.ProcessSpec{
		Tag: "allowlist-proof", Argv: []string{"/bin/sh", "-c", command},
	}); err != nil {
		t.Fatal(err)
	}
	output, err := env.AttachProcess(ctx, "allowlist-proof", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	var stdout, stderr strings.Builder
	for {
		event, err := output.Next(ctx)
		if err != nil {
			t.Fatalf("guest did not report an allowlist result: %v", err)
		}
		if event.Kind == execenv.OutputExit {
			if event.Exit.Code != 0 || event.Exit.Signal != 0 {
				t.Fatalf("guest allowlist probe exited with %+v, stderr: %q", event.Exit, stderr.String())
			}
			break
		}
		switch event.Stream {
		case execenv.StreamStdout:
			stdout.Write(event.Data)
		case execenv.StreamStderr:
			stderr.Write(event.Data)
		}
	}
	switch strings.TrimSpace(stdout.String()) {
	case "NO_WGET":
		t.Skip("fixture image has no wget")
	case "ALLOW_FAILED":
		t.Fatalf("guest could not reach the allowed test listener, stderr: %q", stderr.String())
	case "LEAKED":
		t.Fatal("guest reached a destination outside the allowlist")
	case "DENIED":
	default:
		t.Fatalf("guest reported stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}

func localHTTP(t *testing.T, address string) string {
	t.Helper()
	ln, err := net.Listen("tcp4", net.JoinHostPort(address, "0"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	return "http://" + ln.Addr().String() + "/"
}

// A grant with network access comes up with its own address and route,
// whether it booted or was restored from a network template: the start
// message configures it either way. Needs root and ip/iptables, like the
// test above.
func TestLiveNetworkGrantIsConfigured(t *testing.T) {
	if os.Getenv("EXECENV_ISOLATION") != "1" {
		t.Skip("set EXECENV_ISOLATION=1 on a machine with isolation hardware")
	}
	kernel := os.Getenv("EXECENV_FIXTURE_KERNEL")
	rootfs := os.Getenv("EXECENV_FIXTURE_ROOTFS")
	if kernel == "" || rootfs == "" {
		t.Skip("set EXECENV_FIXTURE_KERNEL and EXECENV_FIXTURE_ROOTFS")
	}
	hash, err := Digest(kernel, rootfs)
	if err != nil {
		t.Fatal(err)
	}
	size := execenv.Resources{CPUMillis: 1000, MemoryBytes: 256 << 20, DiskBytes: 512 << 20}
	for _, withTemplate := range []bool{false, true} {
		name := "boot"
		if withTemplate {
			name = "template"
		}
		t.Run(name, func(t *testing.T) {
			cfg := Config{
				WorkDir:  t.TempDir(),
				Capacity: size.Times(3),
				Defaults: size,
				Allow:    []string{"203.0.113.1"},
				Images:   []Image{{ID: "fixture", Kernel: kernel, Rootfs: rootfs, Hash: hash}},
			}
			if withTemplate {
				cfg.Shapes = []Shape{{Name: "net", VCPUs: 1, MemoryBytes: size.MemoryBytes}}
			}
			host, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { host.templates.stop() })
			if withTemplate {
				deadline := time.Now().Add(5 * time.Minute)
				for {
					report, err := host.Ready(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					ready := 0
					for _, tpl := range report.Templates {
						if tpl.Network && tpl.Ready {
							ready++
						}
					}
					if ready == 1 && len(report.Templates) == 2 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("network template not ready: %+v", report.Templates)
					}
					time.Sleep(time.Second)
				}
			}
			started := time.Now()
			env, err := host.Ensure(t.Context(), execenv.Spec{ID: execenv.ID("net-" + name), Image: "fixture", Network: execenv.NetworkAllowlist})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s grant started in %v", name, time.Since(started))
			t.Cleanup(func() { _ = env.Revoke(context.Background()) })
			att := planAttach(env.ID(), nil)
			fence := runningFence(t, env)
			sh := execenvtest.StartShell(t, env, fence, "sh")
			if err := sh.Type(`cat /sys/class/net/eth0/operstate; ip -4 -o addr show eth0; cat /proc/net/route; echo net""-done`); err != nil {
				t.Fatal(err)
			}
			sh.Expect("net-done")
			seen := sh.Seen()
			gw := net.ParseIP(att.HostIP).To4()
			route := fmt.Sprintf("eth0\t00000000\t%02X%02X%02X%02X", gw[3], gw[2], gw[1], gw[0])
			if !strings.Contains(seen, "\nup") || !strings.Contains(seen, att.GuestIP+"/30") || !strings.Contains(seen, route) {
				t.Fatalf("guest network: want up, %s/30 and default via %s; saw %q", att.GuestIP, att.HostIP, seen)
			}
		})
	}
}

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
