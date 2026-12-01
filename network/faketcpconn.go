package network

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/esrrhs/gohome/common"
	"github.com/esrrhs/gohome/thread"
	"google.golang.org/protobuf/proto"
)

/*
FaketcpConn 实现了基于假 TCP 头 + FrameMgr 可靠传输的 Conn。

On the wire the packets are IPPROTO_TCP: a real TCP header (ports, seq/ack,
flags) so middleboxes see TCP. Reliability is not kernel TCP and not a
second ARQ — the payload is the same FrameMgr framing used by rudp.

Requires Linux raw sockets (root / CAP_NET_RAW). The kernel TCP stack still
generates RST for these ports because no real TCB exists; FaketcpConn
ignores RST. To hide those RSTs from the path, drop outbound RST for the
listen and ephemeral ports, for example:

	iptables -I OUTPUT -p tcp --sport <port> --tcp-flags RST RST -j DROP

Windows and macOS: NewConn("faketcp") succeeds, but Dial and Listen return
an error explaining that raw IPPROTO_TCP is only supported on Linux.
*/

type FaketcpConfig struct {
	MaxPacketSize      int
	CutSize            int
	MaxId              int
	BufferSize         int
	MaxWin             int
	ResendTimems       int
	Compress           int
	Stat               int
	ConnectTimeoutMs   int
	CloseTimeoutMs     int
	CloseWaitTimeoutMs int
	AcceptChanLen      int
	Congestion         string
	Key                string
	MaxSessions        int
}

func DefaultFaketcpConfig() *FaketcpConfig {
	return &FaketcpConfig{
		MaxPacketSize:      2048,
		CutSize:            1200,
		MaxId:              100000,
		BufferSize:         8 * 1024 * 1024,
		MaxWin:             12000,
		ResendTimems:       200,
		Compress:           0,
		Stat:               0,
		ConnectTimeoutMs:   10000,
		CloseTimeoutMs:     5000,
		CloseWaitTimeoutMs: 5000,
		AcceptChanLen:      128,
		Congestion:         "bb",
		Key:                "",
		MaxSessions:        4096,
	}
}

func faketcpObfuscate(data []byte, key string) {
	if key == "" || len(data) == 0 {
		return
	}
	k := []byte(key)
	klen := len(k)
	for i := range data {
		data[i] ^= k[i%klen]
	}
}

type FaketcpConn struct {
	config        *FaketcpConfig
	dialer        *faketcpConnDialer
	listenersonny *faketcpConnListenerSonny
	listener      *faketcpConnListener
	dialMu        sync.Mutex
	cancel        context.CancelFunc
	dialGen       uint64
	isclose       atomic.Bool
	closelock     sync.Mutex
	cfgMu         sync.RWMutex
}

type faketcpConnDialer struct {
	conn       *rawTCPConn
	fm         *FrameMgr
	wg         *thread.Group
	localIP    net.IP
	remoteIP   net.IP
	localPort  uint16
	remotePort uint16
	localSeq   uint32
	remoteSeq  uint32
	seqMu      sync.Mutex
}

type faketcpConnListenerSonny struct {
	fatherconn  *rawTCPConn
	listener    *faketcpConnListener
	fm          *FrameMgr
	wg          *thread.Group
	localIP     net.IP
	remoteIP    net.IP
	localPort   uint16
	remotePort  uint16
	localSeq    uint32
	remoteSeq   uint32
	seqMu       sync.Mutex
	established atomic.Bool
}

type faketcpListenerSock struct {
	raw    *rawTCPConn
	family int
}

type faketcpConnListener struct {
	socks  []*faketcpListenerSock
	wg     *thread.Group
	sonny  sync.Map
	accept *common.Channel
	addr   string
	bind   string
	port   uint16
}

func (c *FaketcpConn) Name() string {
	return "faketcp"
}

// ListenerAddr returns the bind address (host:port) after Listen, including
// an ephemeral port when the caller passed port 0.
func (c *FaketcpConn) ListenerAddr() string {
	c.checkConfig()
	if c.listener != nil {
		return c.listener.addr
	}
	return ""
}

