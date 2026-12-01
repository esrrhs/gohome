package network

import (
	"encoding/binary"
	"errors"
	"net"
)

// Fake TCP on the wire: a real 20-byte (or longer, with options) TCP header
// so middleboxes see IPPROTO_TCP. Sequence/ack/flags are cosmetic plus a
// thin SYN/SYN-ACK/ACK handshake; reliability is FrameMgr in the payload,
// not the kernel TCP state machine.
const (
	tcpMinHeaderLen = 20
	ipProtoTCP      = 6

	tcpFlagFIN = 0x01
	tcpFlagSYN = 0x02
	tcpFlagRST = 0x04
	tcpFlagPSH = 0x08
	tcpFlagACK = 0x10
	tcpFlagURG = 0x20

	tcpDefaultWindow = 65535
)

var (
	errTCPSegmentShort   = errors.New("faketcp: segment shorter than 20-byte TCP header")
	errTCPDataOffset     = errors.New("faketcp: invalid TCP data offset")
	errTCPChecksum       = errors.New("faketcp: bad TCP checksum")
	errTCPMissingAddress = errors.New("faketcp: missing IPv4/IPv6 address for checksum")
)

// fakeTCPHeader is a decoded TCP segment. Payload is a slice of the input
// buffer (or of the buffer passed to encode) and must not be retained after
// the caller reuses that buffer.
type fakeTCPHeader struct {
	SrcPort    uint16
	DstPort    uint16
	Seq        uint32
	Ack        uint32
	DataOffset int // header length in bytes, multiple of 4
	Flags      uint8
	Window     uint16
	Checksum   uint16
	Urgent     uint16
	Payload    []byte
}

func (h *fakeTCPHeader) has(flag uint8) bool {
	return h != nil && h.Flags&flag != 0
}

func (h *fakeTCPHeader) isRST() bool {
	return h.has(tcpFlagRST)
}

func (h *fakeTCPHeader) isSYN() bool {
	return h.has(tcpFlagSYN) && !h.has(tcpFlagRST)
}

func (h *fakeTCPHeader) isSYNACK() bool {
	return h.has(tcpFlagSYN) && h.has(tcpFlagACK) && !h.has(tcpFlagRST)
}

func (h *fakeTCPHeader) isACK() bool {
	return h.has(tcpFlagACK) && !h.has(tcpFlagSYN) && !h.has(tcpFlagRST)
}

// parseFakeTCP decodes a TCP segment (header + payload, no IP header).
// Checksum is stored but not verified; the caller must have source and
// destination IPs for verifyFakeTCPChecksum.
func parseFakeTCP(seg []byte) (*fakeTCPHeader, error) {
	if len(seg) < tcpMinHeaderLen {
		return nil, errTCPSegmentShort
	}
	dataOff := int(seg[12]>>4) * 4
	if dataOff < tcpMinHeaderLen || dataOff > len(seg) {
		return nil, errTCPDataOffset
	}
	h := &fakeTCPHeader{
		SrcPort:    binary.BigEndian.Uint16(seg[0:2]),
		DstPort:    binary.BigEndian.Uint16(seg[2:4]),
		Seq:        binary.BigEndian.Uint32(seg[4:8]),
		Ack:        binary.BigEndian.Uint32(seg[8:12]),
		DataOffset: dataOff,
		Flags:      seg[13],
		Window:     binary.BigEndian.Uint16(seg[14:16]),
		Checksum:   binary.BigEndian.Uint16(seg[16:18]),
		Urgent:     binary.BigEndian.Uint16(seg[18:20]),
	}
	if dataOff < len(seg) {
		h.Payload = seg[dataOff:]
	}
	return h, nil
}

