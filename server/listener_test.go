package server

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/endpoint"
	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

func TestForwardedNetherNetCandidate(t *testing.T) {
	const (
		hostV6 = "a=candidate:1 1 udp 2122260223 fd00::1 19132 typ host\r\n"
		hostV4 = "a=candidate:2 1 udp 2122260223 192.168.1.5 19132 typ host generation 0 ufrag example\r\n"
		answer = "v=0\r\n" + hostV6 + hostV4 + "a=ice-ufrag:example\r\n"
	)
	signaling := forwardedNetherNetSignaling{
		public: netip.MustParseAddrPort("203.0.113.10:22377"),
		local:  19132,
	}
	got := signaling.addCandidate(answer)
	if !strings.Contains(got, hostV6+hostV4) {
		t.Fatalf("LAN candidates were changed: %q", got)
	}
	if !strings.Contains(got, "203.0.113.10 22377 typ srflx raddr 192.168.1.5 rport 19132 generation 0 ufrag example\r\n") {
		t.Fatalf("forwarded candidate missing: %q", got)
	}
	if got := signaling.addCandidate(hostV6); got != hostV6 {
		t.Fatalf("IPv6 candidate cannot be the base of an IPv4 forward: %q", got)
	}
}

func TestNetherNetConnectsThroughUDPForward(t *testing.T) {
	newSocket := func() *net.UDPConn {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	newAPI := func(conn net.PacketConn) *webrtc.API {
		mux := ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: conn})
		t.Cleanup(func() { _ = mux.Close() })
		settings := webrtc.SettingEngine{}
		settings.SetIncludeLoopbackCandidate(true)
		settings.SetICEUDPMux(mux)
		return webrtc.NewAPI(webrtc.WithSettingEngine(settings))
	}

	local, forward, client := newSocket(), newSocket(), newSocket()
	localAddr := local.LocalAddr().(*net.UDPAddr).AddrPort()
	forwardAddr := forward.LocalAddr().(*net.UDPAddr).AddrPort()
	clientAddr := client.LocalAddr().(*net.UDPAddr).AddrPort()
	go func() {
		packet := make([]byte, 65535)
		for {
			n, from, err := forward.ReadFromUDPAddrPort(packet)
			if err != nil {
				return
			}
			switch from {
			case clientAddr:
				_, _ = forward.WriteToUDPAddrPort(packet[:n], localAddr)
			case localAddr:
				_, _ = forward.WriteToUDPAddrPort(packet[:n], clientAddr)
			}
		}
	}()

	handler := endpoint.HandlerConfig{}.New()
	signaling := forwardedNetherNetSignaling{handler, forwardAddr, localAddr.Port()}
	listener, err := (nethernet.ListenConfig{API: newAPI(local), AllowAnonymous: true}).Listen(signaling)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dialer := nethernet.Dialer{API: newAPI(forwardOnlyUDP{client, forwardAddr})}
	conn, err := dialer.DialContext(ctx, httpServer.URL, endpoint.NewClient())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	received := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			received <- err
			return
		}
		defer peer.Close()
		if deadline, ok := ctx.Deadline(); ok {
			_ = peer.SetReadDeadline(deadline)
		}
		packet, err := peer.(*nethernet.Conn).ReadPacket()
		if err == nil && string(packet) != "hello" {
			err = fmt.Errorf("received %q, want hello", packet)
		}
		received <- err
	}()
	select {
	case err := <-received:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// Treat the direct LAN path as unreachable from the test client.
type forwardOnlyUDP struct {
	*net.UDPConn
	forward netip.AddrPort
}

func (c forwardOnlyUDP) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.UDPConn.ReadFrom(b)
		if err != nil || addr.(*net.UDPAddr).AddrPort() == c.forward {
			return n, addr, err
		}
	}
}
