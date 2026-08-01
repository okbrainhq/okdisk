import Foundation

public enum OKDiskEnvironment: String, Codable, Sendable {
    case development
    case production
    case test
}

/// The kind of a node inside a virtual folder, as reported by `VirtualFolderManager.listTree`,
/// `listDirectory`, and `metadata`. Symlinks are detected with `lstat`/`fstatat(AT_SYMLINK_NOFOLLOW)`
/// and reported as `.symlink` — they are never followed; content reads/mutations on them fail with
/// `VirtualFolderAccessError.unsupportedNode`.
public enum VirtualNodeKind: String, Codable, Sendable {
    case directory
    case regularFile
    case symlink
}

/// A destination is either reachable right now (`online`) or not (`offline`). The redesign removed
/// every other state (healthy/stale/diverged/corrupted) along with the conflict-detection machinery
/// that produced them (design: local-db-redesign §2 — "Destination state is now just online/offline").
public enum DestinationState: String, Codable, Sendable {
    case online
    case offline
}

public enum OperationState: String, Codable, Sendable {
    case running
    case succeeded
    case failed
}

public enum OperationKind: String, Codable, Sendable {
    case backup
    case restore
    case verification
    case prune
    case rebuild
}

public enum RestoreScope: String, Codable, Sendable {
    case fullFolder
    case subfolder
    case singleFile
}

/// A per-folder automatic backup schedule.
///
/// Schedules are **disabled by default**. When enabled, the in-process `BackupScheduler` triggers a
/// backup for the folder once the schedule is due (scheduled backups run inside the app process that
/// hosts the engine — there is no launchd helper).
///
/// Two cadence kinds are supported:
/// - `.interval(minutes:)` — "every N minutes" (e.g. every 5 minutes, or every 3 hours = 180).
/// - `.daily(hour:minute:)` — "every day at HH:MM" **local wall-clock time**.
///
/// `hour`/`minute` are stored as bare integers with no timezone, evaluated against `Calendar.current`.
public enum BackupSchedule: Equatable, Sendable {
    case disabled
    case interval(minutes: Int)
    case daily(hour: Int, minute: Int)

    public var isEnabled: Bool {
        if case .disabled = self { return false }
        return true
    }

    public var validationError: String? {
        switch self {
        case .disabled:
            return nil
        case .interval(let minutes):
            return minutes >= 1 ? nil : "Interval must be at least 1 minute"
        case .daily(let hour, let minute):
            if !(0...23).contains(hour) { return "Daily hour must be between 0 and 23" }
            if !(0...59).contains(minute) { return "Daily minute must be between 0 and 59" }
            return nil
        }
    }

    public func isDue(now: Date, lastBackup: Date?, calendar: Calendar = .current) -> Bool {
        switch self {
        case .disabled:
            return false
        case .interval(let minutes):
            guard let lastBackup else { return true }
            return now.timeIntervalSince(lastBackup) >= TimeInterval(minutes) * 60
        case .daily(let hour, let minute):
            guard let target = Self.dailyTarget(hour: hour, minute: minute, on: now, calendar: calendar) else { return false }
            guard now >= target else { return false }
            guard let lastBackup else { return true }
            return lastBackup < target
        }
    }

    public func nextFireDate(after reference: Date, calendar: Calendar = .current) -> Date? {
        switch self {
        case .disabled:
            return nil
        case .interval(let minutes):
            return reference.addingTimeInterval(TimeInterval(minutes) * 60)
        case .daily(let hour, let minute):
            if let today = Self.dailyTarget(hour: hour, minute: minute, on: reference, calendar: calendar), today >= reference {
                return today
            }
            guard let tomorrow = calendar.date(byAdding: .day, value: 1, to: calendar.startOfDay(for: reference)) else { return nil }
            return Self.dailyTarget(hour: hour, minute: minute, on: tomorrow, calendar: calendar)
        }
    }

