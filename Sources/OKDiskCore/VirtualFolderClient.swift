import Foundation
import Network

/// Internal marker for connection-level failures (dropped connection, timeout). Distinct from
/// server-side typed errors so the v2 surface maps transport failures to `primaryUnavailable`
/// without ever converting genuine server errors.
private struct RPCTransportError: Error, CustomStringConvertible {
    let message: String
    var description: String { message }
}

/// A TCP client for a `VirtualFolderServer`, speaking the `VirtualFolderRPC` wire protocol over a
/// single `NWConnection`. Each public method is a request/response RPC correlated by a unique id: the
/// client registers a continuation for the id, sends the framed request, and resumes the continuation
/// when the matching response frame arrives.
///
/// Two protocol modes share this client:
///
/// - **v1 (legacy)**: `connect()` then the whole-file methods (`listVirtualFolders`, `listTree`,
///   `readFile`, `writeFile`, `delete`, `rename`, `mkdir`). A server-side error is rethrown as
///   `OKDiskError.unrecoverable` carrying the server's message.
/// - **v2 (M4)**: `connectV2(token:)` performs the mandatory `hello` and returns the negotiated
///   `VirtualFolderServerInfo`; every method after that is bounded and typed
///   (`callV2`), errors round-trip as `VirtualFolderAccessError`/`OKDiskError` with full fidelity
///   (including partial-commit details), and in-flight calls honor timeouts and task cancellation.
public final class VirtualFolderClient {
    private let host: String
    private let port: UInt16
    private let queue = DispatchQueue(label: "okdisk.virtual-folder-client")
    private var framed: FramedConnection?
    private let lock = NSLock()
    private var pending: [String: CheckedContinuation<RPCResult, Error>] = [:]
    private var pendingV2: [String: CheckedContinuation<RPCV2Result, Error>] = [:]
    private var pendingHello: [String: CheckedContinuation<RPCV2Response, Error>] = [:]
    private var nextRequestNumber: UInt64 = 0
    private var serverInfo: VirtualFolderServerInfo?
    private let requestTimeout: TimeInterval
    private var sentFrames = 0
    private var maxSentBytes = 0
    private var maxReceivedBytes = 0

    public init(host: String, port: UInt16, requestTimeout: TimeInterval = 60) {
        self.host = host
        self.port = port
        self.requestTimeout = requestTimeout
    }

