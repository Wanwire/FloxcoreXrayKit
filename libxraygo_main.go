package libxraygo

import (
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"

	xraycoreapplog "github.com/xtls/xray-core/app/log"
	xraycoreliveness "github.com/xtls/xray-core/app/observatory/liveness"
	xraycoreappstats "github.com/xtls/xray-core/app/stats"
	xraycorecommonlog "github.com/xtls/xray-core/common/log"
	xraycorefilesystem "github.com/xtls/xray-core/common/platform/filesystem"
	"github.com/xtls/xray-core/core"
	xraycore "github.com/xtls/xray-core/core"
	xraycorestats "github.com/xtls/xray-core/features/stats"
	xraycoreserial "github.com/xtls/xray-core/infra/conf/serial"
	_ "github.com/xtls/xray-core/main/distro/all"
	mobasset "golang.org/x/mobile/asset"
)

// Constants for environment variable keys.
const (
	envLocationAsset = "xray.location.asset"
	envTunFd = "xray.tun.fd"
)

// The Go runtime memory limit. On iOS the network extension process is killed
// at about 50 MB, so the garbage collector must work hard before that point.
// The limit is soft: the runtime collects more often and returns free pages
// eagerly near the limit, but it exceeds the limit instead of thrashing or
// panicking (garbage collection stays capped at 50% CPU).
const memoryLimitBytes = 35 << 20

// The default sampling rate of 512 KB cannot resolve a heap that is spread
// thinly across hundreds of sites — every record comes back as a single
// sample. 16 KB gives 32x the resolution at a moderate CPU cost and keeps
// GoHeapProfile usable on a live tunnel.
const memProfileRateBytes = 16 * 1024

func init() {
	debug.SetMemoryLimit(memoryLimitBytes)
	runtime.MemProfileRate = memProfileRateBytes
}

type XrayCoreCallbackHandler interface {
	OnStart() int
	OnStartFailure(string) int
	OnStop() int
	OnEmitStatus(int, string) int
}

type XrayCoreController struct {
	CallbackHandler XrayCoreCallbackHandler
	statsManager    xraycorestats.Manager
	coreMutex       sync.Mutex
	coreInstance    *core.Instance
	IsRunning       bool
}

func setEnv(key, value string) {
	if err := os.Setenv(key, value); err != nil {
		log.Printf("Failed to set environment variable %s: %v.", key, err)
	}
}

// consoleLogWriter logs without timestamps
type consoleLogWriter struct {
	logger *log.Logger
}

// Log writer implementation
func (w *consoleLogWriter) Write(s string) error {
	w.logger.Print(s)
	return nil
}

func (w *consoleLogWriter) Close() error {
	return nil
}

func createStdoutLogWriter() xraycorecommonlog.WriterCreator {
	return func() xraycorecommonlog.Writer {
		return &consoleLogWriter{
			logger: log.New(os.Stdout, "", 0),
		}
	}
}

func NewXrayCoreController(s XrayCoreCallbackHandler) *XrayCoreController {
	// Register custom logger
	if err := xraycoreapplog.RegisterHandlerCreator(
		xraycoreapplog.LogType_Console,
		func(lt xraycoreapplog.LogType, options xraycoreapplog.HandlerCreatorOptions) (xraycorecommonlog.Handler, error) {
			return xraycorecommonlog.NewLogger(createStdoutLogWriter()), nil
		},
	); err != nil {
		log.Printf("Failed to register log handler: %v", err)
	}

	return &XrayCoreController{
		CallbackHandler: s,
	}
}

func InitXrayCoreAssetEnv(assetPath string) {
	// Setup file reader to checks assets when file is not in the filesystem.
	xraycorefilesystem.NewFileReader = func(path string) (io.ReadCloser, error) {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			_, file := filepath.Split(path)
			return mobasset.Open(file)
		}
		return os.Open(path)
	}

	// Set the environment variable for asset location.
	setEnv(envLocationAsset, assetPath)
}

func InitXrayCoreTunFdEnv(tunFd int32) {
	// Set TUN fd; set to 0 to disable TUN
	setEnv(envTunFd, strconv.Itoa(int(tunFd)))
}

func (controller *XrayCoreController) Start(configContent string) {
	controller.coreMutex.Lock()
	defer controller.coreMutex.Unlock()

	if controller.IsRunning {
		fmt.Println("XrayCoreController.Start: already running")
		// Report the failure, or a task that awaits the start callback waits forever
		controller.CallbackHandler.OnStartFailure("already running")
		return
	}

	controller.doStart(configContent)
}

