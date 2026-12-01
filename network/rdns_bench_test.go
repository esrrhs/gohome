package network

import (
	"bytes"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// BenchmarkRdnsLoopbackThroughput measures DNS-tunnel goodput on local
// loopback with no WAN netem. rdns is not in BenchmarkReliableThroughput:
// CutSize is tiny and the client must poll, so a 200ms/loss WAN comparison
// against rudp/kcp would not be fair. This bench is the registered hook so
// the protocol cannot silently disappear from throughput measurement.
//
//	go test ./network/ -run='^$' -bench=BenchmarkRdnsLoopbackThroughput -benchtime=1x -timeout 5m
func BenchmarkRdnsLoopbackThroughput(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		mbps, total, err := runRdnsLoopbackDownload(5 * time.Second)
		if err != nil {
			b.Fatal(err)
		}
		b.SetBytes(total)
		b.ReportMetric(mbps, "MB/s")
		b.Logf("rdns loopback: %.4f MB/s (%d bytes in 5s)", mbps, total)
	}
}

func TestRdnsLoopbackThroughputSmoke(t *testing.T) {
	mbps, total, err := runRdnsLoopbackDownload(3 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("rdns loopback download %.4f MB/s (%d bytes in 3s)", mbps, total)
	if total < int64(benchPayloadSize) {
		t.Fatalf("expected at least one verified %d-byte chunk, got %d", benchPayloadSize, total)
	}
	if total%int64(benchPayloadSize) != 0 {
		t.Fatalf("verified bytes not multiple of %d: %d", benchPayloadSize, total)
	}
}

func runRdnsLoopbackDownload(duration time.Duration) (mbps float64, verifiedBytes int64, err error) {
	cfg := DefaultRdnsConfig()
	cfg.Domain = "bench.rdns.test"
	cfg.ConnectTimeoutMs = 15000
	cfg.PollIntervalMs = 20
	// Keep the default DNS-like CutSize so this measures tunnel goodput,
	// not a re-tuned bulk protocol.

	lnFactory, err := NewConn("rdns")
	if err != nil {
		return 0, 0, err
	}
	lnFactory.(*RdnsConn).SetConfig(cloneRdnsConfig(cfg))
	ln, err := lnFactory.Listen("127.0.0.1:0")
	if err != nil {
		return 0, 0, err
	}
	defer ln.Close()

	rdnsLn, ok := ln.(*RdnsConn)
	if !ok || rdnsLn.listener == nil || rdnsLn.listener.listenerconn == nil {
		return 0, 0, fmt.Errorf("rdns listener address unavailable")
	}
	dnsAddr := rdnsLn.listener.listenerconn.LocalAddr().String()

	var exit atomic.Bool
	var total atomic.Int64
	var verifyErr atomic.Value
	accepted := make(chan Conn, 1)

	go func() {
		srv, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		accepted <- srv
		defer srv.Close()
		payload := benchPayload
		for !exit.Load() {
			if werr := writeFull(srv, payload); werr != nil {
				return
			}
		}
	}()

	dialFactory, err := NewConn("rdns")
	if err != nil {
		exit.Store(true)
		return 0, 0, err
	}
	dialFactory.(*RdnsConn).SetConfig(cloneRdnsConfig(cfg))
	cli, err := dialFactory.Dial(dnsAddr)
	if err != nil {
		exit.Store(true)
		return 0, 0, fmt.Errorf("Dial: %w", err)
	}

	select {
	case <-accepted:
	case <-time.After(15 * time.Second):
		exit.Store(true)
		_ = cli.Close()
		_ = ln.Close()
		return 0, 0, fmt.Errorf("Accept timeout")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cli.Close()
		buf := make([]byte, benchPayloadSize*2)
		pending := make([]byte, 0, benchPayloadSize)
		for !exit.Load() {
			n, rerr := cli.Read(buf)
			if n > 0 {
				pending = append(pending, buf[:n]...)
				for len(pending) >= benchPayloadSize {
					chunk := pending[:benchPayloadSize]
					if !bytes.Equal(chunk, benchPayload) {
						verifyErr.Store(fmt.Errorf("payload mismatch"))
						return
					}
					total.Add(int64(benchPayloadSize))
					pending = pending[benchPayloadSize:]
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	time.Sleep(duration)
	exit.Store(true)
	_ = cli.Close()
	_ = ln.Close()
	<-done

	if v := verifyErr.Load(); v != nil {
		return 0, 0, v.(error)
	}
	got := total.Load()
	if got <= 0 {
		return 0, 0, fmt.Errorf("no verified bytes in %s", duration)
	}
	mbps = float64(got) / duration.Seconds() / (1024 * 1024)
	return mbps, got, nil
}
