import Foundation
import Darwin
import NetworkExtension
import XrayKitUtil
import LibXrayGo

public enum XrayCoreStartError: Error {
    case invalidConfiguration(String)
    case connectionFailed(String)
}

public protocol XrayCoreManagerProtocol {
    func onEmitStatus(code: Int, message: String?)
    func onStart()
    func onStartFailure(message: String?)
    func onStop()
}

/// Cumulative traffic transferred over a single outbound connection since the
/// core was started.
public struct OutboundTraffic {
    /// The outbound tag this traffic is accounted to.
    public let tag: String
    /// Bytes sent (uplink) over this outbound.
    public let sent: Int64
    /// Bytes received (downlink) over this outbound.
    public let received: Int64
}

public extension Array where Element == OutboundTraffic {
    /// Total bytes sent (uplink) across all outbounds.
    var totalSent: Int64 { reduce(0) { $0 + $1.sent } }
    /// Total bytes received (downlink) across all outbounds.
    var totalReceived: Int64 { reduce(0) { $0 + $1.received } }
}

public class XrayCoreManager {
    private class XrayCoreManagerCallbackHandler: NSObject, LibxraygoXrayCoreCallbackHandlerProtocol {
        var onEmitStatusCb: ((Int, String?) -> ())? = nil
        var onStartCb: (() -> ())? = nil
        var onStartFailureCb: ((String?) -> ())? = nil
        var onStopCb: (() -> ())? = nil
        
        func setEmitStatusCallback(_ cb: @escaping (Int, String?) -> Void) {
            self.onEmitStatusCb = cb
        }
        
        func setStartCallback(_ cb: @escaping () -> Void) {
            self.onStartCb = cb
        }
        
        func setStartFailureCallback(_ cb: @escaping (String?) -> Void) {
            self.onStartFailureCb = cb
        }
        
        func setStopCallback(_ cb: @escaping () -> Void) {
            self.onStopCb = cb
        }
        
        public func onEmitStatus(_ p0: Int, p1: String?) -> Int {
            onEmitStatusCb?(p0, p1)
            return 0
        }
        
        public func onStart() -> Int {
            onStartCb?()
            return 0
        }
        
        public func onStartFailure(_ p0: String?) -> Int {
            onStartFailureCb?(p0)
            return 0
        }
        
        public func onStop() -> Int {
            onStopCb?()
            return 0
        }
    }
    private let libXcCallbackHandler: XrayCoreManagerCallbackHandler = .init()
    private var callbackHandler: XrayCoreManagerProtocol? = nil
    private var controller: LibxraygoXrayCoreController? = nil
    private var startCompletion: ((XrayCoreStartError?) -> ())? = nil
    
    public init(callbackHandler handler: XrayCoreManagerProtocol? = nil) {
        callbackHandler = handler
        controller = LibxraygoNewXrayCoreController(libXcCallbackHandler)
    }