func (c *FaketcpConn) checkConfig() {
	c.cfgMu.Lock()
	if c.config == nil {
		c.config = DefaultFaketcpConfig()
	}
	c.cfgMu.Unlock()
}

func (c *FaketcpConn) SetConfig(config *FaketcpConfig) {
	c.cfgMu.Lock()
	c.config = config
	c.cfgMu.Unlock()
}

func (c *FaketcpConn) GetConfig() *FaketcpConfig {
	c.cfgMu.Lock()
	if c.config == nil {
		c.config = DefaultFaketcpConfig()
	}
	cfg := c.config
	c.cfgMu.Unlock()
	return cfg
}

func (c *FaketcpConn) Read(p []byte) (n int, err error) {
	c.checkConfig()
	if c.isclose.Load() {
		return 0, errors.New("read closed conn")
	}
	if len(p) <= 0 {
		return 0, errors.New("read empty buffer")
	}

	var fm *FrameMgr
	var wg *thread.Group
	if c.dialer != nil {
		fm = c.dialer.fm
		wg = c.dialer.wg
	} else if c.listener != nil {
		return 0, errors.New("listener can not be read")
	} else if c.listenersonny != nil {
		fm = c.listenersonny.fm
		wg = c.listenersonny.wg
	} else {
		return 0, errors.New("empty conn")
	}

	for !c.isclose.Load() {
		if fm.GetRecvBufferSize() <= 0 {
			if wg != nil && wg.IsExit() {
				return 0, errors.New("closed conn")
			}
			time.Sleep(time.Millisecond * 1)
			continue
		}
		size := copy(p, fm.GetRecvReadLineBuffer())
		fm.SkipRecvBuffer(size)
		return size, nil
	}
	return 0, errors.New("read closed conn")
}

func (c *FaketcpConn) Write(p []byte) (n int, err error) {
	c.checkConfig()
	if c.isclose.Load() {
		return 0, errors.New("write closed conn")
	}
	if len(p) <= 0 {
		return 0, errors.New("write empty data")
	}

	var fm *FrameMgr
	var wg *thread.Group
	if c.dialer != nil {
		fm = c.dialer.fm
		wg = c.dialer.wg
	} else if c.listener != nil {
		return 0, errors.New("listener can not be write")
	} else if c.listenersonny != nil {
		fm = c.listenersonny.fm
		wg = c.listenersonny.wg
	} else {
		return 0, errors.New("empty conn")
	}

	totalsize := len(p)
	cur := 0
	for !c.isclose.Load() {
		size := totalsize - cur
		svleft := fm.GetSendBufferLeft()
		if size > svleft {
			size = svleft
		}
		if size <= 0 {
			if wg != nil && wg.IsExit() {
				if cur > 0 {
					return cur, errors.New("closed conn")
				}
				return 0, errors.New("closed conn")
			}
			time.Sleep(time.Millisecond * 1)
			continue
		}
		fm.WriteSendBuffer(p[cur : cur+size])
		cur += size
		if cur >= totalsize {
			return totalsize, nil
		}
		time.Sleep(time.Millisecond * 1)
	}
	if cur > 0 {
		return cur, errors.New("write closed conn")
	}
	return 0, errors.New("write closed conn")
}

func (c *FaketcpConn) Close() error {
	c.checkConfig()
	if c.isclose.Load() {
		return nil
	}

	c.closelock.Lock()
	defer c.closelock.Unlock()
	if c.isclose.Load() {
		return nil
	}
	c.isclose.Store(true)

	c.dialMu.Lock()
	cancel := c.cancel
	c.cancel = nil
	if cancel != nil {
		cancel()
	}
	c.dialMu.Unlock()

	if c.dialer != nil {
		if c.dialer.wg != nil {
			c.dialer.wg.Stop()
			_ = c.dialer.wg.Join()
		}
		if c.dialer.conn != nil {
			_ = c.dialer.conn.Close()
		}
	} else if c.listener != nil {
		if c.listener.accept != nil {
			c.listener.accept.Close()
		}
		for _, s := range c.listener.socks {
			if s != nil && s.raw != nil {
				_ = s.raw.Close()
			}
		}
		c.listener.sonny.Range(func(key, value interface{}) bool {
			u := value.(*FaketcpConn)
			_ = u.Close()
			return true
		})
		if c.listener.wg != nil {
			c.listener.wg.Stop()
			_ = c.listener.wg.Join()
		}
	} else if c.listenersonny != nil {
		if c.listenersonny.wg != nil {
			c.listenersonny.wg.Stop()
			_ = c.listenersonny.wg.Join()
		}
		if c.listenersonny.listener != nil {
			c.listenersonny.listener.sonny.Delete(sonnyKey(c.listenersonny.remoteIP, c.listenersonny.remotePort))
		}
	}
	return nil
}

