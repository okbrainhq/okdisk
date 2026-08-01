import Foundation
import Network

/// A TCP client for a `VirtualFolderServer`, speaking the `VirtualFolderRPC` wire protocol over a
/// single `NWConnection`. Each public method is a request/response RPC correlated by a unique id: the
/// client registers a continuation for the id, sends the framed request, and resumes the continuation
/// when the matching response frame arrives. A server-side error is rethrown as
/// `OKDiskError.unrecoverable` carrying the server's message; a dropped connection fails every
/// in-flight request.
///
/// The client only needs virtual-folder access (not full OKDisk), matching the client-mode scope.
public final class VirtualFolderClient {
    private let host: String
    private let port: UInt16
    private let queue = DispatchQueue(label: "okdisk.virtual-folder-client")
    private var framed: FramedConnection?
    private let lock = NSLock()
    private var pending: [String: CheckedContinuation<RPCResult, Error>] = [:]
    private var nextRequestNumber: UInt64 = 0

    public init(host: String, port: UInt16) {
        self.host = host
        self.port = port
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
                    self.failAllPending(OKDiskError.unrecoverable("Virtual folder client connection failed: \(error)"))
                    if !resumed {
                        resumed = true
                        continuation.resume(throwing: OKDiskError.unrecoverable("Virtual folder client connection failed: \(error)"))
                    }
                default:
                    break
                }
            }, onClosed: { [weak self] in
                self?.failAllPending(OKDiskError.unrecoverable("Virtual folder client connection closed"))
            })
        }
    }

    /// Closes the connection, failing any in-flight requests.
    public func close() {
        framed?.close()
        failAllPending(OKDiskError.unrecoverable("Virtual folder client closed"))
    }

    // MARK: - RPC methods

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

    // MARK: - Internals

    /// Sends one request and suspends until its correlated response arrives.
    private func call(method: String, params: RPCParams) async throws -> RPCResult {
        let id = nextID()
        let request = RPCRequest(id: id, method: method, params: params)
        let payload = try okdiskJSONEncoder().encode(request)

        guard let framed else {
            throw OKDiskError.unrecoverable("Virtual folder client is not connected")
        }

        return try await withCheckedThrowingContinuation { continuation in
            lock.lock()
            pending[id] = continuation
            lock.unlock()
            framed.send(payload)
        }
    }

    private func nextID() -> String {
        lock.lock(); defer { lock.unlock() }
        nextRequestNumber += 1
        return "req-\(nextRequestNumber)"
    }

    /// Decodes a response frame and resumes the continuation registered for its id.
    private func handle(frame: Data) {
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
        lock.unlock()
        for (_, continuation) in stranded {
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
