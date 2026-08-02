import Foundation
import Network
import os

/// A TCP server that exposes a `VirtualFolderManager` over the LAN using the `VirtualFolderRPC`
/// wire protocol (Network.framework `NWListener`, 4-byte length-prefixed JSON frames).
///
/// The server speaks BOTH protocol versions on the same listener:
///
/// - **v1 (legacy)** — no hello, no auth, whole-file `readFile`/`writeFile` bodies. Kept
///   wire-compatible for the development/test constructor and the CLI's explicit `--dev-v1` flag.
///   Never the default writable LAN mode.
/// - **v2 (M4)** — a mandatory first `hello` carrying supported versions, a client session id, and a
///   256-bit bearer token. After negotiation the connection is bounded to the v2 frame ceiling, and
///   every method is typed (offsets, EOF, ETags, commit metadata, lock tokens). Read handles and
///   upload sessions are scoped to the authenticated client session; locks are server-wide.
///
/// Each accepted connection is handled independently on its own serial async chain. The server owns
/// ONE lock table per served namespace (a `LocalVirtualFolderLockBackend`) shared by every
/// connection — separate gateways can never mint independent locks for the same remote resource.
public final class VirtualFolderServer {
    public let manager: VirtualFolderManager
    private let requestedPort: UInt16
    private let queue = DispatchQueue(label: "okdisk.virtual-folder-server")
    private var listener: NWListener?
    private var connections: [FramedConnection] = []
    private var sessionsByConnection: [ObjectIdentifier: VirtualFolderRPCSession] = [:]
    private let lock = NSLock()

    // MARK: v2 configuration

    /// The SHA-256 hash of the accepted bearer token (nil = no auth configured; any token passes but
    /// v1 still requires the development flag). Never the plaintext token.
    private let tokenHash: String?
    /// Legacy unauthenticated v1 is served only behind this explicit development flag.
    private let allowUnauthenticatedV1: Bool
    private let uploadStore: VirtualFolderUploadStore
    /// ONE shared lock table for every connection serving this manager's virtual folders.
    private let sharedLocks = LocalVirtualFolderLockBackend()
    private let readIdleTimeout: TimeInterval
    private let uploadIdleTimeout: TimeInterval
    private let sweepInterval: TimeInterval
    private var sweepTask: Task<Void, Never>?
    private var stopped = false

    // MARK: Observability (tests assert exact RPC call patterns)

    private let countersLock = NSLock()
    private var counters: [String: Int] = [:]

    /// The port the server is actually listening on. Meaningful only after `start()` resolves; `0`
    /// before then. When constructed with an ephemeral port this is the OS-assigned port.
    public private(set) var port: UInt16 = 0

    /// Legacy development constructor: serves unauthenticated v1 (used by the M1–M3 tests and any
    /// in-process harness). The CLI `serve` command uses the authenticated v2 constructor instead.
    public convenience init(manager: VirtualFolderManager, port: UInt16 = 0) {
        self.init(
            manager: manager,
            port: port,
            tokenHash: nil,
            allowUnauthenticatedV1: true,
            uploadRoot: nil,
            uploadLimits: VirtualUploadLimits(),
            readIdleTimeout: 300,
            uploadIdleTimeout: 900,
            sweepInterval: 30
        )
    }

    /// Designated M4 constructor.
    ///
    /// - `tokenHash`: SHA-256 hex of the accepted bearer token. When nil, v2 hellos authenticate
    ///   unconditionally (open development server) but v1 stays gated by `allowUnauthenticatedV1`.
    /// - `allowUnauthenticatedV1`: explicit development flag for the legacy v1 protocol.
    /// - `serverID`: the stable server identity (from the persisted identity document). When nil a
    ///   fresh per-process identity is generated (tests/legacy constructor).
    /// - `uploadRoot`/`uploadLimits`: staging store configuration (tests isolate/bound it).
    /// - `readIdleTimeout`/`uploadIdleTimeout`: per-session idle expiry for read handles/uploads.
    /// - `sweepInterval`: how often the expiry sweep runs.
    public init(manager: VirtualFolderManager,
                port: UInt16 = 0,
                tokenHash: String? = nil,
                allowUnauthenticatedV1: Bool = false,
                serverID: String? = nil,
                uploadRoot: URL? = nil,
                uploadLimits: VirtualUploadLimits = VirtualUploadLimits(),
                readIdleTimeout: TimeInterval = 300,
                uploadIdleTimeout: TimeInterval = 900,
                sweepInterval: TimeInterval = 30) {
        self.manager = manager
        self.requestedPort = port
        self.tokenHash = tokenHash
        self.allowUnauthenticatedV1 = allowUnauthenticatedV1
        self.serverID = serverID ?? okdiskRandomCapability()
        self.uploadStore = VirtualFolderUploadStore(root: uploadRoot, limits: uploadLimits)
        self.readIdleTimeout = readIdleTimeout
        self.uploadIdleTimeout = uploadIdleTimeout
        self.sweepInterval = sweepInterval
    }