func (c *FaketcpConn) Info() string {
	c.checkConfig()
	if c.dialer != nil {
		return formatFakeAddr(c.dialer.localIP, c.dialer.localPort) + "<--faketcp-->" + formatFakeAddr(c.dialer.remoteIP, c.dialer.remotePort)
	}
	if c.listener != nil {
		return "faketcp--" + c.listener.addr
	}
	if c.listenersonny != nil {
		return formatFakeAddr(c.listenersonny.localIP, c.listenersonny.localPort) + "<--faketcp-->" + formatFakeAddr(c.listenersonny.remoteIP, c.listenersonny.remotePort)
	}
	return "empty faketcp conn"
}

func sonnyKey(ip net.IP, port uint16) string {
	return formatFakeAddr(ip, port)
}

func faketcpRandUint32() uint32 {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return uint32(time.Now().UnixNano())
	}
	return binary.BigEndian.Uint32(b[:])
}

func faketcpEphemeralPort(avoid uint16) uint16 {
	for i := 0; i < 64; i++ {
		p := uint16(32768 + faketcpRandUint32()%28231)
		if p != 0 && p != avoid {
			return p
		}
	}
	if avoid == 40000 {
		return 40001
	}
	return 40000
}

func newFaketcpFrameMgr(cfg *FaketcpConfig, id string) *FrameMgr {
	fm := NewFrameMgr(cfg.CutSize, cfg.MaxId, cfg.BufferSize, cfg.MaxWin, cfg.ResendTimems, cfg.Compress, cfg.Stat)
	fm.SetDebugid(id)
	if cfg.Congestion == "bb" {
		fm.SetCongestion(&BBCongestion{})
	}
	return fm
}

func (c *FaketcpConn) sendSegment(conn *rawTCPConn, srcIP, dstIP net.IP, srcPort, dstPort uint16, seq, ack uint32, flags uint8, payload []byte) error {
	buf := payload
	if len(payload) > 0 && c.config.Key != "" {
		buf = append([]byte{}, payload...)
		faketcpObfuscate(buf, c.config.Key)
	}
	seg, err := encodeFakeTCP(srcIP, dstIP, srcPort, dstPort, seq, ack, flags, buf)
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(time.Millisecond * 100))
	return conn.WriteSegment(dstIP, seg)
}