    private var tunnelFileDescriptor: Int32? {
        var ctlInfo = ctl_info()
        withUnsafeMutablePointer(to: &ctlInfo.ctl_name) {
            $0.withMemoryRebound(to: CChar.self, capacity: MemoryLayout.size(ofValue: $0.pointee)) {
                _ = strcpy($0, "com.apple.net.utun_control")
            }
        }
        for fd: Int32 in 0...1024 {
            var addr = sockaddr_ctl()
            var ret: Int32 = -1
            var len = socklen_t(MemoryLayout.size(ofValue: addr))
            withUnsafeMutablePointer(to: &addr) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    ret = getpeername(fd, $0, &len)
                }
            }
            if ret != 0 || addr.sc_family != AF_SYSTEM {
                continue
            }
            if ctlInfo.ctl_id == 0 {
                ret = ioctl(fd, CTLIOCGINFO, &ctlInfo)
                if ret != 0 {
                    continue
                }
            }
            if addr.sc_id == ctlInfo.ctl_id {
                return fd
            }
        }
        return nil
    }
      
    private func emittedStatus(code: Int, message: String?) {
        callbackHandler?.onEmitStatus(code: code, message: message)
    }
    
    private func started() {
        startCompletion?(nil)
        startCompletion = nil
        callbackHandler?.onStart()
    }

    private func startFailed(_ message: String?) {
        if let message = message, message.starts(with: "config error") {
            let error = XrayCoreStartError.invalidConfiguration(message)
            startCompletion?(error)
            startCompletion = nil
            callbackHandler?.onStartFailure(message: message)
            return
        }

        let error = XrayCoreStartError.connectionFailed(message ?? "")
        startCompletion?(error)
        startCompletion = nil
        callbackHandler?.onStartFailure(message: message)
    }
    
    private func stopped() {
        callbackHandler?.onStop()
    }
    
    public func start(config: String, assets: URL, withTun: Bool = false, completion: @escaping (XrayCoreStartError?) -> ()) {
        guard
            let tunFd = withTun ? self.tunnelFileDescriptor : 0
        else {
            let error = XrayCoreStartError.connectionFailed("No tun device found")
            completion(error)
            return
        }

        libXcCallbackHandler.setEmitStatusCallback { [weak self] code, message in
            Task { await self?.emittedStatus(code: code, message: message) }
        }
        libXcCallbackHandler.setStartCallback { [weak self] in
            Task { await self?.started() }
        }
        libXcCallbackHandler.setStartFailureCallback { [weak self] message in
            Task { await self?.startFailed(message) }
        }
        libXcCallbackHandler.setStopCallback { [weak self] in
            Task { await self?.stopped() }
        }

        LibxraygoInitXrayCoreAssetEnv(assets.path)
        LibxraygoInitXrayCoreTunFdEnv(tunFd)
        
        guard let controller else {
            let error = XrayCoreStartError.connectionFailed("No controller")
            completion(error)
            return
        }

        // A new start supersedes a pending one; complete the pending start so
        // its waiting task does not stay suspended forever
        if let pendingCompletion = startCompletion {
            startCompletion = nil
            pendingCompletion(.connectionFailed("superseded by a new start"))
        }

        startCompletion = completion
        controller.start(config)
    }
    
    public func start(config: String, assets: URL, withTun: Bool = false) async -> Result<Void, XrayCoreStartError> {
        await withCheckedContinuation { continuation in
            start(config: config, assets: assets, withTun: withTun) { (error: XrayCoreStartError?) in
                guard let error else { return continuation.resume(returning: .success(())) }
                continuation.resume(returning: .failure(error))
            }
        }
    }
    
    public func stop() {
        controller?.stop()
    }

    /// Closes the stale connections of UDP sessions, forgets the pooled XHTTP
    /// connections and checks the outbounds of the burst observatory. Call it
    /// when the connections and the results of the observatory may be stale,
    /// such as after the device slept (the `wake()` of the tunnel provider): a
    /// UDP session that the server ended during the sleep then starts again
    /// with its next packet, and the balancers stop using an outbound whose
    /// connection broke during the sleep.
    ///
    /// Blocks until the check has finished, after at most the timeout of the
    /// check, so call it off the main thread. Returns a description of what it
    /// did and of the outbounds after the check, for the log.
    @discardableResult
    public func refreshConnections() -> String {
        controller?.refreshConnections() ?? "no controller"
    }

    /// Closes the connections of the UDP sessions that got no data from the
    /// server for 2 minutes, and returns their number. xray-core does not see
    /// that the server ended such a session while the device slept, so its
    /// packets get no answer; after the close the next packet starts a new
    /// session. Quick: call it each time the device wakes up (the `wake()` of
    /// the tunnel provider).
    @discardableResult
    public func closeStaleUDPSessions() -> Int {
        controller?.closeStaleUDPSessions() ?? 0
    }

    /// Returns the cumulative traffic transferred over each outbound connection
    /// since the core was started, one entry per outbound tag.
    ///
    /// Values are read without resetting the underlying counters. Use
    /// `totalSent` / `totalReceived` on the result for grand totals. Returns an
    /// empty array when the core is not running or no traffic has been recorded.
    public func queryOutboundTraffic() -> [OutboundTraffic] {
        guard let raw = controller?.queryOutboundTraffic(), !raw.isEmpty else {
            return []
        }

        // The Go layer serializes traffic as ";"-terminated "tag,direction,bytes"
        // records, emitting an "up" and a "down" record for every outbound tag.
        var byTag: [String: (sent: Int64, received: Int64)] = [:]
        var order: [String] = []
        for record in raw.split(separator: ";") {
            let fields = record.split(separator: ",")
            guard fields.count == 3, let bytes = Int64(fields[2]) else { continue }
            let tag = String(fields[0])
            if byTag[tag] == nil {
                byTag[tag] = (0, 0)
                order.append(tag)
            }
            switch String(fields[1]) {
            case "up": byTag[tag]?.sent = bytes
            case "down": byTag[tag]?.received = bytes
            default: break
            }
        }

        return order.map { tag in
            OutboundTraffic(tag: tag, sent: byTag[tag]?.sent ?? 0, received: byTag[tag]?.received ?? 0)
        }
    }
}

