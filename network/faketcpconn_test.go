package network

import (
	"bytes"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestFaketcpNameAndFactory(t *testing.T) {
	c, err := NewConn("faketcp")
	if err != nil {
		t.Fatal(err)
	}
	if c.Name() != "faketcp" {
		t.Fatalf("Name()=%q", c.Name())
	}
	if _, err := c.Accept(); err == nil {
		t.Fatal("Accept on non-listener should fail")
	}
	if c.Info() != "empty faketcp conn" {
		t.Fatalf("Info()=%q", c.Info())
	}
	if c.(*FaketcpConn).ListenerAddr() != "" {
		t.Fatalf("ListenerAddr on empty conn = %q", c.(*FaketcpConn).ListenerAddr())
	}
}

func TestParseFaketcpListenAddr(t *testing.T) {
	cases := []struct {
		dst       string
		wantFam   []int
		wantBind  string
		wantPort  int
		wantError bool
	}{
		{":1234", []int{faketcpFamilyV4, faketcpFamilyV6}, "", 1234, false},
		{"0.0.0.0:1234", []int{faketcpFamilyV4}, "0.0.0.0", 1234, false},
		{"[::]:1234", []int{faketcpFamilyV6}, "::", 1234, false},
		{"127.0.0.1:0", []int{faketcpFamilyV4}, "127.0.0.1", 0, false},
		{"[::1]:8080", []int{faketcpFamilyV6}, "::1", 8080, false},
		{"127.0.0.1", nil, "", 0, true},
		{"", nil, "", 0, true},
		{"example.com:80", nil, "", 0, true},
		{"127.0.0.1:99999", nil, "", 0, true},
	}
	for _, tc := range cases {
		fams, bind, port, err := parseFaketcpListenAddr(tc.dst)
		if tc.wantError {
			if err == nil {
				t.Fatalf("dst=%q expected error, got families=%v bind=%q port=%d", tc.dst, fams, bind, port)
			}
			continue
		}
		if err != nil {
			t.Fatalf("dst=%q unexpected error: %v", tc.dst, err)
		}
		if len(fams) != len(tc.wantFam) {
			t.Fatalf("dst=%q families=%v want %v", tc.dst, fams, tc.wantFam)
		}
		for i := range fams {
			if fams[i] != tc.wantFam[i] {
				t.Fatalf("dst=%q families=%v want %v", tc.dst, fams, tc.wantFam)
			}
		}
		if bind != tc.wantBind || port != tc.wantPort {
			t.Fatalf("dst=%q bind=%q port=%d want %q %d", tc.dst, bind, port, tc.wantBind, tc.wantPort)
		}
	}
}

func TestFaketcpUnsupportedOrUnprivilegedError(t *testing.T) {
	c, err := NewConn("faketcp")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := c.Listen("127.0.0.1:0")
	if runtime.GOOS != "linux" {
		if err != errFaketcpUnsupported {
			t.Fatalf("Listen on %s err=%v, want errFaketcpUnsupported", runtime.GOOS, err)
		}
		_, derr := c.Dial("127.0.0.1:9")
		if derr != errFaketcpUnsupported {
			t.Fatalf("Dial on %s err=%v, want errFaketcpUnsupported", runtime.GOOS, derr)
		}
		return
	}
	if err == nil {
		if ln.(*FaketcpConn).ListenerAddr() == "" {
			t.Fatal("ListenerAddr empty after Listen")
		}
		_ = ln.Close()
		return
	}
	// Unprivileged Linux: the error must mention CAP_NET_RAW so operators
	// get the same hint ricmp documents.
	if !strings.Contains(err.Error(), "CAP_NET_RAW") {
		t.Fatalf("Listen error %v should mention CAP_NET_RAW", err)
	}
}

func skipWithoutFaketcpRaw(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("faketcp raw sockets are Linux-only")
	}
	c, err := net.ListenPacket("ip4:tcp", "127.0.0.1")
	if err != nil {
		t.Skipf("faketcp raw socket unavailable (need CAP_NET_RAW): %v", err)
	}
	_ = c.Close()
}

func faketcpEchoOnce(t *testing.T, listen, dial string, msg []byte, timeout time.Duration) {
	t.Helper()
	faketcpEchoOnceCfg(t, nil, listen, dial, msg, timeout)
}