func (c *FaketcpConn) Dial(dst string) (Conn, error) {
	c.checkConfig()
	if !faketcpRawSupported() {
		return nil, errFaketcpUnsupported
	}

	raddr, err := net.ResolveTCPAddr("tcp", dst)
	if err != nil {
		return nil, err
	}
	if raddr.Port <= 0 || raddr.Port > 65535 {
		return nil, fmt.Errorf("faketcp dial: invalid port in %q", dst)
	}
	remoteIP := normalizeIP(raddr.IP)
	if remoteIP == nil || remoteIP.IsUnspecified() {
		remoteIP = net.ParseIP("127.0.0.1")
	}
	family := familyOfIP(remoteIP)
	bind := "0.0.0.0"
	if family == faketcpFamilyV6 {
		bind = "::"
	}

	ctx, cancel := context.WithCancel(context.Background())
	c.dialMu.Lock()
	c.dialGen++
	gen := c.dialGen
	c.cancel = cancel
	c.dialMu.Unlock()
	defer func() {
		c.dialMu.Lock()
		if c.dialGen == gen {
			c.cancel = nil
		}
		c.dialMu.Unlock()
		cancel()
	}()

	conn, err := openRawTCP(family, bind)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		_ = conn.Close()
		return nil, errors.New("dial canceled")
	}

	localIP := faketcpSourceIPTowards(remoteIP, raddr.Zone)
	if localIP == nil {
		if family == faketcpFamilyV6 {
			localIP = net.ParseIP("::1")
		} else {
			localIP = net.ParseIP("127.0.0.1")
		}
	}
	remotePort := uint16(raddr.Port)
	localPort := faketcpEphemeralPort(remotePort)
	localISN := faketcpRandUint32()

	id := common.Guid()
	fm := newFaketcpFrameMgr(c.config, id)

	dialer := &faketcpConnDialer{
		conn:       conn,
		fm:         fm,
		localIP:    localIP,
		remoteIP:   remoteIP,
		localPort:  localPort,
		remotePort: remotePort,
		localSeq:   localISN,
	}
	u := &FaketcpConn{config: c.config, dialer: dialer}

	if err := u.sendSegment(conn, localIP, remoteIP, localPort, remotePort, localISN, 0, tcpFlagSYN, nil); err != nil {
		_ = conn.Close()
		return nil, err
	}

	startConnectTime := time.Now()
	buf := make([]byte, c.config.MaxPacketSize+128)
	synacked := false
	for {
		if u.dialer.fm.IsConnected() {
			break
		}
		if synacked {
			u.dialer.fm.Update()
			u.dialer.seqMu.Lock()
			ack := u.dialer.remoteSeq
			u.dialer.seqMu.Unlock()
			if err := u.writeFrames(u.dialer.fm, u.dialer.conn, u.dialer.localIP, u.dialer.remoteIP, u.dialer.localPort, u.dialer.remotePort, &u.dialer.seqMu, &u.dialer.localSeq, ack); err != nil {
				break
			}
		}

		_ = u.dialer.conn.SetReadDeadline(time.Now().Add(time.Millisecond * 100))
		seg, src, dst, err := u.dialer.conn.ReadSegment(buf)
		if err == nil && len(seg) > 0 {
			if dst == nil {
				dst = localIP
			}
			h, aerr := fakeTCPAcceptSegment(src, dst, seg)
			if aerr == nil && h.DstPort == localPort && h.SrcPort == remotePort && ipEqual(src, remoteIP) {
				if !synacked && h.isSYNACK() && h.Ack == localISN+1 {
					u.dialer.seqMu.Lock()
					u.dialer.remoteSeq = h.Seq + 1
					u.dialer.localSeq = localISN + 1
					ack := u.dialer.remoteSeq
					seq := u.dialer.localSeq
					u.dialer.seqMu.Unlock()
					synacked = true
					_ = u.sendSegment(conn, localIP, remoteIP, localPort, remotePort, seq, ack, tcpFlagACK, nil)
					u.dialer.fm.Connect()
				} else if synacked && h.isACK() {
					u.dialer.seqMu.Lock()
					u.noteRemoteSeq(h, &u.dialer.remoteSeq)
					u.dialer.seqMu.Unlock()
					u.feedFrames(h.Payload, u.dialer.fm)
				}
			}
		}

		if c.isclose.Load() || ctx.Err() != nil {
			break
		}
		if time.Since(startConnectTime) > time.Millisecond*time.Duration(c.config.ConnectTimeoutMs) {
			break
		}
		if !synacked {
			// Retransmit SYN while waiting.
			_ = u.sendSegment(conn, localIP, remoteIP, localPort, remotePort, localISN, 0, tcpFlagSYN, nil)
			time.Sleep(time.Millisecond * 10)
		}
	}

	if c.isclose.Load() || ctx.Err() != nil {
		u.Close()
		return nil, errors.New("closed conn")
	}
	if u.isclose.Load() {
		return nil, errors.New("closed conn")
	}
	if !u.dialer.fm.IsConnected() {
		u.Close()
		return nil, errors.New("connect timeout")
	}

	wg := thread.NewGroup("FaketcpConn Dialer"+" "+u.Info(), nil, nil)
	u.dialer.wg = wg
	wg.Go("FaketcpConn updateDialerSonny"+" "+u.Info(), func() error {
		return u.updateDialerSonny()
	})
	return u, nil
}

