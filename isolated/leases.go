package isolated

import (
	"errors"
	"fmt"
	"sync"

	"github.com/sudosylabs/execenv"
)

const (
	firstSubnet = 20
	subnetCount = 200
)

// subnetTaken means discovery rejected this candidate before creating
// anything. A partially installed link must be cleaned up before reuse.
var subnetTaken = fmt.Errorf("%w: grant link subnet already in use", execenv.ErrNetwork)

// subnetPool owns addresses independently of tap lifetimes. Saving a
// machine releases its physical attachment but the guest still remembers
// its address. Only successful retirement releases that logical lease.
type subnetPool struct {
	mu    sync.Mutex
	slots [subnetCount]execenv.ID
	held  map[execenv.ID]uint8
}

func (p *subnetPool) lease(id execenv.ID) uint8 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[id]
}

func (p *subnetPool) claim(id execenv.ID, octet uint8) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if octet < firstSubnet || octet >= firstSubnet+subnetCount {
		return false
	}
	if p.held[id] != 0 || p.slots[octet-firstSubnet] != "" {
		return false
	}
	if p.held == nil {
		p.held = make(map[execenv.ID]uint8)
	}
	p.slots[octet-firstSubnet] = id
	p.held[id] = octet
	return true
}

func (p *subnetPool) release(id execenv.ID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if octet := p.held[id]; octet != 0 {
		p.slots[octet-firstSubnet] = ""
		delete(p.held, id)
	}
}

// Reuse the legacy choice first for a fresh grant. A restored machine
// can use only its exact retained subnet, including after a failed thaw.
func (h *Host) setupNetwork(id execenv.ID, dests []string) (*netAttach, error) {
	if octet := h.links.lease(id); octet != 0 {
		return h.attach.Setup(planSubnet(id, octet, nil), dests)
	}
	for i := range subnetCount {
		octet := uint8(firstSubnet + (int(guestCID(id)%subnetCount)+i)%subnetCount)
		if !h.links.claim(id, octet) {
			continue
		}
		att, err := h.attach.Setup(planSubnet(id, octet, nil), dests)
		if err == nil || att != nil {
			return att, err
		}
		h.links.release(id)
		if !errors.Is(err, subnetTaken) {
			return nil, err
		}
	}
	return nil, execenv.ErrNetwork
}

// Recover the leases before any new admission, including older suspended
// records which had no machine descriptor and used the fixed address.
func (p *subnetPool) recover(states map[execenv.ID]grantState) error {
	for id, s := range states {
		if s.Spec.Network != execenv.NetworkAllowlist || s.Lost || s.Restoring || s.Receipt.State == execenv.ControlRevoked {
			continue
		}
		octet := s.Subnet
		if octet == 0 {
			octet = uint8(firstSubnet + guestCID(id)%subnetCount)
		}
		want := planSubnet(id, octet, nil)
		if saved := s.Machine.Net; saved != nil && (saved.GuestIP != want.GuestIP || saved.HostIP != want.HostIP || saved.Prefix != want.Prefix || saved.MAC != want.MAC || saved.Dev != want.Dev) {
			return fmt.Errorf("%w: inconsistent saved network lease", execenv.ErrNetwork)
		}
		if !p.claim(id, octet) {
			return fmt.Errorf("%w: conflicting saved network leases", execenv.ErrNetwork)
		}
	}
	return nil
}