    /// Opens the connection and suspends until it is `.ready`. Throws if the connection fails.
    public func connect() async throws {
        let endpoint = NWEndpoint.hostPort(host: NWEndpoint.Host(host), port: NWEndpoint.Port(rawValue: port) ?? .any)
        let connection = NWConnection(to: endpoint, using: .tcp)
        let framed = FramedConnection(connection: connection, queue: queue)
        self.framed = framed

        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            var resumed = false
            framed.start(onFrame: { [weak self] payload in
                self?.handle(frame: payload)
            }, onState: { [weak self] state in
                guard let self else { return }
                switch state {
                case .ready:
                    if !resumed {
                        resumed = true
                        continuation.resume()
                    }
                case let .failed(error):
                    self.failAllPending(RPCTransportError(message: "Virtual folder client connection failed: \(error)"))
                    if !resumed {
                        resumed = true
                        continuation.resume(throwing: OKDiskError.unrecoverable("Virtual folder client connection failed: \(error)"))
                    }
                default:
                    break
                }
            }, onClosed: { [weak self] in
                self?.failAllPending(RPCTransportError(message: "Virtual folder client connection closed"))
            })
        }
    }

    /// Opens the connection and performs the mandatory v2 `hello`, returning the negotiated server
    /// info. After this succeeds the client is in v2 mode: use `callV2` for bounded, typed methods.
    /// Throws `VirtualFolderAccessError.primaryUnavailable`-style errors (or `OKDiskError`) when the
    /// server rejects the token or protocol version, and closes the connection.
    public func connectV2(token: String?, clientSessionID: String = UUID().uuidString) async throws -> VirtualFolderServerInfo {
        do {
            try await connect()
            let params = RPCV2Params(
                token: token,
                supportedVersions: [VirtualFolderRPCVersion.v2.rawValue],
                clientSessionID: clientSessionID
            )
            let request = RPCV2Request(id: nextID(), method: VirtualFolderRPC.MethodV2.hello, params: params)
            let payload = try okdiskJSONEncoder().encode(request)
            recordSent(payload)
            guard let framed else {
                throw OKDiskError.unrecoverable("Virtual folder client is not connected")
            }
            let response: RPCV2Response = try await withCheckedThrowingContinuation { continuation in
                lock.lock()
                pendingHello[request.id] = continuation
                lock.unlock()
                framed.send(payload)
                let workItem = DispatchWorkItem { [weak self] in
                    guard let self else { return }
                    self.lock.lock()
                    let stranded = self.pendingHello.removeValue(forKey: request.id)
                    self.lock.unlock()
                    stranded?.resume(throwing: RPCTransportError(message: "hello timed out"))
                }
                queue.asyncAfter(deadline: .now() + requestTimeout, execute: workItem)
            }
            if let error = response.error {
                framed.close()
                throw okdiskVirtualFolderError(from: error)
            }
            guard let hello = response.result?.hello else {
                throw OKDiskError.unrecoverable("hello response carried no server info")
            }
            guard hello.authenticated else {
                throw OKDiskError.unrecoverable("server refused authentication")
            }
            let info = VirtualFolderServerInfo(hello: hello)
            self.serverInfo = info
            framed.setMaxFrameLength(VirtualFolderRPC.v2MaxFrameLength)
            return info
        } catch let error as RPCTransportError {
            throw VirtualFolderAccessError.primaryUnavailable(error.message)
        }
    }

    /// Closes the connection, failing any in-flight requests.
    public func close() {
        framed?.close()
        failAllPending(RPCTransportError(message: "Virtual folder client closed"))
    }

    // MARK: - v1 RPC methods (legacy)

    public func listVirtualFolders() async throws -> [VirtualFolderConfig] {
        try await call(method: VirtualFolderRPC.Method.listVirtualFolders, params: RPCParams()).folders ?? []
    }

    public func listTree(name: String) async throws -> [VirtualFileNode] {
        try await call(method: VirtualFolderRPC.Method.listTree, params: RPCParams(name: name)).nodes ?? []
    }

    public func readFile(name: String, relativePath: String) async throws -> Data {
        let result = try await call(method: VirtualFolderRPC.Method.readFile, params: RPCParams(name: name, relativePath: relativePath))
        guard let base64 = result.dataBase64, let data = Data(base64Encoded: base64) else {
            throw OKDiskError.unrecoverable("readFile response carried no decodable content")
        }
        return data
    }

    @discardableResult
    public func writeFile(name: String, relativePath: String, data: Data) async throws -> VirtualFolderOpResult {
        let params = RPCParams(name: name, relativePath: relativePath, dataBase64: data.base64EncodedString())
        return try await call(method: VirtualFolderRPC.Method.writeFile, params: params).op ?? VirtualFolderOpResult()
    }

    @discardableResult
    public func delete(name: String, relativePath: String) async throws -> VirtualFolderOpResult {
        try await call(method: VirtualFolderRPC.Method.delete, params: RPCParams(name: name, relativePath: relativePath)).op ?? VirtualFolderOpResult()
    }

    @discardableResult
    public func rename(name: String, from: String, to: String) async throws -> VirtualFolderOpResult {
        try await call(method: VirtualFolderRPC.Method.rename, params: RPCParams(name: name, from: from, to: to)).op ?? VirtualFolderOpResult()
    }

    @discardableResult
    public func mkdir(name: String, relativePath: String) async throws -> VirtualFolderOpResult {
        try await call(method: VirtualFolderRPC.Method.mkdir, params: RPCParams(name: name, relativePath: relativePath)).op ?? VirtualFolderOpResult()
    }

    // MARK: - v2 RPC methods (M4)

    /// One bounded, typed v2 call. Fails in-flight calls on timeout or task cancellation; a dropped
    /// connection fails everything. The response error (if any) is rebuilt into the original typed
    /// error.
    @discardableResult
    public func callV2(method: String, params: RPCV2Params = RPCV2Params()) async throws -> RPCV2Result {
        guard serverInfo != nil else {
            throw OKDiskError.unrecoverable("Virtual folder client is not connected in v2 mode")
        }
        let id = nextID()
        let request = RPCV2Request(id: id, method: method, params: params)
        let payload = try okdiskJSONEncoder().encode(request)
        recordSent(payload)
        guard payload.count + 4 <= VirtualFolderRPC.v2MaxFrameLength else {
            throw VirtualFolderAccessError.quotaExceeded("Request frame exceeds the negotiated v2 limit")
        }
        guard let framed else {
            throw OKDiskError.unrecoverable("Virtual folder client is not connected")
        }

        do {
            return try await withTaskCancellationHandler {
                try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<RPCV2Result, Error>) in
                    lock.lock()
                    pendingV2[id] = continuation
                    lock.unlock()
                    framed.send(payload)
                    // Timeout: fail the request if no response arrives in time (a late response is
                    // dropped because the pending entry was already removed).
                    let workItem = DispatchWorkItem { [weak self] in
                        guard let self else { return }
                        if let stranded = self.takePendingV2(id) {
                            stranded.resume(throwing: RPCTransportError(message: "RPC request timed out: \(method)"))
                        }
                    }
                    queue.asyncAfter(deadline: .now() + requestTimeout, execute: workItem)
                }
            } onCancel: {
                if let stranded = self.takePendingV2(id) {
                    stranded.resume(throwing: CancellationError())
                }
            }
        } catch let error as RPCTransportError {
            // A dropped connection / timeout surfaces to the DAV layer as a service outage (503),
            // never as a successful authoritative read. Typed server errors arrive as
            // `VirtualFolderAccessError` (or `OKDiskError` for protocol-level failures) and pass
            // through unchanged.
            throw VirtualFolderAccessError.primaryUnavailable(error.message)
        } catch {
            throw error
        }
    }

    // MARK: - v2 convenience methods

    public func v2ListVirtualFolders() async throws -> [VirtualFolderConfig] {
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.listVirtualFolders)
        return result.folders ?? []
    }

    public func v2Stat(folder: String, path: String?) async throws -> VirtualFileMetadata {
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.stat, params: RPCV2Params(folder: folder, path: path))
        guard let metadata = result.metadata else {
            throw OKDiskError.unrecoverable("stat response carried no metadata")
        }
        return metadata
    }

    public func v2ListDirectory(folder: String, path: String?) async throws -> [VirtualFileMetadata] {
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.listDirectory, params: RPCV2Params(folder: folder, path: path))
        return result.nodes ?? []
    }

    public func v2OpenRead(folder: String, path: String) async throws -> RPCV2OpenReadResult {
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.openRead, params: RPCV2Params(folder: folder, path: path))
        guard let openRead = result.openRead else {
            throw OKDiskError.unrecoverable("openRead response carried no handle")
        }
        return openRead
    }

    public func v2ReadRange(handleID: String, offset: UInt64, length: Int) async throws -> VirtualReadChunk {
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.readRange,
                                      params: RPCV2Params(handleID: handleID, offset: offset, length: length))
        guard let chunk = result.chunk else {
            throw OKDiskError.unrecoverable("readRange response carried no chunk")
        }
        return chunk
    }

    public func v2CloseRead(handleID: String) async throws {
        _ = try await callV2(method: VirtualFolderRPC.MethodV2.closeRead, params: RPCV2Params(handleID: handleID))
    }

    public func v2BeginUpload(folder: String, path: String, condition: VirtualWriteCondition,
                              expectedSize: UInt64?) async throws -> RPCV2BeginUploadResult {
        var params = RPCV2Params(folder: folder, path: path, expectedSize: expectedSize)
        params.setWriteCondition(condition)
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.beginUpload, params: params)
        guard let upload = result.upload else {
            throw OKDiskError.unrecoverable("beginUpload response carried no upload handle")
        }
        return upload
    }

    public func v2UploadChunk(uploadID: String, offset: UInt64, data: Data) async throws {
        _ = try await callV2(method: VirtualFolderRPC.MethodV2.uploadChunk,
                             params: RPCV2Params(uploadID: uploadID, offset: offset, dataBase64: data.base64EncodedString()))
    }

    public func v2CommitUpload(uploadID: String) async throws -> VirtualCommitResult {
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.commitUpload, params: RPCV2Params(uploadID: uploadID))
        guard let commit = result.commit else {
            throw OKDiskError.unrecoverable("commitUpload response carried no commit result")
        }
        return commit
    }

    public func v2AbortUpload(uploadID: String) async throws {
        _ = try await callV2(method: VirtualFolderRPC.MethodV2.abortUpload, params: RPCV2Params(uploadID: uploadID))
    }

    @discardableResult
    public func v2Mkdir(folder: String, path: String) async throws -> VirtualFolderOpResult {
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.mkdir, params: RPCV2Params(folder: folder, path: path))
        return result.op ?? VirtualFolderOpResult()
    }

    @discardableResult
    public func v2Delete(folder: String, path: String, condition: VirtualWriteCondition = .none) async throws -> VirtualFolderOpResult {
        var params = RPCV2Params(folder: folder, path: path)
        params.setWriteCondition(condition)
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.delete, params: params)
        return result.op ?? VirtualFolderOpResult()
    }

    @discardableResult
    public func v2Rename(folder: String, from: String, to: String, overwrite: Bool = true,
                         condition: VirtualWriteCondition = .none) async throws -> VirtualFolderOpResult {
        var params = RPCV2Params(folder: folder, from: from, to: to, overwrite: overwrite)
        params.setWriteCondition(condition)
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.rename, params: params)
        return result.op ?? VirtualFolderOpResult()
    }

    @discardableResult
    public func v2Copy(folder: String, from: String, to: String, overwrite: Bool = false,
                       condition: VirtualWriteCondition = .none) async throws -> VirtualFolderOpResult {
        var params = RPCV2Params(folder: folder, from: from, to: to, overwrite: overwrite)
        params.setWriteCondition(condition)
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.copy, params: params)
        return result.op ?? VirtualFolderOpResult()
    }

    public func v2AcquireLock(folder: String, path: String, ownerXML: String?, depth: VirtualLockDepth,
                              timeout: TimeInterval, presentedTokens: Set<String>,
                              lockNull: Bool = false) async throws -> VirtualLockLease {
        let params = RPCV2Params(folder: folder, path: path, ownerXML: ownerXML, depth: depth,
                                 timeoutSeconds: timeout, presentedTokens: presentedTokens.sorted(),
                                 lockNull: lockNull)
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.acquireLock, params: params)
        guard let lease = result.lease else {
            throw OKDiskError.unrecoverable("acquireLock response carried no lease")
        }
        return lease
    }

    public func v2RefreshLock(token: String, timeout: TimeInterval) async throws -> VirtualLockLease {
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.refreshLock,
                                      params: RPCV2Params(timeoutSeconds: timeout, lockToken: token))
        guard let lease = result.lease else {
            throw OKDiskError.unrecoverable("refreshLock response carried no lease")
        }
        return lease
    }

    public func v2ReleaseLock(token: String) async throws {
        _ = try await callV2(method: VirtualFolderRPC.MethodV2.releaseLock, params: RPCV2Params(lockToken: token))
    }

    public func v2DiscoverLocks(folder: String, path: String) async throws -> [VirtualLockLease] {
        let result = try await callV2(method: VirtualFolderRPC.MethodV2.discoverLocks,
                                      params: RPCV2Params(folder: folder, path: path))
        return result.leases ?? []
    }

    public func v2ValidateLocks(folder: String, paths: [String], presentedTokens: Set<String>) async throws {
        _ = try await callV2(method: VirtualFolderRPC.MethodV2.validateLocks,
                             params: RPCV2Params(folder: folder, presentedTokens: presentedTokens.sorted(), paths: paths))
    }

    /// The negotiated server info (nil until `connectV2` succeeds).
    public var negotiatedServerInfo: VirtualFolderServerInfo? {
        lock.lock(); defer { lock.unlock() }
        return serverInfo
    }

    /// Wire-level frame statistics (tests assert chunk frames stay within the negotiated ceiling).
    public struct VirtualFolderRPCFrameStatistics: Equatable, Sendable {
        public var sentFrames: Int
        public var maxSentBytes: Int
        public var maxReceivedBytes: Int

        public init(sentFrames: Int, maxSentBytes: Int, maxReceivedBytes: Int) {
            self.sentFrames = sentFrames
            self.maxSentBytes = maxSentBytes
            self.maxReceivedBytes = maxReceivedBytes
        }
    }

    public func debugFrameStatistics() -> VirtualFolderRPCFrameStatistics {
        lock.lock(); defer { lock.unlock() }
        return VirtualFolderRPCFrameStatistics(sentFrames: sentFrames, maxSentBytes: maxSentBytes, maxReceivedBytes: maxReceivedBytes)
    }

    // MARK: - Internals

    private func recordSent(_ payload: Data) {
        lock.lock()
        sentFrames += 1
        maxSentBytes = max(maxSentBytes, payload.count + 4)
        lock.unlock()
    }

    private func recordReceived(_ frame: Data) {
        lock.lock()
        maxReceivedBytes = max(maxReceivedBytes, frame.count + 4)
        lock.unlock()
    }

    /// Sends one v1 request and suspends until its correlated response arrives.
    private func call(method: String, params: RPCParams) async throws -> RPCResult {
        let id = nextID()
        let request = RPCRequest(id: id, method: method, params: params)
        let payload = try okdiskJSONEncoder().encode(request)

        guard let framed else {
            throw OKDiskError.unrecoverable("Virtual folder client is not connected")
        }

        do {
            return try await withCheckedThrowingContinuation { continuation in
                lock.lock()
                pending[id] = continuation
                lock.unlock()
                framed.send(payload)
            }
        } catch let error as RPCTransportError {
            // v1 callers observe transport failures as the legacy unrecoverable error.
            throw OKDiskError.unrecoverable(error.message)
        }
    }

    private func nextID() -> String {
        lock.lock(); defer { lock.unlock() }
        nextRequestNumber += 1
        return "req-\(nextRequestNumber)"
    }

    private func takePendingV2(_ id: String) -> CheckedContinuation<RPCV2Result, Error>? {
        lock.lock(); defer { lock.unlock() }
        return pendingV2.removeValue(forKey: id)
    }

    /// Decodes a response frame and resumes the continuation registered for its id. v2 frames are
    /// tried first (a v2 frame also satisfies the v1 shape, so v2 must win).
    private func handle(frame: Data) {
        recordReceived(frame)
        if let response = try? okdiskJSONDecoder().decode(RPCV2Response.self, from: frame) {
            lock.lock()
            let helloContinuation = pendingHello.removeValue(forKey: response.id)
            lock.unlock()
            if let helloContinuation {
                helloContinuation.resume(returning: response)
                return
            }
            lock.lock()
            let continuation = pendingV2.removeValue(forKey: response.id)
            lock.unlock()
            guard let continuation else { return }
            if let error = response.error {
                continuation.resume(throwing: okdiskVirtualFolderError(from: error))
            } else {
                continuation.resume(returning: response.result ?? RPCV2Result())
            }
            return
        }
        guard let response = try? okdiskJSONDecoder().decode(RPCResponse.self, from: frame) else { return }
        lock.lock()
        let continuation = pending.removeValue(forKey: response.id)
        lock.unlock()
        guard let continuation else { return }
        if let error = response.error {
            continuation.resume(throwing: OKDiskError.unrecoverable(error))
        } else {
            continuation.resume(returning: response.result ?? RPCResult())
        }
    }

    /// Fails and clears every in-flight request (used when the connection drops).
    private func failAllPending(_ error: Error) {
        lock.lock()
        let stranded = pending
        pending = [:]
        let strandedV2 = pendingV2
        pendingV2 = [:]
        let strandedHello = pendingHello
        pendingHello = [:]
        lock.unlock()
        for (_, continuation) in stranded {
            continuation.resume(throwing: error)
        }
        for (_, continuation) in strandedV2 {
            continuation.resume(throwing: error)
        }
        for (_, continuation) in strandedHello {
            continuation.resume(throwing: error)
        }
    }
}