// encodeFakeTCP builds a SYN/ACK/PSH-style segment with a 20-byte header
// (no options) and a correct TCP checksum over the IPv4 or IPv6 pseudo-header.
func encodeFakeTCP(srcIP, dstIP net.IP, srcPort, dstPort uint16, seq, ack uint32, flags uint8, payload []byte) ([]byte, error) {
	seg := make([]byte, tcpMinHeaderLen+len(payload))
	binary.BigEndian.PutUint16(seg[0:2], srcPort)
	binary.BigEndian.PutUint16(seg[2:4], dstPort)
	binary.BigEndian.PutUint32(seg[4:8], seq)
	binary.BigEndian.PutUint32(seg[8:12], ack)
	seg[12] = 5 << 4
	seg[13] = flags
	binary.BigEndian.PutUint16(seg[14:16], tcpDefaultWindow)
	copy(seg[20:], payload)
	cs, err := tcpChecksum(srcIP, dstIP, seg)
	if err != nil {
		return nil, err
	}
	binary.BigEndian.PutUint16(seg[16:18], cs)
	return seg, nil
}

func tcpChecksum(srcIP, dstIP net.IP, seg []byte) (uint16, error) {
	if src4 := srcIP.To4(); src4 != nil {
		dst4 := dstIP.To4()
		if dst4 == nil {
			return 0, errTCPMissingAddress
		}
		return checksumIPv4TCP(src4, dst4, seg), nil
	}
	src6 := srcIP.To16()
	dst6 := dstIP.To16()
	if src6 == nil || dst6 == nil || srcIP.To4() != nil || dstIP.To4() != nil {
		return 0, errTCPMissingAddress
	}
	return checksumIPv6TCP(src6, dst6, seg), nil
}

func checksumIPv4TCP(src, dst net.IP, seg []byte) uint16 {
	// RFC 793 pseudo-header: src + dst + zero + proto + TCP length.
	sum := dumpChecksum(src)
	sum += dumpChecksum(dst)
	sum += uint32(ipProtoTCP)
	sum += uint32(len(seg))
	sum += dumpChecksumZeroField(seg, 16)
	return foldChecksum(sum)
}

func checksumIPv6TCP(src, dst net.IP, seg []byte) uint16 {
	// RFC 2460/8200 pseudo-header: src + dst + length + zeros + next header.
	sum := dumpChecksum(src)
	sum += dumpChecksum(dst)
	sum += uint32(len(seg))
	sum += uint32(ipProtoTCP)
	sum += dumpChecksumZeroField(seg, 16)
	return foldChecksum(sum)
}

func dumpChecksum(b []byte) uint32 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	return sum
}

func dumpChecksumZeroField(seg []byte, off int) uint32 {
	if off+1 >= len(seg) {
		return dumpChecksum(seg)
	}
	sum := dumpChecksum(seg[:off])
	// checksum field is skipped (treated as zero)
	sum += dumpChecksum(seg[off+2:])
	return sum
}

func foldChecksum(sum uint32) uint16 {
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// verifyFakeTCPChecksum reports whether the segment's checksum matches the
// pseudo-header for src/dst. A missing destination IP returns false (the
// packet is not accepted as valid for this session).
func verifyFakeTCPChecksum(srcIP, dstIP net.IP, seg []byte) bool {
	if srcIP == nil || dstIP == nil || len(seg) < tcpMinHeaderLen {
		return false
	}
	want, err := tcpChecksum(srcIP, dstIP, seg)
	if err != nil {
		return false
	}
	got := binary.BigEndian.Uint16(seg[16:18])
	return got == want
}

// fakeTCPAcceptSegment parses a raw TCP segment, verifies the checksum, and
// rejects RST / truncated / bad-offset / bad-checksum packets. Ports are
// not filtered here; the caller matches them to a listen or session tuple.
func fakeTCPAcceptSegment(srcIP, dstIP net.IP, seg []byte) (*fakeTCPHeader, error) {
	h, err := parseFakeTCP(seg)
	if err != nil {
		return nil, err
	}
	if !verifyFakeTCPChecksum(srcIP, dstIP, seg) {
		return nil, errTCPChecksum
	}
	if h.isRST() {
		return nil, errors.New("faketcp: ignore RST")
	}
	return h, nil
}
