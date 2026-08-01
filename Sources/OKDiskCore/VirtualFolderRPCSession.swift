import Darwin
import Foundation

// MARK: - M4 server-side session state (T4.2)
//
// Each authenticated v2 connection owns ONE `VirtualFolderRPCSession`. It scopes read handles and
// upload sessions to that client session, tracks the lock tokens the session minted (so they can be
// released when the connection definitively closes), and enforces idle expiry. The server holds ONE
// shared lock table per served namespace (a `LocalVirtualFolderLockBackend`) used by every
// connection — a remote gateway never mints its own independent locks.

/// Per-connection server state for a v2 RPC session.
///
/// Not an actor: requests arrive on the connection's serial queue and the expiry sweep runs on a
/// timer queue, so all state is guarded by an `NSLock`.
final class VirtualFolderRPCSession: @unchecked Sendable {
    struct ReadEntry {
        var folder: String
        var path: String
        var handle: VirtualReadHandle
        var lastActivity: Date
    }

    struct UploadEntry {
        var uploadID: String
        var folder: String
        var path: String
        var condition: VirtualWriteCondition
        var expectedSize: UInt64?
        var lastActivity: Date
    }

    private let lock = NSLock()
    private let manager: VirtualFolderManager
    private let uploadStore: VirtualFolderUploadStore
    private let sharedLocks: LocalVirtualFolderLockBackend
    private let readIdleTimeout: TimeInterval
    private let uploadIdleTimeout: TimeInterval

    /// The client session id from `hello` (nil until hello completes).
    private var clientSessionID: String?
    private var authenticated = false
    private var readEntries: [String: ReadEntry] = [:]
    private var uploadEntries: [String: UploadEntry] = [:]
    /// Lock tokens this session has minted (or refreshed). Released on session close.
    private var lockTokens: Set<String> = []
    private var closed = false

    init(manager: VirtualFolderManager,
         uploadStore: VirtualFolderUploadStore,
         sharedLocks: LocalVirtualFolderLockBackend,
         readIdleTimeout: TimeInterval,
         uploadIdleTimeout: TimeInterval) {
        self.manager = manager
        self.uploadStore = uploadStore
        self.sharedLocks = sharedLocks
        self.readIdleTimeout = readIdleTimeout
        self.uploadIdleTimeout = uploadIdleTimeout
    }

    // MARK: Session lifecycle

    /// Records the authenticated client identity from a successful hello.
    func establish(clientSessionID: String) {
        lock.lock(); defer { lock.unlock() }
        self.clientSessionID = clientSessionID
        authenticated = true
    }

    /// Whether hello has completed (all v2 methods require it).
    var isEstablished: Bool {
        lock.lock(); defer { lock.unlock() }
        return authenticated
    }

    /// Releases every resource this session owns: read handles, upload spools, and lock tokens.
    /// Idempotent; called on connection close and server stop.
    func close() {
        lock.lock()
        guard !closed else { lock.unlock(); return }
        closed = true
        let reads = Array(readEntries.values)
        readEntries = [:]
        let uploads = Array(uploadEntries.values)
        uploadEntries = [:]
        let tokens = lockTokens
        lockTokens = []
        lock.unlock()

        for entry in reads {
            manager.closeRead(entry.handle)
        }
        for entry in uploads {
            uploadStoreAbort(entry: entry)
        }
        for token in tokens {
            Task { try? await sharedLocks.release(token: token) }
        }
    }

    // MARK: Read handles

    func openRead(folder: String, path: String) throws -> RPCV2OpenReadResult {
        let handle = try manager.openRead(name: folder, relativePath: path)
        let entry = ReadEntry(folder: folder, path: path, handle: handle, lastActivity: Date())
        lock.lock()
        readEntries[handle.id] = entry
        lock.unlock()
        return RPCV2OpenReadResult(handleID: handle.id, metadata: handle.metadata)
    }

    func readRange(handleID: String, offset: UInt64, length: Int) throws -> VirtualReadChunk {
        lock.lock()
        guard var entry = readEntries[handleID] else {
            lock.unlock()
            throw VirtualFolderAccessError.invalidHandle("Unknown read handle: \(handleID)")
        }
        let handle = entry.handle
        entry.lastActivity = Date()
        readEntries[handleID] = entry
        lock.unlock()
        return try manager.read(handle, offset: offset, length: length)
    }

    func closeRead(handleID: String) {
        lock.lock()
        let removed = readEntries.removeValue(forKey: handleID)
        lock.unlock()
        if let entry = removed {
            manager.closeRead(entry.handle)
        }
    }