/// A description of an active remote mount, as returned by `RemoteVirtualFolderMountManager.listMounts`.
public struct RemoteVirtualFolderMountInfo: Codable, Equatable, Sendable {
    public var name: String
    public var mountPath: String
    public var host: String
    public var port: UInt16
    public var mountedAt: String
    /// The live-sync state of the remote mount (`.idle` when live sync is off).
    public var syncStatus: VirtualFolderSyncStatus

    public init(name: String, mountPath: String, host: String, port: UInt16, mountedAt: String = okdiskNowUTC(), syncStatus: VirtualFolderSyncStatus = .idle) {
        self.name = name
        self.mountPath = mountPath
        self.host = host
        self.port = port
        self.mountedAt = mountedAt
        self.syncStatus = syncStatus
    }
}

/// A **remote mount** of a virtual folder served by a `VirtualFolderServer`: a real local directory
/// that mirrors the server-side virtual folder, the network analogue of the local
/// `MirroredVirtualFolderMount` (a legacy copy-mount).
///
/// The model mirrors the local mount exactly, but the fan-out to the primary + replicas happens on
/// the SERVER:
///
/// - **Mounting** does an *initial sync* — it pulls the tree from the server (`listTree`) and copies
///   every regular file (`readFile`) into the local mount directory.
/// - **Write-through**: every mutating operation through this mount (`writeFile`, `delete`, `rename`,
///   `mkdir`) is sent to the server FIRST (which fans out to the primary + online replicas), and only
///   then mirrored into the local mount directory. If the server call fails, the local directory is
///   left untouched.
/// - **Reads** (`readFile`, `listTree`) are served from the local mount directory.
public final class RemoteVirtualFolderMount {
    public let name: String
    public let mountPath: String
    public let mountedAt: String
    private let client: VirtualFolderClient

