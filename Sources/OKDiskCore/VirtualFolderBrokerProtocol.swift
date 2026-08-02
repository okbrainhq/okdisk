import Darwin
import Foundation

// MARK: - M5 T5.1 Mount-broker control protocol
//
// The long-lived OKDiskMountBroker owns every background DAV gateway, cache, RPC client, and mount
// session. The CLI and the app talk to it over a PRIVATE per-user Unix-domain socket under the
// selected config/DB directory (mode 0600). The wire protocol is the same shape as the LAN RPC:
// a 4-byte big-endian length prefix followed by exactly that many bytes of UTF-8 JSON.
//
// The broker never exposes the session capability — records carry only the SHA-256 of the mount
// source (which embeds the capability), and remote records carry host/port but NEVER the token.

/// The path mode for an on-demand mount: `.direct` (the requested path is the mountpoint),
/// `.volumes` (mount under /Volumes + symlink at the requested path — the macOS 26.4+ interactive
/// fallback), or `.auto` (choose direct unless the requested path already lives under /Volumes).
public enum VirtualMountPathModePreference: String, Codable, Sendable {
    case direct
    case volumes
    case auto
}

/// The default on-disk socket path for the per-user mount broker, beside `okdisk.db`.
public let okdiskBrokerSocketName = "okdisk-vfolder-broker.sock"

/// The broker identity reported by `ping` (also persisted in registry entries for ownership checks).
public struct VirtualFolderBrokerPong: Codable, Equatable, Sendable {
    public var brokerPID: Int32
    /// Boot-relative process start time (seconds + microseconds) — identity, not a date.
    public var brokerProcessStartTime: Double
    public var socketPath: String
    /// The registry schema version the broker writes (3 for broker-owned entries).
    public var schemaVersion: Int
    /// Count of live sessions the broker currently owns.
    public var sessionCount: Int

    public init(brokerPID: Int32, brokerProcessStartTime: Double, socketPath: String,
                schemaVersion: Int, sessionCount: Int) {
        self.brokerPID = brokerPID
        self.brokerProcessStartTime = brokerProcessStartTime
        self.socketPath = socketPath
        self.schemaVersion = schemaVersion
        self.sessionCount = sessionCount
    }
}

/// The parameters of a `mountLocal`/`mountRemote` request.
public struct VirtualFolderBrokerMountRequest: Codable, Equatable, Sendable {
    public var name: String
    public var requestedPath: String
    public var pathMode: VirtualMountPathModePreference
    /// Remote mounts: RPC server host/port and the LOCAL token-file path. The broker reads the token
    /// from the file itself — the token is never transmitted over the control socket.
    public var host: String?
    public var port: UInt16?
    public var tokenFile: String?

    public init(name: String, requestedPath: String,
                pathMode: VirtualMountPathModePreference = .auto,
                host: String? = nil, port: UInt16? = nil, tokenFile: String? = nil) {
        self.name = name
        self.requestedPath = requestedPath
        self.pathMode = pathMode
        self.host = host
        self.port = port
        self.tokenFile = tokenFile
    }
}

/// A snapshot of a broker-owned mount, as returned by `mounted`/`list`.
public struct VirtualFolderBrokerMountRecord: Codable, Equatable, Sendable {
    public var sessionID: String
    public var name: String
    /// `onDemandLocal` or `onDemandRemote`.
    public var mode: String
    /// The path the user asked for (where a symlink lives in `.volumes` mode).
    public var requestedPath: String
    /// The canonical path the filesystem is actually mounted at (may be a /Volumes path).
    public var actualMountPath: String
    public var gatewayPort: UInt16
    public var mountedAt: String
    /// Registry/session state: `mounted`, `unmounting`, `stopped`, `failed`, `stale`.
    public var state: String
    /// `local` or `remote`.
    public var backendKind: String
    /// Stable identity: `local:<sha256(canonical-db-path)>` or `rpc:<serverID>`.
    public var backendIdentity: String
    /// RPC server identity for remote mounts (never a token).
    public var remoteHost: String?
    public var remotePort: UInt16?
    /// Replica store IDs that were offline and skipped on the last mutation.
    public var skippedReplicas: [String]
    public var failure: String?
    /// Full loopback DAV root URL including the capability — response-only field set ONLY on live
    /// gateway-only (env-gated `OKDISK_E2E_NONINTERACTIVE=1` test-mode) responses. Never copied into
    /// `VirtualFolderMountRegistryEntry`, the DAV access log, broker operational logs, or production
    /// responses; a record reconstructed from the registry always has nil here.
    public var gatewayRootURL: String?
    /// Execution-mode marker: `false` only for a live gateway-only session. It is a response
    /// convenience, NOT a replacement for live mount-table state; registry-reconstructed records
    /// report `true`.
    public var filesystemMounted: Bool

