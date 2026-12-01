package libxraygo

import (
	"bufio"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xraycoreapplog "github.com/xtls/xray-core/app/log"
	xraycorecommonlog "github.com/xtls/xray-core/common/log"
	xraycore "github.com/xtls/xray-core/core"
)

// The trace log is a copy in a file of all that xray-core logs, at the debug
// level and with the DNS log, while a connection trace runs. It starts and
// stops while xray-core runs, and the log of the configuration (the console)
// does not change: that log keeps its own level.
//
// How: traceLog stands between xray-core and its log instance. xray-core asks
// the registered handler for the level before it makes a message, so the
// messages below the level of the configuration exist only while a trace runs.
// Without a trace, a message costs one atomic read more than without traceLog.

// The messages that xray-core logs for each UDP packet. They would fill the
// file and tell nothing about a failure.
var traceSkippedTexts = []string{"dispatch request to", "send packet to", "writing back UDP"}

// The clues: texts in a message that tell of a connection that failed, and
// the counter that each one increases. A message can increase more than one
// counter: "dial" tells that a connection to a server failed, and "timeout",
// "reset", "refused" and "unreachable" tell why.
//
// A socket clue does not count when the line is about a connection with a
// local peer: see traceLocalPeer.
var traceClues = [...]struct {
	name   string
	texts  []string
	socket bool
}{
	{"dial", []string{"failed to find an available destination", "failed to dial", "failed to open connection to"}, false},
	{"timeout", []string{"i/o timeout", "operation timed out"}, true},
	{"reset", []string{"connection reset by peer"}, true},
	{"refused", []string{"connection refused"}, true},
	{"unreachable", []string{"network is unreachable", "no route to host"}, false},
	{"handshake", []string{"REALITY: ", "tls: "}, false},
	// The liveness tracking of a balancer: a connection that got no reply, and
	// an outbound that the balancer passes over
	{"noreply", []string{" got no reply in ", " without a reply"}, false},
	{"demoted", []string{"; passing it over until"}, false},
	// A balancer that has no outbound for a connection: none is alive
	{"noroute", []string{"failed to pick route"}, false},
}

// traceLocalPeer tells whether the line has the error of a connection whose
// other end is on this device or on its local network, as in
//
//	read tcp [::1]:15005->[::1]:51426: read: connection reset by peer
//
// That is a connection of an app (or, with connection sharing, of a device on
// the local network) to an inbound of xray-core. Apps reset their connections
// all the time, and that tells nothing about the way to the servers. A
// connection to a server has a public address after the arrow.
func traceLocalPeer(line string) bool {
	for rest := line; ; {
		_, after, found := strings.Cut(rest, "->")
		if !found {
			return false
		}
		rest = after
		peer, _, _ := strings.Cut(after, ": ")
		if address, err := netip.ParseAddrPort(peer); err == nil {
			ip := address.Addr().Unmap()
			if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
				return true
			}
		}
	}
}

const (
	traceBufferBytes = 4096
	traceClueBytes   = 300
	traceTimeLayout  = "15:04:05.000 "
	// The number of connections whose destination the trace log keeps
	traceSessionCount = 128
)

// traceSession is a connection that the dispatcher of xray-core sent to an
// outbound. A line about a failure has the ID of its connection, but not its
// destination; the session gives it.
type traceSession struct {
	id          uint32
	destination string
	// Empty for the default outbound
	outbound string
}

// traceSessionID gives the ID of the connection that a general message is
// about: "[Info] [3847007479] app/dispatcher: ..." gives 3847007479.
func traceSessionID(line string) (uint32, bool) {
	_, rest, found := strings.Cut(line, "] [")
	if !found {
		return 0, false
	}
	digits, _, found := strings.Cut(rest, "] ")
	if !found {
		return 0, false
	}
	id, err := strconv.ParseUint(digits, 10, 32)
	return uint32(id), err == nil
}

