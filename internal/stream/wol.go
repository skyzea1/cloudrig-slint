package stream

import (
	"context"
	"fmt"
	"net"
	"strings"
)

const (
	wolMagicPacketLen = 102
	wolDefaultPort    = 9
	wolGlobalBcast    = "255.255.255.255:9"
)

// BuildMagicPacket constructs a standard 102-byte Wake-on-LAN magic packet:
// 6 bytes of 0xFF followed by 16 repetitions of the 6-byte Ethernet MAC address.
func BuildMagicPacket(mac string) ([]byte, error) {
	trimmed := strings.TrimSpace(mac)
	if trimmed == "" {
		return nil, fmt.Errorf("Wake-on-LAN MAC address is empty (e.g. AA:BB:CC:DD:EE:FF)")
	}
	hw, err := net.ParseMAC(trimmed)
	if err != nil || len(hw) != 6 {
		return nil, fmt.Errorf("invalid Wake-on-LAN MAC address %q: must be a 6-byte Ethernet MAC (e.g. AA:BB:CC:DD:EE:FF)", trimmed)
	}

	pkt := make([]byte, wolMagicPacketLen)
	for i := 0; i < 6; i++ {
		pkt[i] = 0xFF
	}
	for i := 0; i < 16; i++ {
		copy(pkt[6+i*6:], hw)
	}
	return pkt, nil
}

// subnetBroadcastIPv4 computes the directed IPv4 broadcast address for ipNet.
func subnetBroadcastIPv4(ipNet *net.IPNet) net.IP {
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

// BroadcastTargets returns deduplicated UDP port-9 broadcast destinations for
// Wake-on-LAN: matching local subnet broadcast(s) (when targetIP matches an
// active IPv4 interface subnet), other active non-loopback IPv4 subnet
// broadcasts, and the global broadcast address 255.255.255.255:9.
func BroadcastTargets(targetIP string) []string {
	parsedTarget := net.ParseIP(strings.TrimSpace(targetIP))
	if parsedTarget != nil {
		parsedTarget = parsedTarget.To4()
	}

	var matched []string
	var local []string
	seen := make(map[string]struct{})
	addUnique := func(dst *[]string, addr string) {
		if _, ok := seen[addr]; ok {
			return
		}
		seen[addr] = struct{}{}
		*dst = append(*dst, addr)
	}

	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				ipNet, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				bcast := subnetBroadcastIPv4(ipNet)
				if bcast == nil {
					continue
				}
				addrStr := fmt.Sprintf("%s:%d", bcast.String(), wolDefaultPort)
				if parsedTarget != nil && ipNet.Contains(parsedTarget) {
					addUnique(&matched, addrStr)
				} else {
					addUnique(&local, addrStr)
				}
			}
		}
	}

	targets := make([]string, 0, len(matched)+len(local)+1)
	targets = append(targets, matched...)
	targets = append(targets, local...)
	addUnique(&targets, wolGlobalBcast)
	return targets
}

var resolveBroadcastTargets = BroadcastTargets

// SendWakeOnLAN builds a 102-byte magic packet for mac and broadcasts it over
// UDP port 9 to both global broadcast (255.255.255.255:9) and matching local
// subnet broadcast addresses. It returns the list of target addresses to which
// the packet was successfully sent.
func SendWakeOnLAN(ctx context.Context, mac, targetIP string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pkt, err := BuildMagicPacket(mac)
	if err != nil {
		return nil, err
	}
	targets := resolveBroadcastTargets(targetIP)
	return sendWakeOnLANToTargets(ctx, pkt, targets)
}

func sendWakeOnLANToTargets(ctx context.Context, pkt []byte, targets []string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no Wake-on-LAN broadcast targets available")
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil, fmt.Errorf("open UDP socket for Wake-on-LAN: %w", err)
	}
	defer conn.Close()

	var sent []string
	var errs []string
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return sent, err
		}
		udpAddr, err := net.ResolveUDPAddr("udp4", target)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", target, err))
			continue
		}
		n, err := conn.WriteToUDP(pkt, udpAddr)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", target, err))
			continue
		}
		if n != len(pkt) {
			errs = append(errs, fmt.Sprintf("%s: short write (%d/%d bytes)", target, n, len(pkt)))
			continue
		}
		sent = append(sent, target)
	}

	if len(sent) == 0 {
		return nil, fmt.Errorf("failed to send Wake-on-LAN packet: %s", strings.Join(errs, "; "))
	}
	return sent, nil
}