func (controller *XrayCoreController) doStart(configContent string) error {
	log.Println("Starting xray-core...")

	// The liveness tracking of the balancers is global: the new instance
	// must not inherit what it found in the last one
	xraycoreliveness.Reset()

	config, err := xraycoreserial.LoadJSONConfig(strings.NewReader(configContent))
	if err != nil {
		errorString := fmt.Sprintf("config error: %s", err)
		controller.CallbackHandler.OnStartFailure(errorString)
		return fmt.Errorf("config error: %w", err)
	}

	udpSessions.setOutbounds(config)

	controller.coreInstance, err = xraycore.New(config)
	if err != nil {
		errorString := fmt.Sprintf("xray-core start failed: %s", err)
		controller.CallbackHandler.OnStartFailure(errorString)
		return fmt.Errorf("core init failed: %w", err)
	}
	controller.statsManager = controller.coreInstance.GetFeature(xraycorestats.ManagerType()).(xraycorestats.Manager)
	traceLogger.attach(controller.coreInstance)

	controller.IsRunning = true
	if err := controller.coreInstance.Start(); err != nil {
		controller.IsRunning = false
		errorString := fmt.Sprintf("xray-core start failed: %s", err)
		fmt.Printf("xray-core failed to start: %s\n", errorString)
		controller.CallbackHandler.OnStartFailure(errorString)
		return fmt.Errorf("%s", errorString)
	}

	controller.CallbackHandler.OnStart()
	controller.CallbackHandler.OnEmitStatus(1, "xray-core started")

	log.Println("Started xray-core successfully")
	return nil
}

func (controller *XrayCoreController) Stop() {
	controller.coreMutex.Lock()
	defer controller.coreMutex.Unlock()

	if !controller.IsRunning {
		fmt.Println("XrayCoreController.Stop: not running")
		// Confirm the stopped state, or a caller that waits for the stop callback waits forever
		controller.CallbackHandler.OnStop()
		return
	}

	controller.doStop()
}

func (controller *XrayCoreController) doStop() error {
	log.Printf("stopping xray-core")

	controller.IsRunning = false
	controller.statsManager = nil

	if controller.coreInstance != nil {
		if err := controller.coreInstance.Close(); err != nil {
			log.Printf("xray-core stop error: %v", err)
		}
		controller.CallbackHandler.OnStop()
		controller.CallbackHandler.OnEmitStatus(0, "xray-core stopped")
		controller.coreInstance = nil
	}

	// Return the freed pages to the OS now, while coreMutex is still held:
	// a configuration reload must not start the next instance before the
	// memory of the old instance is gone, or both are resident at once
	debug.FreeOSMemory()

	return nil
}

// QueryOutboundTraffic returns the number of bytes transferred over every
// outbound connection since the core was started, serialized into a single
// string so it can cross the gomobile binding boundary.
//
// The result is a sequence of ";"-terminated records, two per outbound tag:
//
//	<tag>,up,<uplinkBytes>;<tag>,down,<downlinkBytes>;
//
// Counters are read without being reset, so the values are cumulative. An empty
// string is returned when the core is not running or no outbound traffic has
// been recorded.
func (controller *XrayCoreController) QueryOutboundTraffic() string {
	controller.coreMutex.Lock()
	statsManager := controller.statsManager
	controller.coreMutex.Unlock()

	// VisitCounters is only exposed by the concrete stats manager, not the
	// features/stats.Manager interface, so we type-assert to reach it. The
	// assertion also fails when the core is stopped and the manager is nil.
	manager, ok := statsManager.(*xraycoreappstats.Manager)
	if !ok {
		return ""
	}

	// Collect both directions per outbound tag. Traffic counters are named
	// "outbound>>>[tag]>>>traffic>>>[uplink|downlink]". The tags slice preserves
	// the order in which tags are first seen so output is stable within a call.
	type traffic struct{ up, down int64 }
	byTag := make(map[string]*traffic)
	var tags []string
	manager.VisitCounters(func(name string, counter xraycorestats.Counter) bool {
		parts := strings.Split(name, ">>>")
		if len(parts) != 4 || parts[0] != "outbound" || parts[2] != "traffic" {
			return true
		}
		tag := parts[1]
		t := byTag[tag]
		if t == nil {
			t = &traffic{}
			byTag[tag] = t
			tags = append(tags, tag)
		}
		switch parts[3] {
		case "uplink":
			t.up = counter.Value()
		case "downlink":
			t.down = counter.Value()
		}
		return true
	})

	var b strings.Builder
	for _, tag := range tags {
		t := byTag[tag]
		b.WriteString(tag)
		b.WriteString(",up,")
		b.WriteString(strconv.FormatInt(t.up, 10))
		b.WriteByte(';')
		b.WriteString(tag)
		b.WriteString(",down,")
		b.WriteString(strconv.FormatInt(t.down, 10))
		b.WriteByte(';')
	}
	return b.String()
}

func XrayCoreVersion() string {
	return fmt.Sprintf("Xray-Core %s", xraycore.Version())
}

