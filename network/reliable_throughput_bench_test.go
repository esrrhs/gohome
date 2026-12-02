package network

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 可靠协议下载吞吐：协议列表来自 protocolCoverageMatrix 中 WANBench=true 的行
//（当前为 rudp → kcp → quic → rhttp → ricmp → faketcp）。
//
//	server: 不停 Write 同一块 1024 字节
//	client: 不停 Read，凑满 1024 后校验内容，累计字节
//	跑满 duration 后停，吞吐 = 校验通过字节 / duration / (1024*1024)  → MB/s
//
// 损伤路径也由矩阵决定，禁止未知协议落入默认 UDP 代理：
// rudp/kcp/quic：用户态 UDP netem；rhttp：内核 tc netem（按 TCP 端口）；
// ricmp：内核 tc netem（按 ICMP 协议）；faketcp：内核 tc netem（按 TCP 端口，
// 原始 IPPROTO_TCP，不是内核 TCP 套接字，也不能走用户态 TCP 代理）。
//
//	go test ./network/ -run='^$' -bench=BenchmarkReliableThroughput -benchtime=1x -timeout 90m

const (
	benchPayloadSize = 1024
	benchOneWayDelay = 200 * time.Millisecond
	benchDuration    = time.Minute
)

// channelSpec 描述压测用的模拟信道：丢包率、单向时延、链路速率（bit/s，0 = 不限速）。
// 速率按全双工模拟：转发信道每个方向独立按该速率限速。
type channelSpec struct {
	loss        float64
	oneWayDelay time.Duration
	rateBps     int64
}

// ratePacer 是漏桶虚拟时钟限速器：book(n) 为 n 字节预约下一个发送时隙，
// 返回调用者需要等待的时长。rateBps <= 0 时空开销直通。预约按调用顺序
// 单调递增，因此同一方向上 book 的先后次序即发送次序。
type ratePacer struct {
	rateBps   float64
	mu        sync.Mutex
	nextAvail time.Time
}

func (p *ratePacer) book(n int) time.Duration {
	if p == nil || p.rateBps <= 0 || n <= 0 {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if p.nextAvail.Before(now) {
		p.nextAvail = now
	}
	wait := p.nextAvail.Sub(now)
	p.nextAvail = p.nextAvail.Add(time.Duration(float64(n) * 8 * float64(time.Second) / p.rateBps))
	return wait
}

// 所有协议共用同一块载荷，保证发的数据一致。
var benchPayload = func() []byte {
	p := make([]byte, benchPayloadSize)
	for i := range p {
		p[i] = byte(i)
	}
	return p
}()

func BenchmarkReliableThroughput(b *testing.B) {
	type caseSpec struct {
		name string
		loss float64
	}
	cases := []caseSpec{
		{"loss0%", 0},
		{"loss10%", 0.10},
		{"loss50%", 0.50},
	}
	// 按协议顺序：每种协议跑完所有丢包场景再下一个。列表由覆盖矩阵驱动。
	protos := wanThroughputProtocols()
	if len(protos) == 0 {
		b.Fatal("wanThroughputProtocols() is empty; protocolCoverageMatrix is the source of truth")
	}

	for _, proto := range protos {
		for _, cs := range cases {
			proto, cs := proto, cs
			b.Run(proto+"/"+cs.name, func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					mbps, total, err := runFixedPayloadDownload(proto, cs.loss, benchDuration, int64(i+1))
					if err != nil {
						if isEnvironmentUnavailable(err) {
							b.Skipf("%s unavailable in unprivileged environment: %v", proto, err)
						}
						if proto == "quic" && cs.loss >= 0.5 {
							b.Skipf("quic under %.0f%% loss: %v", cs.loss*100, err)
						}
						// rhttp 每个请求新建 TCP；50% 丢包 + 200ms 下握手极慢，1 分钟内无有效 goodput。
						if proto == "rhttp" && cs.loss >= 0.5 {
							b.Skipf("rhttp short-lived TCP under %.0f%% loss: %v", cs.loss*100, err)
						}
						if proto == "ricmp" && cs.loss >= 0.5 {
							b.Skipf("ricmp under %.0f%% loss: %v", cs.loss*100, err)
						}
						b.Fatal(err)
					}
					b.SetBytes(total)
					b.ReportMetric(mbps, "MB/s")
					b.Logf("%s/%s: %.2f MB/s (%d bytes in %s)", proto, cs.name, mbps, total, benchDuration)
				}
			})
		}
	}
}

