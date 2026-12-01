package network

import (
	"encoding/binary"
	"net"
	"testing"
)

func TestEncodeParseFakeTCPRoundTrip(t *testing.T) {
	src := net.ParseIP("192.0.2.1")
	dst := net.ParseIP("192.0.2.2")
	payload := []byte("frame-bytes")
	seg, err := encodeFakeTCP(src, dst, 1234, 443, 100, 200, tcpFlagPSH|tcpFlagACK, payload)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(seg) != tcpMinHeaderLen+len(payload) {
		t.Fatalf("len=%d", len(seg))
	}
	if !verifyFakeTCPChecksum(src, dst, seg) {
		t.Fatal("checksum should verify")
	}
	h, err := parseFakeTCP(seg)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if h.SrcPort != 1234 || h.DstPort != 443 {
		t.Fatalf("ports %d -> %d", h.SrcPort, h.DstPort)
	}
	if h.Seq != 100 || h.Ack != 200 {
		t.Fatalf("seq/ack %d %d", h.Seq, h.Ack)
	}
	if h.DataOffset != tcpMinHeaderLen {
		t.Fatalf("offset %d", h.DataOffset)
	}
	if !h.isACK() || !h.has(tcpFlagPSH) || h.isRST() || h.isSYN() {
		t.Fatalf("flags 0x%02x", h.Flags)
	}
	if string(h.Payload) != string(payload) {
		t.Fatalf("payload %q", h.Payload)
	}
}

func TestEncodeParseFakeTCPIPv6Checksum(t *testing.T) {
	src := net.ParseIP("2001:db8::1")
	dst := net.ParseIP("2001:db8::2")
	seg, err := encodeFakeTCP(src, dst, 40000, 40001, 1, 0, tcpFlagSYN, nil)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !verifyFakeTCPChecksum(src, dst, seg) {
		t.Fatal("ipv6 checksum should verify")
	}
	// IPv4 pseudo-header must not accidentally verify an IPv6 segment.
	if verifyFakeTCPChecksum(net.ParseIP("192.0.2.1"), net.ParseIP("192.0.2.2"), seg) {
		t.Fatal("ipv6 segment verified with ipv4 addresses")
	}
	h, err := fakeTCPAcceptSegment(src, dst, seg)
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if !h.isSYN() || h.isSYNACK() {
		t.Fatalf("flags 0x%02x", h.Flags)
	}
}

