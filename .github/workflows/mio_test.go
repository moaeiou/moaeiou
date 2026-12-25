package mio

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orgmio/mio/v2/client"
	"github.com/orgmio/mio/v2/command"
	"github.com/orgmio/mio/v2/protocol"
	"github.com/orgmio/mio/v2/server"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/spf13/cobra"
)

func genKeyPair(t *testing.T) (priv, pub string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(private.Seed()),
		base64.RawURLEncoding.EncodeToString(public)
}

func newTestLogger(t *testing.T, level string, out io.Writer) (log.Factory, log.ContextLogger) {
	t.Helper()
	ctx := context.Background()
	f, err := log.New(log.Options{
		Context:       ctx,
		DefaultWriter: out,
		BaseTime:      time.Now(),
		Options:       option.LogOptions{Level: level, Disabled: level == "disabled"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f, f.Logger()
}

func freePort(t *testing.T) uint16 {
	t.Helper()
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := tcpLn.Addr().(*net.TCPAddr).Port
	_ = tcpLn.Close()
	return uint16(port)
}

func startTCPEcho(t *testing.T) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).AddrPort()
}

func startUDPEcho(t *testing.T) netip.AddrPort {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 65535)
		for {
			n, src, err := pc.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteToUDPAddrPort(buf[:n], src)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr).AddrPort()
}

type stubDNSRouter struct {
	adapter.DNSRouter
	lookup func(ctx context.Context, domain string, options adapter.DNSQueryOptions) ([]netip.Addr, error)
}

func (r stubDNSRouter) Lookup(ctx context.Context, domain string, options adapter.DNSQueryOptions) ([]netip.Addr, error) {
	return r.lookup(ctx, domain, options)
}

type stubDNSTransportManager struct {
	adapter.DNSTransportManager
	fake adapter.FakeIPTransport
}

func (m stubDNSTransportManager) FakeIP() adapter.FakeIPTransport { return m.fake }

type stubFakeIPTransport struct {
	adapter.FakeIPTransport
	store adapter.FakeIPStore
}

func (f stubFakeIPTransport) Store() adapter.FakeIPStore { return f.store }

type stubFakeIPStore struct {
	adapter.FakeIPStore
	contains func(netip.Addr) bool
}

func (s stubFakeIPStore) Contains(ip netip.Addr) bool { return s.contains(ip) }

type countingPath struct {
	inner     client.PathSession
	tcpDials  atomic.Int32
	udpOpens  atomic.Int32
	closeOnce sync.Once
}

func (p *countingPath) DialTCP(ctx context.Context, addr string) (net.Conn, error) {
	p.tcpDials.Add(1)
	return p.inner.DialTCP(ctx, addr)
}

func (p *countingPath) OpenUDP(ctx context.Context) (client.Association, error) {
	p.udpOpens.Add(1)
	return p.inner.OpenUDP(ctx)
}

func (p *countingPath) Closed() bool { return p.inner.Closed() }

func (p *countingPath) Close() error {
	var err error
	p.closeOnce.Do(func() { err = p.inner.Close() })
	return err
}

type localH2Path struct {
	pool *protocol.H2Pool
}

func (p *localH2Path) DialTCP(ctx context.Context, addr string) (net.Conn, error) {
	return p.pool.DialTCP(ctx, addr)
}

func (p *localH2Path) OpenUDP(ctx context.Context) (client.Association, error) {
	return p.pool.OpenUDP(ctx)
}

func (*localH2Path) Closed() bool { return false }

func (p *localH2Path) Close() error { return p.pool.Close() }

type quicSessionPath struct {
	sess *protocol.QUICSession
}

func (p *quicSessionPath) DialTCP(ctx context.Context, addr string) (net.Conn, error) {
	return p.sess.DialTCP(ctx, addr)
}

func (p *quicSessionPath) OpenUDP(ctx context.Context) (client.Association, error) {
	return p.sess.OpenUDP(ctx)
}

