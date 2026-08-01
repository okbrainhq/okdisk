import Foundation

// MARK: - Read handles (T1.2)

/// An open read handle on a virtual-folder file. The handle owns an `O_RDONLY | O_NOFOLLOW`
/// descriptor on the primary; it survives path renames at the descriptor level and fails with
/// `.staleRead` only when the opened inode's attributes change.
public struct VirtualReadHandle: Codable, Equatable, Hashable, Sendable {
    public var id: String
    public var metadata: VirtualFileMetadata

    public init(id: String, metadata: VirtualFileMetadata) {
        self.id = id
        self.metadata = metadata
    }

    // Hashable is implemented on the handle id only: `VirtualFileMetadata` intentionally stays
    // `Equatable` (not `Hashable`) per the T1.1 contract, and handle identity is the session id.
    public func hash(into hasher: inout Hasher) {
        hasher.combine(id)
    }
}

/// One bounded range read result. `eof` is true when this chunk reaches the end of the file
/// (including offset == EOF, which returns an empty chunk). `etag` is the opening validator.
public struct VirtualReadChunk: Codable, Equatable, Sendable {
    public var offset: UInt64
    public var data: Data
    public var eof: Bool
    public var etag: String

    public init(offset: UInt64, data: Data, eof: Bool, etag: String) {
        self.offset = offset
        self.data = data
        self.eof = eof
        self.etag = etag
    }
}

// MARK: - Backend protocols

/// The protocol-neutral read half of a virtual-folder backend. `folder` is the virtual folder name,
/// `path` is the relative path inside it (`nil`/empty = the folder root). M1 lands this read-only
/// protocol first so it compiles and tests independently; T1.3 adds uploads and T1.4 mutations.
public protocol VirtualFolderReadBackend: Sendable {
    /// Stable backend identity used for cache keys: `local:<sha256(canonical db path)>`,
    /// `rpc:<stable serverID>` for remote backends (M4).
    var backendID: String { get async }

    func metadata(folder: String, path: String?) async throws -> VirtualFileMetadata
    func listDirectory(folder: String, path: String?) async throws -> [VirtualFileMetadata]
    func openRead(folder: String, path: String) async throws -> VirtualReadHandle
    func read(_ handle: VirtualReadHandle, offset: UInt64, length: Int) async throws -> VirtualReadChunk
    func closeRead(_ handle: VirtualReadHandle) async
}

/// Adds bounded upload staging/commit (T1.3). Commits are authoritative: they succeed only after
/// the primary and every online replica have been updated.
public protocol VirtualFolderTransferBackend: VirtualFolderReadBackend {
    func beginUpload(folder: String, path: String, condition: VirtualWriteCondition,
                     expectedSize: UInt64?) async throws -> VirtualUploadHandle
    func appendUpload(_ handle: VirtualUploadHandle, offset: UInt64, data: Data) async throws
    func commitUpload(_ handle: VirtualUploadHandle) async throws -> VirtualCommitResult
    func abortUpload(_ handle: VirtualUploadHandle) async
}

