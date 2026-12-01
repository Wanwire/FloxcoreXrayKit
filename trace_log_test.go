package libxraygo

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	xraycorectx "github.com/xtls/xray-core/common/ctx"
	xraycoreerrors "github.com/xtls/xray-core/common/errors"
	xraycorecommonlog "github.com/xtls/xray-core/common/log"
)

// fakeLogInstance stands for the log instance of xray-core: it has the level
// of the configuration and gets each message that traceLog passes on.
type fakeLogInstance struct {
	level xraycorecommonlog.Severity
	mu    sync.Mutex
	got   []string
}

func (f *fakeLogInstance) Handle(msg xraycorecommonlog.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, msg.String())
}

func (f *fakeLogInstance) Severity() xraycorecommonlog.Severity { return f.level }

func general(severity xraycorecommonlog.Severity, text string) xraycorecommonlog.Message {
	return &xraycorecommonlog.GeneralMessage{Severity: severity, Content: text}
}

// newTraceLog gives a traceLog in front of a log instance with the level
// warning, and the path of its file in a new directory.
func newTraceLog(t *testing.T) (*traceLog, *fakeLogInstance, string) {
	instance := &fakeLogInstance{level: xraycorecommonlog.Severity_Warning}
	var handler xraycorecommonlog.Handler = instance
	trace := &traceLog{}
	trace.inner.Store(&handler)
	t.Cleanup(trace.stop)
	return trace, instance, filepath.Join(t.TempDir(), "xray.log")
}

// cutCounters gives the four lines of the counters of the trace log.
func cutCounters(counters string) (counts, lastClue, destination, outbound string) {
	lines := strings.SplitN(counters, "\n", 4)
	return lines[0], lines[1], lines[2], lines[3]
}

func readLines(t *testing.T, path string) []string {
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(content) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
}

func TestTraceLogCopiesAllMessagesWhileItRuns(t *testing.T) {
	trace, instance, path := newTraceLog(t)

	// Without a trace, xray-core makes messages up to the level of the
	// configuration, and they go to the log instance only
	if got := trace.Severity(); got != xraycorecommonlog.Severity_Warning {
		t.Errorf("level without a trace: %v, want warning", got)
	}
	trace.Handle(general(xraycorecommonlog.Severity_Warning, "before"))

	if err := trace.start(path, 0, 0); err != nil {
		t.Fatal(err)
	}
	if got := trace.Severity(); got != xraycorecommonlog.Severity_Debug {
		t.Errorf("level during a trace: %v, want debug", got)
	}
	if !xraycorecommonlog.DNSLogEnabled() {
		t.Error("the DNS log is off during a trace")
	}
	trace.Handle(general(xraycorecommonlog.Severity_Debug, "app/dispatcher: a debug message"))
	trace.Handle(&xraycorecommonlog.AccessMessage{From: "tcp:[::1]:50000", To: "tcp:example.com:443",
		Status: xraycorecommonlog.AccessAccepted, Detour: "socks -> proxy"})
	trace.Handle(&xraycorecommonlog.DNSLog{Server: "udp:10.255.0.1:53", Domain: "example.com",
		Status: xraycorecommonlog.DNSQueried, Elapsed: 20 * time.Millisecond})
	trace.Handle(general(xraycorecommonlog.Severity_Debug, "transport/internet/udp: dispatch request to: udp:1.2.3.4:53"))
	trace.stop()

	if got := trace.Severity(); got != xraycorecommonlog.Severity_Warning {
		t.Errorf("level after a trace: %v, want warning", got)
	}
	if xraycorecommonlog.DNSLogEnabled() {
		t.Error("the DNS log is on after a trace")
	}
	trace.Handle(general(xraycorecommonlog.Severity_Warning, "after"))

	lines := readLines(t, path)
	want := []string{
		"[Debug] app/dispatcher: a debug message",
		"from tcp:[::1]:50000 accepted tcp:example.com:443 [socks -> proxy]",
		"udp:10.255.0.1:53 got answer: example.com -> [] 20ms",
	}
	if len(lines) != len(want) {
		t.Fatalf("lines in the file: %q, want %d lines", lines, len(want))
	}
	stamp := regexp.MustCompile(`^\d\d:\d\d:\d\d\.\d\d\d `)
	for i, line := range lines {
		if !stamp.MatchString(line) || line[len("15:04:05.000 "):] != want[i] {
			t.Errorf("line %d: %q, want the time of day and %q", i, line, want[i])
		}
	}

	// The log instance gets every message; it applies the level of the
	// configuration itself
	if len(instance.got) != 6 {
		t.Errorf("the log instance got %d messages, want 6: %q", len(instance.got), instance.got)
	}
	if got := trace.counters(); !strings.HasPrefix(got, "dial=0,") || !strings.Contains(got, ",lines=3,skipped=1,lost=0\n") {
		t.Errorf("counters: %q", got)
	}
}