func ipEqual(a, b net.IP) bool {
	if a == nil || b == nil {
		return false
	}
	x, y := normalizeIP(a), normalizeIP(b)
	return x.Equal(y)
}

func (c *FaketcpConn) noteRemoteSeq(h *fakeTCPHeader, remoteSeq *uint32) {
	if h == nil || remoteSeq == nil {
		return
	}
	next := h.Seq + uint32(len(h.Payload))
	if h.isSYN() {
		next = h.Seq + 1
	}
	// Accept a higher in-window next-seq so piggybacked ACKs look current.
	// Reliability does not depend on this number.
	if next > *remoteSeq || *remoteSeq-next > 0x7fffffff {
		*remoteSeq = next
	}
}

func (c *FaketcpConn) feedFrames(payload []byte, fm *FrameMgr) {
	if len(payload) == 0 || fm == nil {
		return
	}
	buf := payload
	if c.config.Key != "" {
		buf = append([]byte{}, payload...)
		faketcpObfuscate(buf, c.config.Key)
	}
	f := &Frame{}
	if err := proto.Unmarshal(buf, f); err == nil {
		fm.OnRecvFrame(f)
	}
}

func (c *FaketcpConn) writeFrames(fm *FrameMgr, conn *rawTCPConn, srcIP, dstIP net.IP, srcPort, dstPort uint16, seqMu *sync.Mutex, localSeq *uint32, remoteSeq uint32) error {
	if fm == nil {
		return nil
	}
	sendlist := fm.GetSendList()
	for e := sendlist.Front(); e != nil; e = e.Next() {
		f := e.Value.(*Frame)
		mb, err := fm.MarshalFrame(f)
		if err != nil {
			return err
		}
		seqMu.Lock()
		seq := *localSeq
		*localSeq += uint32(len(mb))
		ack := remoteSeq
		seqMu.Unlock()
		if err := c.sendSegment(conn, srcIP, dstIP, srcPort, dstPort, seq, ack, tcpFlagPSH|tcpFlagACK, mb); err != nil {
			return err
		}
	}
	return nil
}

func (c *FaketcpConn) Listen(dst string) (Conn, error) {
	c.checkConfig()
	if !faketcpRawSupported() {
		return nil, errFaketcpUnsupported
	}

	families, bind, port, err := parseFaketcpListenAddr(dst)
	if err != nil {
		return nil, err
	}
	if port == 0 {
		fam := families[0]
		p, err := reserveTCPPort(bind, fam)
		if err != nil {
			return nil, err
		}
		port = p
	}

	socks := make([]*faketcpListenerSock, 0, len(families))
	var openErr error
	for _, fam := range families {
		b := bind
		if b == "" {
			if fam == faketcpFamilyV6 {
				b = "::"
			} else {
				b = "0.0.0.0"
			}
		}
		raw, err := openRawTCP(fam, b)
		if err != nil {
			openErr = err
			continue
		}
		socks = append(socks, &faketcpListenerSock{raw: raw, family: fam})
	}
	if len(socks) == 0 {
		if openErr == nil {
			openErr = errors.New("faketcp listen: no raw socket available")
		}
		return nil, openErr
	}

	addrHost := bind
	if addrHost == "" {
		addrHost = "0.0.0.0"
	}
	addr := net.JoinHostPort(addrHost, fmt.Sprintf("%d", port))
	// Prefer a concrete IPv4 loopback-style display when the caller bound an
	// explicit unicast address.
	if bind != "" {
		addr = net.JoinHostPort(bind, fmt.Sprintf("%d", port))
	} else if onlyV6(families) {
		addr = net.JoinHostPort("::", fmt.Sprintf("%d", port))
	}

	ch := common.NewChannel(c.config.AcceptChanLen)
	wg := thread.NewGroup("FaketcpConn Listen"+" "+addr, nil, nil)
	listener := &faketcpConnListener{
		socks:  socks,
		wg:     wg,
		accept: ch,
		addr:   addr,
		bind:   bind,
		port:   uint16(port),
	}
	u := &FaketcpConn{config: c.config, listener: listener}
	for _, s := range socks {
		sock := s
		wg.Go("FaketcpConn loopListenerRecv"+" "+addr, func() error {
			return u.loopListenerRecv(sock)
		})
	}
	return u, nil
}