// traceRoute gives the destination and the outbound of the line with which
// the dispatcher tells where it sends a connection:
//
//	taking detour [proxy-a] for [tcp:example.com:443]
//	default route for tcp:example.com:443
func traceRoute(line string) (destination, outbound string, found bool) {
	if _, rest, found := strings.Cut(line, "taking detour ["); found {
		if outbound, rest, found = strings.Cut(rest, "] for ["); found {
			destination, _, found = strings.Cut(rest, "]")
			return destination, outbound, found
		}
		return "", "", false
	}
	_, destination, found = strings.Cut(line, ": default route for ")
	return destination, "", found
}

// traceClueRoute gives the destination and the outbound that a line about a
// failure names itself:
//
//	liveness: proxy-a tcp:example.com:443 got no reply in 5s
//	failed to pick route for tcp:example.com:443 > ...
func traceClueRoute(line string) (destination, outbound string) {
	if _, rest, found := strings.Cut(line, ": liveness: "); found {
		fields := strings.SplitN(rest, " ", 3)
		if len(fields) == 3 && strings.Contains(fields[1], ":") {
			return fields[1], fields[0]
		}
		return "", ""
	}
	if _, rest, found := strings.Cut(line, "failed to pick route for "); found {
		destination, _, _ = strings.Cut(rest, " ")
	}
	return destination, ""
}

type traceLog struct {
	// True while a trace runs. Each log call of xray-core reads it
	active atomic.Bool
	// The log instance of the running xray-core
	inner atomic.Pointer[xraycorecommonlog.Handler]

	mu       sync.Mutex
	file     *os.File
	writer   *bufio.Writer
	path     string
	maxBytes int64
	written  int64
	// The time zone of the times in the file
	zone    *time.Location
	stopped chan struct{}
	// The DNS log setting of the configuration, to set it back after a trace
	configDNSLog bool

	clues      [len(traceClues)]int64
	dnsNoReply int64
	lines      int64
	skipped    int64
	lost       int64
	lastClue   string
	// The destination and the outbound of the connection of lastClue, or empty
	lastDestination string
	lastOutbound    string
	// The last connections, the oldest replaced first
	sessions    [traceSessionCount]traceSession
	nextSession int
}

var traceLogger = &traceLog{}

// Handle implements log.Handler.
func (t *traceLog) Handle(msg xraycorecommonlog.Message) {
	if t.active.Load() {
		t.record(msg)
	}
	if inner := t.inner.Load(); inner != nil {
		(*inner).Handle(msg)
	}
}

// Severity implements log.SeverityLogger: the level up to which xray-core
// makes messages.
func (t *traceLog) Severity() xraycorecommonlog.Severity {
	if !t.active.Load() {
		if inner := t.inner.Load(); inner != nil {
			if leveled, ok := (*inner).(xraycorecommonlog.SeverityLogger); ok {
				return leveled.Severity()
			}
		}
	}
	return xraycorecommonlog.Severity_Debug
}

// attach puts traceLog between xray-core and the log instance of a new core
// instance. core.New registers that log instance as the handler, so each start
// must attach again. The messages that core.New itself logs do not pass
// through traceLog.
func (t *traceLog) attach(instance *xraycore.Instance) {
	handler, ok := instance.GetFeature((*xraycoreapplog.Instance)(nil)).(xraycorecommonlog.Handler)
	if !ok {
		return
	}
	t.inner.Store(&handler)
	xraycorecommonlog.RegisterHandler(t)

	// The new log instance has set the DNS log as its configuration tells
	t.mu.Lock()
	defer t.mu.Unlock()
	t.configDNSLog = xraycorecommonlog.DNSLogEnabled()
	if t.active.Load() {
		xraycorecommonlog.SetDNSLogEnabled(true)
	}
}