func TestTraceLogCountsClues(t *testing.T) {
	trace, _, path := newTraceLog(t)
	if err := trace.start(path, 0, 0); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{
		"[1] app/proxyman/outbound: failed to process outbound traffic > proxy/vless/outbound: failed to find an available destination > common/retry: [dial tcp 192.0.2.1:443: i/o timeout]",
		"[2] proxy/freedom: failed to open connection to tcp:192.0.2.2:443 > dial tcp 192.0.2.2:443: connect: connection refused",
		"[3] app/proxyman/outbound: failed to process outbound traffic > read tcp 10.0.0.2:50000->192.0.2.1:443: read: connection reset by peer",
		"[4] transport/internet/tcp: failed to dial to dest > dial tcp 192.0.2.1:443: connect: network is unreachable",
		"[5] transport/internet/reality: REALITY: received real certificate (potential MITM or redirection)",
		"app/observatory/liveness: liveness: proxy-a tcp:example.com:443 got no reply in 5s",
		"app/observatory/liveness: liveness: proxy-a tcp:example.com:443 ended after 2s without a reply",
		"app/observatory/liveness: liveness: proxy-a tcp:example.com:443 replied after 80ms",
		"app/observatory/liveness: liveness: 3 connections in a row through proxy-a got no reply, but another got one 1s ago; not passing it over yet",
		"app/observatory/liveness: liveness: 3 connections in a row through proxy-a got no reply; passing it over until its next health check",
		"[6] app/dispatcher: failed to pick route for tcp:example.com:443 > app/router: balancing strategy returns empty tag",
	} {
		trace.Handle(general(xraycorecommonlog.Severity_Info, text))
	}
	trace.Handle(&xraycorecommonlog.DNSLog{Server: "udp:10.255.0.1:53", Domain: "example.com",
		Status: xraycorecommonlog.DNSNoReply, Error: errors.New("timeout")})

	counters, last, _, _ := cutCounters(trace.counters())
	if want := "dial=3,timeout=1,reset=1,refused=1,unreachable=1,handshake=1,noreply=2,demoted=1,noroute=1,dnsnoreply=1,lines=12,skipped=0,lost=0"; counters != want {
		t.Errorf("counters:\n got %s\nwant %s", counters, want)
	}
	if !strings.HasSuffix(last, " udp:10.255.0.1:53 no reply: example.com -> [] <timeout>") {
		t.Errorf("the last clue: %q", last)
	}

	// A new trace starts at zero
	if err := trace.start(path, 0, 0); err != nil {
		t.Fatal(err)
	}
	if got := trace.counters(); got != "dial=0,timeout=0,reset=0,refused=0,unreachable=0,handshake=0,noreply=0,demoted=0,noroute=0,dnsnoreply=0,lines=0,skipped=0,lost=0\n\n\n" {
		t.Errorf("counters of a new trace: %q", got)
	}
}