    public func upcomingFireDate(now: Date, lastBackup: Date?, calendar: Calendar = .current) -> Date? {
        switch self {
        case .disabled:
            return nil
        case .interval:
            return nextFireDate(after: lastBackup ?? now, calendar: calendar)
        case .daily:
            return nextFireDate(after: now, calendar: calendar)
        }
    }

    public var humanDescription: String {
        switch self {
        case .disabled:
            return "Off"
        case .interval(let minutes):
            if minutes >= 60, minutes % 60 == 0 {
                let hours = minutes / 60
                return hours == 1 ? "Every 1 hour" : "Every \(hours) hours"
            }
            return minutes == 1 ? "Every 1 minute" : "Every \(minutes) minutes"
        case .daily(let hour, let minute):
            return String(format: "Daily at %02d:%02d", hour, minute)
        }
    }

    private static func dailyTarget(hour: Int, minute: Int, on day: Date, calendar: Calendar) -> Date? {
        let startOfDay = calendar.startOfDay(for: day)
        return calendar.date(bySettingHour: hour, minute: minute, second: 0, of: startOfDay)
    }
}

extension BackupSchedule: Codable {
    enum ScheduleKind: String, Codable {
        case disabled
        case interval
        case daily
    }

    private enum CodingKeys: String, CodingKey {
        case kind
        case intervalMinutes = "interval_minutes"
        case hour
        case minute
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        let kind = try container.decode(ScheduleKind.self, forKey: .kind)
        switch kind {
        case .disabled:
            self = .disabled
        case .interval:
            let minutes = try container.decode(Int.self, forKey: .intervalMinutes)
            self = .interval(minutes: minutes)
        case .daily:
            let hour = try container.decode(Int.self, forKey: .hour)
            let minute = try container.decode(Int.self, forKey: .minute)
            self = .daily(hour: hour, minute: minute)
        }
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        switch self {
        case .disabled:
            try container.encode(ScheduleKind.disabled, forKey: .kind)
        case .interval(let minutes):
            try container.encode(ScheduleKind.interval, forKey: .kind)
            try container.encode(minutes, forKey: .intervalMinutes)
        case .daily(let hour, let minute):
            try container.encode(ScheduleKind.daily, forKey: .kind)
            try container.encode(hour, forKey: .hour)
            try container.encode(minute, forKey: .minute)
        }
    }
}

public struct AttachDestinationRequest: Codable, Equatable, Sendable {
    public var rootPath: String

    public init(rootPath: String) {
        self.rootPath = rootPath
    }
}

public struct AddFolderRequest: Codable, Equatable, Sendable {
    public var sourcePath: String
    public var replicaCount: Int
    public var excludedPatterns: [String]
    public var schedule: BackupSchedule

    public init(sourcePath: String, replicaCount: Int, excludedPatterns: [String] = [".DS_Store", ".okdisk/**"], schedule: BackupSchedule = .disabled) {
        self.sourcePath = sourcePath
        self.replicaCount = replicaCount
        self.excludedPatterns = excludedPatterns
        self.schedule = schedule
    }
}

public struct UpdateFolderRequest: Codable, Equatable, Sendable {
    public var folderID: String
    public var replicaCount: Int?
    public var excludedPatterns: [String]?
    public var schedule: BackupSchedule?

    public init(folderID: String, replicaCount: Int? = nil, excludedPatterns: [String]? = nil, schedule: BackupSchedule? = nil) {
        self.folderID = folderID
        self.replicaCount = replicaCount
        self.excludedPatterns = excludedPatterns
        self.schedule = schedule
    }
}

/// Test-only fault injection. Retained (design §7: "keep — retarget to marker-write failures") so the
/// recovery paths stay covered. `after-payload-writes` still trips mid-mirror; `before-marker` trips
/// right after a mirror succeeds but before its `folder.json` marker is written.
public struct BackupFault: Codable, Equatable, Sendable {
    public var mode: String
    public var payloadWriteLimit: Int?

