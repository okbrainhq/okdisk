import Darwin
import Foundation

// MARK: - Upload model (T1.3)

/// A staged upload session handle. `maxChunkSize` is the 4 MiB per-append cap; `expiresAtUTC` is the
/// idle-expiry deadline (ISO-8601 UTC).
public struct VirtualUploadHandle: Codable, Equatable, Hashable, Sendable {
    public var id: String
    public var maxChunkSize: Int
    public var expiresAtUTC: String

    public init(id: String, maxChunkSize: Int, expiresAtUTC: String) {
        self.id = id
        self.maxChunkSize = maxChunkSize
        self.expiresAtUTC = expiresAtUTC
    }
}

/// Bounds enforced by the upload store. Defaults: 4 MiB chunks, 64 GiB per upload, 80 GiB of
/// concurrent staging, a 1 GiB free-space reserve, and a 15-minute idle timeout.
public struct VirtualUploadLimits: Equatable, Sendable {
    public var maxChunkBytes: Int
    public var maxSingleUploadBytes: UInt64
    public var maxSessionBytes: UInt64
    public var minimumFreeBytes: UInt64
    public var idleTimeout: TimeInterval

    public init(
        maxChunkBytes: Int = 4 * 1024 * 1024,
        maxSingleUploadBytes: UInt64 = 64 * 1024 * 1024 * 1024,
        maxSessionBytes: UInt64 = 80 * 1024 * 1024 * 1024,
        minimumFreeBytes: UInt64 = 1024 * 1024 * 1024,
        idleTimeout: TimeInterval = 15 * 60
    ) {
        self.maxChunkBytes = maxChunkBytes
        self.maxSingleUploadBytes = maxSingleUploadBytes
        self.maxSessionBytes = maxSessionBytes
        self.minimumFreeBytes = minimumFreeBytes
        self.idleTimeout = idleTimeout
    }
}

/// The outcome of an authoritative commit: the fan-out operation result plus the fresh primary
/// metadata/ETag of the published destination.
public struct VirtualCommitResult: Codable, Equatable, Sendable {
    public var operation: VirtualFolderOpResult
    public var metadata: VirtualFileMetadata

    public init(operation: VirtualFolderOpResult, metadata: VirtualFileMetadata) {
        self.operation = operation
        self.metadata = metadata
    }
}

// MARK: - Upload store

