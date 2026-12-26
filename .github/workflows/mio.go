package mio

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apernet/quic-go"
	"github.com/orgmio/mio/v2/client"
	"github.com/orgmio/mio/v2/command"
	"github.com/orgmio/mio/v2/protocol"
	"github.com/orgmio/mio/v2/server"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/spf13/cobra"
)

const protocolType = "mio"

func RegisterCommand(root *cobra.Command) {
	mio := &cobra.Command{
		Use:   protocolType,
		Short: "Mio utilities",
	}
	mio.AddCommand(command.Keygen(), &cobra.Command{
		Use:   "version",
		Short: "Print embedded Mio and protocol versions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "mio version %s\nProtocol version: %s\n", command.Version, command.ProtocolVersion)
			return err
		},
	})
	root.AddCommand(mio)
}

func normalizeTransport(s string) (string, error) {
	if s == "" {
		return "auto", nil
	}
	switch s {
	case "auto", "tcp", "udp":
		return s, nil
	default:
		return "", errors.New("mio transport must be auto, tcp or udp")
	}
}

func validHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 || strings.Trim(host, "0123456789.") == "" {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

type inboundOptions struct {
	Listen     string  `json:"listen,omitempty"`
	ListenPort uint16  `json:"listen_port"`
	Transport  string  `json:"transport,omitempty"`
	Dest       string  `json:"dest"`
	DestPort   *uint16 `json:"dest_port,omitempty"`
	PrivateKey string  `json:"private_key"`
}

type mioInbound struct {
	inbound.Adapter
	listenAddr string
	dest       string
	destAddr   string
	transport  string
	protoSrv   *protocol.Server
	tlsConf    *tls.Config
	privateKey string
	certHash   []byte
	logger     log.ContextLogger
}

func RegisterInbound(registry *inbound.Registry) {
	inbound.Register[inboundOptions](registry, protocolType, newInbound)
}

func newInbound(ctx context.Context, _ adapter.Router, logger log.ContextLogger, tag string, options inboundOptions) (adapter.Inbound, error) {
	if options.Listen != "" {
		if _, err := netip.ParseAddr(options.Listen); err != nil {
			return nil, errors.New("mio listen must be an IP address")
		}
	}
	if options.ListenPort == 0 {
		return nil, errors.New("mio listen_port must be 1-65535")
	}
	if !validHost(options.Dest) {
		return nil, errors.New("mio dest must be a hostname or IP address")
	}
	transport, err := normalizeTransport(options.Transport)
	if err != nil {
		return nil, err
	}
	destPort := options.ListenPort
	if options.DestPort != nil {
		destPort = *options.DestPort
	}
	if destPort == 0 {
		return nil, errors.New("mio dest_port must be 1-65535")
	}
	var protoSrv *protocol.Server
	if transport == "auto" || transport == "tcp" {
		protoSrv, err = protocol.NewServer(options.PrivateKey, func(sctx context.Context, c *protocol.Conn) error {
			return protocol.ServeH2(sctx, c.Tunnel(nil), nil)
		})
		if err != nil {
			return nil, err
		}
		protoSrv.SetDest(options.Dest)
	}
	var tlsConf *tls.Config
	var certHash []byte
	if transport == "auto" || transport == "udp" {
		tlsConf, err = protocol.QUICServerTLS(options.PrivateKey, options.Dest)
		if err != nil {
			return nil, err
		}
		certHash, err = protocol.QUICServerCertHash(tlsConf)
		if err != nil {
			return nil, err
		}
	}
	return &mioInbound{
		Adapter:    inbound.NewAdapter(protocolType, tag),
		listenAddr: net.JoinHostPort(options.Listen, strconv.Itoa(int(options.ListenPort))),
		dest:       options.Dest,
		destAddr:   net.JoinHostPort(options.Dest, strconv.Itoa(int(destPort))),
		transport:  transport,
		protoSrv:   protoSrv,
		tlsConf:    tlsConf,
		privateKey: options.PrivateKey,
		certHash:   certHash,
		logger:     logger,
	}, nil
}

func (h *mioInbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	ctx, cancel := context.WithCancel(h.logContext(scope.Context()))
	var quicPC net.PacketConn
	var quicTr *quic.Transport
	var quicLn *quic.Listener
	if h.tlsConf != nil {
		pc, err := net.ListenPacket("udp", h.listenAddr)
		if err == nil {
			tr := &quic.Transport{Conn: pc, ConnContext: func(ctx context.Context, _ *quic.ClientInfo) (context.Context, error) {
				return h.logContext(ctx), nil
			}}
			ln, lerr := tr.Listen(h.tlsConf, protocol.DefaultQUICConfig())
			if lerr != nil {
				_ = tr.Close()
				_ = pc.Close()
				err = lerr
			} else {
				quicPC, quicTr, quicLn = pc, tr, ln
			}
		}
		if err != nil {
			if h.transport == "auto" {
				h.logger.WarnContext(ctx, "mio UDP inbound unavailable, continuing with TCP only: ", err)
			} else {
				cancel()
				return err
			}
		}
	}
	var wg sync.WaitGroup
	if h.protoSrv != nil {
		h.logger.InfoContext(ctx, "mio TCP inbound listening at ", h.listenAddr)
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := server.Listen(ctx, h.listenAddr, h.destAddr, func() server.Session {
				return h.protoSrv.Session()
			})
			if err != nil && ctx.Err() == nil {
				h.logger.ErrorContext(ctx, "serve mio tcp: ", err)
			}
		}()
	}
	if quicLn != nil {
		h.logger.InfoContext(ctx, "mio QUIC inbound listening at ", h.listenAddr)
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := server.ServeQUIC(ctx, quicLn, h.dest, h.destAddr, h.privateKey, h.certHash, nil)
			if err != nil && ctx.Err() == nil {
				if h.transport == "auto" {
					h.logger.WarnContext(ctx, "mio QUIC inbound stopped, continuing with TCP only: ", err)
				} else {
					h.logger.ErrorContext(ctx, "serve mio quic: ", err)
				}
			}
		}()
	}
	scope.Add(func() error {
		cancel()
		wg.Wait()
		if quicTr != nil {
			return errors.Join(quicTr.Close(), quicPC.Close())
		}
		return nil
	})
	return nil
}