func (t *traceLog) start(path string, maxBytes int64, utcOffsetSeconds int) error {
	t.stop()

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.file = file
	t.writer = bufio.NewWriterSize(file, traceBufferBytes)
	t.path = path
	t.maxBytes = maxBytes
	t.written = info.Size()
	t.zone = time.FixedZone("", utcOffsetSeconds)
	t.clues = [len(traceClues)]int64{}
	t.dnsNoReply, t.lines, t.skipped, t.lost = 0, 0, 0, 0
	t.lastClue, t.lastDestination, t.lastOutbound = "", "", ""
	t.sessions = [traceSessionCount]traceSession{}
	t.stopped = make(chan struct{})
	go t.flushEachSecond(t.stopped)
	xraycorecommonlog.SetDNSLogEnabled(true)
	t.active.Store(true)
	return nil
}

func (t *traceLog) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.active.Swap(false) {
		return
	}
	close(t.stopped)
	t.closeFile()
	xraycorecommonlog.SetDNSLogEnabled(t.configDNSLog)
}

// closeFile needs t.mu.
func (t *traceLog) closeFile() {
	if t.writer != nil {
		t.writer.Flush()
		t.file.Close()
	}
	t.writer, t.file = nil, nil
}

// A line stays in the buffer for one second at most, so that the file is
// almost complete when the system stops the process.
func (t *traceLog) flushEachSecond(stopped <-chan struct{}) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stopped:
			return
		case <-ticker.C:
			t.mu.Lock()
			if t.writer != nil {
				t.writer.Flush()
			}
			t.mu.Unlock()
		}
	}
}