    /// Closes every read handle idle longer than the read timeout. Returns the number reaped.
    func sweepReads(now: Date = Date()) -> Int {
        lock.lock()
        let expired = readEntries.filter { now.timeIntervalSince($0.value.lastActivity) > readIdleTimeout }.map { $0.key }
        let removed = expired.compactMap { readEntries.removeValue(forKey: $0) }
        lock.unlock()
        for entry in removed {
            manager.closeRead(entry.handle)
        }
        return removed.count
    }

    // MARK: Uploads

    func beginUpload(folder: String, path: String, condition: VirtualWriteCondition,
                     expectedSize: UInt64?) async throws -> RPCV2BeginUploadResult {
        try manager.checkPrimaryOnline(name: folder)
        let handle = try await uploadStore.begin(folder: folder, path: path, condition: condition, expectedSize: expectedSize)
        let entry = UploadEntry(uploadID: handle.id, folder: folder, path: path, condition: condition,
                                expectedSize: expectedSize, lastActivity: Date())
        lock.lock()
        uploadEntries[handle.id] = entry
        lock.unlock()
        return RPCV2BeginUploadResult(uploadID: handle.id, maxChunkBytes: handle.maxChunkSize,
                                      expiresAtUTC: handle.expiresAtUTC)
    }

    func uploadChunk(uploadID: String, offset: UInt64, data: Data) async throws {
        lock.lock()
        guard var entry = uploadEntries[uploadID] else {
            lock.unlock()
            throw VirtualFolderAccessError.invalidHandle("Unknown or expired upload handle: \(uploadID)")
        }
        entry.lastActivity = Date()
        uploadEntries[uploadID] = entry
        lock.unlock()
        let handle = VirtualUploadHandle(id: uploadID, maxChunkSize: 0, expiresAtUTC: okdiskNowUTC())
        try await uploadStore.append(handle, offset: offset, data: data)
    }

    func commitUpload(uploadID: String) async throws -> VirtualCommitResult {
        lock.lock()
        guard let entry = uploadEntries[uploadID] else {
            lock.unlock()
            throw VirtualFolderAccessError.invalidHandle("Unknown or expired upload handle: \(uploadID)")
        }
        uploadEntries.removeValue(forKey: uploadID)
        lock.unlock()
        let handle = VirtualUploadHandle(id: uploadID, maxChunkSize: 0, expiresAtUTC: okdiskNowUTC())
        let stagedURL = try await uploadStore.finish(handle)
        do {
            let result = try manager.commitStagedFile(
                name: entry.folder,
                relativePath: entry.path,
                stagedURL: stagedURL,
                condition: entry.condition
            )
            // Consume the finished session (its spool was consumed by the commit).
            uploadStoreAbort(handle: handle)
            return result
        } catch {
            uploadStoreAbort(handle: handle)
            throw error
        }
    }

    func abortUpload(uploadID: String) {
        lock.lock()
        let removed = uploadEntries.removeValue(forKey: uploadID)
        lock.unlock()
        if removed != nil {
            uploadStoreAbort(handle: VirtualUploadHandle(id: uploadID, maxChunkSize: 0, expiresAtUTC: okdiskNowUTC()))
        }
    }

    /// Reaps upload sessions idle longer than the upload timeout. Returns the number reaped.
    func sweepUploads(now: Date = Date()) -> Int {
        lock.lock()
        let expired = uploadEntries.filter { now.timeIntervalSince($0.value.lastActivity) > uploadIdleTimeout }.map { $0.key }
        for id in expired { uploadEntries.removeValue(forKey: id) }
        lock.unlock()
        for id in expired {
            uploadStoreAbort(handle: VirtualUploadHandle(id: id, maxChunkSize: 0, expiresAtUTC: okdiskNowUTC()))
        }
        return expired.count
    }

    // MARK: Locks

    /// Records a token this session minted so close() can release it.
    func trackLockToken(_ token: String) {
        lock.lock(); defer { lock.unlock() }
        lockTokens.insert(token)
    }

    /// Removes a token from the session's ownership (after an explicit release).
    func untrackLockToken(_ token: String) {
        lock.lock(); defer { lock.unlock() }
        lockTokens.remove(token)
    }

    // MARK: Internals

    /// The upload store's abort is async; fire-and-forget is fine because the store is an actor that
    /// serializes its own cleanup and outlives any session.
    private func uploadStoreAbort(entry: UploadEntry) {
        uploadStoreAbort(handle: VirtualUploadHandle(id: entry.uploadID, maxChunkSize: 0, expiresAtUTC: okdiskNowUTC()))
    }

    private func uploadStoreAbort(handle: VirtualUploadHandle) {
        Task {
            await uploadStore.abort(handle)
        }
    }
}