type outboundOptions struct {
	option.ServerOptions
	PortRange string `json:"port_range,omitempty"`
	JumpTime  string `json:"jump_time,omitempty"`
	Transport string `json:"transport,omitempty"`
	Dest      string `json:"dest"`
	PublicKey string `json:"public_key"`
}

type mioOutbound struct {
	outbound.Adapter
	router       *client.Router
	dns          adapter.DNSRouter
	dnsTransport adapter.DNSTransportManager
}

func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register[outboundOptions](registry, protocolType, newOutbound)
}

func newOutbound(ctx context.Context, _ adapter.Router, logger log.ContextLogger, tag string, options outboundOptions) (adapter.Outbound, error) {
	if !validHost(options.Server) {
		return nil, errors.New("mio server must be a hostname or IP address")
	}
	if options.ServerPort == 0 {
		return nil, errors.New("mio server_port must be 1-65535")
	}
	if !validHost(options.Dest) {
		return nil, errors.New("mio dest must be a hostname or IP address")
	}
	transport, err := normalizeTransport(options.Transport)
	if err != nil {
		return nil, err
	}
	jump, err := protocol.ParsePortJump(options.PortRange, options.JumpTime)
	if err != nil {
		return nil, err
	}
	if _, err := protocol.NewClient(options.PublicKey); err != nil {
		return nil, err
	}
	router, err := client.NewRouter(client.RouterConfig{
		Logger:    routerLogger{logger},
		Transport: transport,
		Server:    net.JoinHostPort(options.Server, strconv.Itoa(int(options.ServerPort))),
		PortJump:  jump,
		Dest:      options.Dest,
		PublicKey: options.PublicKey,
	})
	if err != nil {
		return nil, err
	}
	return &mioOutbound{
		Adapter:      outbound.NewAdapter(protocolType, tag, []string{N.NetworkTCP, N.NetworkUDP}, nil),
		router:       router,
		dns:          service.FromContext[adapter.DNSRouter](ctx),
		dnsTransport: service.FromContext[adapter.DNSTransportManager](ctx),
	}, nil
}