    /// The live-sync watcher for this remote mount, when live sync is enabled (set by the mount
    /// manager after the initial sync). Write-through ops fold their mirror writes into the watcher's
    /// baseline so those self-writes are not re-propagated over the LAN.
    var watcher: MirroredVirtualFolderWatcher?

    init(name: String, mountPath: String, client: VirtualFolderClient, mountedAt: String = okdiskNowUTC()) {
        self.name = name
        self.mountPath = mountPath
        self.client = client
        self.mountedAt = mountedAt
    }

    // MARK: - Write-through file operations (server first, then the local mirror)

    @discardableResult
    public func writeFile(relativePath: String, data: Data) async throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let result = try await client.writeFile(name: name, relativePath: rel, data: data)
        try okdiskAtomicWrite(data, to: mountPath + "/" + rel)
        watcher?.absorbPaths([rel])
        return result
    }

    @discardableResult
    public func delete(relativePath: String) async throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let result = try await client.delete(name: name, relativePath: rel)
        let path = mountPath + "/" + rel
        try okdiskRemoveItemIfExists(path)
        okdiskFsyncDirectory(URL(fileURLWithPath: path).deletingLastPathComponent().path)
        watcher?.absorbPaths([rel])
        return result
    }

    @discardableResult
    public func rename(from: String, to: String) async throws -> VirtualFolderOpResult {
        let fromRel = try okdiskValidateRelativePath(from)
        let toRel = try okdiskValidateRelativePath(to)
        let result = try await client.rename(name: name, from: fromRel, to: toRel)
        let src = mountPath + "/" + fromRel
        let dst = mountPath + "/" + toRel
        try okdiskEnsureDirectory(URL(fileURLWithPath: dst).deletingLastPathComponent().path)
        try okdiskRename(src, to: dst)
        watcher?.absorbPaths([fromRel, toRel])
        return result
    }

    @discardableResult
    public func mkdir(relativePath: String) async throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let result = try await client.mkdir(name: name, relativePath: rel)
        try okdiskEnsureDirectory(mountPath + "/" + rel)
        watcher?.absorbPaths([rel])
        return result
    }

    // MARK: - Reads (served from the local mount directory)

    public func readFile(relativePath: String) throws -> Data {
        let rel = try okdiskValidateRelativePath(relativePath)
        let path = mountPath + "/" + rel
        guard okdiskPathExists(path) else {
            throw OKDiskError.invalidPath("File not found in remote mount: \(rel)")
        }
        return try Data(contentsOf: URL(fileURLWithPath: path))
    }

    public func listTree() throws -> [VirtualFileNode] {
        let snapshot = try FileMirror.snapshotTree(rootPath: mountPath)
        return snapshot.nodes.values
            .map { VirtualFileNode(relativePath: $0.relativePath, kind: VirtualNodeKind(rawValue: $0.kind.rawValue) ?? .regularFile, size: $0.size) }
            .sorted { $0.relativePath < $1.relativePath }
    }
}

