package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

const (
	faketcpFamilyV4 = 4
	faketcpFamilyV6 = 6
)

var errFaketcpUnsupported = errors.New("faketcp: raw IPPROTO_TCP sockets are only supported on Linux (requires root/CAP_NET_RAW)")

// rawTCPConn is a Linux raw IPPROTO_TCP packet socket. Go delivers the TCP
// segment without the IP header; source and destination IPs come from the
// kernel via IP_PKTINFO / IPV6_RECVPKTINFO (and ReadFrom's address).
type rawTCPConn struct {
	pc     net.PacketConn
	family int
	v4     *ipv4.PacketConn
	v6     *ipv6.PacketConn
}

func faketcpRawSupported() bool {
	return runtime.GOOS == "linux"
}

func openRawTCP(family int, bindIP string) (*rawTCPConn, error) {
	if !faketcpRawSupported() {
		return nil, errFaketcpUnsupported
	}
	network := "ip4:tcp"
	if bindIP == "" {
		bindIP = "0.0.0.0"
	}
	if family == faketcpFamilyV6 {
		network = "ip6:tcp"
		if bindIP == "" || bindIP == "0.0.0.0" {
			bindIP = "::"
		}
	} else if family != faketcpFamilyV4 {
		return nil, fmt.Errorf("faketcp: unknown address family %d", family)
	}

	lc := net.ListenConfig{}
	if ctrl := getDialerController(); ctrl != nil {
		lc.Control = ctrl
	}
	pc, err := lc.ListenPacket(context.Background(), network, bindIP)
	if err != nil {
		return nil, fmt.Errorf("faketcp raw socket: %w (requires root/CAP_NET_RAW)", err)
	}
	raw := &rawTCPConn{pc: pc, family: family}
	if family == faketcpFamilyV6 {
		raw.v6 = ipv6.NewPacketConn(pc)
		if err := raw.v6.SetControlMessage(ipv6.FlagDst|ipv6.FlagSrc, true); err != nil {
			_ = pc.Close()
			return nil, fmt.Errorf("faketcp ipv6 pktinfo: %w", err)
		}
	} else {
		raw.v4 = ipv4.NewPacketConn(pc)
		if err := raw.v4.SetControlMessage(ipv4.FlagDst|ipv4.FlagSrc, true); err != nil {
			_ = pc.Close()
			return nil, fmt.Errorf("faketcp ipv4 pktinfo: %w", err)
		}
	}
	return raw, nil
}

func (c *rawTCPConn) Close() error {
	if c == nil || c.pc == nil {
		return nil
	}
	return c.pc.Close()
}

func (c *rawTCPConn) SetReadDeadline(t time.Time) error {
	if c == nil || c.pc == nil {
		return errors.New("faketcp: closed raw socket")
	}
	return c.pc.SetReadDeadline(t)
}

func (c *rawTCPConn) SetWriteDeadline(t time.Time) error {
	if c == nil || c.pc == nil {
		return errors.New("faketcp: closed raw socket")
	}
	return c.pc.SetWriteDeadline(t)
}

// ReadSegment returns one incoming TCP segment plus the on-wire endpoints.
func (c *rawTCPConn) ReadSegment(buf []byte) (seg []byte, src, dst net.IP, err error) {
	if c == nil || c.pc == nil {
		return nil, nil, nil, errors.New("faketcp: closed raw socket")
	}
	if c.v6 != nil {
		n, cm, addr, err := c.v6.ReadFrom(buf)
		if err != nil {
			return nil, nil, nil, err
		}
		src = ipFromAddr(addr)
		if cm != nil {
			if cm.Src != nil {
				src = cm.Src
			}
			dst = cm.Dst
		}
		return buf[:n], normalizeIP(src), normalizeIP(dst), nil
	}
	n, cm, addr, err := c.v4.ReadFrom(buf)
	if err != nil {
		return nil, nil, nil, err
	}
	src = ipFromAddr(addr)
	if cm != nil {
		if cm.Src != nil {
			src = cm.Src
		}
		dst = cm.Dst
	}
	return buf[:n], normalizeIP(src), normalizeIP(dst), nil
}

