package sip

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/netip"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// transport is one SIP listener together with the client and dialog caches
// bound to it. The differences between UDP, TCP and TLS end in this file:
// the rest of the package picks a transport by name and uses it the same way.
type transport struct {
	name   string
	addr   netip.AddrPort // bound address
	public netip.AddrPort // advertised in Via, Contact and From

	contact       sip.ContactHeader        // sent in our requests and 2xx responses
	client        *sipgo.Client            // non-dialog requests (REGISTER)
	dialogs       *sipgo.DialogServerCache // calls we receive
	clientDialogs *sipgo.DialogClientCache // calls we place
	socket        socket
}

// socket is what differs between transports.
type socket struct {
	addr  netip.AddrPort
	serve func() error
	close func() error
	// clientOptions bind outgoing requests. UDP sends from the listening
	// socket; TCP and TLS dial (or reuse) a connection per peer.
	clientOptions []sipgo.ClientOption
	// traceName is the transport name sipgo uses when tracing: TLS is
	// traced as "TCP".
	traceName string
	// owns reports whether a traced socket is one of ours.
	owns func(laddr, raddr string) bool
	// ready reports whether serve has registered the socket with the SIP
	// stack; nil means it is ready once bound.
	ready func() bool
}

// listeners opens the socket of each supported transport.
var listeners = map[string]func(context.Context, *Server, TransportConfig) (socket, error){
	sipstage.TransportUDP: listenUDP,
	sipstage.TransportTCP: listenTCP,
	sipstage.TransportTLS: listenTLS,
}

func listenUDP(ctx context.Context, s *Server, cfg TransportConfig) (socket, error) {
	var lc net.ListenConfig
	conn, err := lc.ListenPacket(ctx, "udp", cfg.Listen)
	if err != nil {
		return socket{}, fmt.Errorf("sip: listen udp %s: %w", cfg.Listen, err)
	}
	laddr := conn.LocalAddr().String()
	pool := s.ua.TransportLayer().Pool(sipstage.TransportUDP)
	return socket{
		addr:          conn.LocalAddr().(*net.UDPAddr).AddrPort(),
		serve:         func() error { return s.srv.ServeUDP(conn) },
		close:         conn.Close,
		clientOptions: []sipgo.ClientOption{sipgo.WithClientConnectionAddr(laddr)},
		traceName:     "UDP",
		owns:          func(l, _ string) bool { return l == laddr },
		// Requests are sent from the listening socket, which the stack only
		// knows once serve has added it to the pool. Before that a client
		// would try to bind the same address itself and fail.
		ready: func() bool { return peekConn(pool, laddr) != nil },
	}, nil
}

func listenTCP(ctx context.Context, s *Server, cfg TransportConfig) (socket, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return socket{}, fmt.Errorf("sip: listen tcp %s: %w", cfg.Listen, err)
	}
	return streamSocket(s, ln, sipstage.TransportTCP, s.srv.ServeTCP), nil
}

func listenTLS(ctx context.Context, s *Server, cfg TransportConfig) (socket, error) {
	conf, err := cfg.serverTLS(s.log)
	if err != nil {
		return socket{}, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return socket{}, fmt.Errorf("sip: listen tls %s: %w", cfg.Listen, err)
	}
	return streamSocket(s, tls.NewListener(ln, conf), sipstage.TransportTLS, s.srv.ServeTLS), nil
}

// streamSocket describes a TCP or TLS listener. Its connections, accepted
// and dialed, live in sipgo's pool for the transport, keyed by peer address.
func streamSocket(s *Server, ln net.Listener, name string, serve func(net.Listener) error) socket {
	pool := s.ua.TransportLayer().Pool(name)
	return socket{
		addr:      ln.Addr().(*net.TCPAddr).AddrPort(),
		serve:     func() error { return serve(ln) },
		close:     ln.Close,
		traceName: "TCP",
		owns: func(laddr, raddr string) bool {
			c := peekConn(pool, raddr)
			return c != nil && c.LocalAddr().String() == laddr
		},
	}
}

// peekConn looks a connection up without keeping a reference: the pool's
// Get counts one, which must be given back.
func peekConn(pool *sip.ConnectionPool, addr string) sip.Connection {
	c := pool.Get(addr)
	if c != nil {
		_, _ = c.TryClose()
	}
	return c
}

// newTransport binds the client and dialog caches to a socket.
func (s *Server) newTransport(name string, sock socket) (*transport, error) {
	host := s.cfg.PublicIP
	if !host.IsValid() {
		host = sock.addr.Addr()
	}
	public := netip.AddrPortFrom(host, sock.addr.Port())
	opts := append([]sipgo.ClientOption{sipgo.WithClientLogger(s.log), sipgo.WithClientAddr(public.String())},
		sock.clientOptions...)
	client, err := sipgo.NewClient(s.ua, opts...)
	if err != nil {
		return nil, fmt.Errorf("sip: create %s client: %w", name, err)
	}
	contact := sip.ContactHeader{Address: sip.Uri{Scheme: "sip", Host: host.String(), Port: int(public.Port())}}
	if name != sipstage.TransportUDP {
		contact.Address.UriParams = sip.NewParams()
		contact.Address.UriParams.Add("transport", name)
	}
	return &transport{
		name:          name,
		addr:          sock.addr,
		public:        public,
		contact:       contact,
		client:        client,
		dialogs:       sipgo.NewDialogServerCache(client, contact),
		clientDialogs: sipgo.NewDialogClientCache(client, contact),
		socket:        sock,
	}, nil
}