/// Tracks and manages active remote mounts of server-hosted virtual folders. An in-memory registry
/// (guarded by a lock), like the local `MirroredVirtualFolderMountManager` — not persisted.
public final class RemoteVirtualFolderMountManager {
    private let client: VirtualFolderClient
    private let host: String
    private let port: UInt16
    private let lock = NSLock()
    private var mounts: [String: RemoteVirtualFolderMount] = [:]
    private var watchers: [String: MirroredVirtualFolderWatcher] = [:]
    private var mountStatuses: [String: VirtualFolderSyncStatus] = [:]

    /// When true, each remote mount gets a filesystem watcher that propagates DIRECT changes in the
    /// client mount directory to the server over the LAN (the server fans out to the replicas). The
    /// long-lived app enables this; the short-lived CLI leaves it off.
    private let liveSync: Bool
    private let liveSyncLatency: TimeInterval
    private let liveSyncSettleDelay: TimeInterval
    private let onStatusChange: ((String, VirtualFolderSyncStatus) -> Void)?

    public init(
        client: VirtualFolderClient,
        host: String,
        port: UInt16,
        liveSync: Bool = false,
        liveSyncLatency: TimeInterval = 0.3,
        liveSyncSettleDelay: TimeInterval = 0.2,
        onStatusChange: ((String, VirtualFolderSyncStatus) -> Void)? = nil
    ) {
        self.client = client
        self.host = host
        self.port = port
        self.liveSync = liveSync
        self.liveSyncLatency = liveSyncLatency
        self.liveSyncSettleDelay = liveSyncSettleDelay
        self.onStatusChange = onStatusChange
    }

