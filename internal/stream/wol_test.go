package stream

import (
	"bytes"
	"context"
	"net"
	"slices"
	"testing"
	"time"
)

func TestBuildMagicPacketValid(t *testing.T) {
	for _, mac := range []string{"AA:BB:CC:DD:EE:FF", "aa-bb-cc-dd-ee-ff", "aabb.ccdd.eeff"} {
		pkt, err := BuildMagicPacket(mac)
		if err != nil {
			t.Fatalf("BuildMagicPacket(%q) unexpected error: %v", mac, err)
		}
		if len(pkt) != 102 {
			t.Fatalf("BuildMagicPacket(%q) len = %d, want 102", mac, len(pkt))
		}
		for i := 0; i < 6; i++ {
			if pkt[i] != 0xFF {
				t.Fatalf("BuildMagicPacket(%q) sync byte %d = 0x%02x, want 0xFF", mac, i, pkt[i])
			}
		}
		wantMAC := []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}
		for rep := 0; rep < 16; rep++ {
			got := pkt[6+rep*6 : 6+(rep+1)*6]
			if !bytes.Equal(got, wantMAC) {
				t.Fatalf("BuildMagicPacket(%q) rep %d = %x, want %x", mac, rep, got, wantMAC)
			}
		}
	}
}

func TestBuildMagicPacketInvalid(t *testing.T) {
	for _, bad := range []string{
		"",
		"not-a-mac",
		"AA:BB:CC:DD:EE",
		"AA:BB:CC:DD:EE:FF:00:11",
		"GG:BB:CC:DD:EE:FF",
	} {
		if _, err := BuildMagicPacket(bad); err == nil {
			t.Errorf("BuildMagicPacket(%q) succeeded, want error", bad)
		}
	}
}

func TestSubnetBroadcastIPv4(t *testing.T) {
	_, ipNet, err := net.ParseCIDR("192.168.1.42/24")
	if err != nil {
		t.Fatalf("ParseCIDR: %v", err)
	}
	got := subnetBroadcastIPv4(ipNet)
	if got == nil || got.String() != "192.168.1.255" {
		t.Fatalf("subnetBroadcastIPv4 = %v, want 192.168.1.255", got)
	}

	_, ipNet2, err := net.ParseCIDR("10.20.30.40/16")
	if err != nil {
		t.Fatalf("ParseCIDR: %v", err)
	}
	got2 := subnetBroadcastIPv4(ipNet2)
	if got2 == nil || got2.String() != "10.20.255.255" {
		t.Fatalf("subnetBroadcastIPv4 = %v, want 10.20.255.255", got2)
	}
}

func TestBroadcastTargetsIncludesGlobal(t *testing.T) {
	targets := BroadcastTargets("192.168.1.50")
	if !slices.Contains(targets, wolGlobalBcast) {
		t.Fatalf("BroadcastTargets missing %s: %v", wolGlobalBcast, targets)
	}
}

func TestSendWakeOnLANToLocalListener(t *testing.T) {
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer pc.Close()

	orig := resolveBroadcastTargets
	resolveBroadcastTargets = func(string) []string {
		return []string{pc.LocalAddr().String()}
	}
	defer func() { resolveBroadcastTargets = orig }()

	sent, err := SendWakeOnLAN(context.Background(), "AA:BB:CC:DD:EE:FF", "127.0.0.1")
	if err != nil {
		t.Fatalf("SendWakeOnLAN error: %v", err)
	}
	if len(sent) != 1 || sent[0] != pc.LocalAddr().String() {
		t.Fatalf("unexpected sent targets: %v", sent)
	}

	_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 256)
	n, _, err := pc.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("ReadFromUDP: %v", err)
	}
	if n != 102 {
		t.Fatalf("received %d bytes, want 102", n)
	}
	want, _ := BuildMagicPacket("AA:BB:CC:DD:EE:FF")
	if !bytes.Equal(buf[:n], want) {
		t.Fatalf("received packet does not match magic packet")
	}
}
