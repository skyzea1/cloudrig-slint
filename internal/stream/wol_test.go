package stream

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestParseEthernetMAC(t *testing.T) {
	want := net.HardwareAddr{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}

	valid := []string{
		"AA:BB:CC:DD:EE:FF",
		"aa:bb:cc:dd:ee:ff",
		"AA-BB-CC-DD-EE-FF",
		"aabb.ccdd.eeff",
		"  aa:bb:cc:dd:ee:ff  ",
	}
	for _, raw := range valid {
		got, err := ParseEthernetMAC(raw)
		if err != nil {
			t.Errorf("ParseEthernetMAC(%q) unexpected error: %v", raw, err)
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("ParseEthernetMAC(%q) = %v, want %v", raw, got, want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"not-a-mac",
		"AA:BB:CC:DD:EE",
		"AA:BB:CC:DD:EE:GG",
		"00:11:22:33:44:55:66:77", // 8-byte EUI-64
		"00:11:22:33:44:55:66:77:88:99:aa:bb:cc:dd:ee:ff:00:11:22:33", // 20-byte InfiniBand
		"AA:BB:CC:DD:EE:FF:00",
	}
	for _, raw := range invalid {
		if got, err := ParseEthernetMAC(raw); err == nil {
			t.Errorf("ParseEthernetMAC(%q) = %v, want error", raw, got)
		}
	}
}

func TestBuildMagicPacket(t *testing.T) {
	pkt, err := BuildMagicPacket("01:23:45:67:89:AB")
	if err != nil {
		t.Fatalf("BuildMagicPacket returned error: %v", err)
	}
	if len(pkt) != 102 {
		t.Fatalf("len(pkt) = %d, want 102", len(pkt))
	}
	for i := 0; i < 6; i++ {
		if pkt[i] != 0xFF {
			t.Fatalf("pkt[%d] = 0x%02x, want 0xFF", i, pkt[i])
		}
	}
	macBytes := []byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xAB}
	for rep := 0; rep < 16; rep++ {
		offset := 6 + rep*6
		if !bytes.Equal(pkt[offset:offset+6], macBytes) {
			t.Fatalf("repetition %d = %x, want %x", rep, pkt[offset:offset+6], macBytes)
		}
	}

	if _, err := BuildMagicPacket("invalid"); err == nil {
		t.Fatalf("expected error for invalid MAC")
	}
}

func TestIPv4Broadcast(t *testing.T) {
	cases := []struct {
		name string
		ip   net.IP
		mask net.IPMask
		want string
	}{
		{
			name: "/24 subnet",
			ip:   net.IPv4(192, 168, 1, 42),
			mask: net.CIDRMask(24, 32),
			want: "192.168.1.255",
		},
		{
			name: "/16 subnet",
			ip:   net.IPv4(10, 20, 3, 4),
			mask: net.CIDRMask(16, 32),
			want: "10.20.255.255",
		},
		{
			name: "/32 host route skipped",
			ip:   net.IPv4(10, 0, 0, 1),
			mask: net.CIDRMask(32, 32),
			want: "",
		},
		{
			name: "/31 point-to-point skipped",
			ip:   net.IPv4(10, 0, 0, 0),
			mask: net.CIDRMask(31, 32),
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ipv4Broadcast(tc.ip, tc.mask)
			if tc.want == "" {
				if got != nil {
					t.Fatalf("ipv4Broadcast() = %v, want nil", got)
				}
				return
			}
			if got == nil || got.String() != tc.want {
				t.Fatalf("ipv4Broadcast() = %v, want %s", got, tc.want)
			}
		})
	}
}

func TestSendMagicPacketToLocalUDP(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer func() { _ = conn.Close() }()

	pkt, err := BuildMagicPacket("AA:BB:CC:DD:EE:FF")
	if err != nil {
		t.Fatalf("BuildMagicPacket: %v", err)
	}

	targetAddr := conn.LocalAddr().(*net.UDPAddr)
	if err := sendMagicPacketTo(context.Background(), pkt, []wolTarget{{remote: targetAddr}}); err != nil {
		t.Fatalf("sendMagicPacketTo: %v", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 256)
	n, _, err := conn.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("ReadFromUDP: %v", err)
	}
	if n != 102 {
		t.Fatalf("received %d bytes, want 102", n)
	}
	if !bytes.Equal(buf[:n], pkt) {
		t.Fatalf("received payload mismatch")
	}
}

func TestSendWakeOnLANContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := SendWakeOnLAN(ctx, "AA:BB:CC:DD:EE:FF")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SendWakeOnLAN(canceled) = %v, want context.Canceled", err)
	}
}