    /// Mounts the server-hosted virtual folder `name` at the local directory `localPath`.
    ///
    /// The mount directory must be absent or empty. Mounting performs an initial sync over the
    /// network: `listTree` from the server, then `readFile` for each regular file into the mount
    /// directory (directories are recreated structurally). Double-mounting a name, or mounting any
    /// name at an already-used path, is rejected.
    @discardableResult
    public func mount(name: String, at localPath: String) async throws -> RemoteVirtualFolderMount {
        let validatedName = try VirtualFolderManager.validateName(name)
        let trimmedPath = localPath.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedPath.isEmpty else { throw OKDiskError.invalidPath("Mount path is empty") }
        let mountPath = okdiskCanonicalPathAllowingMissing(trimmedPath)

        try validateMountAvailable(name: validatedName, mountPath: mountPath)

        if okdiskIsDirectory(mountPath) {
            let contents = (try? FileManager.default.contentsOfDirectory(atPath: mountPath)) ?? []
            guard contents.isEmpty else {
                throw OKDiskError.invalidConfig("Mount path is not empty: \(mountPath)")
            }
        }

        // Confirm the folder exists on the server, then seed the local mirror from its tree. Done
        // outside the registry lock so a slow sync does not block other mount operations.
        let folders = try await client.listVirtualFolders()
        guard folders.contains(where: { $0.name == validatedName }) else {
            throw OKDiskError.folderNotFound(validatedName)
        }
        try await Self.initialSync(client: client, name: validatedName, mountPath: mountPath)

        let mount = RemoteVirtualFolderMount(name: validatedName, mountPath: mountPath, client: client)
        try register(mount)

        // Start live sync AFTER the initial sync so the watcher's baseline is the synced tree; direct
        // edits in the client mount dir from here on propagate to the server over the LAN.
        if liveSync {
            startWatcher(for: mount)
        }
        return mount
    }