func (t *traceLog) record(msg xraycorecommonlog.Message) {
	var line string
	var hits [len(traceClues)]bool
	clue, dnsNoReply := false, false
	var session traceSession
	hasSession, isRoute := false, false

	switch m := msg.(type) {
	case *xraycorecommonlog.GeneralMessage:
		line = m.String()
		for _, text := range traceSkippedTexts {
			if strings.Contains(line, text) {
				t.mu.Lock()
				t.skipped++
				t.mu.Unlock()
				return
			}
		}
		for i := range traceClues {
			for _, text := range traceClues[i].texts {
				if strings.Contains(line, text) {
					if !traceClues[i].socket || !traceLocalPeer(line) {
						hits[i], clue = true, true
					}
					break
				}
			}
		}
		session.id, hasSession = traceSessionID(line)
		if hasSession && !clue {
			if destination, outbound, found := traceRoute(line); found {
				// The line can be gone from memory long before the session
				session.destination, session.outbound = strings.Clone(destination), strings.Clone(outbound)
				isRoute = true
			}
		}
	case *xraycorecommonlog.AccessMessage:
		line = m.String()
	case *xraycorecommonlog.DNSLog:
		line = m.String()
		dnsNoReply = m.Status == xraycorecommonlog.DNSNoReply
		clue = dnsNoReply
	default:
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.writer == nil {
		// The trace stopped in the meantime, or the file did not open again
		// after a rotation
		t.lost++
		return
	}

	if isRoute {
		t.sessions[t.nextSession] = session
		t.nextSession = (t.nextSession + 1) % traceSessionCount
	}

	var stamp [len(traceTimeLayout)]byte
	prefix := time.Now().In(t.zone).AppendFormat(stamp[:0], traceTimeLayout)
	if clue {
		for i, hit := range hits {
			if hit {
				t.clues[i]++
			}
		}
		if dnsNoReply {
			t.dnsNoReply++
		}
		t.lastClue = strings.ReplaceAll(string(prefix)+line, "\n", " ")
		if len(t.lastClue) > traceClueBytes {
			t.lastClue = t.lastClue[:traceClueBytes]
		}
		t.lastDestination, t.lastOutbound = t.clueRoute(line, session.id, hasSession)
	}

	t.writer.Write(prefix)
	t.writer.WriteString(line)
	if err := t.writer.WriteByte('\n'); err != nil {
		// A bufio.Writer keeps its first error, so this is each line after it
		t.lost++
		return
	}
	t.lines++
	t.written += int64(len(prefix) + len(line) + 1)
	if t.maxBytes > 0 && t.written >= t.maxBytes {
		t.rotate()
	}
}

// clueRoute gives the destination and the outbound of the connection that a
// line about a failure is about, or empty strings. Needs t.mu.
func (t *traceLog) clueRoute(line string, id uint32, hasID bool) (destination, outbound string) {
	if hasID {
		// From the newest session to the oldest: an ID can come again
		for i := 1; i <= traceSessionCount; i++ {
			session := &t.sessions[(t.nextSession-i+traceSessionCount)%traceSessionCount]
			if session.id == id && session.destination != "" {
				return session.destination, session.outbound
			}
		}
	}
	destination, outbound = traceClueRoute(line)
	return strings.Clone(destination), strings.Clone(outbound)
}

// rotate keeps the full file as the older file, in the place of the last
// older file, and starts an empty file. Thus the two files together hold at
// most two times maxBytes. Needs t.mu.
func (t *traceLog) rotate() {
	t.closeFile()
	os.Rename(t.path, tracePreviousPath(t.path))
	file, err := os.OpenFile(t.path, os.O_TRUNC|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	t.file = file
	t.writer = bufio.NewWriterSize(file, traceBufferBytes)
	t.written = 0
}

// tracePreviousPath is the path of the older file: "xray.log" gives "xray.1.log".
func tracePreviousPath(path string) string {
	extension := filepath.Ext(path)
	return strings.TrimSuffix(path, extension) + ".1" + extension
}

func (t *traceLog) counters() string {
	t.mu.Lock()
	defer t.mu.Unlock()

	var b strings.Builder
	add := func(name string, value int64) {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(strconv.FormatInt(value, 10))
	}
	for i := range traceClues {
		add(traceClues[i].name, t.clues[i])
	}
	add("dnsnoreply", t.dnsNoReply)
	add("lines", t.lines)
	add("skipped", t.skipped)
	add("lost", t.lost)
	b.WriteByte('\n')
	b.WriteString(t.lastClue)
	b.WriteByte('\n')
	b.WriteString(t.lastDestination)
	b.WriteByte('\n')
	b.WriteString(t.lastOutbound)
	return b.String()
}

// StartTraceLog starts the trace log: from now on, all that xray-core logs at
// the debug level, its access log and its DNS log go to the file at path, each
// line with the time of day in front. The log of the configuration does not
// change. xray-core can be running or not; the trace log stays on when
// xray-core restarts.
//
// utcOffsetSeconds is the time zone of the times in the file, east of UTC. On
// iOS the Go runtime does not know the time zone of the device.
//
// The file is appended to. When it reaches maxBytes it becomes the older file
// (for "xray.log": "xray.1.log", which replaces the last older file) and a new
// file starts. maxBytes 0 means no limit.
//
// A trace log that runs is stopped first, and the counters start at zero.
func StartTraceLog(path string, maxBytes int64, utcOffsetSeconds int) error {
	return traceLogger.start(path, maxBytes, utcOffsetSeconds)
}

// StopTraceLog stops the trace log and closes its file.
func StopTraceLog() {
	traceLogger.stop()
}

// TraceLogCounters reports what the trace log has seen since StartTraceLog,
// serialized into a single string so it can cross the gomobile binding boundary:
//
//	dial=<n>,timeout=<n>,reset=<n>,refused=<n>,unreachable=<n>,handshake=<n>,noreply=<n>,demoted=<n>,noroute=<n>,dnsnoreply=<n>,lines=<n>,skipped=<n>,lost=<n>
//	<the last line that increased one of the counters up to dnsnoreply>
//	<the destination of the connection of that line, as "tcp:example.com:443">
//	<the outbound of that connection>
//
// The counters up to "dnsnoreply" count the lines that tell of a failure:
// see traceClues. A timeout, reset or refusal of a connection from an app to
// xray-core does not count; "dnsnoreply" counts the DNS queries of the device that got
// no reply. "lines" counts the lines written, "skipped" the messages for
// single UDP packets that were left out, and "lost" the lines that could not
// be written. The second line is empty when no counter has increased. The
// third and the fourth line are empty when xray-core did not tell them; the
// fourth is also empty for the default outbound. The trace log knows the
// destination of the last 128 connections. The counters stay readable after
// StopTraceLog.
func TraceLogCounters() string {
	return traceLogger.counters()
}