    public init(sessionID: String, name: String, mode: String, requestedPath: String,
                actualMountPath: String, gatewayPort: UInt16, mountedAt: String, state: String,
                backendKind: String, backendIdentity: String, remoteHost: String? = nil,
                remotePort: UInt16? = nil, skippedReplicas: [String] = [], failure: String? = nil,
                gatewayRootURL: String? = nil, filesystemMounted: Bool = true) {
        self.sessionID = sessionID
        self.name = name
        self.mode = mode
        self.requestedPath = requestedPath
        self.actualMountPath = actualMountPath
        self.gatewayPort = gatewayPort
        self.mountedAt = mountedAt
        self.state = state
        self.backendKind = backendKind
        self.backendIdentity = backendIdentity
        self.remoteHost = remoteHost
        self.remotePort = remotePort
        self.skippedReplicas = skippedReplicas
        self.failure = failure
        self.gatewayRootURL = gatewayRootURL
        self.filesystemMounted = filesystemMounted
    }

    /// Builds a record from a registry entry (used by `list`/`doctor` when no live session exists).
    /// Reconstructed records never carry the capability URL and report `filesystemMounted == true`.
    public init(entry: VirtualFolderMountRegistryEntry) {
        self.init(
            sessionID: entry.sessionID,
            name: entry.name,
            mode: entry.mode.rawValue,
            requestedPath: entry.requestedPath,
            actualMountPath: entry.actualMountPath,
            gatewayPort: entry.gatewayPort,
            mountedAt: entry.mountedAt,
            state: entry.state,
            backendKind: entry.backendKind ?? (entry.mode == .onDemandRemote ? "remote" : "local"),
            backendIdentity: entry.backendIdentity ?? "",
            remoteHost: entry.remoteHost,
            remotePort: entry.remotePort,
            skippedReplicas: entry.skippedReplicas ?? [],
            failure: entry.failure
        )
    }
}

/// The `/Volumes`-fallback doctor: whether the requested path exists, is user-owned, is a directory,
/// is empty, and whether the OS is macOS 26.4+ (where a direct custom path may prompt or be denied).
public struct VirtualFolderBrokerPathDoctor: Codable, Equatable, Sendable {
    public var path: String
    public var exists: Bool
    public var isDirectory: Bool
    public var isUserOwned: Bool
    public var isEmpty: Bool
    /// True when this macOS version (26.4+) may reject/deny a direct custom mount path.
    public var directPathCaveat: Bool

    public init(path: String, exists: Bool, isDirectory: Bool, isUserOwned: Bool,
                isEmpty: Bool, directPathCaveat: Bool) {
        self.path = path
        self.exists = exists
        self.isDirectory = isDirectory
        self.isUserOwned = isUserOwned
        self.isEmpty = isEmpty
        self.directPathCaveat = directPathCaveat
    }
}

/// The remote-server doctor: whether the RPC server is reachable and (if a token file was supplied)
/// whether authentication succeeded.
public struct VirtualFolderBrokerServerDoctor: Codable, Equatable, Sendable {
    public var host: String
    public var port: UInt16
    /// `reachable`, `unreachable`, or `authFailed`.
    public var status: String
    public var serverID: String?
    public var detail: String?