    /// Unmounts `name`, releasing its handle and EMPTYING the mount directory (its contents are
    /// removed; the directory itself is kept). Every write is synchronous write-through, so nothing
    /// is pending at unmount — the destinations already hold all data — and no virtual-folder files
    /// remain visible at the mount path afterwards.
    public func unmount(name: String) throws {
        let validatedName = try VirtualFolderManager.validateName(name)
        lock.lock()
        let removed = mounts.removeValue(forKey: validatedName)
        let watcher = watchers.removeValue(forKey: validatedName)
        mountStatuses.removeValue(forKey: validatedName)
        lock.unlock()
        guard let removed else {
            throw OKDiskError.invalidConfig("Virtual folder is not mounted: \(validatedName)")
        }
        // CRITICAL: stop the watcher (and drain any in-flight propagation) BEFORE emptying, so the
        // emptying's deletes are not propagated over the LAN and wiped across the replicas.
        watcher?.stop()
        try okdiskEmptyMountDirectory(removed.mountPath)
    }

    public func listMounts() -> [RemoteVirtualFolderMountInfo] {
        lock.lock(); defer { lock.unlock() }
        return mounts.values
            .map { mount in
                RemoteVirtualFolderMountInfo(
                    name: mount.name,
                    mountPath: mount.mountPath,
                    host: host,
                    port: port,
                    mountedAt: mount.mountedAt,
                    syncStatus: mountStatuses[mount.name] ?? .idle
                )
            }
            .sorted { $0.name < $1.name }
    }