func (h *mioOutbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage == adapter.StartStateInitialize {
		scope.Add(h.router.Close)
	}
	return nil
}

func (h *mioOutbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		return h.router.DialTCP(ctx, destination.String())
	case N.NetworkUDP:
		conn, ip, err := h.ListenPacketWithDestination(ctx, destination)
		if err != nil {
			return nil, err
		}
		return bufio.NewBindPacketConn(conn, M.SocksaddrFrom(ip, destination.Port)), nil
	default:
		return nil, N.ErrUnknownNetwork
	}
}

func (h *mioOutbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	conn, ip, err := h.ListenPacketWithDestination(ctx, destination)
	if err != nil {
		return nil, err
	}
	if destination.IsDomain() {
		return bufio.NewNATPacketConn(bufio.NewPacketConn(conn), M.SocksaddrFrom(ip, destination.Port), destination), nil
	}
	return conn, nil
}

func (h *mioOutbound) ListenPacketWithDestination(ctx context.Context, destination M.Socksaddr) (net.PacketConn, netip.Addr, error) {
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = h.Tag()
	metadata.Destination = destination
	ip, err := h.resolveUDP(ctx, destination)
	if err != nil {
		return nil, netip.Addr{}, err
	}
	assoc, err := h.router.OpenUDP(ctx)
	if err != nil {
		return nil, netip.Addr{}, err
	}
	return newPacketConn(assoc, h.realUDPAddress), ip, nil
}

func (h *mioOutbound) resolveUDP(ctx context.Context, destination M.Socksaddr) (netip.Addr, error) {
	if destination.Port == 0 {
		return netip.Addr{}, errors.New("mio UDP requires a destination port")
	}
	if !destination.IsDomain() {
		if h.realUDPAddress(destination.Addr) {
			return destination.Addr.Unmap(), nil
		}
		return netip.Addr{}, errors.New("mio UDP requires a real destination IP")
	}
	if h.dns == nil {
		return netip.Addr{}, errors.New("mio UDP requires the sing-box DNS router for domains")
	}
	ips, err := h.dns.Lookup(ctx, destination.Fqdn, adapter.DNSQueryOptions{})
	if err != nil {
		return netip.Addr{}, err
	}
	for _, ip := range ips {
		if h.realUDPAddress(ip) {
			return ip.Unmap(), nil
		}
	}
	return netip.Addr{}, errors.New("mio UDP target has no real IP")
}

func (h *mioOutbound) realUDPAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsUnspecified() || ip.Zone() != "" {
		return false
	}
	if h.dnsTransport != nil {
		if fake := h.dnsTransport.FakeIP(); fake != nil && fake.Store().Contains(ip) {
			return false
		}
	}
	return true
}

type mioPacket struct {
	data []byte
	src  netip.AddrPort
	err  error
}

type mioPacketConn struct {
	assoc         client.Association
	realIP        func(netip.Addr) bool
	rx            chan mioPacket
	closed        chan struct{}
	readOnce      sync.Once
	closeOnce     sync.Once
	closeErr      error
	readDeadline  packetDeadline
	writeDeadline packetDeadline
}

func newPacketConn(assoc client.Association, realIP func(netip.Addr) bool) *mioPacketConn {
	return &mioPacketConn{
		assoc:  assoc,
		realIP: realIP,
		rx:     make(chan mioPacket, 16),
		closed: make(chan struct{}),
	}
}

func (c *mioPacketConn) readLoop() {
	defer close(c.rx)
	buf := make([]byte, 65535)
	for {
		n, src, err := c.assoc.Receive(buf)
		if err != nil {
			select {
			case c.rx <- mioPacket{err: err}:
			case <-c.closed:
			}
			return
		}
		data := make([]byte, n)
		copy(data, buf[:n])
		select {
		case c.rx <- mioPacket{data: data, src: src}:
		case <-c.closed:
			return
		}
	}
}