func onlyV6(families []int) bool {
	return len(families) == 1 && families[0] == faketcpFamilyV6
}

func (c *FaketcpConn) Accept() (Conn, error) {
	c.checkConfig()
	if c.listener == nil || c.listener.wg == nil {
		return nil, errors.New("not listen")
	}
	for !c.listener.wg.IsExit() {
		s := <-c.listener.accept.Ch()
		if s == nil {
			break
		}
		sonny := s.(*FaketcpConn)
		_, ok := c.listener.sonny.Load(sonnyKey(sonny.listenersonny.remoteIP, sonny.listenersonny.remotePort))
		if !ok {
			continue
		}
		if sonny.isclose.Load() {
			continue
		}
		return sonny, nil
	}
	return nil, errors.New("listener close")
}

func (c *FaketcpConn) loopListenerRecv(sock *faketcpListenerSock) error {
	c.checkConfig()
	buf := make([]byte, c.config.MaxPacketSize+128)
	lastCleanTime := time.Now()
	port := c.listener.port

	for !c.listener.wg.IsExit() {
		_ = sock.raw.SetReadDeadline(time.Now().Add(time.Millisecond * 100))
		seg, src, dst, err := sock.raw.ReadSegment(buf)
		if err != nil {
			if time.Since(lastCleanTime) > time.Second {
				lastCleanTime = time.Now()
				c.cleanSonny()
			}
			continue
		}
		if dst == nil {
			if c.listener.bind != "" {
				dst = net.ParseIP(c.listener.bind)
			}
		}
		h, aerr := fakeTCPAcceptSegment(src, dst, seg)
		if aerr != nil || h.DstPort != port {
			if time.Since(lastCleanTime) > time.Second {
				lastCleanTime = time.Now()
				c.cleanSonny()
			}
			continue
		}
		if dst == nil {
			continue
		}

		key := sonnyKey(src, h.SrcPort)
		v, ok := c.listener.sonny.Load(key)
		if !ok {
			if !h.isSYN() || h.isSYNACK() {
				continue
			}
			if !c.canAcceptMore() {
				continue
			}
			localISN := faketcpRandUint32()
			id := common.Guid()
			fm := newFaketcpFrameMgr(c.config, id)
			sonny := &faketcpConnListenerSonny{
				fatherconn: sock.raw,
				listener:   c.listener,
				fm:         fm,
				localIP:    dst,
				remoteIP:   src,
				localPort:  port,
				remotePort: h.SrcPort,
				localSeq:   localISN,
				remoteSeq:  h.Seq + 1,
			}
			u := &FaketcpConn{config: c.config, listenersonny: sonny}
			u.listenersonny.wg = thread.NewGroup("FaketcpConn ListenerSonny"+" "+u.Info(), c.listener.wg, nil)
			c.listener.sonny.Store(key, u)
			_ = u.sendSegment(sock.raw, dst, src, port, h.SrcPort, localISN, h.Seq+1, tcpFlagSYN|tcpFlagACK, nil)
			c.listener.wg.Go("FaketcpConn accept"+" "+u.Info(), func() error {
				return c.accept(u)
			})
		} else {
			u := v.(*FaketcpConn)
			if u.isclose.Load() {
				c.listener.sonny.Delete(key)
				continue
			}
			sn := u.listenersonny
			if !sn.established.Load() {
				sn.seqMu.Lock()
				expectAck := sn.localSeq + 1
				synSeq, synAck := sn.localSeq, sn.remoteSeq
				isHandshakeAck := h.isACK() && h.Ack == expectAck
				if isHandshakeAck {
					sn.localSeq = expectAck
					u.noteRemoteSeq(h, &sn.remoteSeq)
				}
				sn.seqMu.Unlock()
				if isHandshakeAck {
					sn.established.Store(true)
					u.feedFrames(h.Payload, sn.fm)
				} else if h.isSYN() && !h.isSYNACK() {
					_ = u.sendSegment(sn.fatherconn, sn.localIP, sn.remoteIP, sn.localPort, sn.remotePort, synSeq, synAck, tcpFlagSYN|tcpFlagACK, nil)
				}
			} else if h.isACK() {
				sn.seqMu.Lock()
				u.noteRemoteSeq(h, &sn.remoteSeq)
				sn.seqMu.Unlock()
				u.feedFrames(h.Payload, sn.fm)
			}
		}

		if time.Since(lastCleanTime) > time.Second {
			lastCleanTime = time.Now()
			c.cleanSonny()
		}
	}
	return nil
}

