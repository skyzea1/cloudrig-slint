package stream

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

const (
	wolMagicPacketLen = 102
	wolDefaultPort    = 9
)

// ParseMAC parses a strict 6-byte Ethernet MAC address in colon
// (AA:BB:CC:DD:EE:FF) or hyphen (AA-BB-CC-DD-EE-FF) notation.
func ParseMAC(raw string) (net.HardwareAddr, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) != 17 {
		return nil, fmt.Errorf("invalid MAC address %q: expected 6-byte colon or hyphen notation (e.g. AA:BB:CC:DD:EE:FF)", raw)
	}
	sep := trimmed[2]
	if sep != ':' && sep != '-' {
		return nil, fmt.Errorf("invalid MAC address %q: expected colon or hyphen separators", raw)
	}
	for _, idx := range []int{5, 8, 11, 14} {
		if trimmed[idx] != sep {
			return nil, fmt.Errorf("invalid MAC address %q: inconsistent separators", raw)
		}
	}
	hw, err := net.ParseMAC(trimmed)
	if err != nil || len(hw) != 6 {
		return nil, fmt.Errorf("invalid MAC address %q: expected 6-byte Ethernet MAC (e.g. AA:BB:CC:DD:EE:FF)", raw)
	}
	return hw, nil
}

// BuildMagicPacket constructs a standard 102-byte Wake-on-LAN magic packet:
// 6 bytes of 0xFF followed by 16 repetitions of the 6-byte target MAC address.
func BuildMagicPacket(mac string) ([]byte, error) {
	hw, err := ParseMAC(mac)
	if err != nil {
		return nil, err
	}
	pkt := make([]byte, wolMagicPacketLen)
	for i := 0; i < 6; i++ {
		pkt[i] = 0xFF
	}
	for i := 0; i < 16; i++ {
		copy(pkt[6+i*6:6+(i+1)*6], hw)
	}
	return pkt, nil
}

// ipv4Broadcast computes the directed broadcast address for an IPv4 network.
func ipv4Broadcast(ipNet *net.IPNet) net.IP {
	if ipNet == nil {
		return nil
	}
	ip4 := ipNet.IP.To4()
	if ip4 == nil || len(ipNet.Mask) != net.IPv4len {
		return nil
	}
	bcast := make(net.IP, net.IPv4len)
	for i := 0; i < net.IPv4len; i++ {
		bcast[i] = ip4[i] | ^ipNet.Mask[i]
	}
	return bcast
}

// BroadcastAddresses returns 255.255.255.255 plus directed IPv4 subnet
// broadcast addresses for all active, non-loopback network interfaces.
func BroadcastAddresses() []net.IP {
	seen := make(map[string]struct{})
	var result []net.IP
	add := func(ip net.IP) {
		ip4 := ip.To4()
		if ip4 == nil {
			return
		}
		key := ip4.String()
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		result = append(result, ip4)
	}

	add(net.IPv4bcast)

	ifaces, err := net.Interfaces()
	if err != nil {
		return result
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			if bcast := ipv4Broadcast(ipNet); bcast != nil {
				add(bcast)
			}
		}
	}
	return result
}

// SendWakeOnLAN builds a 102-byte magic packet for mac and transmits UDP
// datagrams to port 9 on 255.255.255.255 and active IPv4 subnet broadcast
// addresses. It returns nil if at least one datagram is transmitted.
func SendWakeOnLAN(mac string) error {
	pkt, err := BuildMagicPacket(mac)
	if err != nil {
		return err
	}
	bcasts := BroadcastAddresses()
	targets := make([]net.UDPAddr, 0, len(bcasts))
	for _, ip := range bcasts {
		targets = append(targets, net.UDPAddr{IP: ip, Port: wolDefaultPort})
	}
	return sendMagicPacketTo(pkt, targets)
}

func sendMagicPacketTo(pkt []byte, targets []net.UDPAddr) error {
	if len(targets) == 0 {
		return fmt.Errorf("no Wake-on-LAN broadcast targets available")
	}
	var errs []error
	sent := 0
	for i := range targets {
		addr := targets[i]
		conn, err := net.DialUDP("udp4", nil, &addr)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", addr.String(), err))
			continue
		}
		n, werr := conn.Write(pkt)
		cerr := conn.Close()
		if werr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", addr.String(), werr))
			continue
		}
		if n != len(pkt) {
			errs = append(errs, fmt.Errorf("%s: short write (%d/%d bytes)", addr.String(), n, len(pkt)))
			continue
		}
		if cerr != nil {
			errs = append(errs, fmt.Errorf("%s: close: %w", addr.String(), cerr))
			continue
		}
		sent++
	}
	if sent > 0 {
		return nil
	}
	return fmt.Errorf("failed to send Wake-on-LAN packet: %w", errors.Join(errs...))
}