/// A snapshot of the Go runtime memory counters inside the Xray core. All sizes
/// are in bytes.
public struct GoMemoryStats {
    /// Bytes in in-use heap spans.
    public let heapInUse: UInt64
    /// Bytes of allocated, still reachable heap objects.
    public let heapAllocated: UInt64
    /// Bytes returned to the operating system. The gap between a shrinking heap
    /// and a shrinking process footprint shows up here.
    public let heapReleased: UInt64
    /// Bytes of heap memory obtained from the operating system.
    public let heapSystem: UInt64
    /// Bytes of stack memory obtained from the operating system.
    public let stackSystem: UInt64
    /// Total bytes obtained from the operating system.
    public let system: UInt64
    /// Number of live goroutines, a direct proxy for live connections.
    public let goroutines: Int
    /// The garbage collections since the start of the process.
    public let collections: UInt64
    /// The CPU time that the garbage collections used, in nanoseconds: an estimate of the runtime.
    public let collectorCpuNanoseconds: UInt64

    /// The memory that the memory limit of the runtime counts.
    public var managed: UInt64 { system >= heapReleased ? system - heapReleased : 0 }

    /// Parses the ","-separated "key=value" form produced by the Go layer.
    fileprivate init?(serialized: String) {
        var values: [String: UInt64] = [:]
        for field in serialized.split(separator: ",") {
            let parts = field.split(separator: "=")
            guard parts.count == 2, let value = UInt64(parts[1]) else { continue }
            values[String(parts[0])] = value
        }
        guard
            let heapInUse = values["heapinuse"],
            let heapAllocated = values["heapalloc"],
            let heapReleased = values["heapreleased"],
            let heapSystem = values["heapsys"],
            let stackSystem = values["stacksys"],
            let system = values["sys"],
            let goroutines = values["goroutines"],
            let collections = values["numgc"],
            let collectorCpuNanoseconds = values["gccpuns"]
        else {
            return nil
        }
        self.heapInUse = heapInUse
        self.heapAllocated = heapAllocated
        self.heapReleased = heapReleased
        self.heapSystem = heapSystem
        self.stackSystem = stackSystem
        self.system = system
        self.goroutines = Int(goroutines)
        self.collections = collections
        self.collectorCpuNanoseconds = collectorCpuNanoseconds
    }
}

/// What the trace log has seen since it started. See `XrayCore.startTraceLog`.
public struct XrayTraceLogCounters: Equatable {
    /// Connections to a server that xray-core could not make.
    public let failedDials: Int
    /// Lines that tell of a timeout.
    public let timeouts: Int
    /// Lines that tell of a connection that the other side reset.
    public let resets: Int
    /// Lines that tell of a connection that the other side refused.
    public let refusals: Int
    /// Lines that tell that the network or the host cannot be reached.
    public let unreachable: Int
    /// Lines that tell of a TLS or REALITY handshake that failed.
    public let handshakeFailures: Int
    /// Connections through a balancer with `demote` that got no reply.
    public let connectionsWithoutReply: Int
    /// The times that a balancer started to pass over an outbound.
    public let demotions: Int
    /// Connections for which a balancer had no outbound: none is alive.
    public let connectionsWithoutRoute: Int
    /// DNS queries of the device that got no reply.
    public let dnsQueriesWithoutReply: Int
    /// Lines written to the file.
    public let lines: Int
    /// Messages for single UDP packets, which the trace log leaves out.
    public let skipped: Int
    /// Lines that could not be written.
    public let lost: Int
    /// The last line that increased one of the counters up to
    /// `dnsQueriesWithoutReply`, with its time of day, cut off at 300 bytes.
    /// Empty when none has increased.
    public let lastClue: String
    /// The destination of the connection that `lastClue` is about, as
    /// "tcp:example.com:443". Empty when xray-core did not tell it.
    public let lastClueDestination: String
    /// The tag of the outbound of that connection. Empty when xray-core did
    /// not tell it, and for the default outbound.
    public let lastClueOutbound: String

    /// The sum of the counters that tell of a failure. It increases when the
    /// trace log gets a new clue.
    public var clues: Int {
        failedDials + timeouts + resets + refusals + unreachable + handshakeFailures
            + connectionsWithoutReply + demotions + connectionsWithoutRoute + dnsQueriesWithoutReply
    }

