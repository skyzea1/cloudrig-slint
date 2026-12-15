package stream

import (
	"bytes"
	"net"
	"testing"
	"time"
)

func TestParseMAC(t *testing.T) {
	valid := []struct {
		input string
		want  []byte
	}{
		{"AA:BB:CC:DD:EE:FF", []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}},
		{"aa:bb:cc:dd:ee:ff", []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}},
		{"00-11-22-33-44-55", []byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}},
		{"Aa-Bb-Cc-Dd-Ee-Ff", []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}},
	}
	for _, tc := range valid {
		hw, err := ParseMAC(tc.input)
		if err != nil {
			t.Errorf("ParseMAC(%q) unexpected error: %v", tc.input, err)
			continue
		}
		if !bytes.Equal(hw, tc.want) {
			t.Errorf("ParseMAC(%q) = %x, want %x", tc.input, hw, tc.want)
		}
	}

	invalid := []string{
		"",
		"ZZ:11:22",
		"ZZ:11:22:33:44:55",
		"AA:BB:CC:DD:EE",
		"AA:BB:CC:DD:EE:FF:00:11",
		"AABB.CCDD.EEFF",
		"AABBCCDDEEFF",
		"AA:BB-CC:DD:EE:FF",
		"AA:BB:CC:DD:EE:GG",
		"not-a-mac-address",
	}
	for _, raw := range invalid {
		if hw, err := ParseMAC(raw); err == nil {
			t.Errorf("ParseMAC(%q) = %v, want error", raw, hw)
		}
	}
}

func TestBuildMagicPacketLayout(t *testing.T) {
	pkt, err := BuildMagicPacket("AA:BB:CC:DD:EE:FF")
	if err != nil {
		t.Fatalf("BuildMagicPacket failed: %v", err)
	}
	if len(pkt) != 102 {
		t.Fatalf("packet length = %d, want 102", len(pkt))
	}
	for i := 0; i < 6; i++ {
		if pkt[i] != 0xFF {
			t.Fatalf("header byte %d = 0x%02X, want 0xFF", i, pkt[i])
		}
	}
	wantMAC := []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}
	for rep := 0; rep < 16; rep++ {
		start := 6 + rep*6
		got := pkt[start : start+6]
		if !bytes.Equal(got, wantMAC) {
			t.Fatalf("repetition %d = %x, want %x", rep, got, wantMAC)
		}
	}

	// Hyphen format produces identical bytes.
	pktHyphen, err := BuildMagicPacket("aa-bb-cc-dd-ee-ff")
	if err != nil {
		t.Fatalf("BuildMagicPacket hyphen failed: %v", err)
	}
	if !bytes.Equal(pkt, pktHyphen) {
		t.Fatalf("hyphen magic packet differs from colon magic packet")
	}

	if _, err := BuildMagicPacket("ZZ:11:22"); err == nil {
		t.Fatalf("expected BuildMagicPacket to reject invalid MAC")
	}
}

func TestIPv4Broadcast(t *testing.T) {
	_, net24, _ := net.ParseCIDR("192.168.1.42/24")
	if got := ipv4Broadcast(net24).String(); got != "192.168.1.255" {
		t.Fatalf("ipv4Broadcast(/24) = %q, want 192.168.1.255", got)
	}
	_, net16, _ := net.ParseCIDR("10.20.30.40/16")
	if got := ipv4Broadcast(net16).String(); got != "10.20.255.255" {
		t.Fatalf("ipv4Broadcast(/16) = %q, want 10.20.255.255", got)
	}
	_, net6, _ := net.ParseCIDR("fd7a:115c:a1e0::1/64")
	if got := ipv4Broadcast(net6); got != nil {
		t.Fatalf("ipv4Broadcast(ipv6) = %v, want nil", got)
	}
}

func TestBroadcastAddressesIncludesGlobalBroadcast(t *testing.T) {
	addrs := BroadcastAddresses()
	found := false
	for _, ip := range addrs {
		if ip.Equal(net.IPv4bcast) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("BroadcastAddresses() = %v, expected 255.255.255.255", addrs)
	}
}

func TestSendMagicPacketToLoopbackUDP(t *testing.T) {
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer func() { _ = pc.Close() }()

	pkt, err := BuildMagicPacket("DE:AD:BE:EF:01:23")
	if err != nil {
		t.Fatalf("BuildMagicPacket: %v", err)
	}

	target := *pc.LocalAddr().(*net.UDPAddr)
	if err := sendMagicPacketTo(pkt, []net.UDPAddr{target}); err != nil {
		t.Fatalf("sendMagicPacketTo: %v", err)
	}

	if err := pc.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	buf := make([]byte, 256)
	n, _, err := pc.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("ReadFromUDP: %v", err)
	}
	if !bytes.Equal(buf[:n], pkt) {
		t.Fatalf("received %d bytes != expected magic packet", n)
	}
}