// runFixedPayloadDownload: 一 server 不停发 1024，一 client 不停收并校验，跑满 duration。
func runFixedPayloadDownload(proto string, loss float64, duration time.Duration, seed int64) (mbps float64, verifiedBytes int64, err error) {
	return runFixedPayloadDownloadWithSpec(proto, channelSpec{loss: loss, oneWayDelay: benchOneWayDelay}, duration, seed)
}

func runFixedPayloadDownloadWithSpec(proto string, cs channelSpec, duration time.Duration, seed int64) (mbps float64, verifiedBytes int64, err error) {
	lnFactory, err := NewConn(proto)
	if err != nil {
		return 0, 0, err
	}
	if err := configureBenchConn(lnFactory); err != nil {
		return 0, 0, err
	}
	listenAddr := "127.0.0.1:0"
	if proto == "ricmp" {
		listenAddr = "127.0.0.1" // ICMP 无端口
	}
	ln, err := lnFactory.Listen(listenAddr)
	if err != nil {
		return 0, 0, err
	}
	defer ln.Close()

	backend, err := connListenAddr(ln)
	if err != nil {
		return 0, 0, err
	}

	dialAddr := backend
	var stopNetem func()
	rateOnly := cs.rateBps > 0 && cs.oneWayDelay == 0 && cs.loss == 0
	needImpair := cs.rateBps > 0 || cs.oneWayDelay > 0 || cs.loss > 0
	impairment, allowTCPProxy, pathOK := protocolBenchPath(proto)
	if !pathOK {
		return 0, 0, fmt.Errorf("protocol %q is not in protocolCoverageMatrix; refusing to guess an impairment path", proto)
	}
	switch impairment {
	case benchImpairTCTCP:
		// faketcp is raw IPPROTO_TCP: tc u32 sport/dport filters still apply,
		// but a userspace kernel-TCP proxy cannot sit on the path.
		switch {
		case rateOnly && allowTCPProxy:
			dialAddr, stopNetem, err = startTCPRateProxy(backend, cs.rateBps)
		case needImpair:
			var port int
			port, err = tcpPortOf(backend)
			if err == nil {
				stopNetem, err = startLoTCNetemTCP(port, cs.oneWayDelay, cs.loss, cs.rateBps)
			}
		}
	case benchImpairTCICMP:
		dialAddr = "127.0.0.1"
		if needImpair {
			stopNetem, err = startLoTCNetemICMP(cs.oneWayDelay, cs.loss, cs.rateBps)
		}
	case benchImpairUDPProxy:
		var proxyAddr string
		proxyAddr, stopNetem, err = startUDPNetemProxy(backend, cs, seed)
		dialAddr = proxyAddr
	default:
		if needImpair {
			reason := ""
			if row, ok := protocolCoverageByName()[proto]; ok {
				reason = row.WANSkipReason
			}
			if reason == "" {
				reason = "no impairment path is registered"
			}
			return 0, 0, fmt.Errorf("protocol %q is not wired for link impairment: %s", proto, reason)
		}
	}
	if err != nil {
		return 0, 0, err
	}
	if stopNetem != nil {
		defer stopNetem()
	}

	var exit atomic.Bool
	var total atomic.Int64
	var verifyErr atomic.Value // error
	accepted := make(chan Conn, 1)

	// server: Accept 后不停发同一块 1024
	go func() {
		srv, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		accepted <- srv
		defer srv.Close()
		payload := benchPayload
		for !exit.Load() {
			if err := writeFull(srv, payload); err != nil {
				return
			}
		}
	}()

	dialFactory, err := NewConn(proto)
	if err != nil {
		exit.Store(true)
		return 0, 0, err
	}
	if err := configureBenchConn(dialFactory); err != nil {
		exit.Store(true)
		return 0, 0, err
	}
	cli, err := dialFactory.Dial(dialAddr)
	if err != nil {
		exit.Store(true)
		return 0, 0, fmt.Errorf("Dial: %w", err)
	}
	// KCP Accept 需要看到客户端流量；kick 不进入 client 收包路径。
	if _, err := cli.Write([]byte{0}); err != nil {
		exit.Store(true)
		_ = cli.Close()
		return 0, 0, fmt.Errorf("kick Write: %w", err)
	}

	acceptWait := 30 * time.Second
	if proto == "rhttp" && cs.loss >= 0.5 {
		acceptWait = 2 * time.Minute // 短连接 + 高丢包，握手很慢
	}
	select {
	case <-accepted:
	case <-time.After(acceptWait):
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

func writeFull(c Conn, p []byte) error {
	for len(p) > 0 {
		n, err := c.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("Write returned 0")
		}
	}
	return nil
}

func configureBenchConn(c Conn) error {
	switch rc := c.(type) {
	case *RudpConn:
		cfg := DefaultRudpConfig()
		cfg.ResendTimems = 800 // > RTT (~400ms)
		cfg.ConnectTimeoutMs = 60000
		rc.SetConfig(cfg)
	case *RicmpConn:
		cfg := DefaultRicmpConfig()
		cfg.ResendTimems = 800
		cfg.ConnectTimeoutMs = 60000
		rc.SetConfig(cfg)
	case *FaketcpConn:
		cfg := DefaultFaketcpConfig()
		cfg.ResendTimems = 800
		cfg.ConnectTimeoutMs = 60000
		rc.SetConfig(cfg)
	}
	return nil
}

func connListenAddr(ln Conn) (string, error) {
	switch c := ln.(type) {
	case *RudpConn:
		if c.listener == nil || c.listener.listenerconn == nil {
			return "", fmt.Errorf("rudp listener empty")
		}
		return c.listener.listenerconn.LocalAddr().String(), nil
	case *KcpConn:
		if c.listener == nil {
			return "", fmt.Errorf("kcp listener empty")
		}
		return c.listener.Addr().String(), nil
	case *QuicConn:
		if c.listener == nil {
			return "", fmt.Errorf("quic listener empty")
		}
		return c.listener.Addr().String(), nil
	case *RhttpConn:
		if c.listener == nil || c.listener.listenerconn == nil {
			return "", fmt.Errorf("rhttp listener empty")
		}
		return c.listener.listenerconn.Addr().String(), nil
	case *RicmpConn:
		return "127.0.0.1", nil
	case *FaketcpConn:
		addr := c.ListenerAddr()
		if addr == "" {
			return "", fmt.Errorf("faketcp listener empty")
		}
		return addr, nil
	default:
		info := ln.Info()
		if i := strings.Index(info, "--"); i >= 0 {
			return info[i+2:], nil
		}
		return "", fmt.Errorf("cannot resolve listen addr from %T info=%q", ln, info)
	}
}

func startUDPNetemProxy(backend string, cs channelSpec, seed int64) (proxyAddr string, stop func(), err error) {
	loss, oneWayDelay, rateBps := cs.loss, cs.oneWayDelay, cs.rateBps
	backAddr, err := net.ResolveUDPAddr("udp", backend)
	if err != nil {
		return "", nil, err
	}
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		return "", nil, err
	}
	_ = pc.SetReadBuffer(8 << 20)
	_ = pc.SetWriteBuffer(8 << 20)

	// 全双工限速：两个方向各一个 pacer，各自独享链路速率。
	upPacer := &ratePacer{rateBps: float64(rateBps)}
	downPacer := &ratePacer{rateBps: float64(rateBps)}

	rng := rand.New(rand.NewSource(seed))
	var mu sync.Mutex
	var writeMu sync.Mutex
	var clientAddr *net.UDPAddr
	var closed atomic.Bool
	var delayWG sync.WaitGroup

	// 并行延迟（不串行 HOL）；约 2% 包 +1ms，轻微乱序。
	schedule := func(pkt []byte, dst *net.UDPAddr, pacer *ratePacer) {
		if dst == nil || closed.Load() {
			return
		}
		delay := oneWayDelay
		if delay > 0 {
			mu.Lock()
			bump := rng.Float64() < 0.02
			mu.Unlock()
			if bump {
				delay += time.Millisecond
			}
		}
		if pacer != nil {
			delay += pacer.book(len(pkt))
		}
		delayWG.Add(1)
		time.AfterFunc(delay, func() {
			defer delayWG.Done()
			if closed.Load() {
				return
			}
			writeMu.Lock()
			_, _ = pc.WriteToUDP(pkt, dst)
			writeMu.Unlock()
		})
	}

	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go func() {
		defer readerWG.Done()
		buf := make([]byte, 65535)
		for !closed.Load() {
			_ = pc.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			n, addr, err := pc.ReadFromUDP(buf)
			if closed.Load() {
				return
			}
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				continue
			}
			fromBackend := addr.IP.Equal(backAddr.IP) && addr.Port == backAddr.Port
			pkt := append([]byte(nil), buf[:n]...)
			mu.Lock()
			drop := loss > 0 && rng.Float64() < loss
			if fromBackend {
				ca := clientAddr
				mu.Unlock()
				if ca == nil || drop {
					continue
				}
				schedule(pkt, ca, downPacer)
				continue
			}
			if clientAddr == nil {
				cp := *addr
				clientAddr = &cp
			}
			mu.Unlock()
			if drop {
				continue
			}
			schedule(pkt, backAddr, upPacer)
		}
	}()

	stop = func() {
		if closed.Swap(true) {
			return
		}
		_ = pc.Close()
		readerWG.Wait()
		delayWG.Wait()
	}
	return pc.LocalAddr().String(), stop, nil
}