// Lines from an iPhone during browsing, 2026-12-01: apps reset their
// connections to the HTTP inbound of xray-core all the time.
func TestTraceLogDoesNotCountTheEndOfAConnectionOfAnApp(t *testing.T) {
	trace, _, path := newTraceLog(t)
	if err := trace.start(path, 0, 0); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{
		"[1] app/proxyman/outbound: failed to process outbound traffic > proxy/vless/outbound: connection ends > proxy/vless/outbound: failed to transfer request payload > read tcp [::1]:15005->[::1]:51426: read: connection reset by peer",
		"[2] app/proxyman/outbound: failed to process outbound traffic > proxy/freedom: connection ends > proxy/freedom: failed to process request > read tcp 127.0.0.1:15006->127.0.0.1:51500: read: connection reset by peer",
		// With connection sharing, a device on the local network
		"[3] app/proxyman/outbound: failed to process outbound traffic > proxy/vless/outbound: connection ends > proxy/vless/outbound: failed to transfer request payload > read tcp 192.168.2.31:15005->192.168.2.50:50123: i/o timeout",
		"[4] app/proxyman/outbound: failed to process outbound traffic > proxy/vless/outbound: connection ends > proxy/vless/outbound: failed to transfer request payload > read tcp [fe80::1%en0]:15005->[fe80::2%en0]:50123: read: connection reset by peer",
	} {
		trace.Handle(general(xraycorecommonlog.Severity_Info, text))
	}
	counters, last, _, _ := cutCounters(trace.counters())
	if !strings.HasPrefix(counters, "dial=0,timeout=0,reset=0,refused=0,") || !strings.Contains(counters, ",lines=4,") || last != "" {
		t.Errorf("counters: %s, last clue: %q", counters, last)
	}

	// The same errors on a connection to a server count
	for _, text := range []string{
		"[5] app/proxyman/outbound: failed to process outbound traffic > proxy/vless/outbound: connection ends > proxy/vless/outbound: failed to transfer response payload > read tcp 192.168.2.31:51000->45.58.147.213:443: read: connection reset by peer",
		"[6] app/proxyman/outbound: failed to process outbound traffic > proxy/vless/outbound: connection ends > proxy/vless/outbound: failed to transfer request payload > write tcp [2001:db8::2]:51001->[2001:db8::1]:443: i/o timeout",
	} {
		trace.Handle(general(xraycorecommonlog.Severity_Info, text))
	}
	if counters, _, _, _ := cutCounters(trace.counters()); !strings.HasPrefix(counters, "dial=0,timeout=1,reset=1,refused=0,") {
		t.Errorf("counters with the connections to a server: %s", counters)
	}
}