func faketcpEchoOnceCfg(t *testing.T, cfg *FaketcpConfig, listen, dial string, msg []byte, timeout time.Duration) {
	t.Helper()
	c, err := NewConn("faketcp")
	if err != nil {
		t.Fatal(err)
	}
	if cfg != nil {
		c.(*FaketcpConn).SetConfig(cfg)
	}
	ln, err := c.Listen(listen)
	if err != nil {
		t.Skipf("faketcp listen unavailable: %v", err)
	}
	defer ln.Close()

	if dial == "" {
		dial = ln.(*FaketcpConn).ListenerAddr()
	}

	srvReady := make(chan Conn, 1)
	errCh := make(chan error, 2)
	go func() {
		srv, err := ln.Accept()
		if err != nil {
			errCh <- err
			return
		}
		srvReady <- srv
		buf := make([]byte, 4096)
		var got []byte
		for len(got) < len(msg) {
			n, err := srv.Read(buf)
			if err != nil {
				errCh <- err
				return
			}
			got = append(got, buf[:n]...)
		}
		_, err = srv.Write(got)
		errCh <- err
	}()

	time.Sleep(50 * time.Millisecond)
	cli, err := c.Dial(dial)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer cli.Close()

	var srv Conn
	select {
	case srv = <-srvReady:
	case err := <-errCh:
		t.Fatalf("Accept: %v", err)
	case <-time.After(timeout):
		t.Fatal("Accept timed out")
	}
	defer srv.Close()

	if _, err := cli.Write(msg); err != nil {
		t.Fatalf("Write: %v", err)
	}

	readDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		var got []byte
		for {
			n, err := cli.Read(buf)
			if err != nil {
				readDone <- err
				return
			}
			got = append(got, buf[:n]...)
			if bytes.Equal(got, msg) {
				readDone <- nil
				return
			}
			if len(got) > len(msg) {
				readDone <- errPayloadMismatch{got: got, want: msg}
				return
			}
		}
	}()

	select {
	case err := <-readDone:
		if err != nil {
			t.Fatalf("client Read: %v", err)
		}
	case <-time.After(timeout):
		t.Fatal("client Read timed out")
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("server: %v", err)
		}
	case <-time.After(timeout):
		t.Fatal("server side timed out")
	}
}

type errPayloadMismatch struct{ got, want []byte }

func (e errPayloadMismatch) Error() string {
	return "payload mismatch"
}

func TestFaketcpAcceptImmediateReadWrite(t *testing.T) {
	skipWithoutFaketcpRaw(t)
	faketcpEchoOnce(t, "127.0.0.1:0", "", []byte("faketcp-accept-ready"), 8*time.Second)
}

func TestFaketcpAcceptImmediateReadWriteIPv6(t *testing.T) {
	skipWithoutFaketcpRaw(t)
	l, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	_ = l.Close()
	faketcpEchoOnce(t, "[::1]:0", "", []byte("faketcp6-accept-ready"), 8*time.Second)
}

func TestFaketcpReliableLargeEcho(t *testing.T) {
	skipWithoutFaketcpRaw(t)
	msg := bytes.Repeat([]byte("faketcp-frame-"), 800) // ~11KiB, several FrameMgr cuts
	faketcpEchoOnce(t, "127.0.0.1:0", "", msg, 15*time.Second)
}

