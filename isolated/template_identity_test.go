package isolated

import (
	"bytes"
	"errors"
	"regexp"
	"testing"

	"github.com/sudosylabs/execenv"
)

type guestIdentity struct {
	uuid    string
	machine string
	random  [32]byte
	epoch   string
}

var (
	randomUUID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
	machineID  = regexp.MustCompile("^[0-9a-f]{32}$")
)

func parseIdentity(data []byte, fence execenv.ProjectionFence) (guestIdentity, error) {
	fields := bytes.SplitN(data, []byte{'\n'}, 3)
	if len(fields) != 3 || !randomUUID.Match(fields[0]) || !machineID.Match(fields[1]) || len(fields[2]) != 32 ||
		bytes.Equal(fields[2], make([]byte, 32)) || execenv.ValidateProjectionFence(fence) != nil {
		return guestIdentity{}, errors.New("invalid or missing guest identity field")
	}
	return guestIdentity{uuid: string(fields[0]), machine: string(fields[1]), random: [32]byte(fields[2]), epoch: fence.EnvironmentEpoch}, nil
}

func independent(a, b guestIdentity) error {
	switch {
	case a.uuid == b.uuid:
		return errors.New("shared random UUID")
	case a.machine == b.machine:
		return errors.New("shared machine ID")
	case a.random == b.random:
		return errors.New("identical random bytes")
	case a.epoch == b.epoch:
		return errors.New("shared grant epoch")
	}
	return nil
}

func TestTemplateProbeRejectsEachRepeatedIdentityField(t *testing.T) {
	fence := execenv.ProjectionFence{ExecutionGrantID: "grant", EnvironmentEpoch: "epoch", FenceRevision: 1}
	data := []byte("01234567-1234-4abc-8123-0123456789ab\n0123456789abcdef0123456789abcdef\n0123456789abcdef0123456789abcdef")
	a, err := parseIdentity(data, fence)
	if err != nil {
		t.Fatal(err)
	}
	b := guestIdentity{uuid: "12345678-1234-4abc-8123-0123456789ab", machine: "1123456789abcdef0123456789abcdef", random: [32]byte{1}, epoch: "different"}
	if err := independent(a, b); err != nil {
		t.Fatal(err)
	}
	for _, same := range []guestIdentity{a, {a.uuid, b.machine, b.random, b.epoch}, {b.uuid, a.machine, b.random, b.epoch}, {b.uuid, b.machine, a.random, b.epoch}, {b.uuid, b.machine, b.random, a.epoch}} {
		if independent(a, same) == nil {
			t.Fatal("shared field hidden by other differences")
		}
	}
	for _, invalid := range [][]byte{nil, data[:len(data)-1], data[1:], bytes.Replace(data, []byte("4abc"), []byte("3abc"), 1)} {
		if _, err := parseIdentity(invalid, fence); err == nil {
			t.Fatal("malformed identity accepted")
		}
	}
}