    public init(mode: String, payloadWriteLimit: Int? = nil) {
        self.mode = mode
        self.payloadWriteLimit = payloadWriteLimit
    }

    public static let beforeMarker = BackupFault(mode: "before-marker")

    public static func afterPayloadWrites(_ limit: Int) -> BackupFault {
        BackupFault(mode: "after-payload-writes", payloadWriteLimit: limit)
    }
}

public struct BackupRequest: Codable, Equatable, Sendable {
    public var folderID: String?
    public var fault: BackupFault?
    /// When true, backup compares every file by full content hash instead of the size+mtime fast
    /// path. Slower, but catches even adversarial cases (e.g. a same-size edit whose mtime was
    /// manually reset to match the replica). Defaults to false so normal backups stay fast.
    public var deep: Bool
    /// What triggered this backup: `"manual"` (GUI/CLI) or `"scheduled"` (the in-process scheduler).
    /// Recorded on the `runs` row (trigger_kind) so scheduled-backup history can be sourced from the
    /// runs table instead of a separate log.
    public var triggerKind: String

    public init(folderID: String? = nil, fault: BackupFault? = nil, deep: Bool = false, triggerKind: String = "manual") {
        self.folderID = folderID
        self.fault = fault
        self.deep = deep
        self.triggerKind = triggerKind
    }
}

public struct RestoreRequest: Codable, Equatable, Sendable {
    public var folderID: String
    public var destinationPath: String
    public var scope: RestoreScope
    public var relativePath: String?
    public var overwriteConfirmed: Bool

    public init(
        folderID: String,
        destinationPath: String,
        scope: RestoreScope = .fullFolder,
        relativePath: String? = nil,
        overwriteConfirmed: Bool = false
    ) {
        self.folderID = folderID
        self.destinationPath = destinationPath
        self.scope = scope
        self.relativePath = relativePath
        self.overwriteConfirmed = overwriteConfirmed
    }
}

/// Verify is implemented as a deep backup (design §5.5): one pass that both detects and fixes drift.
public struct VerifyRequest: Codable, Equatable, Sendable {
    public var folderID: String?

    public init(folderID: String? = nil) {
        self.folderID = folderID
    }
}

public struct PruneDestinationRequest: Codable, Equatable, Sendable {
    public var destinationRootPath: String?
    public var confirmed: Bool

    enum CodingKeys: String, CodingKey {
        case destinationRootPath = "destination_root_path"
        case confirmed
    }

    public init(destinationRootPath: String? = nil, confirmed: Bool = false) {
        self.destinationRootPath = destinationRootPath
        self.confirmed = confirmed
    }
}

/// Rebuild the local database by scanning the destinations' `folder.json` markers (design §6).
public struct RebuildRequest: Codable, Equatable, Sendable {
    public var confirmed: Bool

    public init(confirmed: Bool = false) {
        self.confirmed = confirmed
    }
}

/// Outcome of a rebuild-from-destinations scan (design §6).
public struct RebuildReport: Codable, Equatable, Sendable {
    public var scannedDestinations: Int
    public var importedFolders: Int
    public var importedPins: Int
    public var legacyFallbackFolders: Int
    public var otherHostMarkers: Int
    public var unknownOrphans: Int
    public var message: String?

    enum CodingKeys: String, CodingKey {
        case scannedDestinations = "scanned_destinations"
        case importedFolders = "imported_folders"
        case importedPins = "imported_pins"
        case legacyFallbackFolders = "legacy_fallback_folders"
        case otherHostMarkers = "other_host_markers"
        case unknownOrphans = "unknown_orphans"
        case message
    }

