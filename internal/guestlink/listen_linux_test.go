//go:build linux

package guestlink

import (
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestGuestListenerOnlyDeliversHostCID(t *testing.T) {
	peers := []unix.Sockaddr{
		&unix.SockaddrVM{CID: unix.VMADDR_CID_LOCAL},
		nil,
		&unix.SockaddrInet4{},
		&unix.SockaddrVM{CID: 7},
		&unix.SockaddrVM{CID: unix.VMADDR_CID_HOST},
	}
	var rejected []int
	next := 0
	fd, err := acceptHostPeer(func() (int, unix.Sockaddr, error) {
		id := next
		next++
		return id, peers[id], nil
	}, func(id int) error { rejected = append(rejected, id); return nil })
	if err != nil || fd != 4 || !slices.Equal(rejected, []int{0, 1, 2, 3}) {
		t.Fatalf("delivered fd=%d err=%v, rejected %v", fd, err, rejected)
	}
}