    /// Parses the form produced by the Go layer: a line of ","-separated
    /// "key=value" fields, then a line each for the last clue, its
    /// destination and its outbound.
    fileprivate init?(serialized: String) {
        let parts = serialized.split(separator: "\n", maxSplits: 3, omittingEmptySubsequences: false)
        var values: [String: Int] = [:]
        for field in parts[0].split(separator: ",") {
            let pair = field.split(separator: "=")
            guard pair.count == 2, let value = Int(pair[1]) else { continue }
            values[String(pair[0])] = value
        }
        guard
            let failedDials = values["dial"],
            let timeouts = values["timeout"],
            let resets = values["reset"],
            let refusals = values["refused"],
            let unreachable = values["unreachable"],
            let handshakeFailures = values["handshake"],
            let connectionsWithoutReply = values["noreply"],
            let demotions = values["demoted"],
            let connectionsWithoutRoute = values["noroute"],
            let dnsQueriesWithoutReply = values["dnsnoreply"],
            let lines = values["lines"],
            let skipped = values["skipped"],
            let lost = values["lost"]
        else {
            return nil
        }
        self.failedDials = failedDials
        self.timeouts = timeouts
        self.resets = resets
        self.refusals = refusals
        self.unreachable = unreachable
        self.handshakeFailures = handshakeFailures
        self.connectionsWithoutReply = connectionsWithoutReply
        self.demotions = demotions
        self.connectionsWithoutRoute = connectionsWithoutRoute
        self.dnsQueriesWithoutReply = dnsQueriesWithoutReply
        self.lines = lines
        self.skipped = skipped
        self.lost = lost
        self.lastClue = parts.count > 1 ? String(parts[1]) : ""
        self.lastClueDestination = parts.count > 2 ? String(parts[2]) : ""
        self.lastClueOutbound = parts.count > 3 ? String(parts[3]) : ""
    }
}

public enum XrayCore {
    public static let controller: XrayCoreManager = XrayCoreManager()

    /// Reads the Go runtime memory counters. Returns nil when the values cannot
    /// be parsed.
    public static func memoryStats() -> GoMemoryStats? {
        GoMemoryStats(serialized: LibxraygoGoMemoryStats())
    }

    /// Runs a garbage collection and returns as much unused memory to the
    /// operating system as the Go runtime can. Blocks until it completes.
    public static func freeOSMemory() {
        LibxraygoGoFreeOSMemory()
    }

    /// The allocation sites holding the most live heap memory, largest first,
    /// one per line. Runs a garbage collection first, so it is not cheap — call
    /// it when diagnosing retention, not on a timer.
    public static func heapProfile(top: Int = 12) -> String {
        LibxraygoGoHeapProfile(top)
    }

    /// Starts the trace log: a copy in a file of all that xray-core logs, at
    /// the debug level and with its access log and DNS log, each line with the
    /// time of day in front, in the time zone of the device at the start. The log of the configuration does not change, and
    /// xray-core does not restart. The trace log stays on when xray-core
    /// restarts, until `stopTraceLog()`.
    ///
    /// The file is appended to. When it reaches `maxBytes` it becomes the older
    /// file (for "xray.log": "xray.1.log", which replaces the last older file)
    /// and a new file starts. 0 means no limit. The directory must exist.
    ///
    /// A trace log that runs is stopped first, and the counters start at zero.
    public static func startTraceLog(at file: URL, maxBytes: Int64) throws {
        var error: NSError?
        // The Go runtime does not know the time zone of the device on iOS
        if !LibxraygoStartTraceLog(file.path, maxBytes, TimeZone.current.secondsFromGMT(), &error) {
            throw error ?? CocoaError(.fileWriteUnknown)
        }
    }

    /// Stops the trace log and closes its file.
    public static func stopTraceLog() {
        LibxraygoStopTraceLog()
    }

    /// What the trace log has seen since it started. Cheap enough to call each
    /// second. The values stay after `stopTraceLog()`.
    public static func traceLogCounters() -> XrayTraceLogCounters? {
        XrayTraceLogCounters(serialized: LibxraygoTraceLogCounters())
    }
    
    public static func run(config: Data, assets: URL) -> Result<Void, NEVPNError> {
        guard let dataStr = String(data: config, encoding: .utf8) else {
            return .failure(NEVPNError(.configurationReadWriteFailed))
        }

        let group = DispatchGroup()
        var taskResult: Result<Void, NEVPNError> = .failure(NEVPNError(.configurationReadWriteFailed))
        
        group.enter()
        
        Task {
            let result = await controller.start(config: dataStr, assets: assets)
            switch result {
            case .failure(let error):
                switch error {
                case .connectionFailed:
                    taskResult = .failure(NEVPNError(.connectionFailed))
                case .invalidConfiguration:
                    taskResult = .failure(NEVPNError(.configurationInvalid))
                }
            case .success:
                taskResult = .success(())
            }
            group.leave()
        }
        
        group.wait()
        
        return taskResult
    }

    public static func quit() {
        Task {
            await controller.stop()
        }
    }
}