// A line about a failure has the ID of its connection. The line with which
// the dispatcher sent that connection to an outbound gives its destination.
func TestTraceLogGivesTheConnectionOfAClue(t *testing.T) {
	trace, _, path := newTraceLog(t)
	if err := trace.start(path, 0, 0); err != nil {
		t.Fatal(err)
	}
	connection := func() (destination, outbound string) {
		_, _, destination, outbound = cutCounters(trace.counters())
		return
	}
	info := func(text string) { trace.Handle(general(xraycorecommonlog.Severity_Info, text)) }

	info("[11] app/dispatcher: taking detour [proxy-a] for [tcp:example.com:443]")
	info("[12] app/dispatcher: Hit route rule: [video] so taking detour [proxy-b] for [udp:192.0.2.9:3478]")
	info("[13] app/dispatcher: default route for tcp:example.org:80")

	info("[11] app/proxyman/outbound: failed to process outbound traffic > proxy/vless/outbound: failed to find an available destination > common/retry: [dial tcp 192.0.2.1:443: i/o timeout]")
	if destination, outbound := connection(); destination != "tcp:example.com:443" || outbound != "proxy-a" {
		t.Errorf("connection 11: to %q through %q", destination, outbound)
	}
	info("[12] app/proxyman/outbound: failed to process outbound traffic > read udp 192.168.2.31:50000->192.0.2.1:443: i/o timeout")
	if destination, outbound := connection(); destination != "udp:192.0.2.9:3478" || outbound != "proxy-b" {
		t.Errorf("connection 12: to %q through %q", destination, outbound)
	}
	// The default outbound has no name in the line of the dispatcher
	info("[13] proxy/freedom: failed to open connection to tcp:example.org:80 > dial tcp 192.0.2.3:80: connect: connection refused")
	if destination, outbound := connection(); destination != "tcp:example.org:80" || outbound != "" {
		t.Errorf("connection 13: to %q through %q", destination, outbound)
	}

	// Some lines name the destination themselves
	info("app/observatory/liveness: liveness: proxy-c tcp:10.255.0.1:88 got no reply in 5s")
	if destination, outbound := connection(); destination != "tcp:10.255.0.1:88" || outbound != "proxy-c" {
		t.Errorf("the liveness line: to %q through %q", destination, outbound)
	}
	trace.Handle(general(xraycorecommonlog.Severity_Error, "[14] app/dispatcher: failed to pick route for tcp:example.net:443 > app/router: balancing strategy returns empty tag"))
	if destination, outbound := connection(); destination != "tcp:example.net:443" || outbound != "" {
		t.Errorf("the line without a route: to %q through %q", destination, outbound)
	}
	// A line that names no connection
	info("app/observatory/liveness: liveness: 3 connections in a row through proxy-a got no reply; passing it over until its next health check")
	if destination, outbound := connection(); destination != "" || outbound != "" {
		t.Errorf("the line without a connection: to %q through %q", destination, outbound)
	}

	// The trace log forgets the oldest connections
	for id := 100; id < 100+traceSessionCount; id++ {
		info(fmt.Sprintf("[%d] app/dispatcher: taking detour [proxy-a] for [tcp:%d.example.com:443]", id, id))
	}
	info("[11] app/proxyman/outbound: failed to process outbound traffic > read tcp 192.168.2.31:50000->192.0.2.1:443: read: connection reset by peer")
	if destination, outbound := connection(); destination != "" || outbound != "" {
		t.Errorf("a connection that the trace log forgot: to %q through %q", destination, outbound)
	}
	info("[100] app/proxyman/outbound: failed to process outbound traffic > read tcp 192.168.2.31:50000->192.0.2.1:443: read: connection reset by peer")
	if destination, _ := connection(); destination != "tcp:100.example.com:443" {
		t.Errorf("the oldest connection that the trace log keeps: to %q", destination)
	}
}

// One debug message of xray-core while a trace log runs: made, written to
// the file, and given to the log instance, which drops it.
func BenchmarkTraceLogLine(b *testing.B) {
	instance := &xraycoreapplogInstance{}
	var handler xraycorecommonlog.Handler = instance
	trace := &traceLog{}
	trace.inner.Store(&handler)
	if err := trace.start(filepath.Join(b.TempDir(), "xray.log"), 0, 0); err != nil {
		b.Fatal(err)
	}
	defer trace.stop()
	xraycorecommonlog.RegisterHandler(trace)
	ctx := xraycorectx.ContextWithID(context.Background(), 3847007479)
	b.ReportAllocs()
	for b.Loop() {
		xraycoreerrors.LogDebug(ctx, "proxy: Xtls Unpadding new block, content ", 105, " padding ", 196, " command ", 1)
	}
}

// The same call without a trace log: xray-core does not make the message.
func BenchmarkLogLineWithoutTraceLog(b *testing.B) {
	instance := &xraycoreapplogInstance{}
	var handler xraycorecommonlog.Handler = instance
	trace := &traceLog{}
	trace.inner.Store(&handler)
	xraycorecommonlog.RegisterHandler(trace)
	ctx := xraycorectx.ContextWithID(context.Background(), 3847007479)
	b.ReportAllocs()
	for b.Loop() {
		xraycoreerrors.LogDebug(ctx, "proxy: Xtls Unpadding new block, content ", 105, " padding ", 196, " command ", 1)
	}
}