    public init(
        scannedDestinations: Int = 0,
        importedFolders: Int = 0,
        importedPins: Int = 0,
        legacyFallbackFolders: Int = 0,
        otherHostMarkers: Int = 0,
        unknownOrphans: Int = 0,
        message: String? = nil
    ) {
        self.scannedDestinations = scannedDestinations
        self.importedFolders = importedFolders
        self.importedPins = importedPins
        self.legacyFallbackFolders = legacyFallbackFolders
        self.otherHostMarkers = otherHostMarkers
        self.unknownOrphans = unknownOrphans
        self.message = message
    }
}

public struct FolderConfig: Codable, Equatable, Sendable {
    public var folderID: String
    public var hostname: String
    public var sourcePath: String
    public var replicaCount: Int
    public var replicaStoreIDs: [String]?
    public var excludedPatterns: [String]
    public var removed: Bool
    public var schedule: BackupSchedule

    enum CodingKeys: String, CodingKey {
        case folderID = "folder_id"
        case hostname
        case sourcePath = "source_path"
        case replicaCount = "replica_count"
        case replicaStoreIDs = "replica_store_ids"
        case excludedPatterns = "excluded_patterns"
        case removed
        case schedule
    }

    public init(
        folderID: String,
        hostname: String,
        sourcePath: String,
        replicaCount: Int,
        replicaStoreIDs: [String]? = nil,
        excludedPatterns: [String] = [".DS_Store", ".okdisk/**"],
        removed: Bool = false,
        schedule: BackupSchedule = .disabled
    ) {
        self.folderID = folderID
        self.hostname = hostname
        self.sourcePath = sourcePath
        self.replicaCount = replicaCount
        self.replicaStoreIDs = replicaStoreIDs
        self.excludedPatterns = excludedPatterns
        self.removed = removed
        self.schedule = schedule
    }
}

/// Scheduler-facing view of a folder: its configured schedule plus the last completed backup time
/// (read from the local `runs` table). The scheduler uses this to decide which folders are due.
public struct FolderScheduleInfo: Codable, Equatable, Sendable {
    public var folderID: String
    public var sourcePath: String
    public var schedule: BackupSchedule
    public var lastBackupAtUTC: String?

    enum CodingKeys: String, CodingKey {
        case folderID = "folder_id"
        case sourcePath = "source_path"
        case schedule
        case lastBackupAtUTC = "last_backup_at_utc"
    }

    public init(folderID: String, sourcePath: String, schedule: BackupSchedule, lastBackupAtUTC: String? = nil) {
        self.folderID = folderID
        self.sourcePath = sourcePath
        self.schedule = schedule
        self.lastBackupAtUTC = lastBackupAtUTC
    }
}

public struct DestinationStatus: Codable, Equatable, Sendable {
    public var rootPath: String
    public var canonicalRootPath: String?
    public var storeID: String?
    public var state: DestinationState
    public var isWritable: Bool
    public var message: String?

    enum CodingKeys: String, CodingKey {
        case rootPath = "root_path"
        case canonicalRootPath = "canonical_root_path"
        case storeID = "store_id"
        case state
        case isWritable = "is_writable"
        case message
    }

    public init(
        rootPath: String,
        canonicalRootPath: String? = nil,
        storeID: String? = nil,
        state: DestinationState,
        isWritable: Bool = false,
        message: String? = nil
    ) {
        self.rootPath = rootPath
        self.canonicalRootPath = canonicalRootPath
        self.storeID = storeID
        self.state = state
        self.isWritable = isWritable
        self.message = message
    }
}

public struct ServiceStatus: Codable, Equatable, Sendable {
    public var state: String
    public var detail: String
    public var destinationCount: Int
    public var onlineDestinationCount: Int
    public var folderCount: Int
    public var activeOperationID: String?

    enum CodingKeys: String, CodingKey {
        case state
        case detail
        case destinationCount = "destination_count"
        case onlineDestinationCount = "online_destination_count"
        case folderCount = "folder_count"
        case activeOperationID = "active_operation_id"
    }

