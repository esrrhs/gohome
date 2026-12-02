package network

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"sync/atomic"
	"testing"
	"time"
)

// BenchmarkWssLoopbackThroughput measures TLS WebSocket goodput on local
// loopback with no WAN netem. wss is not in BenchmarkReliableThroughput:
// Listen needs a certificate fixture the generic WAN harness does not
// install, and it was not in the 2026-09-19 comparison. This bench is the
// registered hook so the protocol cannot silently disappear.
//
//	go test ./network/ -run='^$' -bench=BenchmarkWssLoopbackThroughput -benchtime=1x -timeout 5m
func BenchmarkWssLoopbackThroughput(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		mbps, total, err := runWssLoopbackDownload(5 * time.Second)
		if err != nil {
			b.Fatal(err)
		}
		b.SetBytes(total)
		b.ReportMetric(mbps, "MB/s")
		b.Logf("wss loopback: %.4f MB/s (%d bytes in 5s)", mbps, total)
	}
}

func TestWssLoopbackThroughputSmoke(t *testing.T) {
	mbps, total, err := runWssLoopbackDownload(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("wss loopback download %.4f MB/s (%d bytes in 2s)", mbps, total)
	if total < int64(benchPayloadSize) {
		t.Fatalf("expected at least one verified %d-byte chunk, got %d", benchPayloadSize, total)
	}
	if total%int64(benchPayloadSize) != 0 {
		t.Fatalf("verified bytes not multiple of %d: %d", benchPayloadSize, total)
	}
}

func wssLoopbackTLS() (serverTLS, clientTLS *tls.Config, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	cert := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "wss.bench"},
		DNSNames:              []string{"wss.bench"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}},
		&tls.Config{RootCAs: roots, ServerName: "wss.bench"},
		nil
}

func runWssLoopbackDownload(duration time.Duration) (mbps float64, verifiedBytes int64, err error) {
	serverTLS, clientTLS, err := wssLoopbackTLS()
	if err != nil {
		return 0, 0, err
	}

	lnFactory, err := NewConn("wss")
	if err != nil {
		return 0, 0, err
	}
	lnCfg := DefaultWssConfig()
	lnCfg.TLSConfig = serverTLS
	lnFactory.(*WssConn).SetConfig(lnCfg)
	ln, err := lnFactory.Listen("127.0.0.1:0")
	if err != nil {
		return 0, 0, err
	}
	defer ln.Close()

	wssLn, ok := ln.(*WssConn)
	if !ok || wssLn.Addr() == nil {
		return 0, 0, fmt.Errorf("wss listener address unavailable")
	}
	dialAddr := wssLn.Addr().String()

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

	dialFactory, err := NewConn("wss")
	if err != nil {
		exit.Store(true)
		return 0, 0, err
	}
	dialCfg := DefaultWssConfig()
	dialCfg.TLSConfig = clientTLS
	dialFactory.(*WssConn).SetConfig(dialCfg)
	cli, err := dialFactory.Dial(dialAddr)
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