    public init(host: String, port: UInt16, status: String, serverID: String? = nil, detail: String? = nil) {
        self.host = host
        self.port = port
        self.status = status
        self.serverID = serverID
        self.detail = detail
    }
}

/// The full `doctor` report. Everything is computed from live state (broker identity, mount table,
/// filesystem, OS) — never from the registry JSON alone.
public struct VirtualFolderBrokerDoctorReport: Codable, Equatable, Sendable {
    /// Whether the broker process is alive and answered (always true for a broker-served report).
    public var brokerAlive: Bool
    public var brokerPID: Int32?
    public var brokerStartTime: Double?
    public var socketPath: String?
    /// Whether `/sbin/mount_webdav` exists and is executable.
    public var helperPresent: Bool
    public var osVersion: String
    /// Whether an interactive console (GUI) session is present (heuristic via utmpx USER_PROCESS).
    public var guiSessionActive: Bool
    public var path: VirtualFolderBrokerPathDoctor?
    public var server: VirtualFolderBrokerServerDoctor?
    public var mounts: [VirtualFolderBrokerMountRecord]
    /// Mount-table rows that are live but whose owning gateway is dead (stale; force-unmount needed).
    public var staleMounts: [VirtualFolderBrokerMountRecord]

    public init(brokerAlive: Bool, brokerPID: Int32?, brokerStartTime: Double?, socketPath: String?,
                helperPresent: Bool, osVersion: String, guiSessionActive: Bool,
                path: VirtualFolderBrokerPathDoctor?, server: VirtualFolderBrokerServerDoctor?,
                mounts: [VirtualFolderBrokerMountRecord], staleMounts: [VirtualFolderBrokerMountRecord]) {
        self.brokerAlive = brokerAlive
        self.brokerPID = brokerPID
        self.brokerStartTime = brokerStartTime
        self.socketPath = socketPath
        self.helperPresent = helperPresent
        self.osVersion = osVersion
        self.guiSessionActive = guiSessionActive
        self.path = path
        self.server = server
        self.mounts = mounts
        self.staleMounts = staleMounts
    }
}

/// A control-socket request. `method` names the operation; the payload fields are per-method.
public struct VirtualFolderBrokerRequest: Codable, Equatable, Sendable {
    /// Client-generated correlation id (echoed in the response).
    public var id: String
    /// One of: `ping`, `mountLocal`, `mountRemote`, `unmount`, `list`, `doctor`, `shutdown`.
    public var method: String
    public var mount: VirtualFolderBrokerMountRequest?
    /// The mount name for `unmount`.
    public var name: String?
    /// Whether `unmount` should use `/sbin/umount -f`.
    public var force: Bool?
    /// The requested path to doctor (`--at <path>`).
    public var doctorPath: String?
    /// The RPC server to doctor (`--host`/`--port`).
    public var doctorHost: String?
    public var doctorPort: UInt16?
    public var doctorTokenFile: String?

    public init(id: String, method: String, mount: VirtualFolderBrokerMountRequest? = nil,
                name: String? = nil, force: Bool? = nil, doctorPath: String? = nil,
                doctorHost: String? = nil, doctorPort: UInt16? = nil, doctorTokenFile: String? = nil) {
        self.id = id
        self.method = method
        self.mount = mount
        self.name = name
        self.force = force
        self.doctorPath = doctorPath
        self.doctorHost = doctorHost
        self.doctorPort = doctorPort
        self.doctorTokenFile = doctorTokenFile
    }

    public static let methodPing = "ping"
    public static let methodMountLocal = "mountLocal"
    public static let methodMountRemote = "mountRemote"
    public static let methodUnmount = "unmount"
    public static let methodList = "list"
    public static let methodDoctor = "doctor"
    public static let methodShutdown = "shutdown"
}

/// A control-socket response. `ok` is false exactly when `errorCode`/`errorMessage` are set.
public struct VirtualFolderBrokerResponse: Codable, Equatable, Sendable {
    public var id: String
    public var ok: Bool
    public var errorCode: String?
    public var errorMessage: String?
    public var pong: VirtualFolderBrokerPong?
    public var mount: VirtualFolderBrokerMountRecord?
    public var mounts: [VirtualFolderBrokerMountRecord]?
    public var doctor: VirtualFolderBrokerDoctorReport?

