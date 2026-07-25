import Foundation
import SQLite3

/// SQLite's `SQLITE_TRANSIENT` sentinel, telling SQLite to make its own copy of a bound string.
/// The C macro is not imported into Swift, so it is reconstructed here (the documented workaround).
private let okdiskSQLTransient = unsafeBitCast(-1, to: sqlite3_destructor_type.self)

/// One recorded scheduled-backup attempt.
///
/// These entries live **only** in the local schedule-log SQLite database (see `ScheduleLogStore`) —
/// never in the core metadata log on the destinations. Scheduled-backup history is a convenience
/// feature for the GUI; it is deliberately decoupled from core state so that corruption or deletion
/// of the schedule-log DB can never affect backup/restore/verify operations.
public struct ScheduleLogEntry: Codable, Equatable, Sendable, Identifiable {
    /// The outcome of a scheduled-backup attempt.
    public enum Status: String, Codable, Sendable {
        /// The backup ran and completed successfully.
        case succeeded
        /// The backup was attempted but failed (e.g. destination offline, I/O error).
        case failed
        /// The scheduler decided to run but yielded without backing up (e.g. another operation was
        /// already running, or destinations were conflict-blocked). The folder stays due and is
        /// retried on the next tick.
        case skipped
    }

    public var id: Int64
    public var folderID: String
    public var sourcePath: String
    public var scheduleDescription: String
    public var triggeredAtUTC: String
    public var finishedAtUTC: String?
    public var status: Status
    public var operationID: String?
    public var filesMirrored: Int
    public var bytesMirrored: Int64
    public var message: String?

    enum CodingKeys: String, CodingKey {
        case id
        case folderID = "folder_id"
        case sourcePath = "source_path"
        case scheduleDescription = "schedule_description"
        case triggeredAtUTC = "triggered_at_utc"
        case finishedAtUTC = "finished_at_utc"
        case status
        case operationID = "operation_id"
        case filesMirrored = "files_mirrored"
        case bytesMirrored = "bytes_mirrored"
        case message
    }

    public init(
        id: Int64 = 0,
        folderID: String,
        sourcePath: String,
        scheduleDescription: String,
        triggeredAtUTC: String,
        finishedAtUTC: String? = nil,
        status: Status,
        operationID: String? = nil,
        filesMirrored: Int = 0,
        bytesMirrored: Int64 = 0,
        message: String? = nil
    ) {
        self.id = id
        self.folderID = folderID
        self.sourcePath = sourcePath
        self.scheduleDescription = scheduleDescription
        self.triggeredAtUTC = triggeredAtUTC
        self.finishedAtUTC = finishedAtUTC
        self.status = status
        self.operationID = operationID
        self.filesMirrored = filesMirrored
        self.bytesMirrored = bytesMirrored
        self.message = message
    }
}