/// The final DAV-ready backend contract (T1.4): read + transfer + explicit mutations with
/// preconditions. Used by the M2 loopback gateway and a future FSKit front end.
public protocol VirtualFolderAccessBackend: VirtualFolderTransferBackend {
    /// Mutation results are optional at the call site: DAV handlers often discard them and rely on
    /// error/status mapping, so the unused-result warning is suppressed (`@discardableResult`).
    @discardableResult
    func mkdir(folder: String, path: String) async throws -> VirtualFolderOpResult
    @discardableResult
    func delete(folder: String, path: String,
                condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult
    @discardableResult
    func rename(folder: String, from: String, to: String, overwrite: Bool,
                condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult
    @discardableResult
    func copy(folder: String, from: String, to: String, overwrite: Bool,
              condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult
}

// MARK: - Local backend

/// The local virtual-folder backend: a thin actor over `VirtualFolderManager` plus a
/// `VirtualFolderUploadStore`. All authoritative semantics (reads from the primary, fan-out to
/// primary + online replicas, streamed commit, mutation preconditions) live in the manager; this
/// actor owns the async protocol surface, upload sessions, and handle teardown.
public actor LocalVirtualFolderAccessBackend: VirtualFolderAccessBackend {
    public let manager: VirtualFolderManager
    private let uploadStore: VirtualFolderUploadStore
    private var uploadSessions: [String: SessionInfo] = [:]

    private struct SessionInfo {
        var folder: String
        var path: String
        var condition: VirtualWriteCondition
    }

    /// Wraps `manager`. `uploadLimits`/`uploadRoot` are exposed so tests can bound the store; the
    /// store's initializer performs startup cleanup of abandoned `*.tmp` spools.
    public init(manager: VirtualFolderManager, uploadLimits: VirtualUploadLimits = VirtualUploadLimits(), uploadRoot: URL? = nil) {
        self.manager = manager
        self.uploadStore = VirtualFolderUploadStore(root: uploadRoot, limits: uploadLimits)
    }

    /// Closes every read handle this backend opened (idempotent). Called on teardown.
    deinit {
        manager.closeAllReadHandles()
    }

    public var backendID: String {
        let canonical = okdiskCanonicalExistingPath(manager.engine.localStore.dbPath)
        return "local:" + okdiskSHA256Hex(canonical)
    }

    // MARK: Read half

    public func metadata(folder: String, path: String?) async throws -> VirtualFileMetadata {
        try manager.metadata(name: folder, relativePath: path)
    }

    public func listDirectory(folder: String, path: String?) async throws -> [VirtualFileMetadata] {
        try manager.listDirectory(name: folder, relativePath: path)
    }

    public func openRead(folder: String, path: String) async throws -> VirtualReadHandle {
        try manager.openRead(name: folder, relativePath: path)
    }

    public func read(_ handle: VirtualReadHandle, offset: UInt64, length: Int) async throws -> VirtualReadChunk {
        try manager.read(handle, offset: offset, length: length)
    }

    public func closeRead(_ handle: VirtualReadHandle) async {
        manager.closeRead(handle)
    }

    // MARK: Transfer half

    public func beginUpload(folder: String, path: String, condition: VirtualWriteCondition,
                            expectedSize: UInt64?) async throws -> VirtualUploadHandle {
        // The primary must be online before staging begins (an offline primary fails early).
        try manager.checkPrimaryOnline(name: folder)
        let handle = try await uploadStore.begin(folder: folder, path: path, condition: condition, expectedSize: expectedSize)
        uploadSessions[handle.id] = SessionInfo(folder: folder, path: path, condition: condition)
        return handle
    }

    public func appendUpload(_ handle: VirtualUploadHandle, offset: UInt64, data: Data) async throws {
        try await uploadStore.append(handle, offset: offset, data: data)
    }

    public func commitUpload(_ handle: VirtualUploadHandle) async throws -> VirtualCommitResult {
        guard let info = uploadSessions[handle.id] else {
            throw VirtualFolderAccessError.invalidHandle("Unknown upload handle: \(handle.id)")
        }
        let stagedURL = try await uploadStore.finish(handle)
        do {
            let result = try manager.commitStagedFile(
                name: info.folder,
                relativePath: info.path,
                stagedURL: stagedURL,
                condition: info.condition
            )
            // Consume the finished session: its spool was consumed by the commit and its byte
            // accounting must be released (idempotent on the already-removed spool).
            await uploadStore.abort(handle)
            uploadSessions.removeValue(forKey: handle.id)
            return result
        } catch {
            await uploadStore.abort(handle)
            uploadSessions.removeValue(forKey: handle.id)
            throw error
        }
    }

    public func abortUpload(_ handle: VirtualUploadHandle) async {
        uploadSessions.removeValue(forKey: handle.id)
        await uploadStore.abort(handle)
    }

    // MARK: Mutations (T1.4)

    /// DAV `MKCOL` semantics: the direct parent must already exist; intermediates are never created.
    @discardableResult
    public func mkdir(folder: String, path: String) async throws -> VirtualFolderOpResult {
        try manager.mkdir(name: folder, relativePath: path, createIntermediates: false)
    }

    /// DAV `DELETE` semantics: a missing path is a `notFound` error (`requireExists`).
    @discardableResult
    public func delete(folder: String, path: String,
                       condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult {
        try manager.delete(name: folder, relativePath: path, condition: condition, requireExists: true)
    }

    @discardableResult
    public func rename(folder: String, from: String, to: String, overwrite: Bool,
                       condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult {
        try manager.rename(name: folder, from: from, to: to, overwrite: overwrite, condition: condition)
    }

    @discardableResult
    public func copy(folder: String, from: String, to: String, overwrite: Bool,
                     condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult {
        try manager.copy(name: folder, from: from, to: to, overwrite: overwrite, condition: condition)
    }
}
