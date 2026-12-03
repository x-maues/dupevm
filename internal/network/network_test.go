package network

import "testing"

func TestSlotAddressing(t *testing.T) {
	cases := []struct {
		slot        int
		host, guest string
	}{
		{1, "10.200.0.5", "10.200.0.6"},
		{63, "10.200.0.253", "10.200.0.254"},
		{64, "10.200.1.1", "10.200.1.2"},
		{MaxSlot, "10.200.255.253", "10.200.255.254"},
	}
	for _, c := range cases {
		if got := HostIP(c.slot).String(); got != c.host {
			t.Errorf("HostIP(%d) = %s, want %s", c.slot, got, c.host)
		}
		if got := VMIP(c.slot).String(); got != c.guest {
			t.Errorf("VMIP(%d) = %s, want %s", c.slot, got, c.guest)
		}
	}
}

func TestVethNameFitsIFNAMSIZ(t *testing.T) {
	if n := len(hostVeth(MaxSlot)); n > 15 {
		t.Fatalf("veth name is %d chars, limit is 15", n)
	}
}