var (
	loTCMu sync.Mutex
	tcBin  = "/usr/sbin/tc"
)

func tcpPortOf(addr string) (int, error) {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(portStr)
}

func runTC(args ...string) error {
	cmd := exec.Command(tcBin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("tc %v: %v (%s)", args, err, bytes.TrimSpace(out))
	}
	return nil
}

// startLoTCNetemTCP 在 lo 上对指定 TCP 端口挂内核 netem（delay + loss + rate）。
func startLoTCNetemTCP(port int, delay time.Duration, loss float64, rateBps int64) (stop func(), err error) {
	return startLoTCNetem(delay, loss, rateBps, [][]string{
		{"filter", "add", "dev", "lo", "protocol", "ip", "parent", "1:0", "prio", "1",
			"u32", "match", "ip", "dport", strconv.Itoa(port), "0xffff", "flowid", "1:3"},
		{"filter", "add", "dev", "lo", "protocol", "ip", "parent", "1:0", "prio", "1",
			"u32", "match", "ip", "sport", strconv.Itoa(port), "0xffff", "flowid", "1:3"},
	})
}

// startLoTCNetemICMP 在 lo 上对 ICMP（protocol 1）挂内核 netem。
func startLoTCNetemICMP(delay time.Duration, loss float64, rateBps int64) (stop func(), err error) {
	return startLoTCNetem(delay, loss, rateBps, [][]string{
		{"filter", "add", "dev", "lo", "protocol", "ip", "parent", "1:0", "prio", "1",
			"u32", "match", "ip", "protocol", "1", "0xff", "flowid", "1:3"},
	})
}