func (p *quicSessionPath) Closed() bool { return p.sess.Closed() }

func (p *quicSessionPath) Close() error { return p.sess.Close() }

func newLocalH2Path(t *testing.T, dest string) *countingPath {
	t.Helper()
	var c2sKey, s2cKey [32]byte
	var c2sIV, s2cIV [12]byte
	_, _ = rand.Read(c2sKey[:])
	_, _ = rand.Read(s2cKey[:])
	_, _ = rand.Read(c2sIV[:])
	_, _ = rand.Read(s2cIV[:])

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	pool := protocol.NewH2Pool(func(context.Context) (*protocol.TunnelConn, error) {
		cRaw, sRaw := net.Pipe()
		cTun, err := protocol.NewTunnel(cRaw, s2cKey[:], s2cIV, c2sKey[:], c2sIV, protocol.DefaultPadding())
		if err != nil {
			_ = cRaw.Close()
			_ = sRaw.Close()
			return nil, err
		}
		sTun, err := protocol.NewTunnel(sRaw, c2sKey[:], c2sIV, s2cKey[:], s2cIV, nil)
		if err != nil {
			_ = cTun.Close()
			_ = sRaw.Close()
			return nil, err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer sTun.Close()
			stop := context.AfterFunc(ctx, func() { _ = sTun.Close() })
			defer stop()
			_ = protocol.ServeH2(ctx, sTun, nil)
		}()
		return cTun, nil
	}, dest, 2)
	return &countingPath{inner: &localH2Path{pool: pool}}
}

func TestKeygenAndValidation(t *testing.T) {
	root := &cobra.Command{Use: "sing-box"}
	RegisterCommand(root)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"mio", "keygen"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	var priv, pub string
	for line := range strings.SplitSeq(out.String(), "\n") {
		if v, ok := strings.CutPrefix(line, "PrivateKey: "); ok {
			priv = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "PublicKey: "); ok {
			pub = strings.TrimSpace(v)
		}
	}
	if priv == "" || pub == "" {
		t.Fatalf("unexpected keygen output %q", out.String())
	}

	_, logger := newTestLogger(t, "error", io.Discard)
	ctx := context.Background()
	if _, err := newInbound(ctx, nil, logger, "in", inboundOptions{
		Listen:     "127.0.0.1",
		ListenPort: 443,
		Dest:       "example.test",
		PrivateKey: priv,
	}); err != nil {
		t.Fatalf("newInbound with generated private key: %v", err)
	}
	zeroPort := uint16(0)
	if _, err := newInbound(ctx, nil, logger, "in", inboundOptions{
		ListenPort: 443,
		Dest:       "example.test",
		DestPort:   &zeroPort,
		PrivateKey: priv,
	}); err == nil {
		t.Fatal("expected error for dest_port=0")
	}
	if _, err := newInbound(ctx, nil, logger, "in", inboundOptions{
		Listen:     "not-an-ip",
		ListenPort: 443,
		Dest:       "example.test",
		PrivateKey: priv,
	}); err == nil {
		t.Fatal("expected error for invalid listen IP")
	}
	if _, err := newInbound(ctx, nil, logger, "in", inboundOptions{
		ListenPort: 443,
		Transport:  "bad",
		Dest:       "example.test",
		PrivateKey: priv,
	}); err == nil {
		t.Fatal("expected error for invalid inbound transport")
	}

	ob, err := newOutbound(ctx, nil, logger, "out", outboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
		PortRange:     "20000-20010",
		JumpTime:      "30s-60s",
		Transport:     "udp",
		Dest:          "example.test",
		PublicKey:     pub,
	})
	if err != nil {
		t.Fatalf("newOutbound with generated public key and port jump: %v", err)
	}
	_ = ob.(*mioOutbound).router.Close()

	if _, err := newOutbound(ctx, nil, logger, "out", outboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
		JumpTime:      "30s",
		Transport:     "udp",
		Dest:          "example.test",
		PublicKey:     pub,
	}); err == nil {
		t.Fatal("expected error for jump_time without port_range")
	}
	if _, err := newOutbound(ctx, nil, logger, "out", outboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
		PortRange:     "500-400",
		Transport:     "udp",
		Dest:          "example.test",
		PublicKey:     pub,
	}); err == nil {
		t.Fatal("expected error for invalid port_range")
	}

	if _, err := newOutbound(ctx, nil, logger, "out", outboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
		Transport:     "udp",
		Dest:          "example.test",
		PublicKey:     "invalid-key",
	}); err == nil {
		t.Fatal("expected error for invalid public_key in udp transport mode")
	}
}

