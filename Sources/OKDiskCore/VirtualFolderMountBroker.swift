import Darwin
import Foundation

// MARK: - M5 T5.1 Long-lived mount broker
//
// `VirtualFolderMountBroker` is the durable lifecycle owner of on-demand mounts. It is the SOLE
// owner of background DAV gateways, caches, RPC clients, and `VirtualFolderMountSession` instances,
// and it serves a private per-user Unix-domain control socket (mode 0600) to the CLI and the app.
//
// Invariants upheld here:
//   - Lifecycle changes are serialized in this actor (one mount/unmount at a time).
//   - Stop order is the T3.1 invariant: unmount (and poll the mount table) BEFORE stopping any
//     gateway. The broker never terminates a gateway under a live mount.
//   - The registry is never trusted on PID alone: every entry is validated against PID + process
//     start time, the control-socket path, the capability hash of the live mount source, and the
//     kernel mount table before it is adopted, pruned, or reported.
//   - The capability and any LAN token are never persisted and never leave this process.

/// A broker-owned session bundle: the mount session plus the resources that must outlive it
/// (backends, caches, RPC clients) and the last known registry snapshot.
final class OwnedBrokerMountSession: @unchecked Sendable {
    let session: VirtualFolderMountSession
    let cache: VirtualFolderReadCache
    /// The RPC client for remote mounts (nil for local) — closed only AFTER the session stops.
    var remoteClient: VirtualFolderClient?
    var record: VirtualFolderBrokerMountRecord
    var registryEntry: VirtualFolderMountRegistryEntry?

    init(session: VirtualFolderMountSession, cache: VirtualFolderReadCache,
         remoteClient: VirtualFolderClient?, record: VirtualFolderBrokerMountRecord,
         registryEntry: VirtualFolderMountRegistryEntry?) {
        self.session = session
        self.cache = cache
        self.remoteClient = remoteClient
        self.record = record
        self.registryEntry = registryEntry
    }
}

/// Lock-guarded runtime for the POSIX AF_UNIX control socket. The accept loop and per-connection
/// handlers run on background queues and must not touch actor-isolated state directly, so the file
/// descriptors and running flag live here behind a lock; requests are handed to the broker actor via
/// a closure.
final class BrokerControlSocketRuntime: @unchecked Sendable {
    private let lock = NSLock()
    private var listenerFD: Int32 = -1
    private var running = false
    /// The request dispatcher (the broker actor's `handle`). Set at start; never nil afterwards.
    var handleRequest: (@Sendable (VirtualFolderBrokerRequest) async -> VirtualFolderBrokerResponse)?

    /// Starts the accept loop for `fd`. No-op if a loop is already running.
    func start(listenerFD fd: Int32) {
        lock.lock()
        listenerFD = fd
        running = true
        lock.unlock()
        let queue = DispatchQueue(label: "okdisk.broker.accept")
        queue.async { [weak self] in
            while let self, self.acceptNext() >= 0 { /* acceptNext dispatches each client */ }
        }
    }

    /// Accepts and dispatches one client, or returns -1 when the socket is closed.
    private func acceptNext() -> Int32 {
        lock.lock()
        let fd = listenerFD
        let shouldRun = running
        lock.unlock()
        guard shouldRun, fd >= 0 else { return -1 }
        let clientFD = accept(fd, nil, nil)
        if clientFD < 0 {
            let error = errno
            if error == EINTR { return 0 }
            if error == EBADF || error == EINVAL { return -1 }
            return 0
        }
        dispatch(clientFD)
        return 0
    }

    private func dispatch(_ clientFD: Int32) {
        // A client disconnect mid-write must surface as EPIPE, never kill the broker.
        var noSignal: Int32 = 1
        setsockopt(clientFD, SOL_SOCKET, SO_NOSIGPIPE, &noSignal, socklen_t(MemoryLayout<Int32>.size))
        let queue = DispatchQueue(label: "okdisk.broker.conn.\(clientFD)")
        queue.async { [weak self] in
            guard let self else { close(clientFD); return }
            while true {
                do {
                    guard let payload = try VirtualFolderBrokerFraming.readFrame(from: clientFD) else { break }
                    let request = try okdiskJSONDecoder().decode(VirtualFolderBrokerRequest.self, from: payload)
                    // Bridge the async actor call into this synchronous queue: the actor handles the
                    // request (lifecycle changes are serialized), then the response is written from
                    // this queue — one in-flight request per connection, in order.
                    let gate = DispatchSemaphore(value: 0)
                    var response: VirtualFolderBrokerResponse?
                    let handler = self.handleRequest
                    let fallback = VirtualFolderBrokerResponse(
                        id: request.id, ok: false, errorCode: "shutdown",
                        errorMessage: "broker is shutting down"
                    )
                    Task {
                        response = await handler?(request) ?? fallback
                        gate.signal()
                    }
                    gate.wait()
                    if let response {
                        try okdiskWriteAll(clientFD, VirtualFolderBrokerFraming.encode(response))
                    }
                } catch {
                    close(clientFD)
                    return
                }
            }
            close(clientFD)
        }
    }