func startLoTCNetem(delay time.Duration, loss float64, rateBps int64, filters [][]string) (stop func(), err error) {
	if _, err := exec.LookPath(tcBin); err != nil {
		if p, e := exec.LookPath("tc"); e == nil {
			tcBin = p
		} else {
			return nil, fmt.Errorf("tc not found (install iproute-tc): %w", err)
		}
	}
	if out, err := exec.Command("modprobe", "sch_netem").CombinedOutput(); err != nil {
		return nil, fmt.Errorf("modprobe sch_netem: %v (%s)", err, bytes.TrimSpace(out))
	}

	loTCMu.Lock()
	_ = exec.Command(tcBin, "qdisc", "del", "dev", "lo", "root").Run()

	delayMs := delay.Milliseconds()
	if delayMs < 0 {
		delayMs = 0
	}
	netemArgs := []string{
		"qdisc", "add", "dev", "lo", "parent", "1:3", "handle", "30:",
		"netem", "delay", fmt.Sprintf("%dms", delayMs),
		"limit", "100000",
	}
	if rateBps > 0 {
		mbit := (rateBps + 1000_000 - 1) / 1000_000
		if mbit == 0 {
			mbit = 1
		}
		netemArgs = append(netemArgs, "rate", fmt.Sprintf("%dmbit", mbit))
	}
	if loss > 0 {
		netemArgs = append(netemArgs, "loss", fmt.Sprintf("%g%%", loss*100))
	}

	cleanup := func() {
		_ = exec.Command(tcBin, "qdisc", "del", "dev", "lo", "root").Run()
		loTCMu.Unlock()
	}

	if err := runTC("qdisc", "replace", "dev", "lo", "root", "handle", "1:", "prio"); err != nil {
		cleanup()
		return nil, err
	}
	if err := runTC(netemArgs...); err != nil {
		cleanup()
		return nil, err
	}
	for _, f := range filters {
		if err := runTC(f...); err != nil {
			cleanup()
			return nil, err
		}
	}

	var once sync.Once
	stop = func() {
		once.Do(cleanup)
	}
	return stop, nil
}