    public func isMounted(name: String) -> Bool {
        lock.lock(); defer { lock.unlock() }
        return mounts[name] != nil
    }

    public func mount(for name: String) -> RemoteVirtualFolderMount? {
        lock.lock(); defer { lock.unlock() }
        return mounts[name]
    }

    /// Pre-sync registry check (synchronous, so the `NSLock` stays out of the async `mount` body):
    /// rejects a name that is already mounted and a path already used by another mount.
    private func validateMountAvailable(name: String, mountPath: String) throws {
        lock.lock(); defer { lock.unlock() }
        if mounts[name] != nil {
            throw OKDiskError.invalidConfig("Virtual folder already mounted: \(name)")
        }
        if mounts.values.contains(where: { $0.mountPath == mountPath }) {
            throw OKDiskError.invalidConfig("Mount path already in use by another mount: \(mountPath)")
        }
    }

    /// Post-sync registry insert (synchronous): re-checks in case a concurrent mount won the race
    /// during the lock-free initial sync, then registers the mount.
    private func register(_ mount: RemoteVirtualFolderMount) throws {
        lock.lock(); defer { lock.unlock() }
        if mounts[mount.name] != nil || mounts.values.contains(where: { $0.mountPath == mount.mountPath }) {
            throw OKDiskError.invalidConfig("Virtual folder already mounted: \(mount.name)")
        }
        mounts[mount.name] = mount
    }

    /// Creates, starts, and registers a live-sync watcher for a remote mount. Changes are propagated
    /// over the LAN via `RemoteVirtualFolderPropagator` (the server fans out to the replicas).
    private func startWatcher(for mount: RemoteVirtualFolderMount) {
        let propagator = RemoteVirtualFolderPropagator(client: client, folderName: mount.name)
        let watcher = MirroredVirtualFolderWatcher(
            mountPath: mount.mountPath,
            propagator: propagator,
            latency: liveSyncLatency,
            settleDelay: liveSyncSettleDelay,
            onStatus: { [weak self] status in
                self?.handleStatus(mount.name, status)
            }
        )
        mount.watcher = watcher
        watcher.start()
        lock.lock()
        watchers[mount.name] = watcher
        mountStatuses[mount.name] = watcher.status
        lock.unlock()
    }

    /// Records a remote mount's latest sync status and forwards it to the status callback.
    private func handleStatus(_ name: String, _ status: VirtualFolderSyncStatus) {
        lock.lock()
        guard mounts[name] != nil else {
            lock.unlock()
            return
        }
        mountStatuses[name] = status
        lock.unlock()
        onStatusChange?(name, status)
    }

    /// Pulls the server-side tree for `name` and materializes it at `mountPath`: directories are
    /// created structurally and each regular file is fetched with `readFile` and written atomically.
    /// Nodes arrive sorted by relative path, so a directory always precedes its children.
    private static func initialSync(client: VirtualFolderClient, name: String, mountPath: String) async throws {
        try okdiskEnsureDirectory(mountPath)
        let nodes = try await client.listTree(name: name)
        for node in nodes {
            let destination = mountPath + "/" + node.relativePath
            switch node.kind {
            case .directory:
                try okdiskEnsureDirectory(destination)
            case .regularFile:
                let data = try await client.readFile(name: name, relativePath: node.relativePath)
                try okdiskAtomicWrite(data, to: destination)
            case .symlink:
                // Symlinks are not represented in the remote mount's initial sync (their target is not
                // carried by readFile); they are skipped rather than materialized as regular files.
                continue
            }
        }
    }
}