    public init(
        state: String,
        detail: String,
        destinationCount: Int,
        onlineDestinationCount: Int,
        folderCount: Int,
        activeOperationID: String? = nil
    ) {
        self.state = state
        self.detail = detail
        self.destinationCount = destinationCount
        self.onlineDestinationCount = onlineDestinationCount
        self.folderCount = folderCount
        self.activeOperationID = activeOperationID
    }
}

public struct BackupRunSummary: Codable, Equatable, Sendable {
    public var filesMirrored: Int
    public var filesDeleted: Int
    public var bytesMirrored: Int64
    public var errors: Int
    /// Optional human-readable note (e.g. a scheduled-backup failure/skip reason). Informational only;
    /// never summed when aggregating per-destination summaries.
    public var message: String?

    enum CodingKeys: String, CodingKey {
        case filesMirrored = "files_mirrored"
        case filesDeleted = "files_deleted"
        case bytesMirrored = "bytes_mirrored"
        case errors
        case message
    }

    public init(filesMirrored: Int = 0, filesDeleted: Int = 0, bytesMirrored: Int64 = 0, errors: Int = 0, message: String? = nil) {
        self.filesMirrored = filesMirrored
        self.filesDeleted = filesDeleted
        self.bytesMirrored = bytesMirrored
        self.errors = errors
        self.message = message
    }

    mutating func add(_ other: BackupRunSummary) {
        filesMirrored += other.filesMirrored
        filesDeleted += other.filesDeleted
        bytesMirrored += other.bytesMirrored
        errors += other.errors
    }
}

/// A single scheduled-backup attempt sourced from the local `runs` table (`kind = backup`,
/// `trigger_kind = scheduled`). Powers the GUI's "Recent Scheduled Backups" panel. `outcome` is
/// `"succeeded"`, `"failed"`, or `"skipped"`.
public struct ScheduledBackupRecord: Codable, Equatable, Sendable, Identifiable {
    public var id: String
    public var folderID: String
    public var startedAtUTC: String
    public var finishedAtUTC: String?
    public var outcome: String
    public var filesMirrored: Int
    public var bytesMirrored: Int64
    public var message: String?

    public init(
        id: String,
        folderID: String,
        startedAtUTC: String,
        finishedAtUTC: String? = nil,
        outcome: String,
        filesMirrored: Int = 0,
        bytesMirrored: Int64 = 0,
        message: String? = nil
    ) {
        self.id = id
        self.folderID = folderID
        self.startedAtUTC = startedAtUTC
        self.finishedAtUTC = finishedAtUTC
        self.outcome = outcome
        self.filesMirrored = filesMirrored
        self.bytesMirrored = bytesMirrored
        self.message = message
    }
}

public struct OperationSummary: Codable, Equatable, Sendable {
    public var filesMirrored: Int
    public var filesDeleted: Int
    public var bytesMirrored: Int64
    public var filesRestored: Int
    public var bytesRestored: Int64
    public var prunedTrees: Int
    /// Pinned destination stores that were offline and therefore skipped during a backup (design §5.3).
    public var destinationMissing: Int
    /// Folders whose online replica count fell below their configured `replica_count` (design §5.3).
    public var insufficientReplicas: Bool
    public var outputPath: String?
    public var message: String?

    enum CodingKeys: String, CodingKey {
        case filesMirrored = "files_mirrored"
        case filesDeleted = "files_deleted"
        case bytesMirrored = "bytes_mirrored"
        case filesRestored = "files_restored"
        case bytesRestored = "bytes_restored"
        case prunedTrees = "pruned_trees"
        case destinationMissing = "destination_missing"
        case insufficientReplicas = "insufficient_replicas"
        case outputPath = "output_path"
        case message
    }