/// A fail-soft, local-only SQLite store of scheduled-backup history.
///
/// Design goals:
/// - **Decoupled from core.** This DB sits next to `destinations.json` in the config directory and
///   is never read by the engine's replay/conflict logic. Deleting or corrupting it has zero effect
///   on backups.
/// - **Fail-soft.** Every public method is non-throwing. If the database cannot be opened, fails an
///   integrity check, or any statement errors, the store degrades to a no-op (writes are dropped,
///   reads return `[]`) rather than surfacing an error to the scheduler or the GUI.
/// - **Self-healing.** On open the store runs `PRAGMA integrity_check`; a corrupt file is deleted
///   (along with its `-wal`/`-shm`/`-journal` sidecars) and recreated empty.
/// - **Bounded.** Each insert prunes history to the most recent `keepPerFolder` rows per folder, so
///   a high-frequency schedule (e.g. every 5 minutes) cannot grow the file without bound.
///
/// It is an actor so the scheduler (off the main actor) and the GUI (`@MainActor`) can both access
/// it safely; the only mutable state is the SQLite handle.
public actor ScheduleLogStore {
    public let dbPath: String
    private var db: OpaquePointer?
    private var disabled = false
    private let keepPerFolder: Int

    public init(dbPath: String, keepPerFolder: Int = 200) {
        self.dbPath = dbPath
        self.keepPerFolder = keepPerFolder
        // Opening is done in nonisolated static helpers (an actor's init is nonisolated), so the
        // handle is fully ready — and any corruption already healed — before the actor is used.
        let opened = Self.openDatabase(at: dbPath)
        self.db = opened.db
        self.disabled = opened.disabled
    }

    deinit {
        if let db { sqlite3_close(db) }
    }

    /// Resolves the default schedule-log DB path, mirroring `DestinationConfigStore`'s config-dir
    /// logic so the log sits beside `destinations.json` for the same environment.
    public static func defaultDBPath(configPath: String? = nil, environment: OKDiskEnvironment = .development) -> String {
        if let configPath {
            return pathBeside(okdiskStandardPath(configPath))
        }
        if let override = ProcessInfo.processInfo.environment["OKDISK_DESTINATIONS_CONFIG"], !override.isEmpty {
            return pathBeside(okdiskStandardPath(override))
        }
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        switch environment {
        case .production:
            return home + "/Library/Application Support/OKDisk/schedule_log.sqlite"
        case .development:
            return home + "/Library/Application Support/OKDisk-Dev/schedule_log.sqlite"
        case .test:
            return FileManager.default.temporaryDirectory
                .appendingPathComponent("okdisk-test-\(UUID().uuidString)/schedule_log.sqlite").path
        }
    }

    private static func pathBeside(_ configPath: String) -> String {
        let dir = (configPath as NSString).deletingLastPathComponent
        return dir + "/schedule_log.sqlite"
    }

    // MARK: - Writing

    /// Records a completed scheduled-backup attempt. Returns the new row id, or `nil` if the store
    /// is unavailable (in which case the entry is silently dropped). Never throws.
    @discardableResult
    public func record(_ entry: ScheduleLogEntry) -> Int64? {
        guard !disabled, let db else { return nil }
        let sql = """
        INSERT INTO schedule_log
            (folder_id, source_path, schedule_description, triggered_at_utc, finished_at_utc,
             status, operation_id, files_mirrored, bytes_mirrored, message)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        """
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return nil }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, entry.folderID)
        bindText(stmt, 2, entry.sourcePath)
        bindText(stmt, 3, entry.scheduleDescription)
        bindText(stmt, 4, entry.triggeredAtUTC)
        bindText(stmt, 5, entry.finishedAtUTC)
        bindText(stmt, 6, entry.status.rawValue)
        bindText(stmt, 7, entry.operationID)
        sqlite3_bind_int64(stmt, 8, Int64(entry.filesMirrored))
        sqlite3_bind_int64(stmt, 9, entry.bytesMirrored)
        bindText(stmt, 10, entry.message)
        guard sqlite3_step(stmt) == SQLITE_DONE else { return nil }
        let rowID = sqlite3_last_insert_rowid(db)
        prune()
        return rowID
    }

    // MARK: - Reading

    /// The most recent entries across all folders, newest first. Returns `[]` if unavailable.
    public func recentEntries(limit: Int = 100) -> [ScheduleLogEntry] {
        guard !disabled, let db else { return [] }
        let sql = """
        SELECT id, folder_id, source_path, schedule_description, triggered_at_utc, finished_at_utc,
               status, operation_id, files_mirrored, bytes_mirrored, message
        FROM schedule_log ORDER BY id DESC LIMIT ?
        """
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return [] }
        defer { sqlite3_finalize(stmt) }
        sqlite3_bind_int(stmt, 1, Int32(max(0, limit)))
        var entries: [ScheduleLogEntry] = []
        while sqlite3_step(stmt) == SQLITE_ROW {
            entries.append(parseRow(stmt))
        }
        return entries
    }

    /// The most recent entries for a single folder, newest first. Returns `[]` if unavailable.
    public func recentEntries(folderID: String, limit: Int = 20) -> [ScheduleLogEntry] {
        guard !disabled, let db else { return [] }
        let sql = """
        SELECT id, folder_id, source_path, schedule_description, triggered_at_utc, finished_at_utc,
               status, operation_id, files_mirrored, bytes_mirrored, message
        FROM schedule_log WHERE folder_id = ? ORDER BY id DESC LIMIT ?
        """
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return [] }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, folderID)
        sqlite3_bind_int(stmt, 2, Int32(max(0, limit)))
        var entries: [ScheduleLogEntry] = []
        while sqlite3_step(stmt) == SQLITE_ROW {
            entries.append(parseRow(stmt))
        }
        return entries
    }

    /// Whether the store opened a usable database. Exposed for tests/diagnostics; the GUI never
    /// needs to branch on this because reads already return `[]` when unavailable.
    public var isAvailable: Bool { !disabled }

    // MARK: - Internals

    /// Opens (and if necessary heals) the database, returning a ready handle or `disabled = true`.
    /// Nonisolated so it can run from the actor's `init`.
    private static func openDatabase(at dbPath: String) -> (db: OpaquePointer?, disabled: Bool) {
        let dir = (dbPath as NSString).deletingLastPathComponent
        try? FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)

        guard let handle = openHandle(at: dbPath) else { return (nil, true) }
        if integrityOK(handle) {
            createSchema(handle)
            return (handle, false)
        }
        // Corrupt: close, delete the file (and SQLite sidecars), and recreate from scratch.
        sqlite3_close(handle)
        for path in [dbPath, dbPath + "-wal", dbPath + "-shm", dbPath + "-journal"] {
            try? FileManager.default.removeItem(atPath: path)
        }
        guard let fresh = openHandle(at: dbPath) else { return (nil, true) }
        createSchema(fresh)
        return (fresh, false)
    }

    private static func openHandle(at dbPath: String) -> OpaquePointer? {
        var handle: OpaquePointer?
        let flags = SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_FULLMUTEX
        guard sqlite3_open_v2(dbPath, &handle, flags, nil) == SQLITE_OK, let handle else {
            if let handle { sqlite3_close(handle) }
            return nil
        }
        return handle
    }

    private static func integrityOK(_ db: OpaquePointer) -> Bool {
        var stmt: OpaquePointer?
        defer { sqlite3_finalize(stmt) }
        guard sqlite3_prepare_v2(db, "PRAGMA integrity_check", -1, &stmt, nil) == SQLITE_OK else { return false }
        if sqlite3_step(stmt) == SQLITE_ROW, let c = sqlite3_column_text(stmt, 0) {
            return String(cString: c) == "ok"
        }
        return false
    }

    private static func createSchema(_ db: OpaquePointer) {
        let sql = """
        CREATE TABLE IF NOT EXISTS schedule_log (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            folder_id TEXT NOT NULL,
            source_path TEXT NOT NULL,
            schedule_description TEXT NOT NULL,
            triggered_at_utc TEXT NOT NULL,
            finished_at_utc TEXT,
            status TEXT NOT NULL,
            operation_id TEXT,
            files_mirrored INTEGER NOT NULL DEFAULT 0,
            bytes_mirrored INTEGER NOT NULL DEFAULT 0,
            message TEXT
        );
        CREATE INDEX IF NOT EXISTS idx_schedule_log_folder_id ON schedule_log (folder_id, id);
        """
        sqlite3_exec(db, sql, nil, nil, nil)
    }

    /// Keeps only the most recent `keepPerFolder` rows per folder. Best-effort; ignores errors.
    private func prune() {
        guard let db, keepPerFolder > 0 else { return }
        let sql = """
        DELETE FROM schedule_log WHERE id NOT IN (
            SELECT id FROM (
                SELECT id, ROW_NUMBER() OVER (PARTITION BY folder_id ORDER BY id DESC) AS rn
                FROM schedule_log
            ) WHERE rn <= ?
        )
        """
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return }
        defer { sqlite3_finalize(stmt) }
        sqlite3_bind_int(stmt, 1, Int32(keepPerFolder))
        sqlite3_step(stmt)
    }

    private func bindText(_ stmt: OpaquePointer?, _ index: Int32, _ value: String?) {
        if let value {
            sqlite3_bind_text(stmt, index, value, -1, okdiskSQLTransient)
        } else {
            sqlite3_bind_null(stmt, index)
        }
    }

    private func parseRow(_ stmt: OpaquePointer?) -> ScheduleLogEntry {
        func text(_ i: Int32) -> String? {
            if let c = sqlite3_column_text(stmt, i) { return String(cString: c) }
            return nil
        }
        return ScheduleLogEntry(
            id: sqlite3_column_int64(stmt, 0),
            folderID: text(1) ?? "",
            sourcePath: text(2) ?? "",
            scheduleDescription: text(3) ?? "",
            triggeredAtUTC: text(4) ?? "",
            finishedAtUTC: text(5),
            status: ScheduleLogEntry.Status(rawValue: text(6) ?? "") ?? .failed,
            operationID: text(7),
            filesMirrored: Int(sqlite3_column_int64(stmt, 8)),
            bytesMirrored: sqlite3_column_int64(stmt, 9),
            message: text(10)
        )
    }
}