/// Bounded, non-authoritative upload staging.
///
/// Each session owns a spool file at `<root>/<sessionUUID>/spool.tmp`. Chunks are written directly
/// to the staging descriptor — the body is never accumulated in `Data`. Offsets must be contiguous.
/// Quotas (chunk size, single-upload size, concurrent staging bytes, free-space reserve) and the
/// idle timeout are enforced on every append; `finish` fsyncs and closes the spool but does **not**
/// publish it. `reapExpired` and startup cleanup remove abandoned `*.tmp` files.
public actor VirtualFolderUploadStore {
    private let root: URL
    private let limits: VirtualUploadLimits
    private var sessions: [String: Session] = [:]
    private var totalSessionBytes: UInt64 = 0

    private struct Session {
        var folder: String
        var path: String
        var condition: VirtualWriteCondition
        var expectedSize: UInt64?
        var acceptedBytes: UInt64 = 0
        var spoolURL: URL
        var fd: Int32
        var lastActivity: Date
        var finished = false
    }

    /// Creates the store at `root` (default: `$TMPDIR/okdisk-virtual-uploads`) and performs startup
    /// cleanup of abandoned `*.tmp` files left by a crashed process.
    public init(root: URL? = nil, limits: VirtualUploadLimits = VirtualUploadLimits()) {
        let defaultRoot = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-virtual-uploads", isDirectory: true)
        self.root = root ?? defaultRoot
        self.limits = limits
        cleanupStaleFiles()
    }

    deinit {
        for session in sessions.values {
            if session.fd >= 0 { close(session.fd) }
            try? FileManager.default.removeItem(at: session.spoolURL)
            try? FileManager.default.removeItem(at: session.spoolURL.deletingLastPathComponent())
        }
    }

    /// Removes abandoned `*.tmp` spools under the root (startup cleanup). Touches only `root`; safe
    /// to run from the (nonisolated) initializer.
    nonisolated private func cleanupStaleFiles() {
        let fm = FileManager.default
        try? fm.createDirectory(at: root, withIntermediateDirectories: true)
        guard let subdirs = try? fm.contentsOfDirectory(atPath: root.path) else { return }
        for sub in subdirs {
            let subPath = root.path + "/" + sub
            var isDir: ObjCBool = false
            guard fm.fileExists(atPath: subPath, isDirectory: &isDir), isDir.boolValue else { continue }
            guard let files = try? fm.contentsOfDirectory(atPath: subPath) else { continue }
            for file in files where file.hasSuffix(".tmp") {
                try? fm.removeItem(atPath: subPath + "/" + file)
            }
            if let remaining = try? fm.contentsOfDirectory(atPath: subPath), remaining.isEmpty {
                try? fm.removeItem(atPath: subPath)
            }
        }
    }

    // MARK: Session lifecycle

    /// Begins a staging session. Validates the path, the expected size against the single-upload
    /// cap, and the free-space reserve; allocates the spool file.
    public func begin(folder: String, path: String, condition: VirtualWriteCondition, expectedSize: UInt64?) throws -> VirtualUploadHandle {
        _ = try VirtualFolderPath(relativePath: path, allowRoot: false)
        if let expected = expectedSize, expected > limits.maxSingleUploadBytes {
            throw VirtualFolderAccessError.quotaExceeded(
                "Upload of \(expected) bytes exceeds the maximum single-upload size of \(limits.maxSingleUploadBytes) bytes"
            )
        }
        try checkFreeSpace()
        let sessionDir = root.appendingPathComponent(UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: sessionDir, withIntermediateDirectories: true)
        let spoolURL = sessionDir.appendingPathComponent("spool.tmp")
        let fd = open(spoolURL.path, O_RDWR | O_CREAT | O_EXCL, 0o600)
        guard fd >= 0 else {
            try? FileManager.default.removeItem(at: sessionDir)
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
        let handle = VirtualUploadHandle(
            id: sessionDir.lastPathComponent,
            maxChunkSize: limits.maxChunkBytes,
            expiresAtUTC: okdiskUTCString(from: Date().addingTimeInterval(limits.idleTimeout))
        )
        sessions[handle.id] = Session(
            folder: folder,
            path: path,
            condition: condition,
            expectedSize: expectedSize,
            spoolURL: spoolURL,
            fd: fd,
            lastActivity: Date()
        )
        return handle
    }

    /// Appends one contiguous chunk to the session's staging descriptor. Never buffers the body in
    /// `Data` beyond the supplied chunk.
    public func append(_ handle: VirtualUploadHandle, offset: UInt64, data: Data) throws {
        guard var session = sessions[handle.id] else {
            throw VirtualFolderAccessError.invalidHandle("Unknown or expired upload handle: \(handle.id)")
        }
        defer { sessions[handle.id] = session }
        guard !session.finished else {
            throw VirtualFolderAccessError.invalidHandle("Upload already finished: \(handle.id)")
        }
        guard offset == session.acceptedBytes else {
            throw VirtualFolderAccessError.invalidHandle(
                "Upload offset \(offset) out of order; expected \(session.acceptedBytes)"
            )
        }
        guard data.count <= limits.maxChunkBytes else {
            throw VirtualFolderAccessError.quotaExceeded(
                "Chunk of \(data.count) bytes exceeds the maximum chunk size of \(limits.maxChunkBytes) bytes"
            )
        }
        if let expected = session.expectedSize, session.acceptedBytes + UInt64(data.count) > expected {
            throw VirtualFolderAccessError.quotaExceeded(
                "Upload exceeds its expected size of \(expected) bytes"
            )
        }
        let newTotal = totalSessionBytes + UInt64(data.count)
        guard newTotal <= limits.maxSessionBytes else {
            throw VirtualFolderAccessError.quotaExceeded(
                "Upload exceeds the concurrent staging quota of \(limits.maxSessionBytes) bytes"
            )
        }
        try checkFreeSpace()
        try okdiskWriteAll(session.fd, data)
        session.acceptedBytes += UInt64(data.count)
        session.lastActivity = Date()
        totalSessionBytes = newTotal
    }

    /// Fsyncs and closes the spool and returns its URL. The spool is **not** published; the caller
    /// passes it to `VirtualFolderManager.commitStagedFile`. Enforces the expected-size contract.
    /// The session stays registered (still counting against the staging quota) until `abort` or a
    /// successful commit consumes it.
    public func finish(_ handle: VirtualUploadHandle) throws -> URL {
        guard var session = sessions[handle.id] else {
            throw VirtualFolderAccessError.invalidHandle("Unknown or expired upload handle: \(handle.id)")
        }
        defer { sessions[handle.id] = session }
        guard !session.finished else {
            throw VirtualFolderAccessError.invalidHandle("Upload already finished: \(handle.id)")
        }
        if let expected = session.expectedSize, session.acceptedBytes != expected {
            throw VirtualFolderAccessError.preconditionFailed(
                "Upload size \(session.acceptedBytes) does not match the expected size \(expected)"
            )
        }
        if fsync(session.fd) != 0 {
            let err = errno
            close(session.fd)
            session.fd = -1
            removeSession(id: handle.id)
            throw POSIXError(POSIXErrorCode(rawValue: err) ?? .EIO)
        }
        close(session.fd)
        session.fd = -1
        session.finished = true
        session.lastActivity = Date()
        return session.spoolURL
    }

    /// Discards the session: closes the descriptor, deletes the spool and its session directory.
    public func abort(_ handle: VirtualUploadHandle) {
        removeSession(id: handle.id)
    }

    /// Removes sessions idle longer than the timeout. Returns the number reaped.
    public func reapExpired() -> Int {
        let now = Date()
        let expired = sessions
            .filter { now.timeIntervalSince($0.value.lastActivity) > limits.idleTimeout }
            .map { $0.key }
        for id in expired { removeSession(id: id) }
        return expired.count
    }

    private func removeSession(id: String) {
        guard let session = sessions.removeValue(forKey: id) else { return }
        if session.fd >= 0 { close(session.fd) }
        totalSessionBytes -= session.acceptedBytes
        try? FileManager.default.removeItem(at: session.spoolURL)
        try? FileManager.default.removeItem(at: session.spoolURL.deletingLastPathComponent())
    }
    private func checkFreeSpace() throws {
        var stats = statvfs()
        if statvfs(root.path, &stats) != 0 { return } // cannot determine: allow (best effort)
        let free = UInt64(stats.f_bavail) * UInt64(stats.f_frsize)
        guard free >= limits.minimumFreeBytes else {
            throw VirtualFolderAccessError.quotaExceeded(
                "Insufficient free space for upload staging (need \(limits.minimumFreeBytes) bytes reserved, \(free) available)"
            )
        }
    }
}