    public init(
        filesMirrored: Int = 0,
        filesDeleted: Int = 0,
        bytesMirrored: Int64 = 0,
        filesRestored: Int = 0,
        bytesRestored: Int64 = 0,
        prunedTrees: Int = 0,
        destinationMissing: Int = 0,
        insufficientReplicas: Bool = false,
        outputPath: String? = nil,
        message: String? = nil
    ) {
        self.filesMirrored = filesMirrored
        self.filesDeleted = filesDeleted
        self.bytesMirrored = bytesMirrored
        self.filesRestored = filesRestored
        self.bytesRestored = bytesRestored
        self.prunedTrees = prunedTrees
        self.destinationMissing = destinationMissing
        self.insufficientReplicas = insufficientReplicas
        self.outputPath = outputPath
        self.message = message
    }

    mutating func addBackup(_ backup: BackupRunSummary) {
        filesMirrored += backup.filesMirrored
        filesDeleted += backup.filesDeleted
        bytesMirrored += backup.bytesMirrored
    }
}

public struct OperationStatus: Codable, Equatable, Sendable {
    public var id: String
    public var kind: OperationKind
    public var state: OperationState
    public var startedAtUTC: String
    public var completedAtUTC: String?
    public var summary: OperationSummary?
    public var rebuildReport: RebuildReport?
    public var errorMessage: String?
    public var progress: OperationProgress?

    enum CodingKeys: String, CodingKey {
        case id
        case kind
        case state
        case startedAtUTC = "started_at_utc"
        case completedAtUTC = "completed_at_utc"
        case summary
        case rebuildReport = "rebuild_report"
        case errorMessage = "error_message"
        case progress
    }

    public init(
        id: String,
        kind: OperationKind,
        state: OperationState,
        startedAtUTC: String,
        completedAtUTC: String? = nil,
        summary: OperationSummary? = nil,
        rebuildReport: RebuildReport? = nil,
        errorMessage: String? = nil,
        progress: OperationProgress? = nil
    ) {
        self.id = id
        self.kind = kind
        self.state = state
        self.startedAtUTC = startedAtUTC
        self.completedAtUTC = completedAtUTC
        self.summary = summary
        self.rebuildReport = rebuildReport
        self.errorMessage = errorMessage
        self.progress = progress
    }
}

public enum OKDiskError: Error, CustomStringConvertible, LocalizedError {
    case invalidConfig(String)
    case invalidPath(String)
    case duplicateDestination(String)
    case destinationUnavailable(String)
    case noDestinations
    case insufficientReplicas(required: Int, available: Int)
    case folderNotFound(String)
    case sourceUnavailable(String)
    case sourceDestinationOverlap(String)
    case restoreCollision(String)
    case overwriteNotConfirmed(String)
    case operationBusy(String)
    case faultInjected(String)
    case pruneNotConfirmed
    case rebuildNotConfirmed
    case unrecoverable(String)

    public var description: String {
        switch self {
        case .invalidConfig(let message): return "Invalid config: \(message)"
        case .invalidPath(let message): return "Invalid path: \(message)"
        case .duplicateDestination(let path): return "Destination already attached: \(path)"
        case .destinationUnavailable(let path): return "Destination unavailable: \(path)"
        case .noDestinations: return "No destinations attached"
        case .insufficientReplicas(let required, let available): return "Insufficient replicas: required \(required), available \(available)"
        case .folderNotFound(let id): return "Folder not found: \(id)"
        case .sourceUnavailable(let path): return "Source unavailable: \(path)"
        case .sourceDestinationOverlap(let message): return "Source and destination overlap: \(message)"
        case .restoreCollision(let path): return "Restore collision: \(path)"
        case .overwriteNotConfirmed(let path): return "Overwrite not confirmed: \(path)"
        case .operationBusy(let id): return "Operation already running: \(id)"
        case .faultInjected(let message): return "Fault injected: \(message)"
        case .pruneNotConfirmed: return "Prune requires explicit confirmation"
        case .rebuildNotConfirmed: return "Rebuild requires explicit confirmation"
        case .unrecoverable(let message): return "Unrecoverable: \(message)"
        }
    }

    public var errorDescription: String? { description }
}