func (c *mioPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		expired := c.readDeadline.wait()
		if err := c.check(expired); err != nil {
			return 0, nil, err
		}
		c.readOnce.Do(func() { go c.readLoop() })
		select {
		case <-c.closed:
			return 0, nil, net.ErrClosed
		case <-expired:
			return 0, nil, os.ErrDeadlineExceeded
		case pkt, ok := <-c.rx:
			if !ok {
				return 0, nil, net.ErrClosed
			}
			if pkt.err != nil {
				return 0, nil, pkt.err
			}
			if !pkt.src.IsValid() || pkt.src.Port() == 0 {
				continue
			}
			ap := netip.AddrPortFrom(pkt.src.Addr().Unmap(), pkt.src.Port())
			return copy(p, pkt.data), net.UDPAddrFromAddrPort(ap), nil
		}
	}
}

func (c *mioPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	expired := c.writeDeadline.wait()
	if err := c.check(expired); err != nil {
		return 0, err
	}
	if addr == nil {
		return 0, errors.New("mio UDP packet requires a real destination IP")
	}
	dst := M.SocksaddrFromNet(addr)
	if dst.Port == 0 || !c.realIP(dst.Addr) {
		return 0, errors.New("mio UDP packet requires a real destination IP")
	}
	target := netip.AddrPortFrom(dst.Addr.Unmap(), dst.Port)
	if err := c.assoc.Send(target.String(), p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *mioPacketConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.readDeadline.set(time.Time{})
		c.writeDeadline.set(time.Time{})
		c.closeErr = c.assoc.Close()
	})
	return c.closeErr
}

func (*mioPacketConn) LocalAddr() net.Addr { return &net.UDPAddr{IP: net.IPv4zero} }

func (c *mioPacketConn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

func (c *mioPacketConn) SetReadDeadline(t time.Time) error {
	return c.setDeadline(&c.readDeadline, t)
}

func (c *mioPacketConn) SetWriteDeadline(t time.Time) error {
	return c.setDeadline(&c.writeDeadline, t)
}

func (c *mioPacketConn) setDeadline(d *packetDeadline, t time.Time) error {
	d.set(t)
	if err := c.check(nil); err != nil {
		d.set(time.Time{})
		return err
	}
	return nil
}

func (c *mioPacketConn) check(expired <-chan struct{}) error {
	select {
	case <-c.closed:
		return net.ErrClosed
	case <-expired:
		return os.ErrDeadlineExceeded
	default:
		return nil
	}
}

type packetDeadline struct {
	mu      sync.Mutex
	timer   *time.Timer
	expired chan struct{}
}

func (d *packetDeadline) wait() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.expired == nil {
		d.expired = make(chan struct{})
	}
	return d.expired
}

func (d *packetDeadline) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil {
		if !d.timer.Stop() {
			<-d.expired
		}
		d.timer = nil
	}
	select {
	case <-d.expired:
		d.expired = nil
	default:
	}
	if t.IsZero() {
		return
	}
	if d.expired == nil {
		d.expired = make(chan struct{})
	}
	ch := d.expired
	if delay := time.Until(t); delay > 0 {
		d.timer = time.AfterFunc(delay, func() { close(ch) })
	} else {
		close(ch)
	}
}

func (h *mioInbound) logContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, server.LogKey{}, func(format string, args ...any) {
		h.logger.WarnContext(ctx, fmt.Sprintf(format, args...))
	})
}

type routerLogger struct{ log.ContextLogger }

func (l routerLogger) Info(msg string, args ...any) {
	l.ContextLogger.Info(logMessage(msg, args))
}

func (l routerLogger) Warn(msg string, args ...any) {
	l.ContextLogger.Warn(logMessage(msg, args))
}

func logMessage(msg string, args []any) string {
	var b strings.Builder
	b.WriteString(msg)
	for len(args) >= 2 {
		fmt.Fprintf(&b, " %v=%v", args[0], args[1])
		args = args[2:]
	}
	return b.String()
}