func (c *FaketcpConn) canAcceptMore() bool {
	maxSess := c.config.MaxSessions
	if maxSess <= 0 {
		maxSess = 4096
	}
	curSess := 0
	c.listener.sonny.Range(func(_, value interface{}) bool {
		u := value.(*FaketcpConn)
		if !u.isclose.Load() {
			curSess++
		}
		return curSess < maxSess
	})
	return curSess < maxSess
}

func (c *FaketcpConn) cleanSonny() {
	if c.listener == nil {
		return
	}
	c.listener.sonny.Range(func(key, value interface{}) bool {
		u := value.(*FaketcpConn)
		if u.isclose.Load() {
			c.listener.sonny.Delete(key)
		}
		return true
	})
}

func (c *FaketcpConn) accept(u *FaketcpConn) error {
	startConnectTime := time.Now()
	done := false
	for !c.listener.wg.IsExit() {
		if u.listenersonny.fm.IsConnected() {
			done = true
			break
		}
		if u.listenersonny.established.Load() {
			u.listenersonny.fm.Update()
			u.listenersonny.seqMu.Lock()
			ack := u.listenersonny.remoteSeq
			u.listenersonny.seqMu.Unlock()
			_ = u.writeFrames(u.listenersonny.fm, u.listenersonny.fatherconn,
				u.listenersonny.localIP, u.listenersonny.remoteIP,
				u.listenersonny.localPort, u.listenersonny.remotePort,
				&u.listenersonny.seqMu, &u.listenersonny.localSeq, ack)
		} else {
			// Retransmit SYN-ACK until the client ACK arrives.
			u.listenersonny.seqMu.Lock()
			synSeq, synAck := u.listenersonny.localSeq, u.listenersonny.remoteSeq
			u.listenersonny.seqMu.Unlock()
			_ = u.sendSegment(u.listenersonny.fatherconn,
				u.listenersonny.localIP, u.listenersonny.remoteIP,
				u.listenersonny.localPort, u.listenersonny.remotePort,
				synSeq, synAck, tcpFlagSYN|tcpFlagACK, nil)
		}
		if time.Since(startConnectTime) > time.Millisecond*time.Duration(c.config.ConnectTimeoutMs) {
			break
		}
		time.Sleep(time.Millisecond * 10)
	}

	if !done || c.listener.wg.IsExit() {
		u.Close()
		return nil
	}

	wg := u.listenersonny.wg
	if wg == nil {
		u.Close()
		return nil
	}
	wg.Go("FaketcpConn updateListenerSonny"+" "+u.Info(), func() error {
		return u.updateListenerSonny()
	})
	if !c.listener.accept.WriteTimeout(u, 100) {
		u.Close()
		return nil
	}
	return nil
}

func (c *FaketcpConn) updateListenerSonny() error {
	defer func() {
		c.isclose.Store(true)
		if c.listenersonny != nil && c.listenersonny.listener != nil {
			c.listenersonny.listener.sonny.Delete(sonnyKey(c.listenersonny.remoteIP, c.listenersonny.remotePort))
		}
	}()
	return c.update_faketcp(c.listenersonny.wg, c.listenersonny.fm, c.listenersonny.fatherconn,
		c.listenersonny.localIP, c.listenersonny.remoteIP, c.listenersonny.localPort, c.listenersonny.remotePort,
		&c.listenersonny.seqMu, &c.listenersonny.localSeq, &c.listenersonny.remoteSeq, false)
}