func TestFaketcpRejectForeignPacket(t *testing.T) {
	skipWithoutFaketcpRaw(t)

	c, err := NewConn("faketcp")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := c.Listen("127.0.0.1:0")
	if err != nil {
		t.Skipf("faketcp listen unavailable: %v", err)
	}
	defer ln.Close()
	addr := ln.(*FaketcpConn).ListenerAddr()
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	laddr, err := net.ResolveTCPAddr("tcp", "127.0.0.1:"+portStr)
	if err != nil {
		t.Fatal(err)
	}

	srvReady := make(chan Conn, 1)
	errCh := make(chan error, 2)
	go func() {
		srv, err := ln.Accept()
		if err != nil {
			errCh <- err
			return
		}
		srvReady <- srv
		buf := make([]byte, 64)
		n, err := srv.Read(buf)
		if err != nil {
			errCh <- err
			return
		}
		_, err = srv.Write(buf[:n])
		errCh <- err
	}()

	time.Sleep(50 * time.Millisecond)

	// Inject packets that must not become a session or corrupt the handshake:
	// RST, bad checksum, wrong destination port, and a SYN from another port
	// that we will not complete. The real client then still echoes.
	raw, err := openRawTCP(faketcpFamilyV4, "127.0.0.1")
	if err != nil {
		t.Fatalf("open inject socket: %v", err)
	}
	defer raw.Close()
	sip := net.ParseIP("127.0.0.1")
	dip := sip
	listenPort := uint16(laddr.Port)

	rst, err := encodeFakeTCP(sip, dip, 51001, listenPort, 1, 0, tcpFlagRST|tcpFlagACK, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.WriteSegment(dip, rst); err != nil {
		t.Fatalf("inject RST: %v", err)
	}

	bad, err := encodeFakeTCP(sip, dip, 51002, listenPort, 1, 0, tcpFlagPSH|tcpFlagACK, []byte("not-a-frame"))
	if err != nil {
		t.Fatal(err)
	}
	bad[20] ^= 0xff
	if err := raw.WriteSegment(dip, bad); err != nil {
		t.Fatalf("inject bad checksum: %v", err)
	}

	wrongPort, err := encodeFakeTCP(sip, dip, 51003, listenPort+1, 1, 0, tcpFlagSYN, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.WriteSegment(dip, wrongPort); err != nil {
		t.Fatalf("inject wrong port: %v", err)
	}

	// Valid checksum, valid listen port, but not a Frame and not a SYN — ignored.
	noise, err := encodeFakeTCP(sip, dip, 51004, listenPort, 9, 0, tcpFlagPSH|tcpFlagACK, []byte("garbage-payload"))
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.WriteSegment(dip, noise); err != nil {
		t.Fatalf("inject noise: %v", err)
	}

	cli, err := c.Dial(addr)
	if err != nil {
		t.Fatalf("Dial after foreign packets: %v", err)
	}
	defer cli.Close()

	var srv Conn
	select {
	case srv = <-srvReady:
	case err := <-errCh:
		t.Fatalf("Accept: %v", err)
	case <-time.After(8 * time.Second):
		t.Fatal("Accept timed out")
	}
	defer srv.Close()

	msg := []byte("faketcp-still-ok")
	if _, err := cli.Write(msg); err != nil {
		t.Fatalf("Write: %v", err)
	}
	buf := make([]byte, 64)
	deadline := time.After(8 * time.Second)
	var got []byte
	for {
		n, err := cli.Read(buf)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		got = append(got, buf[:n]...)
		if bytes.Equal(got, msg) {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("incomplete read: %q", got)
		default:
		}
	}

	// Keep injecting after the session is up; it must not abort the conn.
	if err := raw.WriteSegment(dip, rst); err != nil {
		t.Fatalf("inject post-session RST: %v", err)
	}
	if err := raw.WriteSegment(dip, noise); err != nil {
		t.Fatalf("inject post-session noise: %v", err)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("server after foreign packets: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("server side timed out")
	}
}

func TestFaketcpAcceptNotListen(t *testing.T) {
	c, err := NewConn("faketcp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Accept(); err == nil {
		t.Fatal("Accept on non-listener should fail")
	}
}

func TestFaketcpObfuscate(t *testing.T) {
	// Empty key is a no-op (including empty payload).
	orig := []byte("hello-faketcp")
	buf := append([]byte{}, orig...)
	faketcpObfuscate(buf, "")
	if !bytes.Equal(buf, orig) {
		t.Fatalf("empty key mutated data: %q", buf)
	}
	faketcpObfuscate(nil, "k")
	faketcpObfuscate([]byte{}, "k")

	// Repeating XOR must be its own inverse and cycle the key.
	key := "ab"
	payload := []byte("0123456789")
	once := append([]byte{}, payload...)
	faketcpObfuscate(once, key)
	if bytes.Equal(once, payload) {
		t.Fatal("non-empty key should change payload")
	}
	if once[0] != payload[0]^'a' || once[1] != payload[1]^'b' || once[2] != payload[2]^'a' {
		t.Fatalf("XOR cycle mismatch: %v", once[:3])
	}
	faketcpObfuscate(once, key)
	if !bytes.Equal(once, payload) {
		t.Fatalf("second XOR did not restore payload: %q", once)
	}
}

func TestFaketcpKeyObfuscationEcho(t *testing.T) {
	skipWithoutFaketcpRaw(t)
	cfg := DefaultFaketcpConfig()
	cfg.Key = "faketcp-key-xor"
	faketcpEchoOnceCfg(t, cfg, "127.0.0.1:0", "", []byte("faketcp-key-roundtrip"), 8*time.Second)
}

func TestFaketcpAcceptUnblocksOnClose(t *testing.T) {
	skipWithoutFaketcpRaw(t)
	c, err := NewConn("faketcp")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := c.Listen("127.0.0.1:0")
	if err != nil {
		t.Skipf("faketcp listen unavailable: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := ln.Accept()
		done <- err
	}()

	time.Sleep(50 * time.Millisecond)
	if err := ln.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Double close must stay safe.
	if err := ln.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Accept should fail after Close")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Accept blocked after Close")
	}
}

func TestFaketcpConnectTimeout(t *testing.T) {
	skipWithoutFaketcpRaw(t)

	// Bind a TCP port so Dial has a valid destination, but nothing speaks
	// fake TCP — SYN gets no SYN-ACK and Dial must surface connect timeout.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	defer l.Close()

	cfg := DefaultFaketcpConfig()
	cfg.ConnectTimeoutMs = 200
	c, err := NewConn("faketcp")
	if err != nil {
		t.Fatal(err)
	}
	c.(*FaketcpConn).SetConfig(cfg)

	start := time.Now()
	_, err = c.Dial(addr)
	if err == nil {
		t.Fatal("Dial to silent peer must fail")
	}
	if !strings.Contains(err.Error(), "connect timeout") {
		t.Fatalf("Dial err=%v, want connect timeout", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("connect timeout took too long")
	}
}

func TestFaketcpDoubleCloseEmpty(t *testing.T) {
	c := &FaketcpConn{}
	if err := c.Close(); err != nil {
		t.Fatalf("empty Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second empty Close: %v", err)
	}
	if _, err := c.Read(make([]byte, 4)); err == nil || !strings.Contains(err.Error(), "read closed conn") {
		t.Fatalf("closed Read err=%v", err)
	}
	if _, err := c.Write([]byte("x")); err == nil || !strings.Contains(err.Error(), "write closed conn") {
		t.Fatalf("closed Write err=%v", err)
	}
}