// GoMemoryStats reports the Go runtime memory counters, serialized into a single
// string so the values can cross the gomobile binding boundary:
//
//	heapinuse=<n>,heapalloc=<n>,heapreleased=<n>,heapsys=<n>,stacksys=<n>,sys=<n>,goroutines=<n>,numgc=<n>,gccpuns=<n>
//
// All sizes are in bytes. heapreleased counts memory returned to the operating
// system, which is what separates a shrinking Go heap from a shrinking process
// footprint. sys less heapreleased is the memory that the memory limit counts.
//
// numgc counts the garbage collections since the start of the process, and
// gccpuns is the CPU time that they used, in nanoseconds. Together they show
// what the memory limit costs: near the limit the runtime collects more often.
func GoMemoryStats() string {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return fmt.Sprintf("heapinuse=%d,heapalloc=%d,heapreleased=%d,heapsys=%d,stacksys=%d,sys=%d,goroutines=%d,numgc=%d,gccpuns=%d",
		m.HeapInuse, m.HeapAlloc, m.HeapReleased, m.HeapSys, m.StackSys, m.Sys, runtime.NumGoroutine(),
		m.NumGC, gcCPUNanoseconds())
}

// gcCPUNanoseconds is the CPU time of the garbage collector since the start of
// the process: an estimate of the runtime, which it brings up to date at the
// end of each collection.
func gcCPUNanoseconds() int64 {
	sample := []metrics.Sample{{Name: "/cpu/classes/gc/total:cpu-seconds"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindFloat64 {
		return 0
	}
	return int64(sample[0].Value.Float64() * 1e9)
}

// GoFreeOSMemory runs a garbage collection and returns as much unused memory to
// the operating system as the runtime can.
func GoFreeOSMemory() {
	debug.FreeOSMemory()
}

// GoHeapProfile reports the allocation sites holding the most live heap memory,
// largest first, one per line:
//
//	<inUseKB>KB x<objects> <function> <- <caller> <- <caller>
//
// Sizes come from the sampling profiler (runtime.MemProfileRate), so they are
// proportional estimates rather than exact totals. This is the measurement that
// names what is retaining memory when FreeOSMemory cannot give it back.
func GoHeapProfile(top int) string {
	// MemProfile reports the state as of the most recent completed collection.
	runtime.GC()

	var records []runtime.MemProfileRecord
	n, ok := runtime.MemProfile(nil, false)
	for attempt := 0; attempt < 5; attempt++ {
		records = make([]runtime.MemProfileRecord, n+64)
		n, ok = runtime.MemProfile(records, false)
		if ok {
			records = records[:n]
			break
		}
	}
	if !ok {
		return "heap profile unavailable"
	}

	sort.Slice(records, func(i, j int) bool {
		return records[i].InUseBytes() > records[j].InUseBytes()
	})
	if top <= 0 || top > len(records) {
		top = len(records)
	}

	rate := int64(runtime.MemProfileRate)

	// Total across every record, so the caller can see how much of the heap the
	// listed sites actually account for. A large gap between the total and
	// heapinuse means the heap is genuinely diffuse rather than concentrated.
	var totalBytes int64
	var liveRecords int
	for _, record := range records {
		if record.InUseBytes() == 0 {
			continue
		}
		liveRecords++
		_, bytes := scaleHeapSample(record.InUseObjects(), record.InUseBytes(), rate)
		totalBytes += bytes
	}

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)

	var b strings.Builder
	fmt.Fprintf(&b, "rate=%dKB sites=%d profiled=%dKB heapinuse=%dKB (profile covers %d%%)\n",
		rate/1024, liveRecords, totalBytes/1024, memStats.HeapInuse/1024,
		percent(totalBytes, int64(memStats.HeapInuse)))

	var listedBytes int64
	for i := 0; i < top; i++ {
		record := records[i]
		if record.InUseBytes() == 0 {
			break
		}
		objects, bytes := scaleHeapSample(record.InUseObjects(), record.InUseBytes(), rate)
		listedBytes += bytes
		fmt.Fprintf(&b, "%dKB x%d %s\n", bytes/1024, objects, callSite(record.Stack()))
	}
	fmt.Fprintf(&b, "(top %d = %dKB, %d%% of profiled)\n",
		top, listedBytes/1024, percent(listedBytes, totalBytes))
	return b.String()
}

func percent(part, whole int64) int64 {
	if whole <= 0 {
		return 0
	}
	return part * 100 / whole
}

// scaleHeapSample reverses the runtime's allocation sampling the same way
// runtime/pprof does, so the reported sizes approximate real live bytes instead
// of sampled bytes.
func scaleHeapSample(count, size, rate int64) (int64, int64) {
	if count == 0 || size == 0 {
		return 0, 0
	}
	// rate == 1 means every allocation was recorded, so nothing to correct for.
	if rate <= 1 {
		return count, size
	}
	averageSize := float64(size) / float64(count)
	scale := 1 / (1 - math.Exp(-averageSize/float64(rate)))
	return int64(float64(count) * scale), int64(float64(size) * scale)
}

// callSite names the first few non-runtime frames of a profile record, so the
// line points at the code that asked for the memory rather than at the
// allocator.
func callSite(stack []uintptr) string {
	frames := runtime.CallersFrames(stack)
	var parts []string
	for len(parts) < 3 {
		frame, more := frames.Next()
		if frame.Function != "" && !strings.HasPrefix(frame.Function, "runtime.") {
			name := frame.Function
			if index := strings.LastIndex(name, "/"); index >= 0 {
				name = name[index+1:]
			}
			parts = append(parts, name)
		}
		if !more {
			break
		}
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, " <- ")
}
