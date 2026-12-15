package stream

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	wolUDPPort        = 9
	wolMagicPacketLen = 6 + 16*6 // 102 bytes: 6x 0xFF + 16x 6-byte MAC
	wolWriteTimeout   = 2 * time.Second
)

type wolTarget struct {
	localIP net.IP
	remote  *net.UDPAddr
}

// ParseEthernetMAC parses raw as a 6-byte IEEE 802 Ethernet MAC address.
func ParseEthernetMAC(raw string) (net.HardwareAddr, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty MAC address")
	}
	hw, err := net.ParseMAC(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid MAC address %q: %w", trimmed, err)
	}
	if len(hw) != 6 {
		return nil, fmt.Errorf("MAC address %q must be 6 bytes (Ethernet MAC), got %d bytes", trimmed, len(hw))
	}
	return hw, nil
}

// BuildMagicPacket constructs a standard 102-byte Wake-on-LAN magic packet
// consisting of six 0xFF sync bytes followed by 16 repetitions of the 6-byte MAC.
func BuildMagicPacket(mac string) ([]byte, error) {
	hw, err := ParseEthernetMAC(mac)
	if err != nil {
		return nil, err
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

// SendWakeOnLAN broadcasts a 102-byte Wake-on-LAN magic packet over UDP port 9
// to 255.255.255.255 and to each active IPv4 interface's directed broadcast address.
func SendWakeOnLAN(ctx context.Context, mac string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	pkt, err := BuildMagicPacket(mac)
	if err != nil {
		return err
	}
	return sendMagicPacketTo(ctx, pkt, collectWoLTargets())
}

func collectWoLTargets() []wolTarget {
	targets := []wolTarget{
		{remote: &net.UDPAddr{IP: net.IPv4bcast, Port: wolUDPPort}},
	}
	seen := map[string]struct{}{
		"->255.255.255.255:9": {},
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return targets
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 ||
			iface.Flags&net.FlagLoopback != 0 ||
			iface.Flags&net.FlagBroadcast == 0 {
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
			ip4 := ipNet.IP.To4()
			if ip4 == nil {
				continue
			}
			bcast := ipv4Broadcast(ip4, ipNet.Mask)
			if bcast == nil {
				continue
			}
			remote := &net.UDPAddr{IP: bcast, Port: wolUDPPort}
			localCopy := make(net.IP, net.IPv4len)
			copy(localCopy, ip4)
			key := localCopy.String() + "->" + remote.String()
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			targets = append(targets, wolTarget{
				localIP: localCopy,
				remote:  remote,
			})
		}
	}
	return targets
}

func ipv4Broadcast(ip net.IP, mask net.IPMask) net.IP {
	ip4 := ip.To4()
	if ip4 == nil || len(mask) != net.IPv4len {
		return nil
	}
	ones, bits := mask.Size()
	if bits != 32 || ones >= 31 {
		return nil
	}
	bcast := make(net.IP, net.IPv4len)
	for i := 0; i < net.IPv4len; i++ {
		bcast[i] = ip4[i] | ^mask[i]
	}
	if bcast.Equal(ip4) || bcast.Equal(net.IPv4zero) {
		return nil
	}
	return bcast
}

func sendMagicPacketTo(ctx context.Context, pkt []byte, targets []wolTarget) error {
	if len(targets) == 0 {
		return errors.New("no Wake-on-LAN broadcast targets available")
	}

	var (
		sent int
		errs []error
	)
	for _, t := range targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := writeWoLPacket(ctx, pkt, t); err != nil {
			errs = append(errs, err)
			continue
		}
		sent++
	}
	if sent > 0 {
		return nil
	}
	return fmt.Errorf("send Wake-on-LAN packet: %w", errors.Join(errs...))
}

func writeWoLPacket(ctx context.Context, pkt []byte, t wolTarget) error {
	localAddr := &net.UDPAddr{IP: net.IPv4zero, Port: 0}
	if t.localIP != nil {
		localAddr.IP = t.localIP
	}
	conn, err := net.ListenUDP("udp4", localAddr)
	if err != nil {
		return fmt.Errorf("listen udp4 (%s): %w", localAddr.IP, err)
	}
	defer func() { _ = conn.Close() }()

	deadline := time.Now().Add(wolWriteTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetWriteDeadline(deadline)

	n, err := conn.WriteToUDP(pkt, t.remote)
	if err != nil {
		return fmt.Errorf("write to %s: %w", t.remote, err)
	}
	if n != len(pkt) {
		return fmt.Errorf("short write to %s: wrote %d of %d bytes", t.remote, n, len(pkt))
	}
	return nil
}