func (c *rawTCPConn) WriteSegment(dst net.IP, seg []byte) error {
	if c == nil || c.pc == nil {
		return errors.New("faketcp: closed raw socket")
	}
	_, err := c.pc.WriteTo(seg, &net.IPAddr{IP: dst})
	return err
}

func ipFromAddr(addr net.Addr) net.IP {
	switch a := addr.(type) {
	case *net.IPAddr:
		return a.IP
	case *net.IPNet:
		return a.IP
	case *net.UDPAddr:
		return a.IP
	case *net.TCPAddr:
		return a.IP
	default:
		host, _, err := net.SplitHostPort(addr.String())
		if err != nil {
			return net.ParseIP(addr.String())
		}
		return net.ParseIP(host)
	}
}

func normalizeIP(ip net.IP) net.IP {
	if ip == nil {
		return nil
	}
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip.To16()
}

func familyOfIP(ip net.IP) int {
	if ip.To4() != nil {
		return faketcpFamilyV4
	}
	return faketcpFamilyV6
}

// parseFaketcpListenAddr resolves a Listen bind string of the form host:port.
// An empty host or a literal unspecified address with no family preference
// (":1234") opens both IPv4 and IPv6 raw sockets. "0.0.0.0:port" is IPv4
// only; "[::]:port" is IPv6 only. Port 0 means an ephemeral port is chosen.
func parseFaketcpListenAddr(dst string) (families []int, bind string, port int, err error) {
	dst = strings.TrimSpace(dst)
	if dst == "" {
		return nil, "", 0, errors.New("faketcp listen: address host:port is required")
	}
	host, portStr, err := net.SplitHostPort(dst)
	if err != nil {
		return nil, "", 0, fmt.Errorf("faketcp listen: %w", err)
	}
	port, err = strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return nil, "", 0, fmt.Errorf("faketcp listen: invalid port %q", portStr)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return []int{faketcpFamilyV4, faketcpFamilyV6}, "", port, nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil, "", 0, fmt.Errorf("faketcp listen: invalid bind address %q", host)
	}
	if ip.IsUnspecified() {
		if ip.To4() != nil {
			return []int{faketcpFamilyV4}, "0.0.0.0", port, nil
		}
		return []int{faketcpFamilyV6}, "::", port, nil
	}
	if ip.To4() != nil {
		return []int{faketcpFamilyV4}, ip.To4().String(), port, nil
	}
	return []int{faketcpFamilyV6}, ip.String(), port, nil
}

func reserveTCPPort(bind string, family int) (int, error) {
	network := "tcp4"
	host := bind
	if family == faketcpFamilyV6 {
		network = "tcp6"
		if host == "" {
			host = "::"
		}
	} else if host == "" {
		host = "127.0.0.1"
	}
	l, err := net.Listen(network, net.JoinHostPort(host, "0"))
	if err != nil {
		// Fallback: any TCP family the stack will give us.
		l, err = net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			return 0, fmt.Errorf("faketcp: reserve ephemeral port: %w", err)
		}
	}
	defer l.Close()
	ta, ok := l.Addr().(*net.TCPAddr)
	if !ok || ta.Port <= 0 {
		return 0, errors.New("faketcp: reserve ephemeral port: missing port")
	}
	return ta.Port, nil
}

func formatFakeAddr(ip net.IP, port uint16) string {
	host := ""
	if ip != nil {
		host = ip.String()
	}
	return net.JoinHostPort(host, strconv.Itoa(int(port)))
}

func faketcpSourceIPTowards(dst net.IP, zone string) net.IP {
	network := "udp4"
	if dst.To4() == nil {
		network = "udp6"
	}
	probe, err := net.DialUDP(network, nil, &net.UDPAddr{IP: dst, Zone: zone, Port: 9})
	if err != nil {
		return nil
	}
	defer probe.Close()
	if la, ok := probe.LocalAddr().(*net.UDPAddr); ok {
		return normalizeIP(la.IP)
	}
	return nil
}