// xraycoreapplogInstance stands for the log instance of xray-core with the
// level warning: it drops what is below its level.
type xraycoreapplogInstance struct{}

func (*xraycoreapplogInstance) Handle(xraycorecommonlog.Message) {}

func (*xraycoreapplogInstance) Severity() xraycorecommonlog.Severity {
	return xraycorecommonlog.Severity_Warning
}

func TestTraceLogKeepsTheLastClueShort(t *testing.T) {
	trace, _, path := newTraceLog(t)
	if err := trace.start(path, 0, 0); err != nil {
		t.Fatal(err)
	}
	trace.Handle(general(xraycorecommonlog.Severity_Info, "i/o timeout "+strings.Repeat("x", 1000)))
	_, last, _, _ := cutCounters(trace.counters())
	if len(last) != traceClueBytes {
		t.Errorf("the last clue has %d bytes, want %d", len(last), traceClueBytes)
	}
}

func TestTraceLogWritesTheTimeInTheGivenZone(t *testing.T) {
	trace, _, path := newTraceLog(t)
	// Nepal is 5:45 east of UTC, so the hour and the minute tell the zone
	const offset = 5*3600 + 45*60
	if err := trace.start(path, 0, offset); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC().Add(offset * time.Second)
	trace.Handle(general(xraycorecommonlog.Severity_Debug, "a message"))
	after := time.Now().UTC().Add(offset * time.Second)
	trace.stop()

	stamp := readLines(t, path)[0][:len("15:04")]
	if stamp != before.Format("15:04") && stamp != after.Format("15:04") {
		t.Errorf("the time of the line: %s, want %s", stamp, before.Format("15:04"))
	}
}

func TestTraceLogRotates(t *testing.T) {
	trace, _, path := newTraceLog(t)
	const maxBytes = 1000
	if err := trace.start(path, maxBytes, 0); err != nil {
		t.Fatal(err)
	}
	// Each line has 100 bytes: the time of day, "[Debug] ", the number and the fill
	for i := 0; i < 35; i++ {
		trace.Handle(general(xraycorecommonlog.Severity_Debug, fmt.Sprintf("%04d %s", i, strings.Repeat("x", 73))))
	}
	trace.stop()

	previous := filepath.Join(filepath.Dir(path), "xray.1.log")
	current, older := readLines(t, path), readLines(t, previous)
	if len(older) != 10 || len(current) != 5 {
		t.Fatalf("lines: %d in the older file and %d in the file, want 10 and 5", len(older), len(current))
	}
	// The files hold the last lines, in sequence
	if !strings.Contains(older[0], " 0020 ") || !strings.Contains(current[4], " 0034 ") {
		t.Errorf("the older file starts with %q and the file ends with %q", older[0], current[4])
	}

	// A trace that starts again adds to the file and counts its size
	if err := trace.start(path, maxBytes, 0); err != nil {
		t.Fatal(err)
	}
	for i := 35; i < 40; i++ {
		trace.Handle(general(xraycorecommonlog.Severity_Debug, fmt.Sprintf("%04d %s", i, strings.Repeat("x", 73))))
	}
	trace.stop()
	if current, older := readLines(t, path), readLines(t, previous); len(current) != 0 || len(older) != 10 || !strings.Contains(older[9], " 0039 ") {
		t.Errorf("after the second trace: %d lines in the file and %d in the older file, which ends with %q", len(current), len(older), older[len(older)-1])
	}
}

func TestTraceLogFailsToStartWithoutItsDirectory(t *testing.T) {
	trace, _, _ := newTraceLog(t)
	if err := trace.start(filepath.Join(t.TempDir(), "missing", "xray.log"), 0, 0); err == nil {
		t.Error("no error for a file in a directory that does not exist")
	}
	if trace.active.Load() {
		t.Error("the trace runs without a file")
	}
}