    /// Stops accepting and closes the listener. Safe to call multiple times.
    func stop() {
        lock.lock()
        running = false
        let fd = listenerFD
        listenerFD = -1
        lock.unlock()
        if fd >= 0 { close(fd) }
    }
}

/// The long-lived mount broker. Constructed by the OKDiskMountBroker executable (production) or by
/// tests with injected fakes (never a real mount).
public actor VirtualFolderMountBroker {
    public struct Configuration: Sendable {
        /// The directory beside `okdisk.db` (registry + control socket live here).
        public var configDirectory: String
        /// The mount registry path (defaults to `<configDirectory>/okdisk-vfolder-mounts.json`).
        public var registryPath: String
        /// The control-socket path (defaults to `<configDirectory>/okdisk-vfolder-broker.sock`).
        public var socketPath: String
        /// `.filesystem` (production) or `.gatewayOnly` (env-gated non-interactive e2e). Gateway-only
        /// sessions live solely in the actor's in-memory `sessions` dictionary: no registry entry,
        /// no mount helper, no mount-table interaction.
        public var executionMode: VirtualFolderMountExecutionMode
        public var processRunner: any VirtualMountProcessRunning
        public var mountTable: any VirtualFolderMountTableVerifying
        /// Optional gateway read-cache root override (defaults to OKDISK_VMOUNT_CACHE_DIR or the
        /// standard ~/Library/Caches/OKDisk/VirtualMounts/v1).
        public var cacheRootOverride: String?
        /// Optional DAV access-log path (defaults to OKDISK_VMOUNT_ACCESS_LOG or
        /// `<configDirectory>/okdisk-vfolder-access.log`).
        public var accessLogPathOverride: String?
        /// Observability hook for broker lifecycle events (tests assert ordering).
        public var onLog: (@Sendable (String) -> Void)?

        public init(configDirectory: String, registryPath: String? = nil, socketPath: String? = nil,
                    executionMode: VirtualFolderMountExecutionMode = .filesystem,
                    processRunner: any VirtualMountProcessRunning = VirtualMountProcessRunner(),
                    mountTable: any VirtualFolderMountTableVerifying = VirtualFolderMountTable(),
                    cacheRootOverride: String? = nil, accessLogPathOverride: String? = nil,
                    onLog: (@Sendable (String) -> Void)? = nil) {
            self.configDirectory = configDirectory
            self.registryPath = registryPath ?? configDirectory + "/okdisk-vfolder-mounts.json"
            self.socketPath = socketPath ?? VirtualFolderBrokerLauncher.socketPath(dbDirectory: configDirectory)
            self.executionMode = executionMode
            self.processRunner = processRunner
            self.mountTable = mountTable
            self.cacheRootOverride = cacheRootOverride
            self.accessLogPathOverride = accessLogPathOverride
            self.onLog = onLog
        }
    }

    /// Schema version the broker writes for its registry entries.
    public static let registrySchemaVersion = 3

    public let engine: OKDiskEngine
    public let manager: VirtualFolderManager
    public let configuration: Configuration

    private let registry: VirtualFolderMountRegistry
    private var sessions: [String: OwnedBrokerMountSession] = [:]
    private var accessLog: AccessLogWriter?
    private let socketRuntime = BrokerControlSocketRuntime()

    public init(engine: OKDiskEngine, configuration: Configuration) {
        self.engine = engine
        self.manager = VirtualFolderManager(engine: engine)
        self.configuration = configuration
        self.registry = VirtualFolderMountRegistry(path: configuration.registryPath)
    }

    // MARK: - Lifecycle

    /// Starts the broker: reconciles the persisted registry against live state, then binds the
    /// control socket. Throws if another broker already owns the socket.
    public func start() throws {
        socketRuntime.handleRequest = { [weak self] request in
            await self?.handle(request) ?? VirtualFolderBrokerResponse(
                id: request.id, ok: false, errorCode: "shutdown", errorMessage: "broker is shutting down"
            )
        }
        reconcile()
        try bindControlSocket()
    }

    /// Reconciles the persisted registry against the socket identity, process identity, capability
    /// hashes, and the live mount table. Prunes dead-owner entries whose mount is gone; keeps (and
    /// marks `stale`) dead-owner entries whose filesystem is still mounted so `unmount --force` can
    /// clean them; never kills a reused PID (start time must match). Entries owned by OTHER live
    /// processes (e.g. an M3 foreground gateway) are left untouched.
    public func reconcile() {
        let document = registry.load()
        for entry in document.entries where entry.mode != .legacyMirror {
            let identity = entry.ownerIdentity
            let ownerAlive = okdiskOwnerIdentityMatches(pid: identity.pid, expectedStartTime: identity.startTime)
            let mountLive = !entry.actualMountPath.isEmpty && configuration.mountTable.isMounted(path: entry.actualMountPath)
            if !ownerAlive && !mountLive {
                log("reconcile: pruning stale entry \(entry.name) (owner dead, mount absent)")
                _ = try? registry.removeEntry(name: entry.name, mode: entry.mode)
            } else if !ownerAlive && mountLive {
                log("reconcile: stale mounted filesystem \(entry.name) at \(entry.actualMountPath) (owner dead; force-unmount to clean)")
                if entry.state != "stale" {
                    _ = try? registry.updateState(name: entry.name, mode: entry.mode, state: "stale", failure: entry.failure)
                }
            } else {
                log("reconcile: keeping \(entry.name) (owner \(ownerAlive ? "alive" : "dead"), mount \(mountLive ? "live" : "absent"))")
            }
        }
    }

    /// Stops every owned session (unmount FIRST, then gateway), closes RPC clients, and shuts down
    /// the control socket. Called on SIGINT/SIGTERM and by the app on quit — the broker never leaves
    /// a gateway running under a live mount.
    public func shutdown() async {
        log("shutdown: unmounting \(sessions.count) session(s)")
        for name in sessions.keys.sorted() {
            await stopSession(name: name, force: false)
        }
        socketRuntime.stop()
        if FileManager.default.fileExists(atPath: configuration.socketPath) {
            try? FileManager.default.removeItem(atPath: configuration.socketPath)
        }
    }

    // MARK: - Control requests

    /// Dispatches a control-socket request. Always answers (never throws across the socket).
    public func handle(_ request: VirtualFolderBrokerRequest) async -> VirtualFolderBrokerResponse {
        func failure(_ code: String, _ message: String) -> VirtualFolderBrokerResponse {
            VirtualFolderBrokerResponse(id: request.id, ok: false, errorCode: code, errorMessage: message)
        }
        switch request.method {
        case VirtualFolderBrokerRequest.methodPing:
            return VirtualFolderBrokerResponse(id: request.id, ok: true, pong: pong())
        case VirtualFolderBrokerRequest.methodMountLocal:
            guard let mount = request.mount else { return failure("badRequest", "mountLocal requires a mount payload") }
            do {
                let record = try await mountLocal(name: mount.name, requestedPath: mount.requestedPath, pathMode: mount.pathMode)
                return VirtualFolderBrokerResponse(id: request.id, ok: true, mount: record)
            } catch {
                return failure("mountFailed", describe(error))
            }
        case VirtualFolderBrokerRequest.methodMountRemote:
            guard let mount = request.mount else { return failure("badRequest", "mountRemote requires a mount payload") }
            do {
                let record = try await mountRemote(name: mount.name, requestedPath: mount.requestedPath,
                                                   pathMode: mount.pathMode, host: mount.host,
                                                   port: mount.port, tokenFile: mount.tokenFile)
                return VirtualFolderBrokerResponse(id: request.id, ok: true, mount: record)
            } catch {
                return failure("mountFailed", describe(error))
            }
        case VirtualFolderBrokerRequest.methodUnmount:
            guard let name = request.name else { return failure("badRequest", "unmount requires a name") }
            do {
                let record = try await unmount(name: name, force: request.force ?? false)
                return VirtualFolderBrokerResponse(id: request.id, ok: true, mount: record)
            } catch {
                return failure("unmountFailed", describe(error))
            }
        case VirtualFolderBrokerRequest.methodList:
            return VirtualFolderBrokerResponse(id: request.id, ok: true, mounts: list())
        case VirtualFolderBrokerRequest.methodDoctor:
            let report = await doctor(path: request.doctorPath, host: request.doctorHost,
                                      port: request.doctorPort, tokenFile: request.doctorTokenFile)
            return VirtualFolderBrokerResponse(id: request.id, ok: true, doctor: report)
        case VirtualFolderBrokerRequest.methodShutdown:
            await shutdown()
            return VirtualFolderBrokerResponse(id: request.id, ok: true)
        default:
            return failure("unknownMethod", "unknown control method: \(request.method)")
        }
    }

    // MARK: - Mount operations

    /// Mounts a LOCAL virtual folder as a real WebDAV filesystem. Throws on any failure; nothing is
    /// registered unless the kernel mount table verified.
    public func mountLocal(name: String, requestedPath: String,
                           pathMode: VirtualMountPathModePreference) async throws -> VirtualFolderBrokerMountRecord {
        let mode = resolvePathMode(pathMode, requestedPath: requestedPath)
        let backend = LocalVirtualFolderAccessBackend(manager: manager)
        let backendIdentity = "local:" + okdiskSHA256Hex(configuration.configDirectory)
        let cache = makeCache()
        return try await startSession(name: name, requestedPath: requestedPath, pathMode: mode,
                                      backend: backend, lockBackend: LocalVirtualFolderLockBackend(),
                                      cache: cache, backendKind: "local", backendIdentity: backendIdentity,
                                      remoteHost: nil, remotePort: nil, remoteClient: nil)
    }

    /// Mounts a REMOTE virtual folder (v2 RPC server) as a real WebDAV filesystem through a local
    /// loopback gateway. The token is read from `tokenFile` BY THE BROKER — never transmitted over
    /// the control socket and never persisted.
    public func mountRemote(name: String, requestedPath: String, pathMode: VirtualMountPathModePreference,
                            host: String?, port: UInt16?, tokenFile: String?) async throws -> VirtualFolderBrokerMountRecord {
        guard let host, !host.isEmpty else { throw VirtualFolderMountSessionError.invalidRequestedPath("remote mount requires a host") }
        guard let port else { throw VirtualFolderMountSessionError.invalidRequestedPath("remote mount requires a port") }
        guard let tokenFile else { throw VirtualFolderMountSessionError.invalidRequestedPath("remote mount requires --token-file") }
        guard let token = readTokenFile(tokenFile) else {
            throw VirtualFolderMountSessionError.invalidRequestedPath("cannot read --token-file: \(tokenFile)")
        }
        let mode = resolvePathMode(pathMode, requestedPath: requestedPath)
        let client = VirtualFolderClient(host: host, port: port)
        let serverInfo: VirtualFolderServerInfo
        do {
            serverInfo = try await client.connectV2(token: token)
        } catch {
            client.close()
            throw error
        }
        let backend = RemoteVirtualFolderAccessBackend(client: client, serverInfo: serverInfo)
        let cache = makeCache()
        return try await startSession(name: name, requestedPath: requestedPath, pathMode: mode,
                                      backend: backend, lockBackend: backend,
                                      cache: cache, backendKind: "remote",
                                      backendIdentity: "rpc:" + serverInfo.serverID,
                                      remoteHost: host, remotePort: port, remoteClient: client)
    }

    /// Unmounts a session (or cleans a stale registry entry): unmount FIRST (polling the mount
    /// table), then stop the gateway, then close the RPC client, then drop the registry entry.
    public func unmount(name: String, force: Bool) async throws -> VirtualFolderBrokerMountRecord {
        if let owned = sessions[name] {
            await stopSession(name: name, force: force)
            return owned.record
        }
        // No live session: clean a stale/dead-owner entry (e.g. from a previous broker or a killed
        // foreground gateway) — validate the live mount row + capability hash first.
        let mode: VirtualFolderMountRegistryMode
        if registry.entry(name: name, mode: .onDemandLocal) != nil {
            mode = .onDemandLocal
        } else if registry.entry(name: name, mode: .onDemandRemote) != nil {
            mode = .onDemandRemote
        } else {
            throw VirtualFolderMountSessionError.invalidRequestedPath("no on-demand mount registered: \(name)")
        }
        guard let entry = registry.entry(name: name, mode: mode) else {
            throw VirtualFolderMountSessionError.invalidRequestedPath("no on-demand mount registered: \(name)")
        }
        let table = configuration.mountTable
        guard let row = table.stat(at: entry.actualMountPath),
              row.filesystemType.lowercased().hasPrefix("webdav"),
              okdiskSHA256Hex(row.source) == entry.capabilityHash else {
            // The mount is gone entirely: just drop the stale entry.
            _ = try registry.removeEntry(name: name, mode: mode)
            var record = VirtualFolderBrokerMountRecord(entry: entry)
            record.state = "stopped"
            return record
        }
        let result = try await configuration.processRunner.run(
            executableURL: URL(fileURLWithPath: "/sbin/umount"),
            arguments: force ? ["-f", entry.actualMountPath] : [entry.actualMountPath]
        )
        if result.terminationStatus != 0, table.isMounted(path: entry.actualMountPath) {
            throw VirtualFolderMountSessionError.unmountFailed(
                "/sbin/umount exited \(result.terminationStatus): \(result.standardError)"
            )
        }
        _ = try registry.removeEntry(name: name, mode: mode)
        var record = VirtualFolderBrokerMountRecord(entry: entry)
        record.state = "stopped"
        log("unmounted stale entry \(name) from \(entry.actualMountPath)")
        return record
    }

    /// Every mount the broker knows about: live sessions plus registry entries not covered by a live
    /// session (stale/dead-owner mounts still in the mount table).
    public func list() -> [VirtualFolderBrokerMountRecord] {
        var records: [VirtualFolderBrokerMountRecord] = []
        var seen = Set<String>()
        for name in sessions.keys.sorted() {
            if let owned = sessions[name] {
                records.append(owned.record)
                seen.insert(name)
            }
        }
        for entry in registry.entries(mode: .onDemandLocal) + registry.entries(mode: .onDemandRemote) {
            if !seen.contains(entry.name) {
                records.append(VirtualFolderBrokerMountRecord(entry: entry))
            }
        }
        return records.sorted { $0.name < $1.name }
    }

    // MARK: - Doctor

    /// The mount doctor: broker presence/identity, helper presence, OS version, active console
    /// (GUI) session, path ownership/emptiness, direct-path policy caveat, optional RPC server
    /// reachability/auth, every mount record, and stale mounted filesystems.
    public func doctor(path: String?, host: String?, port: UInt16?,
                       tokenFile: String?) async -> VirtualFolderBrokerDoctorReport {
        let pong = pong()
        var stale: [VirtualFolderBrokerMountRecord] = []
        let table = configuration.mountTable
        for entry in registry.entries(mode: .onDemandLocal) + registry.entries(mode: .onDemandRemote) {
            guard sessions[entry.name] == nil else { continue }
            let identity = entry.ownerIdentity
            let ownerAlive = okdiskOwnerIdentityMatches(pid: identity.pid, expectedStartTime: identity.startTime)
            if !ownerAlive, let row = table.stat(at: entry.actualMountPath),
               row.filesystemType.lowercased().hasPrefix("webdav"),
               okdiskSHA256Hex(row.source) == entry.capabilityHash {
                stale.append(VirtualFolderBrokerMountRecord(entry: entry))
            }
        }

        var pathDoctor: VirtualFolderBrokerPathDoctor?
        if let path {
            pathDoctor = doctorPath(path)
        }
        var serverDoctor: VirtualFolderBrokerServerDoctor?
        if let host, let port {
            serverDoctor = await doctorServer(host: host, port: port, tokenFile: tokenFile)
        }

        return VirtualFolderBrokerDoctorReport(
            brokerAlive: true,
            brokerPID: pong.brokerPID,
            brokerStartTime: pong.brokerProcessStartTime,
            socketPath: pong.socketPath,
            helperPresent: FileManager.default.isExecutableFile(atPath: "/sbin/mount_webdav"),
            osVersion: ProcessInfo.processInfo.operatingSystemVersionString,
            guiSessionActive: okdiskConsoleSessionActive(),
            path: pathDoctor,
            server: serverDoctor,
            mounts: list(),
            staleMounts: stale
        )
    }

    // MARK: - Internals

    private func startSession(name: String, requestedPath: String, pathMode: VirtualMountPathMode,
                              backend: any VirtualFolderAccessBackend,
                              lockBackend: any VirtualFolderLockBackend,
                              cache: VirtualFolderReadCache,
                              backendKind: String, backendIdentity: String,
                              remoteHost: String?, remotePort: UInt16?,
                              remoteClient: VirtualFolderClient?) async throws -> VirtualFolderBrokerMountRecord {
        // A name can only be mounted once (live session OR registry entry).
        if sessions[name] != nil {
            throw VirtualFolderMountSessionError.invalidRequestedPath("virtual folder \(name) is already mounted")
        }
        if registry.entry(name: name, mode: .onDemandLocal) != nil || registry.entry(name: name, mode: .onDemandRemote) != nil {
            throw VirtualFolderMountSessionError.invalidRequestedPath("virtual folder \(name) is already registered; unmount it first")
        }
        guard try manager.listVirtualFolders().contains(where: { $0.name == name }) else {
            throw VirtualFolderMountSessionError.invalidRequestedPath("virtual folder does not exist: \(name)")
        }

        let accessLogPath = configuration.accessLogPathOverride
            ?? ProcessInfo.processInfo.environment["OKDISK_VMOUNT_ACCESS_LOG"]
            ?? configuration.configDirectory + "/okdisk-vfolder-access.log"
        let accessLog = AccessLogWriter(path: accessLogPath)
        let session = VirtualFolderMountSession(
            name: name,
            requestedPath: requestedPath,
            backend: backend,
            lockBackend: lockBackend,
            cache: cache,
            pathMode: pathMode,
            executionMode: configuration.executionMode,
            processRunner: configuration.processRunner,
            mountTable: configuration.mountTable,
            onRequest: { method, relativePath in accessLog.append(method, relativePath) }
        )
        let info = try await session.start()

        // Gateway-only: keep the session solely in the actor's in-memory sessions dictionary. No
        // registry entry (the registry models kernel mounts and direct-unmount fallback), no
        // capability hash (there is no mount row), no fake filesystem record. The record is built
        // directly from the returned info; `gatewayRootURL` is exposed ONLY in this env-gated mode
        // and is never persisted, never written to the access log, and never logged here.
        if configuration.executionMode == .gatewayOnly {
            let mode: VirtualFolderMountRegistryMode = backendKind == "remote" ? .onDemandRemote : .onDemandLocal
            let record = VirtualFolderBrokerMountRecord(
                sessionID: info.sessionID,
                name: info.name,
                mode: mode.rawValue,
                requestedPath: info.requestedPath,
                actualMountPath: info.actualMountPath,
                gatewayPort: info.gatewayPort,
                mountedAt: info.mountedAt,
                state: info.state.rawValue,
                backendKind: backendKind,
                backendIdentity: backendIdentity,
                remoteHost: remoteHost,
                remotePort: remotePort,
                skippedReplicas: [],
                failure: nil,
                gatewayRootURL: info.gatewayRootURL,
                filesystemMounted: info.filesystemMounted
            )
            sessions[name] = OwnedBrokerMountSession(
                session: session, cache: cache, remoteClient: remoteClient,
                record: record, registryEntry: nil
            )
            log("gateway-only \\(name) at \\(info.actualMountPath) (requested \\(info.requestedPath), mode \\(backendKind))")
            return record
        }

        let table = configuration.mountTable
        let capabilityHash = table.stat(at: info.actualMountPath).map { okdiskSHA256Hex($0.source) } ?? ""
        let mode: VirtualFolderMountRegistryMode = backendKind == "remote" ? .onDemandRemote : .onDemandLocal
        let entry = VirtualFolderMountRegistryEntry(
            schemaVersion: Self.registrySchemaVersion,
            sessionID: info.sessionID,
            name: info.name,
            mode: mode,
            requestedPath: info.requestedPath,
            actualMountPath: info.actualMountPath,
            ownerPID: getpid(),
            ownerProcessStartTime: okdiskProcessStartTime(pid: getpid()) ?? 0,
            gatewayPort: info.gatewayPort,
            capabilityHash: capabilityHash,
            mountedAt: info.mountedAt,
            state: info.state.rawValue,
            failure: nil,
            remoteHost: remoteHost,
            remotePort: remotePort,
            brokerPID: getpid(),
            brokerProcessStartTime: okdiskProcessStartTime(pid: getpid()) ?? 0,
            socketPath: configuration.socketPath,
            backendKind: backendKind,
            backendIdentity: backendIdentity,
            skippedReplicas: []
        )
        try registry.addEntry(entry)
        let record = VirtualFolderBrokerMountRecord(entry: entry)
        sessions[name] = OwnedBrokerMountSession(
            session: session, cache: cache, remoteClient: remoteClient,
            record: record, registryEntry: entry
        )
        log("mounted \(name) at \(info.actualMountPath) (requested \(info.requestedPath), mode \(backendKind))")
        return record
    }

    /// The T3.1 invariant in one place: unmount FIRST, poll the mount table, then stop the gateway,
    /// then close the RPC client, then drop the registry entry. The gateway is never stopped under a
    /// live mount. If the unmount FAILS the registry entry is KEPT (state `unmounting`) so
    /// `unmount --force` can clean up the still-live filesystem — a failed stop never orphans a
    /// mounted filesystem from the registry.
    private func stopSession(name: String, force: Bool) async {
        guard let owned = sessions[name] else { return }
        do {
            try await owned.session.stop(force: force)
        } catch {
            log("stop of \(name) failed: \(describe(error)) — keeping the registry entry for force-unmount")
            if let registryEntry = owned.registryEntry {
                _ = try? registry.updateState(name: name, mode: registryEntry.mode,
                                              state: "unmounting", failure: describe(error))
            }
            return
        }
        owned.remoteClient?.close()
        owned.remoteClient = nil
        if let registryEntry = owned.registryEntry {
            _ = try? registry.removeEntry(name: name, mode: registryEntry.mode)
        }
        sessions[name] = nil
        log("unmounted \(name)")
    }

    private func resolvePathMode(_ preference: VirtualMountPathModePreference,
                                 requestedPath: String) -> VirtualMountPathMode {
        switch preference {
        case .direct:
            return .direct
        case .volumes:
            return .volumes
        case .auto:
            // Auto: a path already under /Volumes uses the volumes fallback; anything else mounts
            // directly (the macOS 26.4+ custom-path caveat is surfaced by the doctor).
            return requestedPath.hasPrefix("/Volumes/") ? .volumes : .direct
        }
    }

    private func makeCache() -> VirtualFolderReadCache {
        let defaultRoot = FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask)[0]
            .appendingPathComponent("OKDisk/VirtualMounts/v1", isDirectory: true)
        let root: URL
        if let override = configuration.cacheRootOverride ?? ProcessInfo.processInfo.environment["OKDISK_VMOUNT_CACHE_DIR"], !override.isEmpty {
            root = URL(fileURLWithPath: override)
        } else {
            root = defaultRoot
        }
        return VirtualFolderReadCache(configuration: .init(rootURL: root))
    }

    private func readTokenFile(_ path: String) -> String? {
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else { return nil }
        let trimmed = String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : trimmed
    }

    private func pong() -> VirtualFolderBrokerPong {
        VirtualFolderBrokerPong(
            brokerPID: getpid(),
            brokerProcessStartTime: okdiskProcessStartTime(pid: getpid()) ?? 0,
            socketPath: configuration.socketPath,
            schemaVersion: Self.registrySchemaVersion,
            sessionCount: sessions.count
        )
    }

    private func doctorPath(_ path: String) -> VirtualFolderBrokerPathDoctor {
        var isDirectory: ObjCBool = false
        let exists = FileManager.default.fileExists(atPath: path, isDirectory: &isDirectory)
        let owner = (try? FileManager.default.attributesOfItem(atPath: path))?[.ownerAccountID] as? NSNumber
        let isUserOwned = owner?.intValue == Int(getuid())
        let contents = exists ? ((try? FileManager.default.contentsOfDirectory(atPath: path)) ?? []) : []
        return VirtualFolderBrokerPathDoctor(
            path: path,
            exists: exists,
            isDirectory: isDirectory.boolValue,
            isUserOwned: isUserOwned,
            isEmpty: contents.isEmpty,
            directPathCaveat: okdiskMacOS26_4OrLater()
        )
    }

    private func doctorServer(host: String, port: UInt16, tokenFile: String?) async -> VirtualFolderBrokerServerDoctor {
        let token = tokenFile.flatMap { readTokenFile($0) }
        let first = VirtualFolderClient(host: host, port: port)
        do {
            let info = try await first.connectV2(token: token)
            first.close()
            return VirtualFolderBrokerServerDoctor(host: host, port: port, status: "reachable",
                                                   serverID: info.serverID, detail: "v2 hello authenticated")
        } catch {
            first.close()
            // Distinguish "wrong token" from "no server": an unauthenticated hello success means the
            // server is up but refused our token.
            let probe = VirtualFolderClient(host: host, port: port)
            do {
                _ = try await probe.connectV2(token: nil)
                probe.close()
                return VirtualFolderBrokerServerDoctor(host: host, port: port, status: "authFailed",
                                                       detail: describe(error))
            } catch {
                probe.close()
                return VirtualFolderBrokerServerDoctor(host: host, port: port, status: "unreachable",
                                                       detail: describe(error))
            }
        }
    }

    // MARK: - Control socket (POSIX AF_UNIX)

    private func bindControlSocket() throws {
        let socketPath = configuration.socketPath
        // A stale socket file (left by a crashed broker) is replaced only when no live broker
        // answers behind it.
        if FileManager.default.fileExists(atPath: socketPath) {
            let probe = VirtualFolderBrokerControlClient(socketPath: socketPath, timeout: 0.5)
            if probe.ping() != nil {
                throw VirtualFolderBrokerError.connectionFailed("another mount broker is already serving \(socketPath)")
            }
            try? FileManager.default.removeItem(atPath: socketPath)
        }
        let parent = (socketPath as NSString).deletingLastPathComponent
        try FileManager.default.createDirectory(atPath: parent, withIntermediateDirectories: true)
        try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: parent)

        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO) }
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
        let bindResult = withUnsafePointer(to: &address) { pointer in
            pointer.withMemoryRebound(to: sockaddr.self, capacity: 1) { sockaddrPointer in
                bind(fd, sockaddrPointer, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        guard bindResult == 0 else {
            let message = String(cString: strerror(errno))
            close(fd)
            throw VirtualFolderBrokerError.connectionFailed("bind(\(socketPath)): \(message)")
        }
        chmod(socketPath, 0o600)
        guard listen(fd, 16) == 0 else {
            let message = String(cString: strerror(errno))
            close(fd)
            throw VirtualFolderBrokerError.connectionFailed("listen: \(message)")
        }
        socketRuntime.start(listenerFD: fd)
        log("broker serving control socket \(socketPath)")
    }

    private func log(_ message: String) {
        configuration.onLog?(message)
    }

    private func describe(_ error: Error) -> String {
        if let okdisk = error as? OKDiskError { return okdisk.description }
        if let access = error as? VirtualFolderAccessError { return access.description }
        if let session = error as? VirtualFolderMountSessionError { return session.description }
        if let broker = error as? VirtualFolderBrokerError { return broker.description }
        return error.localizedDescription
    }
}

// MARK: - Shared helpers

/// Appends DAV request lines to the access log. Serialized and synced per line (same shape as the
/// CLI's AccessLog, but core-side so the broker can own it).
final class AccessLogWriter: @unchecked Sendable {
    private let lock = NSLock()
    private var handle: FileHandle?

    init(path: String) {
        let url = URL(fileURLWithPath: path)
        try? FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        if !FileManager.default.fileExists(atPath: path) {
            _ = FileManager.default.createFile(atPath: path, contents: nil)
        }
        self.handle = FileHandle(forWritingAtPath: path)
        self.handle?.seekToEndOfFile()
    }

    func append(_ method: String, _ relativePath: String) {
        lock.lock(); defer { lock.unlock() }
        guard let handle else { return }
        handle.write(Data("\(okdiskNowUTC()) \(method) \(relativePath)\n".utf8))
        try? handle.synchronize()
    }
}

/// Whether an interactive console (GUI) session is present — a heuristic via utmpx USER_PROCESS
/// entries with a tty line. Headless SSH has none; a logged-in Finder session does.
public func okdiskConsoleSessionActive() -> Bool {
    setutxent()
    defer { endutxent() }
    while let pointer = getutxent() {
        let entry = pointer.pointee
        guard entry.ut_type == USER_PROCESS else { continue }
        let line = withUnsafeBytes(of: entry.ut_line) { raw -> String in
            let chars = raw.bindMemory(to: CChar.self)
            guard let base = chars.baseAddress else { return "" }
            return String(cString: base)
        }
        if !line.isEmpty { return true }
    }
    return false
}

/// Whether this macOS is 26.4 or later, where a direct custom mount path may prompt or be denied
/// (the documented /Volumes fallback caveat).
public func okdiskMacOS26_4OrLater() -> Bool {
    let version = ProcessInfo.processInfo.operatingSystemVersion
    if version.majorVersion > 26 { return true }
    if version.majorVersion == 26 { return version.minorVersion >= 4 }
    return false
}