func TestVersion(t *testing.T) {
	root := &cobra.Command{Use: "sing-box"}
	RegisterCommand(root)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"mio", "version"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if out.String() != "mio version "+command.Version+"\nProtocol version: "+protocol.Version+"\n" {
		t.Fatalf("unexpected version output %q", out.String())
	}
}

func TestLevels(t *testing.T) {
	for _, level := range []string{"info", "warn", "error", "disabled"} {
		t.Run(level, func(t *testing.T) {
			var buf bytes.Buffer
			_, logger := newTestLogger(t, level, &buf)
			in := &mioInbound{logger: logger}
			ctx := in.logContext(context.Background())
			server.MioLog(ctx, "TCP %s: %s", "127.0.0.1:1234", "timeout")
			server.MioLog(ctx, "QUIC %s: %s", "127.0.0.1:5678", "read failed")
			out := routerLogger{logger}
			out.Info("QUIC path active", "rtt", time.Millisecond)
			out.Warn("QUIC background probe failed", "err", io.EOF, "cooldown", time.Second)
			s := buf.String()
			warn := level == "info" || level == "warn"
			if strings.Contains(s, "TCP 127.0.0.1:1234: timeout") != warn ||
				strings.Contains(s, "QUIC 127.0.0.1:5678: read failed") != warn ||
				strings.Contains(s, "QUIC background probe failed err=EOF cooldown=1s") != warn ||
				strings.Contains(s, "QUIC path active rtt=1ms") != (level == "info") {
				t.Fatalf("level=%s unexpected output %q", level, s)
			}
		})
	}
}

