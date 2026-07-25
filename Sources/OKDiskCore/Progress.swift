import Foundation

/// A point-in-time snapshot of how far a long-running operation (currently backup) has progressed.
///
/// Progress is reported as "work processed" rather than "work remaining": every source file is
/// examined on each run (size check + content hash), even when nothing changed, so counting each
/// examined file keeps the bar meaningful and lets it reach 100% even on a no-change incremental
/// backup of a large folder (e.g. a music library). `fraction` prefers bytes (which dominate for
/// large media folders) and falls back to file count.
public struct OperationProgress: Codable, Equatable, Sendable {
    public var operationID: String
    public var kind: String
    public var phase: String
    public var currentFile: String?
    public var filesProcessed: Int
    public var totalFiles: Int
    public var bytesProcessed: Int64
    public var totalBytes: Int64

    enum CodingKeys: String, CodingKey {
        case operationID = "operation_id"
        case kind
        case phase
        case currentFile = "current_file"
        case filesProcessed = "files_processed"
        case totalFiles = "total_files"
        case bytesProcessed = "bytes_processed"
        case totalBytes = "total_bytes"
    }

    public init(
        operationID: String = "",
        kind: String = OperationKind.backup.rawValue,
        phase: String = "preparing",
        currentFile: String? = nil,
        filesProcessed: Int = 0,
        totalFiles: Int = 0,
        bytesProcessed: Int64 = 0,
        totalBytes: Int64 = 0
    ) {
        self.operationID = operationID
        self.kind = kind
        self.phase = phase
        self.currentFile = currentFile
        self.filesProcessed = filesProcessed
        self.totalFiles = totalFiles
        self.bytesProcessed = bytesProcessed
        self.totalBytes = totalBytes
    }

    /// 0.0...1.0 when a total is known, or `nil` for an indeterminate operation.
    public var fraction: Double? {
        if totalBytes > 0 { return min(1.0, Double(bytesProcessed) / Double(totalBytes)) }
        if totalFiles > 0 { return min(1.0, Double(filesProcessed) / Double(totalFiles)) }
        return nil
    }
}

/// Thread-safe progress sink written by the engine on the operation's worker thread and read by the
/// UI/CLI. It is a plain reference type guarded by its own lock so reads never have to wait for the
/// `OperationCoordinator` actor (which is busy running the synchronous backup) — this is what makes
/// live progress polling possible while a backup is in flight.
public final class ProgressReporter: @unchecked Sendable {
    private let lock = NSLock()
    private var progress: OperationProgress

    public init(operationID: String = "", kind: OperationKind = .backup) {
        self.progress = OperationProgress(operationID: operationID, kind: kind.rawValue)
    }

    public func setOperationID(_ operationID: String) {
        lock.lock(); defer { lock.unlock() }
        progress.operationID = operationID
    }

    public func setPhase(_ phase: String) {
        lock.lock(); defer { lock.unlock() }
        progress.phase = phase
    }

    public func setTotals(files: Int, bytes: Int64) {
        lock.lock(); defer { lock.unlock() }
        progress.totalFiles = files
        progress.totalBytes = bytes
    }

    /// Records that one more regular file has been examined (copied or already up to date).
    public func advanceFile(_ relativePath: String, bytes: Int64) {
        lock.lock(); defer { lock.unlock() }
        progress.filesProcessed += 1
        progress.bytesProcessed += bytes
        progress.currentFile = relativePath
    }

    public func snapshot() -> OperationProgress {
        lock.lock(); defer { lock.unlock() }
        return progress
    }
}

/// Holds the reporter for the currently running operation so callers can read live progress without
/// going through the busy `OperationCoordinator` actor. Only one operation runs at a time, so a
/// single slot is sufficient.
final class ActiveProgressBox: @unchecked Sendable {
    private let lock = NSLock()
    private var operationID: String?
    private var reporter: ProgressReporter?

    func set(_ reporter: ProgressReporter?, operationID: String?) {
        lock.lock(); defer { lock.unlock() }
        self.reporter = reporter
        self.operationID = operationID
    }

    /// Live snapshot of whatever operation is currently running, if any.
    func snapshot() -> OperationProgress? {
        lock.lock(); defer { lock.unlock() }
        return reporter?.snapshot()
    }

    /// Live snapshot only if the given operation is the one currently running.
    func snapshot(forOperationID id: String) -> OperationProgress? {
        lock.lock(); defer { lock.unlock() }
        guard operationID == id else { return nil }
        return reporter?.snapshot()
    }
}
