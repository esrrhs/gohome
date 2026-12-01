# network

[中文文档](README_ZH.md)

`network` provides a unified, cross-protocol network abstraction layer (`Conn`) along with framing, flow and congestion control, and application-layer proxies. It enables transparent protocol switching across various transport mechanisms—from standard stream sockets to custom reliable channels layered over raw datagrams.

---

## Table of Contents

- [Key Architecture](#key-architecture)
  - [1. Unified Connection Abstraction (`Conn`)](#1-unified-connection-abstraction-conn)
  - [2. Reliable Frame Manager (`FrameMgr`)](#2-reliable-frame-manager-framemgr)
  - [3. Bandwidth-Based Congestion Control (`BBCongestion`)](#3-bandwidth-based-congestion-control-bbcongestion)
  - [4. SOCKS5 Proxy Implementation](#4-socks5-proxy-implementation)
- [Supported Protocols](#supported-protocols)
- [CI platform coverage](#ci-platform-coverage)
- [Protocol coverage matrix](#protocol-coverage-matrix)
- [Usage Examples](#usage-examples)
  - [Echo Server & Client (KCP / QUIC / TCP / RUDP)](#echo-server--client-kcp--quic--tcp--rudp)
  - [SOCKS5 Server with Password Auth](#socks5-server-with-password-auth)
  - [WSS byte-stream transport](#wss-byte-stream-transport)
- [Reliable Protocol Download Throughput Benchmark](#reliable-protocol-download-throughput-benchmark)
  - [Methodology](#methodology)
  - [Simulated Link Conditions](#simulated-link-conditions)
  - [Execution](#execution)
  - [Test Environment](#test-environment)
  - [Results: Download Speed (MB/s)](#results-download-speed-mbs)
  - [Key Takeaways](#key-takeaways)

---

## Key Architecture

### 1. Unified Connection Abstraction (`Conn`)

The core abstraction is the `Conn` interface (`network/conn.go`), which unifies connection establishment and bidirectional streaming:

```go
type Conn interface {
    io.ReadWriteCloser
    Name() string
    Info() string
    Dial(dst string) (Conn, error)
    Listen(dst string) (Conn, error)
    Accept() (Conn, error)
}
```

- **Factory Creation**: Use `NewConn(proto)` (case-insensitive) to instantiate any supported protocol driver.
- **Dialer Interception**: Register a global socket setup controller using `RegisterDialerController(fn)` to set custom socket options before connecting.
- **Protocol Discovery**: Query available protocols with `SupportProtos()` or check reliable transports with `SupportReliableProtos()`.

### 2. Reliable Frame Manager (`FrameMgr`)

`FrameMgr` is the underlying engine for custom reliable protocols (`rudp`, `ricmp`, `rdns`, and `faketcp`). It implements:
- **Sliding Window ARQ**: Packet sequencing with wrap-around-aware ring indexing (`sendIdRank`), selective ACKs, and hole-targeted retransmission requests (`reqmap`).
- **Dynamic Compression**: Automatic inline payload compression using **Zstd** when payload size exceeds configurable thresholds.
- **Keep-Alive & RTT Tracking**: Periodic ping/pong and heartbeat messages to track latency and detect stale connections.

### 3. Bandwidth-Based Congestion Control (`BBCongestion`)

A rate-based congestion control module implementing the `Congestion` interface:
- Tracks the minimum delivery rate across a sliding window (`bbc_win = 5`).
- Dynamically adapts inflight limits to balance bandwidth saturation against bufferbloat.

### 4. SOCKS5 Proxy Implementation

Standard-compliant implementation of **RFC 1928** and **RFC 1929**:
- Supports `0x00` (No Authentication) and `0x02` (Username/Password authentication), with `0xFF` returned when no acceptable methods match.
- Parses and generates IPv4, IPv6, and Domain Name (`0x03`) addressing for SOCKS5 CONNECT (`0x01`) and UDP ASSOCIATE (`0x03`) requests.
- Handles reply generation (`Sock5SendConnectReply`); UDP datagram header encode/decode (`Sock5PackUDP` / `Sock5UnpackUDP`).
- Client APIs: `Sock5SetRequest` (TCP CONNECT), `Sock5SetUDPRequest` (UDP ASSOCIATE, returns relay address).

---

## Supported Protocols

| Protocol | Category | Description | Underlying Socket |
|---|---|---|---|
| **`tcp`** | Reliable | Standard Go `net.TCPConn` wrapper with cancellable dials. | TCP Stream |
| **`udp`** | Unreliable | Datagram transport supporting session emulation with per-peer receive channels. | UDP Datagram |
| **`kcp`** | Reliable | Low-latency ARQ protocol (`kcp-go`) tuned with fast-retransmit (`NoDelay`) and MTU 1200. | UDP Datagram |
| **`quic`** | Reliable | Modern multiplexed transport (`quic-go`) with single-stream abstraction and explicit UDP socket lifecycle. | UDP Datagram |
| **`rudp`** | Reliable | Lightweight custom reliable UDP powered by `FrameMgr` and `BBCongestion` (uses `sendmmsg` batching on Linux). | UDP Datagram |
| **`ricmp`** | Reliable | Covert reliable transport over ICMP Echo packets (requires `CAP_NET_RAW` privileges). | Raw ICMP Socket |
| **`faketcp`** | Reliable | FrameMgr ARQ (the rudp stack) carried under a real TCP header so the on-wire IP protocol is TCP, not UDP. Linux raw `IPPROTO_TCP` sockets require `CAP_NET_RAW`. Kernel RSTs for these ports are ignored; drop outbound RST to hide them from the path. Windows/macOS: `NewConn` works, `Dial`/`Listen` return an error. | Raw TCP Socket |
| **`rhttp`** | Reliable | Reliable bi-directional data tunnel layered over repeated HTTP requests with connection pooling and server timeouts. | HTTP / TCP |
| **`rdns`** | Reliable | FrameMgr ARQ tunnel over DNS queries/responses (TXT or NULL). Tiny CutSize; optional AES-GCM PSK. DNS metadata stays visible. | UDP DNS |
| **`wss`** | Reliable | Verified TLS WebSocket byte stream; configurable CA, certificate, hostname and path. [API and runnable example](#wss-byte-stream-transport). | TLS / TCP |

---

## CI platform coverage

The cross-platform gate is a bounded portability check, not a claim that every
privileged or kernel-dependent feature works on every OS. Native jobs use `-race`
on all three targets (supported by Go); selectors must run real tests and any
skipped test fails the entry. Matrix jobs use `fail-fast: false`.

| Platform / runner | TCP, UDP, RUDP, KCP, QUIC | RHTTP (H1/H2C) | WSS | RDNS | RICMP / FAKETCP / privileges |
|---|---|---|---|---|---|
| Linux AMD64 / `ubuntu-latest` | Race integration | Race integration | All WSS tests | All RDNS tests incl. weak links | Privileged IPv4/IPv6 + ping-dgram; `CAP_NET_RAW` via `setcap` (sudo fallback), `ping_group_range`. FAKETCP raw TCP IPv4/IPv6 with the same `CAP_NET_RAW` path (no `ping_group_range`) |
| Windows AMD64 / `windows-latest` | Native race integration | Native race integration | All WSS tests (race) | All RDNS tests incl. weak links (race) | Explicitly omitted; no raw-socket coverage promised |
| macOS ARM64 / `macos-latest` | Native race integration | Native race integration | All WSS tests (race) | All RDNS tests incl. weak links (race) | Explicitly omitted; no Linux `setcap`/`sysctl` setup |
| Linux ARM64 / `ubuntu-24.04-arm` | Native race integration | Native race integration | All WSS tests (race) | All RDNS tests incl. weak links (race) | Explicitly omitted; privileged coverage stays on Linux AMD64 |

Loopback integrations use ephemeral unprivileged TCP/UDP ports; RDNS uses a local
scripted loss/reorder/duplicate/delay relay, not kernel netem. Cross-platform jobs
do not invoke `modprobe`, `setcap`, or Linux-only process-group tests. Windows
shell cancellation kills the direct child using Go's default `CommandContext`
behavior; Unix process-group/descendant cancellation is not provided on Windows.

Native jobs build **all packages**, race-test `list`, `lru`, `pool`, `dns/cache`,
`dns/matcher`, `dns/fakeip`, and selected `thread` lifecycle tests, then run eight
protocol entries independently. They do not duplicate the expensive complete
network/crypto suite. A cheap Linux-hosted `CGO_ENABLED=0` build matrix covers
Windows AMD64, macOS AMD64/ARM64, and Linux ARM64; these are builds, not runtime
coverage. Existing Linux AMD64 lint, full tests/coverage, race-fast/race-slow,
protocol checks, nightly fuzzing, and s390x Big Endian checks remain in place.

Runner labels: [GitHub-hosted runner reference](https://docs.github.com/en/actions/reference/runners/github-hosted-runners).
Race support: [Go race detector requirements](https://go.dev/doc/articles/race_detector#Requirements).

## Protocol coverage matrix

Every protocol returned by `SupportProtos()` / `NewConn` must appear in this matrix. The checked-in source of truth is `protocol_coverage_test.go` (`protocolCoverageMatrix`). `TestProtocolCoverageMatrix` fails if that table drifts from `SupportProtos()`, `.github/workflows/protocols.yml`, `scripts/test-portable.py`, or benchmark registration — so a new protocol cannot be omitted silently.

`go.yml` (and `race-slow`) run the matrix test as part of `./network`. The portable cross-platform gate also runs `^TestProtocolCoverage`. Privileged raw protocols stay on Linux AMD64 only.

| Protocol | Reliable | `protocols.yml` (Linux AMD64) | `test-portable.py` | 60s WAN bench | Impairment path | Notes |
|---|---|---|---|---|---|---|
| **`tcp`** | yes | `TestTcpListenCloseJoinEcho` (unprivileged) | yes | no | `tc-tcp` (also a userspace TCP rate proxy for bandwidth saturation) | Kernel TCP baseline; deliberately omitted from the 2026-09-19 WAN table. No published WAN numbers. |
| **`udp`** | no | `TestUdpCloseJoinEcho` | yes | no | — | Unreliable datagram. |
| **`rudp`** | yes | `TestRudpAcceptImmediateReadWrite` | yes | yes | userspace UDP netem proxy | Numbers in the 2026-09-19 table. |
| **`kcp`** | yes | `TestKcp(AcceptImmediateReadWrite\|FecLoopback)` | yes | yes | userspace UDP netem proxy | Numbers in the 2026-09-19 table. |
| **`quic`** | yes | `TestQuicAcceptImmediateReadWrite` | yes | yes | userspace UDP netem proxy | Numbers in the 2026-09-19 table. |
| **`rhttp`** | yes | `TestRhttpH(1\|2C)ReusesConnection` | yes | yes | kernel `tc netem` by TCP port (userspace TCP rate proxy when rate-only) | Numbers in the 2026-09-19 table. |
| **`wss`** | yes | `^TestWss` (generated local certs) | yes | no | could use `tc-tcp`, but Listen needs a TLS certificate the generic WAN harness does not install | `BenchmarkWssLoopbackThroughput` (loopback, no WAN netem). No published WAN numbers. |
| **`rdns`** | yes | `^TestRdns` (includes weak-network) | yes | no | — (must not fall through to the UDP netem default) | DNS tunnel (tiny CutSize, client polling) is not a fair WAN bulk comparison. `BenchmarkRdnsLoopbackThroughput` is the focused hook. No published WAN numbers. |
| **`ricmp`** | yes | Privileged IPv4/IPv6 immediate I/O + `DgramClientIPv4` | **no** | yes | kernel `tc netem` by ICMP protocol | Numbers in the 2026-09-19 table. Linux AMD64 `CAP_NET_RAW` only. |
| **`faketcp`** | yes | Privileged IPv4/IPv6 immediate I/O + `RejectForeignPacket` + `ReliableLargeEcho` | **no** | yes | kernel `tc netem` by TCP port (raw `IPPROTO_TCP`, **not** a kernel TCP socket and **not** a userspace TCP or UDP proxy) | Wired into `BenchmarkReliableThroughput`; no published numbers yet. Linux AMD64 `CAP_NET_RAW` only. |

IPv6 loopback helpers in `ipv6_test.go` cover `tcp`, `udp`, `rudp`, `kcp`, `quic`, and `rhttp`. `ricmp` and `faketcp` have their own privileged IPv6 tests in the protocols matrix. `wss` and `rdns` IPv6 loopback is not in that shared helper (their protocol selectors cannot skip, so a missing IPv6 loopback would fail the portable gate).

Full-suite coverage, lint, full race, nightly fuzz, and Big Endian checks remain separate workflows. Bandwidth saturation (`TestReliableBandwidthSaturation`) is an opt-in long test and is not a substitute for the matrix above.

## Usage Examples

### Echo Server & Client (KCP / QUIC / TCP / RUDP)

```go
package main

import (
	"fmt"
	"github.com/esrrhs/gohome/network"
)

func main() {
	proto := "kcp" // easily switch to "tcp", "rudp", "quic", "faketcp", etc.

	// 1. Listen
	serverDriver, _ := network.NewConn(proto)
	listener, err := serverDriver.Listen("127.0.0.1:9090")
	if err != nil {
		panic(err)
	}
	defer listener.Close()

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		buf := make([]byte, 1024)
		n, _ := conn.Read(buf)
		fmt.Printf("[Server] received: %s\n", string(buf[:n]))
		conn.Write([]byte("pong"))
	}()

	// 2. Dial
	clientDriver, _ := network.NewConn(proto)
	conn, err := clientDriver.Dial("127.0.0.1:9090")
	if err != nil {
		panic(err)
	}
	defer conn.Close()

	conn.Write([]byte("ping"))
	buf := make([]byte, 1024)
	n, _ := conn.Read(buf)
	fmt.Printf("[Client] response: %s\n", string(buf[:n]))
}
```

### SOCKS5 Server with Password Auth

```go
package main

import (
	"net"
	"github.com/esrrhs/gohome/network"
)

func handleClient(conn net.Conn) {
	defer conn.Close()

	// Perform RFC 1928 / RFC 1929 Handshake
	if err := network.Sock5HandshakeBy(conn, "myuser", "mypassword"); err != nil {
		return
	}

	// Parse destination (CONNECT or UDP ASSOCIATE)
	cmd, _, targetHost, err := network.Sock5GetRequest(conn)
	if err != nil {
		return
	}
	if cmd == network.Socks5CmdUDPAssociate {
		// Listen on UDP relay, reply with BND address, keep TCP control conn open
		// ...
		return
	}

	// Forward to remote target
	remote, err := net.Dial("tcp", targetHost)
	if err != nil {
		_ = network.Sock5SendConnectReply(conn, 0x05, "0.0.0.0:0") // 0x05 = Connection refused
		return
	}
	defer remote.Close()

	// Send success reply
	_ = network.Sock5SendConnectReply(conn, 0x00, remote.LocalAddr().String())

	// Relay traffic bidirectionally (io.Copy...)
}
```

### WSS byte-stream transport

`NewConn("wss")` returns `*WssConn`. It uses the existing `Conn` factory
`Dial` / `Listen` / `Accept` interface and is registered as reliable.
No change is required for existing transports.

- `WssConfig.TLSConfig`: standard Go TLS configuration; system roots and URL
  hostname verification by default. Set `RootCAs` for a private CA, `ServerName`
  when dialing an IP for a named certificate, and `Certificates` or
  `GetCertificate` on the server. Optional mutual TLS uses Go's usual fields.
  `InsecureSkipVerify` is rejected; there is no plaintext fallback. TLS >= 1.2.
- `Path`: exact upgrade path, default `/gohome`. `Dial("host:port")` uses it;
  `Dial("wss://host:port/custom")` uses the explicit URL path. No redirects.
- `HandshakeTimeout`: default 10 seconds. `DialContext` adds caller cancellation
  for the handshake only. Closing a factory cancels its pending dials; returned
  connections are independently owned. Configure the factory **before** use.
- Each Write is one binary WebSocket message. Read exposes a byte stream across
  message/frame boundaries; empty messages do not cause zero-progress reads.
  Large messages stream without whole-message buffering. Concurrent reads and
  writes are safe, with same-direction operations serialized. Text messages
  are rejected. Compression is disabled.
- Concrete streams expose `SetDeadline`, `SetReadDeadline`, `SetWriteDeadline`.
  An active deadline expiry permanently closes the stream (coder/websocket
  NetConn semantics), unlike a TCP deadline which can usually be reset afterward.
  Deadline failures satisfy `errors.Is(err, os.ErrDeadlineExceeded)`.
- `Close` is idempotent, aborts IO immediately and does not drain pending data or
  wait for a WebSocket close handshake. Graceful peer close frames yield EOF;
  abrupt closes may yield an error. Closing a listener closes its active/queued
  streams and unblocks Accept. A full accept queue rejects the upgraded stream.
- `Addr()` on a listener reports the actual bound address (including port `0`).
  Client-side `Info()` uses the WebSocket adapter's synthetic remote address.

#### Runnable local client/server

From the repository root, create a temporary development certificate (never use
this example key/certificate for production):

```sh
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout /tmp/gohome-wss.key -out /tmp/gohome-wss.crt -days 1 \
  -subj /CN=localhost -addext subjectAltName=DNS:localhost
```

Save the following program as `/tmp/gohome-wss.go`, then run
`go run /tmp/gohome-wss.go` from the module root:

```go
package main

import (
    "crypto/tls"
    "crypto/x509"
    "fmt"
    "io"
    "log"
    "os"
    "time"

    "github.com/esrrhs/gohome/network"
)

func main() {
    cert, err := tls.LoadX509KeyPair("/tmp/gohome-wss.crt", "/tmp/gohome-wss.key")
    if err != nil { log.Fatal(err) }
    server, _ := network.NewConn("wss")
    sc := network.DefaultWssConfig()
    sc.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
    server.(*network.WssConn).SetConfig(sc)
    listener, err := server.Listen("127.0.0.1:0")
    if err != nil { log.Fatal(err) }
    defer listener.Close()
    done := make(chan error, 1)
    go func() {
        conn, err := listener.Accept()
        if err != nil { done <- err; return }
        defer conn.Close()
        conn.(*network.WssConn).SetDeadline(time.Now().Add(5*time.Second))
        buf := make([]byte, 5)
        if _, err = io.ReadFull(conn, buf); err == nil {
            _, err = conn.Write(buf)
        }
        done <- err
    }()
    pem, err := os.ReadFile("/tmp/gohome-wss.crt")
    if err != nil { log.Fatal(err) }
    roots := x509.NewCertPool()
    if !roots.AppendCertsFromPEM(pem) { log.Fatal("invalid CA") }
    client, _ := network.NewConn("wss")
    cc := network.DefaultWssConfig()
    cc.TLSConfig = &tls.Config{RootCAs: roots, ServerName: "localhost"}
    client.(*network.WssConn).SetConfig(cc)
    conn, err := client.Dial(listener.(*network.WssConn).Addr().String())
    if err != nil { log.Fatal(err) }
    defer conn.Close()
    conn.(*network.WssConn).SetDeadline(time.Now().Add(5*time.Second))
    if _, err = conn.Write([]byte("hello")); err != nil { log.Fatal(err) }
    buf := make([]byte, 5)
    if _, err = io.ReadFull(conn, buf); err != nil { log.Fatal(err) }
    if err = <-done; err != nil { log.Fatal(err) }
    fmt.Println(string(buf))
}
```

#### Reverse proxy

A reverse proxy must forward HTTP/1.1 Upgrade and Connection headers, preserve
(or deliberately rewrite) the configured path, and permit long-lived tunnels.
This implementation intentionally requires **TLS on the upstream too**: use
`https://127.0.0.1:8443`, install the upstream CA in the proxy and verify its
certificate name. Example Nginx location inside an already configured TLS server:

```nginx
location = /gohome {
    proxy_pass https://127.0.0.1:8443;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_set_header Host $host;
    proxy_ssl_verify on;
    proxy_ssl_trusted_certificate /etc/nginx/upstream-ca.pem;
    proxy_ssl_server_name on;
    proxy_ssl_name tunnel.internal.example;
    proxy_read_timeout 3600s;
    proxy_send_timeout 3600s;
}
```

The WSS listener needs a certificate for `tunnel.internal.example`; the public
client verifies the proxy's public domain certificate. This supports reverse
proxies without exposing an unencrypted backend or disabling verification.
WSS encrypts application data, not IP addresses, TLS handshake metadata, traffic
sizes/timing, or the fact that a WebSocket tunnel exists. It does **not** promise
undetectability or bypass of every network restriction. Apply authentication,
access control and resource limits at the proxy; TLS server authentication alone
is not client authorization.

---

## Reliable Protocol Download Throughput Benchmark

Measures single-connection download throughput for every protocol marked `WANBench` in the [coverage matrix](#protocol-coverage-matrix) (**rudp → kcp → quic → rhttp → ricmp → faketcp**) in MB/s under simulated real-world wide-area network impairments.

### Methodology

1. Spin up an in-process server and client.
2. The server continuously `Write`s identical 1024-byte payloads.
3. The client continuously `Read`s, verifying chunk content consistency and accumulating only valid payload bytes.
4. Sustained test duration: **60 seconds**.
5. Metric: `MB/s = verified_bytes / 60 / (1024 * 1024)`.

*Note: `FrameMgr` is an internal engine for rudp/ricmp/rdns/faketcp and is not measured independently. Raw `tcp` and `wss` are omitted from this 60s WAN comparison (see the [coverage matrix](#protocol-coverage-matrix)). `rdns` has a focused loopback bench instead, because a DNS tunnel is not a fair bulk-download comparison. `ricmp` and `faketcp` require `CAP_NET_RAW`.*

### Simulated Link Conditions

| Parameter | Value |
|---|---|
| Connections | 1 |
| One-way Delay | 200 ms (RTT ≈ 400 ms) |
| Packet Loss | 0% / 10% / 50% |
| Payload Chunk | Fixed 1024 bytes (integrity verified) |
| Duration | 60s |
| Impairment Simulation | `rudp` / `kcp` / `quic`: User-space **UDP** netem proxy; `rhttp`: Kernel **tc netem** (TCP port filtered); `ricmp`: Kernel **tc netem** (ICMP protocol filtered); `faketcp`: Kernel **tc netem** (TCP port filtered on raw `IPPROTO_TCP` packets, not a kernel TCP socket) |

*Dependencies: `iproute-tc`, `kernel-modules-extra` (`sch_netem`), root privileges required. tc netem configured with `limit 100000` to prevent unintended buffer exhaustion.*

### Execution

```bash
# Run all reliable throughput benchmarks:
go test ./network/ -run='^$' -bench=BenchmarkReliableThroughput -benchtime=1x -timeout 90m -benchmem

# Run ricmp, rhttp, or faketcp individually:
go test ./network/ -run='^$' -bench=BenchmarkReliableThroughput/ricmp -benchtime=1x -timeout 30m
go test ./network/ -run='^$' -bench=BenchmarkReliableThroughput/rhttp -benchtime=1x -timeout 30m
go test ./network/ -run='^$' -bench=BenchmarkReliableThroughput/faketcp -benchtime=1x -timeout 30m

# Focused loopback benches for protocols not in the 60s WAN comparison:
go test ./network/ -run='^$' -bench=BenchmarkRdnsLoopbackThroughput -benchtime=1x -timeout 5m
go test ./network/ -run='^$' -bench=BenchmarkWssLoopbackThroughput -benchtime=1x -timeout 5m
```

### FrameMgr / BBCongestion microbenchmarks

Allocation-focused hot-path benches live in `framemgr_bench_test.go`. Useful for
regressions around cut/stage/`GetSendFrames` and the congestion controller:

```bash
go test ./network/ -run='^$' -bench='BenchmarkFrameMgr|BenchmarkBBCongestion' -benchmem -count=6 -timeout 10m | tee new.txt
# compare against a previous run saved as old.txt:
benchstat old.txt new.txt
```

`benchstat` is `go install golang.org/x/perf/cmd/benchstat@latest`.

### Test Environment

| Item | Value |
|---|---|
| OS / Arch | Linux / amd64 |
| CPU | AMD EPYC 7K62 48-Core Processor |
| Date | 2026-09-19 |

### Results: Download Speed (MB/s)

| Protocol | 0% Loss | 10% Loss | 50% Loss |
|---|---:|---:|---:|
| **`rudp`** | 4.05 | 2.47 | 0.54 |
| **`kcp`** | 7.39 | 5.13 | 1.83 |
| **`quic`** | 0.08 | 0.02 | 0.00 |
| **`rhttp`** | 0.08 | 0.06 | *Skip* |
| **`ricmp`** | 5.07 | 2.51 | 0.00 |

This table is the published 2026-09-19 run and is left unchanged. Protocols that have since been added to the harness, or that are registered in the [coverage matrix](#protocol-coverage-matrix) but not in this WAN comparison, have **no published numbers yet**:

| Protocol | Status |
|---|---|
| **`faketcp`** | In `BenchmarkReliableThroughput` (tc-tcp on raw `IPPROTO_TCP`). No published MB/s yet. |
| **`rdns`** | Not in the 60s WAN comparison (DNS tunnel bottleneck). Use `BenchmarkRdnsLoopbackThroughput`. No published MB/s yet. |
| **`wss`** | Not in the 60s WAN comparison (TLS fixture). Use `BenchmarkWssLoopbackThroughput`. No published MB/s yet. |
| **`tcp`** | Intentionally omitted from this WAN comparison (kernel baseline). No published WAN MB/s. |
| **`udp`** | Unreliable; not a download-throughput protocol. |

- **`rhttp @ 50%`**: Skipped due to handshake timeouts on short HTTP request cycles under extreme packet loss.
- **`ricmp`**: Uses `FrameMgr` identical to `rudp`, but supports unidirectional ICMP downstream push; impaired via kernel `tc netem`.
- **`faketcp`**: Uses the same `FrameMgr` ARQ as `rudp`, carried under a real TCP header. Impairment is kernel `tc netem` on TCP ports; do not compare unpublished runs against the table above.

### Key Takeaways

1. **Clean Link (0% Loss)**: **`kcp`** leads in throughput. **`ricmp`** (5.07 MB/s) and **`rudp`** (4.05 MB/s) achieve high performance in the same tier. `rhttp` and `quic` exhibit lower sustained single-stream throughput under high RTT.
2. **Moderate Loss (10% Loss)**: **`kcp`** maintains high throughput (~5.13 MB/s). **`ricmp`** and **`rudp`** perform similarly (~2.5 MB/s).
3. **Extreme Loss (50% Loss)**: **`kcp`** remains resilient (~1.83 MB/s), whereas `ricmp` drops to near zero and `rhttp` skips due to dial handshakes failing.
4. **Push vs. Poll**: Unlike `rhttp` (which requires client polling), `ricmp` allows the server to proactively push downstream ICMP packets to the client directly.

## RDNS weak-network regression

`go test -race ./network -run '^TestRdnsWeakNetwork$' -count=3 -timeout=5m`
uses a local unprivileged scripted UDP proxy in both directions: loss,
duplication, delayed packets and actual reordering, with exact seeded payload
checks (16 KiB each way, TXT and NULL+PSK). Each transfer is bounded to 45 seconds;
proxy workers and connection IO are cleaned up on failure. FrameMgr ARQ recovers
transient packet loss within a live session. There is **no automatic reconnect**:
after Close/terminal timeout, explicitly Dial again to create a fresh session;
old byte streams are not resumed. The regression also verifies fresh-session
redial and that writes to a closed stream fail.

The `Protocols` CI workflow has named tcp/udp/rudp/kcp/quic/rhttp/wss/rdns/ricmp/faketcp
matrix entries, kept in lockstep with the [coverage matrix](#protocol-coverage-matrix)
(`protocol_coverage_test.go`). RDNS includes the weak-network regression; WSS uses
generated local test certificates; FAKETCP's privileged entry includes the large echo.
Every entry checks that real tests ran and passed, rejecting empty selectors and skips.
Raw ICMP and raw TCP (`faketcp`) run with CAP_NET_RAW (IPv4/IPv6) on Linux AMD64 only;
they are not added to the portable cross-platform gate.
Full-suite coverage, lint, full race and Big Endian checks remain separate.