    public init(id: String, ok: Bool, errorCode: String? = nil, errorMessage: String? = nil,
                pong: VirtualFolderBrokerPong? = nil, mount: VirtualFolderBrokerMountRecord? = nil,
                mounts: [VirtualFolderBrokerMountRecord]? = nil, doctor: VirtualFolderBrokerDoctorReport? = nil) {
        self.id = id
        self.ok = ok
        self.errorCode = errorCode
        self.errorMessage = errorMessage
        self.pong = pong
        self.mount = mount
        self.mounts = mounts
        self.doctor = doctor
    }
}

/// A broker-side error surfaced to clients with a stable machine code plus a human message.
public struct VirtualFolderBrokerErrorPayload: Codable, Equatable, Sendable {
    public var code: String
    public var message: String

    public init(code: String, message: String) {
        self.code = code
        self.message = message
    }
}

/// Errors thrown by the control client (connection problems) or decoded from a failed response.
public enum VirtualFolderBrokerError: Error, Equatable, CustomStringConvertible {
    case connectionFailed(String)
    case timedOut
    case brokerRejected(code: String, message: String)
    case protocolError(String)

    public var description: String {
        switch self {
        case .connectionFailed(let message): return "cannot reach the mount broker: \(message)"
        case .timedOut: return "the mount broker did not respond in time"
        case .brokerRejected(let code, let message): return "\(message) (\(code))"
        case .protocolError(let message): return "mount broker protocol error: \(message)"
        }
    }
}

/// Framing helpers for the broker control socket — the same 4-byte big-endian length + JSON shape
/// used by the LAN RPC, but with a smaller defensive ceiling (control messages are tiny).
public enum VirtualFolderBrokerFraming {
    /// The maximum control-frame payload (16 MiB — far larger than any control message needs).
    public static let maxFrameLength = 16 * 1024 * 1024

    public static func frame(_ payload: Data) -> Data {
        var frame = Data()
        var length = UInt32(payload.count).bigEndian
        withUnsafeBytes(of: &length) { frame.append(contentsOf: $0) }
        frame.append(payload)
        return frame
    }

    public static func encode<T: Encodable>(_ value: T) throws -> Data {
        frame(try okdiskJSONEncoder().encode(value))
    }

