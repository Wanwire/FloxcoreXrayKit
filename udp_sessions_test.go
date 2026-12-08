package libxraygo

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	xraycorenet "github.com/xtls/xray-core/common/net"
	xraycoresession "github.com/xtls/xray-core/common/session"
	xraycoreserial "github.com/xtls/xray-core/infra/conf/serial"
)

const testUserID = "27848739-7e62-4138-9fd3-098a63964b6b"

func TestUDPSessionDialerKeepsOnlyTheConnectionsOfUDPSessions(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()

	vless := func(tag string, more string) string {
		return fmt.Sprintf(`{"tag": "%s", "protocol": "vless", "settings": {"vnext": [{"address": "127.0.0.1", "port": 443,
			"users": [{"id": "%s", "encryption": "none"}]}]}%s}`, tag, testUserID, more)
	}
	config, err := xraycoreserial.LoadJSONConfig(strings.NewReader(`{"outbounds": [` +
		vless("raw", "") + "," +
		// The servers give these settings: mux is off, so its XUDP setting has no effect
		vless("raw-mux-off", `, "mux": {"enabled": false, "concurrency": -1, "xudpConcurrency": 4, "xudpProxyUDP443": "allow"}`) + "," +
		vless("xhttp", `, "streamSettings": {"network": "xhttp", "xhttpSettings": {"path": "/"}}`) + "," +
		vless("mux", `, "mux": {"enabled": true}`) + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	dialer := &udpSessionDialer{connections: map[*udpSessionConn]struct{}{}}
	dialer.setOutbounds(config)

	server := xraycorenet.DestinationFromAddr(listener.Addr())
	udpTarget := xraycorenet.UDPDestination(xraycorenet.ParseAddress("10.255.0.1"), 53)
	tcpTarget := xraycorenet.TCPDestination(xraycorenet.ParseAddress("10.255.0.1"), 443)
	dial := func(tag string, target xraycorenet.Destination) bool {
		ctx := xraycoresession.ContextWithOutbounds(context.Background(),
			[]*xraycoresession.Outbound{{Tag: tag, Target: target}})
		conn, err := dialer.Dial(ctx, nil, server, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		_, kept := conn.(*udpSessionConn)
		return kept
	}

	if !dial("raw", udpTarget) {
		t.Error("the connection of a UDP session through a raw outbound is not kept")
	}
	if !dial("raw-mux-off", udpTarget) {
		t.Error("the connection of a UDP session through an outbound with mux off is not kept")
	}
	if dial("raw", tcpTarget) {
		t.Error("the connection of a TCP stream is kept")
	}
	if dial("xhttp", udpTarget) {
		t.Error("a pooled XHTTP connection is kept")
	}
	if dial("mux", udpTarget) {
		t.Error("a mux connection is kept")
	}
	if len(dialer.connections) != 2 {
		t.Fatalf("%d connections kept, expected 2", len(dialer.connections))
	}

	// A connection that got data a moment ago is not stale
	if closed := dialer.closeStale(time.Minute); closed != 0 {
		t.Fatalf("closed %d connections that are not stale", closed)
	}
	var kept []*udpSessionConn
	for conn := range dialer.connections {
		kept = append(kept, conn)
	}
	kept[0].lastRead.Store(time.Now().Add(-time.Minute).UnixNano())
	if closed := dialer.closeStale(time.Minute); closed != 1 {
		t.Fatalf("closed %d stale connections, expected 1", closed)
	}
	if _, err := kept[0].Read(make([]byte, 1)); err == nil {
		t.Error("the stale connection is still open")
	}
	// xray-core closes the connection after the failed read
	kept[0].Close()
	if _, still := dialer.connections[kept[1]]; !still || len(dialer.connections) != 1 {
		t.Fatalf("%d connections kept after the close, expected the one that is not stale", len(dialer.connections))
	}
}

func freePort(t *testing.T) int {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// socksUDPAssociation opens a UDP association with a SOCKS5 server, and
// returns the socket for the datagrams. The association lives until the test ends.
func socksUDPAssociation(t *testing.T, port int) *net.UDPConn {
	control, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { control.Close() })
	control.SetDeadline(time.Now().Add(5 * time.Second))

	reply := make([]byte, 10)
	control.Write([]byte{5, 1, 0})
	if _, err := control.Read(reply[:2]); err != nil || reply[1] != 0 {
		t.Fatalf("SOCKS5 greeting failed: %v %v", reply[:2], err)
	}
	control.Write([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0})
	if _, err := control.Read(reply); err != nil || reply[1] != 0 || reply[3] != 1 {
		t.Fatalf("SOCKS5 UDP associate failed: %v %v", reply, err)
	}
	relay := &net.UDPAddr{IP: net.IP(reply[4:8]), Port: int(binary.BigEndian.Uint16(reply[8:10]))}
	socket, err := net.DialUDP("udp", nil, relay)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { socket.Close() })
	return socket
}

func TestClosingAStaleUDPSessionConnectionStartsANewSession(t *testing.T) {
	echo, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		packet := make([]byte, 64)
		for {
			_, from, err := echo.ReadFromUDP(packet)
			if err != nil {
				return
			}
			echo.WriteToUDP([]byte("answer"), from)
		}
	}()
	echoPort := echo.LocalAddr().(*net.UDPAddr).Port

	socksPort, serverPort := freePort(t), freePort(t)
	config := fmt.Sprintf(`{
		"log": {"loglevel": "none"},
		"inbounds": [
			{"tag": "socks", "listen": "127.0.0.1", "port": %[1]d, "protocol": "socks",
				"settings": {"udp": true, "ip": "127.0.0.1"}},
			{"tag": "server", "listen": "127.0.0.1", "port": %[2]d, "protocol": "vless",
				"settings": {"clients": [{"id": "%[3]s"}], "decryption": "none"}}
		],
		"outbounds": [
			{"tag": "proxy", "protocol": "vless", "settings": {"vnext": [{"address": "127.0.0.1", "port": %[2]d,
				"users": [{"id": "%[3]s", "encryption": "none"}]}]},
				"mux": {"enabled": false, "concurrency": -1, "xudpConcurrency": 4, "xudpProxyUDP443": "allow"}},
			{"tag": "direct", "protocol": "freedom", "settings": {"finalRules": [{"action": "allow"}]}}
		],
		"routing": {"rules": [
			{"inboundTag": ["server"], "outboundTag": "direct"},
			{"inboundTag": ["socks"], "outboundTag": "proxy"}
		]}
	}`, socksPort, serverPort, testUserID)

	handler := &fakeCallbackHandler{}
	controller := NewXrayCoreController(handler)
	controller.Start(config)
	if !controller.IsRunning {
		t.Fatalf("xray-core did not start: %s", handler.startFailure)
	}
	defer controller.Stop()

	socket := socksUDPAssociation(t, socksPort)
	datagram := []byte{0, 0, 0, 1, 127, 0, 0, 1, byte(echoPort >> 8), byte(echoPort), '?'}
	answered := func() bool {
		answer := make([]byte, 64)
		socket.Write(datagram)
		socket.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, err := socket.Read(answer)
		return err == nil && n > 10 && string(answer[10:n]) == "answer"
	}
	// The connection of the session; the test has one session
	connection := func() *udpSessionConn {
		udpSessions.access.Lock()
		defer udpSessions.access.Unlock()
		if kept := len(udpSessions.connections); kept != 1 {
			t.Fatalf("%d session connections kept, expected 1", kept)
		}
		for conn := range udpSessions.connections {
			return conn
		}
		return nil
	}

	if !answered() {
		t.Fatal("no answer through the session")
	}
	first := connection()

	// The session got an answer a moment ago: it is not stale
	if closed := controller.CloseStaleUDPSessions(); closed != 0 {
		t.Fatalf("closed %d session connections that are not stale", closed)
	}
	if !answered() || connection() != first {
		t.Fatal("the session did not stay as it was")
	}

	// As after a long sleep: no data from the server for the limit
	first.lastRead.Store(time.Now().Add(-udpSessionIdleLimit).UnixNano())
	if description := controller.RefreshConnections(); !strings.Contains(description, "closed 1 stale UDP session connections") {
		t.Fatalf("unexpected description: %s", description)
	}

	// xray-core needs a moment to end the session; a packet in that moment is lost
	again := false
	for try := 0; try < 10 && !again; try++ {
		again = answered()
	}
	if !again {
		t.Fatal("no answer after the refresh")
	}
	if connection() == first {
		t.Fatal("the answer came through the old connection")
	}
}