func TestTCPFirstBackgroundQUICProbeAndQUICRoundTrip(t *testing.T) {
	priv, pub := genKeyPair(t)
	port := freePort(t)
	tcpEcho := startTCPEcho(t)
	udpEcho := startUDPEcho(t)

	_, logger := newTestLogger(t, "error", io.Discard)
	ctx := context.Background()

	in, err := newInbound(ctx, nil, logger, "mio-in", inboundOptions{
		Listen:     "127.0.0.1",
		ListenPort: port,
		Transport:  "udp",
		Dest:       "example.test",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatal(err)
	}
	inScope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, inScope); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inScope.Close() }()

	tcpPath := newLocalH2Path(t, "example.test")
	var quicDials atomic.Int32
	quicProbeGate := make(chan struct{})
	serverAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))

	router, err := client.NewRouter(client.RouterConfig{
		Transport:         "auto",
		Server:            serverAddr,
		Dest:              "example.test",
		PublicKey:         pub,
		TCP:               tcpPath,
		DisableNetMonitor: true,
		DialQUIC: func(dctx context.Context) (client.PathSession, error) {
			<-quicProbeGate
			quicDials.Add(1)
			s, err := protocol.DialQUIC(dctx, serverAddr, "example.test", pub, 0)
			if err != nil {
				return nil, err
			}
			return &quicSessionPath{sess: s}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	fakeIP := netip.MustParseAddr("198.18.0.2")
	out := &mioOutbound{
		Adapter: outbound.NewAdapter(protocolType, "mio-out", []string{N.NetworkTCP, N.NetworkUDP}, nil),
		router:  router,
		dns: stubDNSRouter{
			lookup: func(_ context.Context, domain string, _ adapter.DNSQueryOptions) ([]netip.Addr, error) {
				if domain == "udp.example.test" {
					return []netip.Addr{fakeIP, udpEcho.Addr()}, nil
				}
				return nil, errors.New("unknown domain")
			},
		},
		dnsTransport: stubDNSTransportManager{
			fake: stubFakeIPTransport{
				store: stubFakeIPStore{
					contains: func(ip netip.Addr) bool { return ip == fakeIP },
				},
			},
		},
	}
	outScope := adapter.NewScope(ctx, logger)
	if err := out.Start(adapter.StartStateInitialize, outScope); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outScope.Close() }()

	// First connection must go over TCP immediately while QUIC probe runs in background.
	c1, err := out.DialContext(ctx, N.NetworkTCP, M.SocksaddrFrom(tcpEcho.Addr(), tcpEcho.Port()))
	if err != nil {
		t.Fatalf("first TCP dial: %v", err)
	}
	if tcpPath.tcpDials.Load() != 1 {
		t.Fatalf("expected first connection on TCP path, got tcpDials=%d", tcpPath.tcpDials.Load())
	}
	if _, err := c1.Write([]byte("hello-tcp")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 32)
	n, err := io.ReadFull(c1, b[:9])
	if err != nil || string(b[:n]) != "hello-tcp" {
		t.Fatalf("TCP echo mismatch: n=%d err=%v data=%q", n, err, b[:n])
	}

	// Allow background QUIC probe to complete against the real mioInbound QUIC server.
	close(quicProbeGate)
	deadline := time.Now().Add(5 * time.Second)
	for router.State() != client.StateQUICActive && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if router.State() != client.StateQUICActive {
		t.Fatalf("expected router to upgrade to QUIC_ACTIVE, got %s", router.State())
	}
	if quicDials.Load() == 0 {
		t.Fatal("expected background QUIC probe to dial")
	}

	// Existing TCP stream stays alive across QUIC upgrade.
	if _, err := c1.Write([]byte("-still-open")); err != nil {
		t.Fatal(err)
	}
	n, err = io.ReadFull(c1, b[:11])
	if err != nil || string(b[:n]) != "-still-open" {
		t.Fatalf("in-flight TCP stream broken after upgrade: n=%d err=%v data=%q", n, err, b[:n])
	}
	if err := c1.Close(); err != nil {
		t.Fatalf("close TCP stream: %v", err)
	}

	// New TCP stream must now take QUIC (TCP dial count must stay 1).
	c2, err := out.DialContext(ctx, N.NetworkTCP, M.SocksaddrFrom(tcpEcho.Addr(), tcpEcho.Port()))
	if err != nil {
		t.Fatalf("QUIC TCP dial: %v", err)
	}
	if tcpPath.tcpDials.Load() != 1 {
		t.Fatalf("expected upgraded TCP stream on QUIC, got tcpDials=%d", tcpPath.tcpDials.Load())
	}
	if _, err := c2.Write([]byte("hello-quic")); err != nil {
		t.Fatal(err)
	}
	n, err = io.ReadFull(c2, b[:10])
	if err != nil || string(b[:n]) != "hello-quic" {
		t.Fatalf("QUIC TCP echo mismatch: n=%d err=%v data=%q", n, err, b[:n])
	}
	_ = c2.Close()

	// UDP over QUIC with sing-box DNS lookup, FakeIP skipping, and UDP NAT translation.
	domainDest := M.Socksaddr{Fqdn: "udp.example.test", Port: udpEcho.Port()}
	pc, err := out.ListenPacket(ctx, domainDest)
	if err != nil {
		t.Fatalf("QUIC UDP ListenPacket: %v", err)
	}
	defer pc.Close()
	if _, err := pc.WriteTo([]byte("ping-quic-udp"), domainDest); err != nil {
		t.Fatalf("QUIC UDP WriteTo: %v", err)
	}
	_ = pc.SetReadDeadline(time.Now().Add(3 * time.Second))
	natPC, ok := pc.(N.PacketConn)
	if !ok {
		t.Fatalf("expected NAT packet conn to implement N.PacketConn, got %T", pc)
	}
	rxBuf := buf.NewPacket()
	defer rxBuf.Release()
	src, err := natPC.ReadPacket(rxBuf)
	if err != nil {
		t.Fatalf("QUIC UDP ReadPacket: %v", err)
	}
	if string(rxBuf.Bytes()) != "ping-quic-udp" {
		t.Fatalf("QUIC UDP echo mismatch: %q", rxBuf.Bytes())
	}
	if src != domainDest {
		t.Fatalf("expected NAT source %q, got %q", domainDest.String(), src.String())
	}
}

func TestUDPOverTCPDNSFakeIPAndClose(t *testing.T) {
	udpEcho := startUDPEcho(t)
	tcpPath := newLocalH2Path(t, "example.test")
	router, err := client.NewRouter(client.RouterConfig{
		Transport:         "tcp",
		Dest:              "example.test",
		TCP:               tcpPath,
		DisableNetMonitor: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer router.Close()

	fakeIP := netip.MustParseAddr("198.18.0.9")
	out := &mioOutbound{
		Adapter: outbound.NewAdapter(protocolType, "mio-out", []string{N.NetworkTCP, N.NetworkUDP}, nil),
		router:  router,
		dns: stubDNSRouter{
			lookup: func(_ context.Context, domain string, _ adapter.DNSQueryOptions) ([]netip.Addr, error) {
				switch domain {
				case "ok.example.test":
					return []netip.Addr{fakeIP, udpEcho.Addr()}, nil
				case "fakeonly.example.test":
					return []netip.Addr{fakeIP}, nil
				default:
					return nil, errors.New("nxdomain")
				}
			},
		},
		dnsTransport: stubDNSTransportManager{
			fake: stubFakeIPTransport{
				store: stubFakeIPStore{
					contains: func(ip netip.Addr) bool { return ip == fakeIP },
				},
			},
		},
	}

	ctx := context.Background()
	if _, err := out.ListenPacket(ctx, M.SocksaddrFrom(fakeIP, udpEcho.Port())); err == nil {
		t.Fatal("expected FakeIP UDP destination to be rejected")
	}
	if _, err := out.ListenPacket(ctx, M.Socksaddr{Fqdn: "fakeonly.example.test", Port: udpEcho.Port()}); err == nil {
		t.Fatal("expected FakeIP-only domain lookup to fail")
	}
	if _, err := out.ListenPacket(ctx, M.SocksaddrFrom(udpEcho.Addr(), 0)); err == nil {
		t.Fatal("expected port 0 UDP destination to fail")
	}

	noDNS := &mioOutbound{
		Adapter: outbound.NewAdapter(protocolType, "no-dns", []string{N.NetworkTCP, N.NetworkUDP}, nil),
		router:  router,
	}
	if _, err := noDNS.ListenPacket(ctx, M.Socksaddr{Fqdn: "ok.example.test", Port: udpEcho.Port()}); err == nil {
		t.Fatal("expected domain UDP without DNS router to fail")
	}

	// DialContext("udp", ...) binds packet conn to resolved real IP over TCP H2 tunnel.
	bound, err := out.DialContext(ctx, N.NetworkUDP, M.Socksaddr{Fqdn: "ok.example.test", Port: udpEcho.Port()})
	if err != nil {
		t.Fatalf("DialContext udp: %v", err)
	}
	if _, err := bound.Write([]byte("bound-udp")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	_ = bound.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := bound.Read(buf)
	if err != nil || string(buf[:n]) != "bound-udp" {
		t.Fatalf("bound UDP echo mismatch: n=%d err=%v data=%q", n, err, buf[:n])
	}
	_ = bound.Close()

	// Direct ListenPacketWithDestination: verify WriteTo FakeIP rejection, deadline recovery, and Close unblocking.
	pc, _, err := out.ListenPacketWithDestination(ctx, M.SocksaddrFrom(udpEcho.Addr(), udpEcho.Port()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pc.WriteTo([]byte("drop"), &net.UDPAddr{IP: fakeIP.AsSlice(), Port: int(udpEcho.Port())}); err == nil {
		t.Fatal("expected WriteTo FakeIP to be rejected")
	}
	if _, err := pc.WriteTo([]byte("drop"), &net.UDPAddr{IP: net.IPv4zero, Port: int(udpEcho.Port())}); err == nil {
		t.Fatal("expected WriteTo unspecified IP to be rejected")
	}

	// Read deadline expires without tearing down the association.
	if err := pc.SetReadDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pc.ReadFrom(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if err := pc.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := pc.WriteTo([]byte("after-timeout"), net.UDPAddrFromAddrPort(udpEcho)); err != nil {
		t.Fatal(err)
	}
	n, src, err := pc.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "after-timeout" || src.String() != udpEcho.String() {
		t.Fatalf("read after deadline reset failed: n=%d src=%v err=%v", n, src, err)
	}

	// Close must promptly unblock a blocked ReadFrom and be idempotent.
	readErr := make(chan error, 1)
	go func() {
		_, _, err := pc.ReadFrom(buf)
		readErr <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if err := pc.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := pc.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	select {
	case err := <-readErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("expected net.ErrClosed after Close, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not unblock ReadFrom")
	}
	if _, err := pc.WriteTo([]byte("after-close"), net.UDPAddrFromAddrPort(udpEcho)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("expected net.ErrClosed on WriteTo after Close, got %v", err)
	}
}

func TestInboundLifecycleAndShutdown(t *testing.T) {
	priv, _ := genKeyPair(t)
	ctx := context.Background()

	// auto mode: binds TCP + QUIC and releases both cleanly on scope close.
	port := freePort(t)
	_, logger := newTestLogger(t, "error", io.Discard)
	in, err := newInbound(ctx, nil, logger, "auto-in", inboundOptions{
		Listen:     "127.0.0.1",
		ListenPort: port,
		Dest:       "example.test",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatal(err)
	}
	scope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, scope); err != nil {
		t.Fatal(err)
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("scope.Close: %v", err)
	}
	rebindUDP, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)})
	if err != nil {
		t.Fatalf("UDP port not released after close: %v", err)
	}
	defer rebindUDP.Close()

	// When UDP port is already occupied: transport=udp fails Start, transport=auto warns and keeps TCP.
	udpOnly, err := newInbound(ctx, nil, logger, "udp-in", inboundOptions{
		Listen:     "127.0.0.1",
		ListenPort: port,
		Transport:  "udp",
		Dest:       "example.test",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatal(err)
	}
	udpScope := adapter.NewScope(ctx, logger)
	if err := udpOnly.Start(adapter.StartStateStart, udpScope); err == nil {
		_ = udpScope.Close()
		t.Fatal("expected transport=udp Start to fail when UDP port is busy")
	}

	var logBuf bytes.Buffer
	_, warnLogger := newTestLogger(t, "warn", &logBuf)
	autoFallback, err := newInbound(ctx, nil, warnLogger, "auto-fallback", inboundOptions{
		Listen:     "127.0.0.1",
		ListenPort: port,
		Transport:  "auto",
		Dest:       "example.test",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatal(err)
	}
	fbScope := adapter.NewScope(ctx, warnLogger)
	if err := autoFallback.Start(adapter.StartStateStart, fbScope); err != nil {
		t.Fatalf("expected transport=auto to continue with TCP only, got %v", err)
	}
	_ = fbScope.Close()
	if !strings.Contains(logBuf.String(), "continuing with TCP only") {
		t.Fatalf("expected TCP-only fallback warning, got %q", logBuf.String())
	}
}
