package libxraygo

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	xraycoreproxyman "github.com/xtls/xray-core/app/proxyman"
	xraycorenet "github.com/xtls/xray-core/common/net"
	xraycoresession "github.com/xtls/xray-core/common/session"
	xraycore "github.com/xtls/xray-core/core"
	xraycoreinternet "github.com/xtls/xray-core/transport/internet"
)

// xray-core ends a UDP session 1 to 2 minutes after the last answer, and the
// servers end the relay of a session after 5 minutes without traffic. The
// timer of xray-core does not run while the device sleeps, so after a long
// sleep xray-core keeps a session that the server ended. The connection does
// not tell: the close of the server came while the device slept. The packets
// of the session then get no answer until the timer ends the session.
//
// CloseStaleUDPSessions ends these sessions. An outbound with a raw transport
// and without mux opens one connection for each UDP session, so the dialer
// below keeps these connections, with the time of the last data from the
// server on the clock that also runs during sleep. To close a connection
// ends its session, and the next packet opens a new session.

// The time without data from the server after which a session connection is
// stale: the longest time that xray-core keeps a session without an answer
// on a device that does not sleep.
const udpSessionIdleLimit = 2 * time.Minute

// CloseStaleUDPSessions closes the connections of the UDP sessions that got
// no data from the server for 2 minutes, and returns their number. Such a
// session starts again with its next packet. Call it when the device wakes
// up: it is quick, and it leaves a session alone that got data a moment ago.
func (controller *XrayCoreController) CloseStaleUDPSessions() int {
	return udpSessions.closeStale(udpSessionIdleLimit)
}

var udpSessions = &udpSessionDialer{connections: map[*udpSessionConn]struct{}{}}

func init() {
	xraycoreinternet.UseAlternativeSystemDialer(udpSessions)
}

// udpSessionDialer dials as the dialer of xray-core does, and keeps the
// connections that carry one UDP session.
type udpSessionDialer struct {
	system xraycoreinternet.DefaultSystemDialer

	access sync.Mutex
	// The tags of the outbounds that open one connection for each session
	outbounds   map[string]bool
	connections map[*udpSessionConn]struct{}
}

type udpSessionConn struct {
	xraycorenet.Conn
	dialer *udpSessionDialer
	// Wall clock time in ns: this clock also runs while the device sleeps
	lastRead atomic.Int64
}

func (c *udpSessionConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.lastRead.Store(time.Now().UnixNano())
	}
	return n, err
}

func (c *udpSessionConn) Close() error {
	c.dialer.access.Lock()
	delete(c.dialer.connections, c)
	c.dialer.access.Unlock()
	return c.Conn.Close()
}

func (d *udpSessionDialer) Dial(ctx context.Context, source xraycorenet.Address, destination xraycorenet.Destination, sockopt *xraycoreinternet.SocketConfig) (xraycorenet.Conn, error) {
	conn, err := d.system.Dial(ctx, source, destination, sockopt)
	if err != nil || destination.Network != xraycorenet.Network_TCP {
		return conn, err
	}
	outbounds := xraycoresession.OutboundsFromContext(ctx)
	if len(outbounds) == 0 {
		return conn, nil
	}
	outbound := outbounds[len(outbounds)-1]
	if outbound.Target.Network != xraycorenet.Network_UDP {
		return conn, nil
	}

	d.access.Lock()
	defer d.access.Unlock()
	if !d.outbounds[outbound.Tag] {
		return conn, nil
	}
	session := &udpSessionConn{Conn: conn, dialer: d}
	session.lastRead.Store(time.Now().UnixNano())
	d.connections[session] = struct{}{}
	return session, nil
}

func (d *udpSessionDialer) DestIpAddress() xraycorenet.IP {
	return d.system.DestIpAddress()
}

// setOutbounds finds the outbounds of the configuration that open one
// connection for each UDP session.
func (d *udpSessionDialer) setOutbounds(config *xraycore.Config) {
	outbounds := map[string]bool{}
	for _, outbound := range config.Outbound {
		sender := &xraycoreproxyman.SenderConfig{}
		if outbound.SenderSettings != nil {
			instance, err := outbound.SenderSettings.GetInstance()
			if err != nil {
				continue
			}
			var ok bool
			if sender, ok = instance.(*xraycoreproxyman.SenderConfig); !ok {
				continue
			}
		}
		// xray-core uses the mux settings, also the ones of XUDP, only when mux is enabled
		if sender.MultiplexSettings.GetEnabled() {
			continue
		}
		if sender.StreamSettings.GetEffectiveProtocol() == "tcp" {
			outbounds[outbound.Tag] = true
		}
	}

	d.access.Lock()
	d.outbounds = outbounds
	d.access.Unlock()
}

// closeStale closes the session connections that got no data from the server
// for the limit or longer, and returns their number.
func (d *udpSessionDialer) closeStale(limit time.Duration) int {
	latest := time.Now().Add(-limit).UnixNano()
	var stale []*udpSessionConn

	d.access.Lock()
	for conn := range d.connections {
		if conn.lastRead.Load() <= latest {
			stale = append(stale, conn)
		}
	}
	d.access.Unlock()

	// xray-core then gets an error from its read, and closes the session
	for _, conn := range stale {
		conn.Conn.Close()
	}
	return len(stale)
}