func TestFakeTCPAcceptRejects(t *testing.T) {
	src := net.ParseIP("192.0.2.10")
	dst := net.ParseIP("192.0.2.20")

	t.Run("truncated", func(t *testing.T) {
		if _, err := parseFakeTCP([]byte{1, 2, 3}); err != errTCPSegmentShort {
			t.Fatalf("err=%v", err)
		}
		if _, err := fakeTCPAcceptSegment(src, dst, []byte{1, 2, 3}); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("bad data offset", func(t *testing.T) {
		seg, err := encodeFakeTCP(src, dst, 1, 2, 0, 0, tcpFlagACK, nil)
		if err != nil {
			t.Fatal(err)
		}
		// data offset 4 (16 bytes) is below the 20-byte minimum
		bad := append([]byte{}, seg...)
		bad[12] = 4 << 4
		if _, err := parseFakeTCP(bad); err != errTCPDataOffset {
			t.Fatalf("err=%v", err)
		}
		// data offset extends past the packet
		short := append([]byte{}, seg...)
		short[12] = 8 << 4
		if _, err := parseFakeTCP(short); err != errTCPDataOffset {
			t.Fatalf("err=%v", err)
		}
	})

	t.Run("options header still parses", func(t *testing.T) {
		// 24-byte header (MSS option) + payload, checksum computed in place.
		seg := make([]byte, 24+3)
		binary.BigEndian.PutUint16(seg[0:2], 9)
		binary.BigEndian.PutUint16(seg[2:4], 10)
		seg[12] = 6 << 4
		seg[13] = tcpFlagSYN
		seg[20], seg[21], seg[22], seg[23] = 2, 4, 5, 0xb4
		copy(seg[24:], []byte("abc"))
		cs, err := tcpChecksum(src, dst, seg)
		if err != nil {
			t.Fatal(err)
		}
		binary.BigEndian.PutUint16(seg[16:18], cs)
		h, err := fakeTCPAcceptSegment(src, dst, seg)
		if err != nil {
			t.Fatalf("accept: %v", err)
		}
		if h.DataOffset != 24 || string(h.Payload) != "abc" {
			t.Fatalf("offset=%d payload=%q", h.DataOffset, h.Payload)
		}
	})

	t.Run("bad checksum", func(t *testing.T) {
		seg, err := encodeFakeTCP(src, dst, 11, 12, 0, 0, tcpFlagACK, []byte("x"))
		if err != nil {
			t.Fatal(err)
		}
		seg[20] ^= 0xff // corrupt payload, checksum no longer matches
		if verifyFakeTCPChecksum(src, dst, seg) {
			t.Fatal("corrupted segment verified")
		}
		if _, err := fakeTCPAcceptSegment(src, dst, seg); err != errTCPChecksum {
			t.Fatalf("err=%v", err)
		}
	})

	t.Run("wrong session addresses", func(t *testing.T) {
		seg, err := encodeFakeTCP(src, dst, 11, 12, 0, 0, tcpFlagACK, []byte("x"))
		if err != nil {
			t.Fatal(err)
		}
		// IPv4 pseudo-header addition is commutative in src/dst, so a
		// swapped pair can still checksum. A different endpoint must not.
		other := net.ParseIP("192.0.2.99")
		if verifyFakeTCPChecksum(src, other, seg) {
			t.Fatal("different destination should not verify")
		}
		if _, err := fakeTCPAcceptSegment(src, other, seg); err != errTCPChecksum {
			t.Fatalf("err=%v", err)
		}
		if _, err := fakeTCPAcceptSegment(src, nil, seg); err != errTCPChecksum {
			t.Fatalf("nil dst err=%v", err)
		}
	})

	t.Run("rst rejected", func(t *testing.T) {
		seg, err := encodeFakeTCP(src, dst, 1, 2, 0, 0, tcpFlagRST|tcpFlagACK, nil)
		if err != nil {
			t.Fatal(err)
		}
		h, err := parseFakeTCP(seg)
		if err != nil || !h.isRST() {
			t.Fatalf("parse rst: %v %#v", err, h)
		}
		if _, err := fakeTCPAcceptSegment(src, dst, seg); err == nil {
			t.Fatal("RST should be rejected")
		}
	})

	t.Run("syn-ack flags", func(t *testing.T) {
		seg, err := encodeFakeTCP(src, dst, 1, 2, 7, 8, tcpFlagSYN|tcpFlagACK, nil)
		if err != nil {
			t.Fatal(err)
		}
		h, err := fakeTCPAcceptSegment(src, dst, seg)
		if err != nil {
			t.Fatal(err)
		}
		if !h.isSYNACK() || h.isACK() {
			t.Fatalf("flags 0x%02x", h.Flags)
		}
		if h.Ack != 8 {
			t.Fatalf("ack %d", h.Ack)
		}
	})
}

func TestTCPChecksumMissingAddress(t *testing.T) {
	seg := make([]byte, 20)
	if _, err := tcpChecksum(net.ParseIP("192.0.2.1"), net.ParseIP("2001:db8::1"), seg); err != errTCPMissingAddress {
		t.Fatalf("err=%v", err)
	}
	if _, err := encodeFakeTCP(nil, net.ParseIP("192.0.2.1"), 1, 2, 0, 0, 0, nil); err == nil {
		t.Fatal("expected error")
	}
}

func TestDumpChecksumOddLength(t *testing.T) {
	// Odd-length payloads must still produce a stable, verifiable checksum.
	src := net.ParseIP("10.0.0.1")
	dst := net.ParseIP("10.0.0.2")
	for _, n := range []int{0, 1, 2, 3, 17} {
		payload := make([]byte, n)
		for i := range payload {
			payload[i] = byte(i + 1)
		}
		seg, err := encodeFakeTCP(src, dst, 80, 81, 9, 10, tcpFlagACK, payload)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if !verifyFakeTCPChecksum(src, dst, seg) {
			t.Fatalf("n=%d checksum", n)
		}
	}
}