    /// Reads one length-prefixed frame payload from `fd`. Returns nil on EOF at a frame boundary.
    /// Throws on a corrupt/oversized prefix or a short read.
    public static func readFrame(from fd: Int32) throws -> Data? {
        var prefix = [UInt8](repeating: 0, count: 4)
        var prefixOffset = 0
        while prefixOffset < 4 {
            let n = read(fd, &prefix[prefixOffset], 4 - prefixOffset)
            if n == 0 { return nil }  // EOF (at a frame boundary, or mid-prefix — both clean EOF)
            if n < 0 {
                if errno == EINTR { continue }
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
            prefixOffset += n
        }
        let length = Int(UInt32(prefix[0]) << 24 | UInt32(prefix[1]) << 16 | UInt32(prefix[2]) << 8 | UInt32(prefix[3]))
        guard length > 0, length <= maxFrameLength else {
            throw POSIXError(.EINVAL)
        }
        var payload = Data(count: length)
        var payloadOffset = 0
        while payloadOffset < length {
            let n = payload.withUnsafeMutableBytes { (raw: UnsafeMutableRawBufferPointer) -> Int in
                read(fd, raw.baseAddress!.advanced(by: payloadOffset), length - payloadOffset)
            }
            if n == 0 { throw POSIXError(.EIO) }  // EOF mid-frame
            if n < 0 {
                if errno == EINTR { continue }
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
            payloadOffset += n
        }
        return payload
    }
}

// MARK: - Control client

/// A synchronous, one-shot control client for the broker's Unix-domain control socket.
///
/// The client connects (with a bounded timeout), sends a length-prefixed JSON request, waits for the
/// correlated response, and closes. It is intentionally simple and blocking: control requests are
/// tiny, rare, and issued from the CLI/app actor off the UI thread.
public struct VirtualFolderBrokerControlClient: Sendable {
    public let socketPath: String
    /// How long to wait for a connect + response (default 10s; mount operations may take longer).
    public var timeout: TimeInterval

    public init(socketPath: String, timeout: TimeInterval = 10) {
        self.socketPath = socketPath
        self.timeout = timeout
    }

    /// Whether a broker currently answers at the socket (quick ping).
    public func ping(timeout: TimeInterval? = nil) -> VirtualFolderBrokerPong? {
        let request = VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodPing)
        guard let response = try? send(request, timeout: timeout ?? self.timeout) else { return nil }
        return response.pong
    }

    /// Sends a request and returns the correlated response, throwing on connection/timeout failures
    /// and on broker-rejected responses.
    @discardableResult
    public func send(_ request: VirtualFolderBrokerRequest, timeout: TimeInterval? = nil) throws -> VirtualFolderBrokerResponse {
        let effectiveTimeout = timeout ?? self.timeout
        let deadline = Date().addingTimeInterval(effectiveTimeout)
        let fd = try Self.connect(socketPath: socketPath, deadline: deadline)
        defer { close(fd) }
        // Disable SIGPIPE so a closed peer surfaces as EPIPE on write, not a process kill.
        var noSignal: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &noSignal, socklen_t(MemoryLayout<Int32>.size))
        try okdiskWriteAll(fd, VirtualFolderBrokerFraming.encode(request))
        guard let payload = try VirtualFolderBrokerFraming.readFrame(from: fd) else {
            throw VirtualFolderBrokerError.connectionFailed("empty response")
        }
        let response = try okdiskJSONDecoder().decode(VirtualFolderBrokerResponse.self, from: payload)
        guard response.id == request.id else {
            throw VirtualFolderBrokerError.protocolError("response id \(response.id) does not match request \(request.id)")
        }
        guard response.ok else {
            throw VirtualFolderBrokerError.brokerRejected(
                code: response.errorCode ?? "error",
                message: response.errorMessage ?? "the mount broker rejected the request"
            )
        }
        return response
    }

    /// Connects to the Unix socket, retrying connect() with a small sleep until `deadline`.
    private static func connect(socketPath: String, deadline: Date) throws -> Int32 {
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw VirtualFolderBrokerError.connectionFailed("socket(): \(String(cString: strerror(errno)))") }
        var address = sockaddr_un()
        address.sun_family = sa_family_t(AF_UNIX)
        let pathBytes = Array(socketPath.utf8)
        guard pathBytes.count < MemoryLayout.size(ofValue: address.sun_path) else {
            close(fd)
            throw VirtualFolderBrokerError.connectionFailed("socket path too long: \(socketPath)")
        }
        // sun_path is a CChar tuple on Darwin (starting at offset 2 after sun_len/sun_family); fill
        // it through the struct's raw bytes so no subscript-on-tuple is needed.
        withUnsafeMutableBytes(of: &address) { raw in
            for (index, byte) in pathBytes.enumerated() {
                raw[2 + index] = byte
            }
            raw[2 + pathBytes.count] = 0
        }
        var lastError: Int32 = 0
        while Date() < deadline {
            let result = withUnsafePointer(to: &address) { pointer in
                pointer.withMemoryRebound(to: sockaddr.self, capacity: 1) { sockaddrPointer in
                    Darwin.connect(fd, sockaddrPointer, socklen_t(MemoryLayout<sockaddr_un>.size))
                }
            }
            if result == 0 { return fd }
            lastError = errno
            if lastError == EINTR { continue }
            if lastError == ECONNREFUSED || lastError == ENOENT {
                // Broker not up yet (or the socket file is stale) — retry briefly.
                usleep(50_000)
                continue
            }
            close(fd)
            throw VirtualFolderBrokerError.connectionFailed(String(cString: strerror(lastError)))
        }
        close(fd)
        throw VirtualFolderBrokerError.connectionFailed("connection to \(socketPath) timed out (\(String(cString: strerror(lastError))))")
    }
}