    /// Starts listening and suspends until the listener is `.ready`, returning the bound port. Throws
    /// if the listener fails to start (e.g. the requested port is already in use).
    @discardableResult
    public func start() async throws -> UInt16 {
        let endpointPort: NWEndpoint.Port = requestedPort == 0 ? .any : (NWEndpoint.Port(rawValue: requestedPort) ?? .any)
        let listener = try NWListener(using: .tcp, on: endpointPort)
        self.listener = listener

        listener.newConnectionHandler = { [weak self] connection in
            self?.accept(connection)
        }

        let bound = try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<UInt16, Error>) in
            let resumed = OSAllocatedUnfairLock<Bool>(initialState: false)
            listener.stateUpdateHandler = { [weak self] state in
                guard let self else { return }
                switch state {
                case .ready:
                    let bound = listener.port?.rawValue ?? 0
                    self.port = bound
                    if Self.claimOnce(resumed) {
                        continuation.resume(returning: bound)
                    }
                case let .failed(error):
                    if Self.claimOnce(resumed) {
                        continuation.resume(throwing: OKDiskError.unrecoverable("Virtual folder server failed to start: \(error)"))
                    }
                default:
                    break
                }
            }
            listener.start(queue: queue)
        }

        startSweepTask()
        return bound
    }

    /// Atomically claims a one-shot flag: returns `true` for the first caller only, `false` afterwards.
    private static func claimOnce(_ flag: OSAllocatedUnfairLock<Bool>) -> Bool {
        flag.withLock { claimed in
            if claimed { return false }
            claimed = true
            return true
        }
    }

    /// Stops listening, closes every active connection, and releases every session's resources.
    public func stop() {
        lock.lock()
        stopped = true
        listener?.cancel()
        listener = nil
        let active = connections
        connections = []
        let sessions = Array(sessionsByConnection.values)
        sessionsByConnection = [:]
        lock.unlock()
        sweepTask?.cancel()
        sweepTask = nil
        active.forEach { $0.close() }
        sessions.forEach { $0.close() }
    }

    deinit {
        stop()
    }

    /// A snapshot of v2 RPC call counts (method name -> count), used by tests to assert exact call
    /// patterns (e.g. PROPFIND causes zero `readRange` calls over the wire).
    public func v2Counters() -> [String: Int] {
        countersLock.lock(); defer { countersLock.unlock() }
        return counters
    }

    private func incrementCounter(_ method: String) {
        countersLock.lock(); defer { countersLock.unlock() }
        counters[method, default: 0] += 1
    }

    // MARK: - Connection lifecycle

    private func accept(_ connection: NWConnection) {
        let connectionQueue = DispatchQueue(label: "okdisk.virtual-folder-server.conn")
        let framed = FramedConnection(connection: connection, queue: connectionQueue)
        let session = VirtualFolderRPCSession(
            manager: manager,
            uploadStore: uploadStore,
            sharedLocks: sharedLocks,
            readIdleTimeout: readIdleTimeout,
            uploadIdleTimeout: uploadIdleTimeout
        )
        lock.lock()
        connections.append(framed)
        sessionsByConnection[ObjectIdentifier(framed)] = session
        lock.unlock()

        // Requests from one client are processed strictly one at a time on a serial async chain.
        let serializer = RPCSerialQueue()
        framed.start(onFrame: { [weak self] payload in
            // Hoist the weak capture to a strong local so the @Sendable enqueue closure captures a
            // `let` (a captured `var self` is a Swift 6 concurrency error).
            guard let self else { return }
            serializer.enqueue {
                await self.handle(frame: payload, over: framed, session: session)
            }
        }, onClosed: { [weak self] in
            self?.forget(framed, session: session)
        })
    }

    private func forget(_ framed: FramedConnection, session: VirtualFolderRPCSession) {
        lock.lock()
        connections.removeAll { $0 === framed }
        sessionsByConnection.removeValue(forKey: ObjectIdentifier(framed))
        lock.unlock()
        session.close()
    }

    // MARK: - Frame handling

    private func handle(frame: Data, over framed: FramedConnection, session: VirtualFolderRPCSession) async {
        let decoder = okdiskJSONDecoder()
        // v2 first: a v2 frame also satisfies the v1 shape (id/method/params), so v2 must win.
        if let request = try? decoder.decode(RPCV2Request.self, from: frame) {
            await handleV2(request, over: framed, session: session)
            return
        }
        // Legacy v1.
        guard let request = try? decoder.decode(RPCRequest.self, from: frame) else {
            let response = RPCResponse(id: "", error: "Malformed request frame")
            sendV1(response, over: framed)
            return
        }
        guard allowUnauthenticatedV1 else {
            let response = RPCResponse(id: request.id, error: "Unauthenticated v1 protocol is disabled on this server")
            sendV1(response, over: framed)
            framed.close()
            return
        }
        let response: RPCResponse
        do {
            let result = try dispatchV1(request)
            response = RPCResponse(id: request.id, result: result)
        } catch {
            response = RPCResponse(id: request.id, error: String(describing: error))
        }
        sendV1(response, over: framed)
    }

    private func sendV1(_ response: RPCResponse, over framed: FramedConnection) {
        guard let payload = try? okdiskJSONEncoder().encode(response) else { return }
        framed.send(payload)
    }

    private func sendV2(_ response: RPCV2Response, over framed: FramedConnection) {
        guard let payload = try? okdiskJSONEncoder().encode(response) else { return }
        framed.send(payload)
    }

    // MARK: - v2 dispatch

    private func handleV2(_ request: RPCV2Request, over framed: FramedConnection, session: VirtualFolderRPCSession) async {
        incrementCounter(request.method)
        if request.method == VirtualFolderRPC.MethodV2.hello {
            await handleHello(request, over: framed, session: session)
            return
        }
        guard session.isEstablished else {
            let error = RPCErrorPayload(
                code: RPCErrorCode.protocolError.rawValue,
                message: "First v2 request must be hello", retryable: false
            )
            let payload = try? okdiskJSONEncoder().encode(RPCV2Response(id: request.id, error: error))
            if let payload {
                framed.sendAndThenClose(payload)
            } else {
                framed.close()
            }
            return
        }
        do {
            let result = try await dispatchV2(request, session: session)
            sendV2(RPCV2Response(id: request.id, result: result), over: framed)
        } catch {
            sendV2(RPCV2Response(id: request.id, error: okdiskRPCErrorPayload(for: error)), over: framed)
        }
    }

    private func handleHello(_ request: RPCV2Request, over framed: FramedConnection, session: VirtualFolderRPCSession) async {
        let params = request.params
        let supported = params.supportedVersions ?? []
        guard supported.contains(VirtualFolderRPCVersion.v2.rawValue) else {
            let error = RPCErrorPayload(
                code: RPCErrorCode.unsupportedVersion.rawValue,
                message: "Server requires protocol version 2 (client offered \(supported))", retryable: false
            )
            let payload = try? okdiskJSONEncoder().encode(RPCV2Response(id: request.id, error: error))
            if let payload {
                framed.sendAndThenClose(payload)
            } else {
                framed.close()
            }
            return
        }
        let presented = params.token ?? ""
        let authenticated: Bool
        if let tokenHash {
            guard !presented.isEmpty, okdiskConstantTimeEquals(okdiskSHA256Hex(presented), tokenHash) else {
                let error = RPCErrorPayload(
                    code: RPCErrorCode.unauthorized.rawValue,
                    message: "Missing or invalid authentication token", retryable: false
                )
                let payload = try? okdiskJSONEncoder().encode(RPCV2Response(id: request.id, error: error))
                if let payload {
                    framed.sendAndThenClose(payload)
                } else {
                    framed.close()
                }
                return
            }
            authenticated = true
        } else {
            authenticated = true
        }
        let hello = RPCV2HelloResult(
            protocolVersion: VirtualFolderRPCVersion.v2.rawValue,
            serverID: serverID,
            capabilities: VirtualFolderRPC.MethodV2.advertisedCapabilities,
            maxChunkBytes: uploadMaxChunkBytes,
            readIdleTimeoutSeconds: readIdleTimeout,
            uploadIdleTimeoutSeconds: uploadIdleTimeout,
            authenticated: authenticated
        )
        session.establish(clientSessionID: params.clientSessionID ?? "")
        // Tighten the negotiated frame ceiling for everything after hello.
        framed.setMaxFrameLength(VirtualFolderRPC.v2MaxFrameLength)
        sendV2(RPCV2Response(id: request.id, result: RPCV2Result(hello: hello)), over: framed)
    }

    /// The negotiated chunk cap advertised to clients: 4 MiB before base64 (the upload store cap).
    private var uploadMaxChunkBytes: Int {
        4 * 1024 * 1024
    }

    /// The stable server identity (from the persisted identity document, or a fresh per-process id).
    private let serverID: String

    private func dispatchV2(_ request: RPCV2Request, session: VirtualFolderRPCSession) async throws -> RPCV2Result {
        let params = request.params
        switch request.method {
        case VirtualFolderRPC.MethodV2.listVirtualFolders:
            return RPCV2Result(folders: try manager.listVirtualFolders())

        case VirtualFolderRPC.MethodV2.stat:
            let folder = try requireFolder(params)
            return RPCV2Result(metadata: try manager.metadata(name: folder, relativePath: params.path))

        case VirtualFolderRPC.MethodV2.listDirectory:
            let folder = try requireFolder(params)
            return RPCV2Result(nodes: try manager.listDirectory(name: folder, relativePath: params.path))

        case VirtualFolderRPC.MethodV2.openRead:
            let folder = try requireFolder(params)
            let path = try requirePath(params)
            return RPCV2Result(openRead: try session.openRead(folder: folder, path: path))

        case VirtualFolderRPC.MethodV2.readRange:
            let handleID = try requireHandleID(params)
            let offset = params.offset ?? 0
            let length = params.length ?? 0
            return RPCV2Result(chunk: try session.readRange(handleID: handleID, offset: offset, length: length))

        case VirtualFolderRPC.MethodV2.closeRead:
            let handleID = try requireHandleID(params)
            session.closeRead(handleID: handleID)
            return RPCV2Result()

        case VirtualFolderRPC.MethodV2.beginUpload:
            let folder = try requireFolder(params)
            let path = try requirePath(params)
            return RPCV2Result(upload: try await session.beginUpload(
                folder: folder, path: path, condition: params.writeCondition, expectedSize: params.expectedSize
            ))

        case VirtualFolderRPC.MethodV2.uploadChunk:
            let uploadID = try requireUploadID(params)
            guard let base64 = params.dataBase64, let data = Data(base64Encoded: base64) else {
                throw VirtualFolderAccessError.invalidHandle("uploadChunk requires valid base64 dataBase64")
            }
            try await session.uploadChunk(uploadID: uploadID, offset: params.offset ?? 0, data: data)
            return RPCV2Result()

        case VirtualFolderRPC.MethodV2.commitUpload:
            let uploadID = try requireUploadID(params)
            return RPCV2Result(commit: try await session.commitUpload(uploadID: uploadID))

        case VirtualFolderRPC.MethodV2.abortUpload:
            let uploadID = try requireUploadID(params)
            session.abortUpload(uploadID: uploadID)
            return RPCV2Result()

        case VirtualFolderRPC.MethodV2.mkdir:
            let folder = try requireFolder(params)
            let path = try requirePath(params)
            return RPCV2Result(op: try manager.mkdir(name: folder, relativePath: path, createIntermediates: false))

        case VirtualFolderRPC.MethodV2.delete:
            let folder = try requireFolder(params)
            let path = try requirePath(params)
            return RPCV2Result(op: try manager.delete(name: folder, relativePath: path,
                                                      condition: params.writeCondition, requireExists: true))

        case VirtualFolderRPC.MethodV2.rename:
            let folder = try requireFolder(params)
            let from = try requireFrom(params)
            let to = try requireTo(params)
            return RPCV2Result(op: try manager.rename(name: folder, from: from, to: to,
                                                      overwrite: params.overwrite ?? true,
                                                      condition: params.writeCondition))

        case VirtualFolderRPC.MethodV2.copy:
            let folder = try requireFolder(params)
            let from = try requireFrom(params)
            let to = try requireTo(params)
            return RPCV2Result(op: try manager.copy(name: folder, from: from, to: to,
                                                    overwrite: params.overwrite ?? false,
                                                    condition: params.writeCondition))

        case VirtualFolderRPC.MethodV2.acquireLock:
            let folder = try requireFolder(params)
            let path = params.path ?? ""
            let depth = params.depth ?? .zero
            let timeout = params.timeoutSeconds ?? 3600
            let presented = Set(params.presentedTokens ?? [])
            if params.lockNull == true {
                let lease = try await sharedLocks.acquireLockNull(
                    folder: folder, path: path, ownerXML: params.ownerXML, depth: depth,
                    timeout: timeout, presentedTokens: presented
                )
                session.trackLockToken(lease.token)
                return RPCV2Result(lease: lease)
            }
            let lease = try await sharedLocks.acquire(
                folder: folder, path: path, ownerXML: params.ownerXML, depth: depth,
                timeout: timeout, presentedTokens: presented
            )
            session.trackLockToken(lease.token)
            return RPCV2Result(lease: lease)

        case VirtualFolderRPC.MethodV2.refreshLock:
            let token = try requireLockToken(params)
            let lease = try await sharedLocks.refresh(token: token, timeout: params.timeoutSeconds ?? 3600)
            session.trackLockToken(lease.token)
            return RPCV2Result(lease: lease)

        case VirtualFolderRPC.MethodV2.releaseLock:
            let token = try requireLockToken(params)
            try await sharedLocks.release(token: token)
            session.untrackLockToken(token)
            return RPCV2Result()

        case VirtualFolderRPC.MethodV2.discoverLocks:
            let folder = try requireFolder(params)
            let path = params.path ?? ""
            return RPCV2Result(leases: await sharedLocks.discover(folder: folder, path: path))

        case VirtualFolderRPC.MethodV2.validateLocks:
            let folder = try requireFolder(params)
            let paths = params.paths ?? []
            let presented = Set(params.presentedTokens ?? [])
            try await sharedLocks.validate(folder: folder, paths: paths, presentedTokens: presented)
            return RPCV2Result()

        default:
            throw RPCProtocolError.unknownMethod(request.method)
        }
    }

    // MARK: - v1 dispatch (legacy, unchanged semantics)

    private func dispatchV1(_ request: RPCRequest) throws -> RPCResult {
        let params = request.params
        switch request.method {
        case VirtualFolderRPC.Method.listVirtualFolders:
            return RPCResult(folders: try manager.listVirtualFolders())

        case VirtualFolderRPC.Method.listTree:
            let name = try requireName(params)
            return RPCResult(nodes: try manager.listTree(name: name))

        case VirtualFolderRPC.Method.readFile:
            let name = try requireName(params)
            let rel = try requireRelativePath(params)
            let data = try manager.readFile(name: name, relativePath: rel)
            return RPCResult(dataBase64: data.base64EncodedString())

        case VirtualFolderRPC.Method.writeFile:
            let name = try requireName(params)
            let rel = try requireRelativePath(params)
            guard let base64 = params.dataBase64, let data = Data(base64Encoded: base64) else {
                throw OKDiskError.invalidConfig("writeFile requires valid base64 'dataBase64'")
            }
            return RPCResult(op: try manager.writeFile(name: name, relativePath: rel, data: data))

        case VirtualFolderRPC.Method.delete:
            let name = try requireName(params)
            let rel = try requireRelativePath(params)
            return RPCResult(op: try manager.delete(name: name, relativePath: rel))

        case VirtualFolderRPC.Method.rename:
            let name = try requireName(params)
            guard let from = params.from, let to = params.to else {
                throw OKDiskError.invalidConfig("rename requires 'from' and 'to'")
            }
            return RPCResult(op: try manager.rename(name: name, from: from, to: to))

        case VirtualFolderRPC.Method.mkdir:
            let name = try requireName(params)
            let rel = try requireRelativePath(params)
            return RPCResult(op: try manager.mkdir(name: name, relativePath: rel))

        default:
            throw OKDiskError.invalidConfig("Unknown RPC method: \(request.method)")
        }
    }

    private func requireName(_ params: RPCParams) throws -> String {
        guard let name = params.name, !name.isEmpty else {
            throw OKDiskError.invalidConfig("RPC requires a 'name' parameter")
        }
        return name
    }

    private func requireRelativePath(_ params: RPCParams) throws -> String {
        guard let rel = params.relativePath else {
            throw OKDiskError.invalidConfig("RPC requires a 'relativePath' parameter")
        }
        return rel
    }

    // MARK: - v2 param helpers

    private func requireFolder(_ params: RPCV2Params) throws -> String {
        guard let folder = params.folder, !folder.isEmpty else {
            throw VirtualFolderAccessError.invalidPath("RPC requires a 'folder' parameter")
        }
        return folder
    }

    private func requirePath(_ params: RPCV2Params) throws -> String {
        guard let path = params.path else {
            throw VirtualFolderAccessError.invalidPath("RPC requires a 'path' parameter")
        }
        return path
    }

    private func requireFrom(_ params: RPCV2Params) throws -> String {
        guard let from = params.from else {
            throw VirtualFolderAccessError.invalidPath("RPC requires a 'from' parameter")
        }
        return from
    }

    private func requireTo(_ params: RPCV2Params) throws -> String {
        guard let to = params.to else {
            throw VirtualFolderAccessError.invalidPath("RPC requires a 'to' parameter")
        }
        return to
    }

    private func requireHandleID(_ params: RPCV2Params) throws -> String {
        guard let handleID = params.handleID, !handleID.isEmpty else {
            throw VirtualFolderAccessError.invalidHandle("RPC requires a 'handleID' parameter")
        }
        return handleID
    }

    private func requireUploadID(_ params: RPCV2Params) throws -> String {
        guard let uploadID = params.uploadID, !uploadID.isEmpty else {
            throw VirtualFolderAccessError.invalidHandle("RPC requires an 'uploadID' parameter")
        }
        return uploadID
    }

    private func requireLockToken(_ params: RPCV2Params) throws -> String {
        guard let token = params.lockToken, !token.isEmpty else {
            throw VirtualFolderAccessError.invalidHandle("RPC requires a 'lockToken' parameter")
        }
        return token
    }

    // MARK: - Expiry sweep

    private func startSweepTask() {
        guard sweepTask == nil else { return }
        sweepTask = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: UInt64((self?.sweepInterval ?? 30) * 1_000_000_000))
                guard let self, !Task.isCancelled else { break }
                await self.sweep()
            }
        }
    }

    private func sweep() async {
        let sessions = snapshotSessions()
        for session in sessions {
            _ = session.sweepReads()
            _ = session.sweepUploads()
        }
        _ = await uploadStore.reapExpired()
    }

    /// Synchronous, lock-guarded snapshot of the live sessions. `NSLock.lock()` is not available
    /// from async contexts (Swift 6), so the lock never crosses an `await` boundary.
    private func snapshotSessions() -> [VirtualFolderRPCSession] {
        lock.lock()
        defer { lock.unlock() }
        return Array(sessionsByConnection.values)
    }
}

/// A protocol-level error thrown by the v2 dispatcher for unknown methods (kept distinct from
/// backend errors so it round-trips as `unknownMethod`).
enum RPCProtocolError: Error {
    case unknownMethod(String)
}

/// Serializes async request handling per connection: every frame handler waits for the previous one.
private final class RPCSerialQueue: @unchecked Sendable {
    private let lock = NSLock()
    private var tail: Task<Void, Never>?

    func enqueue(_ body: @escaping @Sendable () async -> Void) {
        lock.lock()
        let previous = tail
        tail = Task {
            await previous?.value
            await body()
        }
        lock.unlock()
    }
}
