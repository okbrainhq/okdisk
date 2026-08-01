import Foundation

// MARK: - M4 remote backend (T4.3)
//
// `RemoteVirtualFolderAccessBackend` is the LAN half of the on-demand mount: every backend call maps
// to a bounded v2 RPC method on the server, preserving typed errors, offsets, ETags, upload limits,
// operation results, and lock tokens. The DAV gateway on the local machine treats it exactly like the
// local backend; the server owns handles/uploads/locks and fans mutations out to primary + replicas.
//
// The cache identity is `rpc:<stable serverID>` — the server ID from `hello`, never the hostname/IP —
// so cached segments survive a server moving between addresses and never collide across servers.

/// A remote virtual-folder backend speaking the v2 RPC protocol to a `VirtualFolderServer`.
///
/// Also implements `VirtualFolderLockBackend`: acquire/refresh/release/discover/validate are
/// forwarded to the server's ONE shared lock table (so two remote gateways contend correctly), while
/// `lease(for:)` and `covers(folder:token:path:)` are answered from the locally cached leases this
/// client minted (the server enforces actual authority on every mutation).
public actor RemoteVirtualFolderAccessBackend: VirtualFolderAccessBackend, VirtualFolderLockBackend {
    public let client: VirtualFolderClient
    public let serverInfo: VirtualFolderServerInfo

    /// The negotiated chunk cap from the server (4 MiB).
    public let maxChunkBytes: Int

    /// Locally cached leases minted by this backend (token -> lease), used for If-header evaluation
    /// and lock discovery without a round trip. The server's shared table remains authoritative.
    private var leaseCache: [String: VirtualLockLease] = [:]

    public init(client: VirtualFolderClient, serverInfo: VirtualFolderServerInfo) {
        self.client = client
        self.serverInfo = serverInfo
        self.maxChunkBytes = serverInfo.maxChunkBytes
    }

    /// Stable cache identity: `rpc:<stable serverID>` (never hostname/IP).
    public var backendID: String {
        "rpc:" + serverInfo.serverID
    }

    /// Closes the underlying client (releasing server-side session resources via connection close).
    public func close() {
        client.close()
    }

    deinit {
        client.close()
    }

    // MARK: - Read half

    public func metadata(folder: String, path: String?) async throws -> VirtualFileMetadata {
        try await client.v2Stat(folder: folder, path: path)
    }

    public func listDirectory(folder: String, path: String?) async throws -> [VirtualFileMetadata] {
        try await client.v2ListDirectory(folder: folder, path: path)
    }

    public func openRead(folder: String, path: String) async throws -> VirtualReadHandle {
        let opened = try await client.v2OpenRead(folder: folder, path: path)
        return VirtualReadHandle(id: opened.handleID, metadata: opened.metadata)
    }

    public func read(_ handle: VirtualReadHandle, offset: UInt64, length: Int) async throws -> VirtualReadChunk {
        try await client.v2ReadRange(handleID: handle.id, offset: offset, length: length)
    }

    public func closeRead(_ handle: VirtualReadHandle) async {
        try? await client.v2CloseRead(handleID: handle.id)
    }

    // MARK: - Transfer half

    public func beginUpload(folder: String, path: String, condition: VirtualWriteCondition,
                            expectedSize: UInt64?) async throws -> VirtualUploadHandle {
        let result = try await client.v2BeginUpload(folder: folder, path: path, condition: condition, expectedSize: expectedSize)
        return VirtualUploadHandle(id: result.uploadID, maxChunkSize: result.maxChunkBytes,
                                   expiresAtUTC: result.expiresAtUTC)
    }

    public func appendUpload(_ handle: VirtualUploadHandle, offset: UInt64, data: Data) async throws {
        // Never exceed the negotiated chunk cap before base64 expansion.
        guard data.count <= handle.maxChunkSize else {
            throw VirtualFolderAccessError.quotaExceeded(
                "Chunk of \(data.count) bytes exceeds the negotiated maximum of \(handle.maxChunkSize) bytes"
            )
        }
        try await client.v2UploadChunk(uploadID: handle.id, offset: offset, data: data)
    }

    public func commitUpload(_ handle: VirtualUploadHandle) async throws -> VirtualCommitResult {
        try await client.v2CommitUpload(uploadID: handle.id)
    }

    public func abortUpload(_ handle: VirtualUploadHandle) async {
        try? await client.v2AbortUpload(uploadID: handle.id)
    }

    // MARK: - Mutations

    @discardableResult
    public func mkdir(folder: String, path: String) async throws -> VirtualFolderOpResult {
        try await client.v2Mkdir(folder: folder, path: path)
    }

    @discardableResult
    public func delete(folder: String, path: String,
                       condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult {
        try await client.v2Delete(folder: folder, path: path, condition: condition)
    }

    @discardableResult
    public func rename(folder: String, from: String, to: String, overwrite: Bool,
                       condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult {
        try await client.v2Rename(folder: folder, from: from, to: to, overwrite: overwrite, condition: condition)
    }

    @discardableResult
    public func copy(folder: String, from: String, to: String, overwrite: Bool,
                     condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult {
        try await client.v2Copy(folder: folder, from: from, to: to, overwrite: overwrite, condition: condition)
    }

    // MARK: - Lock backend (forwarded to the server's shared table)

    public func acquire(folder: String, path: String, ownerXML: String?, depth: VirtualLockDepth,
                        timeout: TimeInterval, presentedTokens: Set<String>) async throws -> VirtualLockLease {
        let lease = try await client.v2AcquireLock(folder: folder, path: path, ownerXML: ownerXML,
                                                   depth: depth, timeout: timeout,
                                                   presentedTokens: presentedTokens)
        leaseCache[lease.token] = lease
        return lease
    }

    public func acquireLockNull(folder: String, path: String, ownerXML: String?,
                                depth: VirtualLockDepth, timeout: TimeInterval,
                                presentedTokens: Set<String>) async throws -> VirtualLockLease {
        let lease = try await client.v2AcquireLock(folder: folder, path: path, ownerXML: ownerXML,
                                                   depth: depth, timeout: timeout,
                                                   presentedTokens: presentedTokens, lockNull: true)
        leaseCache[lease.token] = lease
        return lease
    }

    public func refresh(token: String, timeout: TimeInterval) async throws -> VirtualLockLease {
        let lease = try await client.v2RefreshLock(token: token, timeout: timeout)
        leaseCache[lease.token] = lease
        return lease
    }

    public func release(token: String) async throws {
        try await client.v2ReleaseLock(token: token)
        leaseCache.removeValue(forKey: token)
    }

    public func discover(folder: String, path: String) async -> [VirtualLockLease] {
        (try? await client.v2DiscoverLocks(folder: folder, path: path)) ?? []
    }

    public func validate(folder: String, paths: [String], presentedTokens: Set<String>) async throws {
        // Server-side: the shared table knows every client's locks, so cross-client contention is
        // enforced exactly like two local gateways.
        try await client.v2ValidateLocks(folder: folder, paths: paths, presentedTokens: presentedTokens)
    }

    public func lease(for token: String) async -> VirtualLockLease? {
        guard let lease = leaseCache[token], lease.isLive else {
            leaseCache.removeValue(forKey: token)
            return nil
        }
        return lease
    }

    public func covers(folder: String, token: String, path: String) async -> Bool {
        guard let lease = leaseCache[token], lease.isLive, lease.folder == folder else { return false }
        if lease.path == path { return true }
        guard lease.depth == .infinity else { return false }
        if lease.path.isEmpty { return true }
        return path.hasPrefix(lease.path + "/")
    }
}