// MARK: - Broker process launcher (shared by the CLI and the app)

/// Resolves and spawns the long-lived mount broker, waiting until it answers `ping`.
///
/// Executable resolution order:
///   1. `OKDISK_MOUNT_BROKER` environment override (tests / custom installs);
///   2. a `OKDiskMountBroker` binary next to the running executable (dev `.build/debug`);
///   3. `OKDisk[-Dev].app/Contents/Helpers/OKDiskMountBroker` (bundled by scripts/build.sh).
public enum VirtualFolderBrokerLauncher: Sendable {
    public static let environmentOverrideKey = "OKDISK_MOUNT_BROKER"

    public static func resolveBrokerExecutable() -> URL? {
        if let override = ProcessInfo.processInfo.environment[environmentOverrideKey], !override.isEmpty {
            let url = URL(fileURLWithPath: override)
            if FileManager.default.isExecutableFile(atPath: url.path) { return url }
        }
        let sibling = URL(fileURLWithPath: CommandLine.arguments.first ?? "").deletingLastPathComponent()
            .appendingPathComponent("OKDiskMountBroker")
        if FileManager.default.isExecutableFile(atPath: sibling.path) { return sibling }
        if let bundle = Bundle.main.bundleURL.absoluteString.isEmpty ? nil : Bundle.main.bundleURL {
            let helper = bundle.appendingPathComponent("Contents/Helpers/OKDiskMountBroker")
            if FileManager.default.isExecutableFile(atPath: helper.path) { return helper }
        }
        return nil
    }

    /// Spawns the broker with `--config <configPath>` (when non-nil) and waits up to `waitSeconds`
    /// for it to answer `ping` at `socketPath`. Returns the spawned process. Throws if the binary is
    /// missing or the broker does not come up.
    @discardableResult
    public static func launch(configPath: String?, socketPath: String,
                              waitSeconds: TimeInterval = 10) throws -> Process {
        var arguments: [String] = []
        if let configPath, !configPath.isEmpty {
            arguments += ["--config", configPath]
        }
        return try launch(arguments: arguments, socketPath: socketPath, waitSeconds: waitSeconds)
    }

    /// Spawns the broker with explicit `arguments` and waits up to `waitSeconds` for it to answer
    /// `ping` at `socketPath`. Returns the spawned process. Throws if the binary is missing or the
    /// broker does not come up.
    @discardableResult
    public static func launch(arguments: [String], socketPath: String,
                              waitSeconds: TimeInterval = 10) throws -> Process {
        guard let executable = resolveBrokerExecutable() else {
            throw VirtualFolderBrokerError.connectionFailed(
                "OKDiskMountBroker binary not found (set \(environmentOverrideKey) or bundle it in Contents/Helpers/)"
            )
        }
        let process = Process()
        process.executableURL = executable
        var processArguments = arguments
        if let registryOverride = ProcessInfo.processInfo.environment["OKDISK_VMOUNT_REGISTRY"] {
            processArguments += ["--registry", registryOverride]
        }
        process.arguments = processArguments
        // The broker is long-lived; detach stdout/stderr so it outlives this process.
        process.standardOutput = FileHandle.nullDevice
        process.standardError = FileHandle.nullDevice
        try process.run()

        let client = VirtualFolderBrokerControlClient(socketPath: socketPath)
        let deadline = Date().addingTimeInterval(waitSeconds)
        while Date() < deadline {
            if client.ping() != nil { return process }
            if process.isRunning == false {
                throw VirtualFolderBrokerError.connectionFailed("broker exited during startup")
            }
            usleep(50_000)
        }
        throw VirtualFolderBrokerError.connectionFailed("broker did not become ready within \(Int(waitSeconds))s")
    }

    /// The default broker socket path beside the config DB directory.
    public static func socketPath(dbDirectory: String) -> String {
        dbDirectory + "/" + okdiskBrokerSocketName
    }
}