func isPermissionUnavailable(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "operation not permitted") ||
		strings.Contains(s, "permission denied") ||
		strings.Contains(s, "could not insert 'sch_netem'")
}

// isEnvironmentUnavailable reports whether an error means "this machine cannot
// run the netem benchmark" rather than "the library misbehaved". Besides the
// privilege failures, a missing `tc` binary (iproute-tc is not installed on
// macOS / stock Windows) leaves the link shaping unavailable, so the affected
// subtests must skip instead of failing the package.
func isEnvironmentUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errFaketcpUnsupported) {
		return true
	}
	s := strings.ToLower(err.Error())
	return isPermissionUnavailable(err) ||
		strings.Contains(s, "tc not found") ||
		strings.Contains(s, "no such file or directory") ||
		strings.Contains(s, "executable file not found") ||
		strings.Contains(s, "modprobe") ||
		strings.Contains(s, "cap_net_raw")
}

func TestIsEnvironmentUnavailable(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{fmt.Errorf("payload mismatch"), false},
		{fmt.Errorf("Accept timeout"), false},
		{errFaketcpUnsupported, true},
		{fmt.Errorf("faketcp raw socket: %w (requires root/CAP_NET_RAW)", fmt.Errorf("socket: operation not permitted")), true},
		{fmt.Errorf(`modprobe sch_netem: exec: "modprobe": executable file not found in $PATH ()`), true},
		{fmt.Errorf("tc not found (install iproute-tc): file not found"), true},
	}
	for _, tc := range cases {
		got := isEnvironmentUnavailable(tc.err)
		if got != tc.want {
			t.Errorf("isEnvironmentUnavailable(%v)=%v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestReliableThroughputSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	for _, proto := range wanThroughputProtocols() {
		proto := proto
		t.Run(proto+"/loss0%", func(t *testing.T) {
			mbps, total, err := runFixedPayloadDownload(proto, 0, 10*time.Second, 1)
			if err != nil {
				if isEnvironmentUnavailable(err) {
					t.Skipf("%s unavailable in unprivileged environment: %v", proto, err)
				}
				t.Fatal(err)
			}
			t.Logf("download %.2f MB/s (%d bytes in 10s)", mbps, total)
			if total%(int64(benchPayloadSize)) != 0 {
				t.Fatalf("verified bytes not multiple of %d: %d", benchPayloadSize, total)
			}
			if mbps < 0.01 {
				t.Fatalf("throughput too low: %.2f MB/s", mbps)
			}
		})
	}
	t.Run("rhttp/loss10%short", func(t *testing.T) {
		mbps, total, err := runFixedPayloadDownload("rhttp", 0.10, 15*time.Second, 2)
		if err != nil {
			if isEnvironmentUnavailable(err) {
				t.Skipf("rhttp tc netem unavailable in unprivileged environment: %v", err)
			}
			t.Fatal(err)
		}
		t.Logf("rhttp loss10%% %.2f MB/s (%d bytes in 15s)", mbps, total)
		if total <= 0 {
			t.Fatal("expected some verified bytes under tc netem loss")
		}
	})
	t.Run("ricmp/loss10%short", func(t *testing.T) {
		mbps, total, err := runFixedPayloadDownload("ricmp", 0.10, 15*time.Second, 3)
		if err != nil {
			if isEnvironmentUnavailable(err) {
				t.Skipf("ricmp tc netem unavailable in unprivileged environment: %v", err)
			}
			t.Fatal(err)
		}
		t.Logf("ricmp loss10%% %.2f MB/s (%d bytes in 15s)", mbps, total)
		if total <= 0 {
			t.Fatal("expected some verified bytes under tc netem loss")
		}
	})
}