func (c *FaketcpConn) updateDialerSonny() error {
	defer func() {
		c.isclose.Store(true)
		if c.dialer != nil && c.dialer.conn != nil {
			_ = c.dialer.conn.Close()
		}
	}()
	return c.update_faketcp(c.dialer.wg, c.dialer.fm, c.dialer.conn,
		c.dialer.localIP, c.dialer.remoteIP, c.dialer.localPort, c.dialer.remotePort,
		&c.dialer.seqMu, &c.dialer.localSeq, &c.dialer.remoteSeq, true)
}

func (c *FaketcpConn) update_faketcp(wg *thread.Group, fm *FrameMgr, conn *rawTCPConn, localIP, remoteIP net.IP, localPort, remotePort uint16, seqMu *sync.Mutex, localSeq, remoteSeq *uint32, readconn bool) error {
	const (
		stageOpen      int32 = 0
		stageClose     int32 = 1
		stageCloseWait int32 = 2
	)
	var stage atomic.Int32
	stage.Store(stageOpen)

	if readconn {
		wg.Go("FaketcpConn update_faketcp recv"+" "+c.Info(), func() error {
			bytes := make([]byte, c.config.MaxPacketSize+128)
			for !wg.IsExit() && stage.Load() != stageCloseWait {
				_ = conn.SetReadDeadline(time.Now().Add(time.Millisecond * 100))
				seg, src, dst, err := conn.ReadSegment(bytes)
				if err != nil || len(seg) == 0 {
					continue
				}
				if dst == nil {
					dst = localIP
				}
				h, aerr := fakeTCPAcceptSegment(src, dst, seg)
				if aerr != nil {
					continue
				}
				if h.DstPort != localPort || h.SrcPort != remotePort || !ipEqual(src, remoteIP) {
					continue
				}
				if !h.isACK() {
					continue
				}
				seqMu.Lock()
				c.noteRemoteSeq(h, remoteSeq)
				seqMu.Unlock()
				c.feedFrames(h.Payload, fm)
			}
			return nil
		})
	}

	reason := ""
	for !wg.IsExit() {
		active := fm.Update()
		sendframes := fm.GetSendFrames()
		numSent := len(sendframes)
		for _, f := range sendframes {
			mb, err := fm.MarshalFrame(f)
			if err != nil {
				reason = "MarshalFrame"
				break
			}
			seqMu.Lock()
			seq := *localSeq
			*localSeq += uint32(len(mb))
			ack := *remoteSeq
			seqMu.Unlock()
			if err := c.sendSegment(conn, localIP, remoteIP, localPort, remotePort, seq, ack, tcpFlagPSH|tcpFlagACK, mb); err != nil {
				reason = "Write"
				break
			}
		}
		fm.PutSendFrames(sendframes)
		if reason == "MarshalFrame" || reason == "Write" {
			break
		}
		if fm.IsHBTimeout() {
			reason = "HBTimeout"
			break
		}
		if fm.IsRemoteClosed() {
			reason = "RemoteClose"
			break
		}
		if !active && numSent <= 0 {
			time.Sleep(time.Millisecond * 1)
		}
	}

	stage.Store(stageClose)
	fm.Close()

	startCloseTime := time.Now()
	for !wg.IsExit() {
		fm.Update()
		seqMu.Lock()
		ack := *remoteSeq
		seqMu.Unlock()
		_ = c.writeFrames(fm, conn, localIP, remoteIP, localPort, remotePort, seqMu, localSeq, ack)
		if time.Since(startCloseTime) > time.Millisecond*time.Duration(c.config.CloseTimeoutMs) {
			break
		}
		if fm.IsRemoteClosed() {
			break
		}
		time.Sleep(time.Millisecond * 10)
	}

	stage.Store(stageCloseWait)
	startEndTime := time.Now()
	for !wg.IsExit() {
		if time.Since(startEndTime) > time.Millisecond*time.Duration(c.config.CloseWaitTimeoutMs) {
			break
		}
		if fm.GetRecvBufferSize() <= 0 {
			break
		}
		time.Sleep(time.Millisecond * 10)
	}
	return errors.New("closed " + reason)
}