// The trace log gets the messages of a running xray-core below the level of
// its configuration, counts a connection that failed, and stays on when
// xray-core restarts.
func TestTraceLogOfXrayCore(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socksPort := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	// A port where nothing listens
	listener, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	listener.Close()
	server := newServer(t, "answer")

	config := fmt.Sprintf(`{
		"log": {"loglevel": "warning"},
		"inbounds": [{"tag": "socks", "listen": "127.0.0.1", "port": %d, "protocol": "socks",
			"settings": {"auth": "noauth"}}],
		"outbounds": [{"tag": "direct", "protocol": "freedom"}]
	}`, socksPort)
	handler := &fakeCallbackHandler{}
	controller := NewXrayCoreController(handler)
	controller.Start(config)
	if !controller.IsRunning {
		t.Fatalf("xray-core did not start: %s", handler.startFailure)
	}
	t.Cleanup(controller.Stop)
	t.Cleanup(StopTraceLog)

	client := &http.Client{
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(&url.URL{Scheme: "socks5", Host: fmt.Sprintf("127.0.0.1:%d", socksPort)}),
			DisableKeepAlives: true,
		},
		Timeout: 2 * time.Second,
	}
	get := func(address string) {
		if response, err := client.Get("http://" + address + "/"); err == nil {
			response.Body.Close()
		}
	}

	path := filepath.Join(t.TempDir(), "xray.log")
	get(server)
	if got := xraycorecommonlog.GetSeverity(); got != xraycorecommonlog.Severity_Warning {
		t.Errorf("level of xray-core before the trace: %v, want warning", got)
	}

	if err := StartTraceLog(path, 0, 0); err != nil {
		t.Fatal(err)
	}
	if got := xraycorecommonlog.GetSeverity(); got != xraycorecommonlog.Severity_Debug {
		t.Errorf("level of xray-core during the trace: %v, want debug", got)
	}
	get(server)
	get(closed)

	controller.Stop()
	controller.Start(config)
	if !controller.IsRunning {
		t.Fatalf("xray-core did not start again: %s", handler.startFailure)
	}
	if !xraycorecommonlog.DNSLogEnabled() {
		t.Error("the DNS log is off after xray-core started again during the trace")
	}
	other := newServer(t, "other")
	get(other)

	// xray-core logs the end of a connection after the client has its answer
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(TraceLogCounters(), "refused=1") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	StopTraceLog()
	if got := xraycorecommonlog.GetSeverity(); got != xraycorecommonlog.Severity_Warning {
		t.Errorf("level of xray-core after the trace: %v, want warning", got)
	}
	if xraycorecommonlog.DNSLogEnabled() {
		t.Error("the DNS log is on after the trace")
	}
	get(server)

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	log := string(content)
	for _, want := range []string{
		" accepted tcp:" + server + " [socks >> direct]",
		" accepted tcp:" + other + " [socks >> direct]",
		"[Info] ",
		"[Debug] ",
		"failed to open connection to tcp:" + closed,
		"connection refused",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the trace log has no %q", want)
		}
	}
	if count := strings.Count(log, " accepted tcp:"+server+" "); count != 1 {
		t.Errorf("the trace log has %d connections to the server, want only the one during the trace", count)
	}
	counters, last, destination, outbound := cutCounters(TraceLogCounters())
	if !strings.Contains(counters, "dial=1,") || !strings.Contains(counters, ",refused=1,") {
		t.Errorf("counters: %s", counters)
	}
	if !strings.Contains(last, "connection refused") {
		t.Errorf("the last clue: %q", last)
	}
	// The connection went to the default outbound
	if destination != "tcp:"+closed || outbound != "" {
		t.Errorf("the connection of the last clue: to %q through %q, want to tcp:%s", destination, outbound, closed)
	}
	if t.Failed() {
		t.Logf("the trace log:\n%s", log)
	}
}
