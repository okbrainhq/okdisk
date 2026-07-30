import Foundation
import SQLite3

/// SQLite's `SQLITE_TRANSIENT` sentinel, telling SQLite to make its own copy of a bound string.
/// The C macro is not imported into Swift, so it is reconstructed here (the documented workaround).
private let okdiskLocalSQLTransient = unsafeBitCast(-1, to: sqlite3_destructor_type.self)

/// The single local SQLite database that is OKDisk's only source of truth (design:
/// `implementation-plan-local-db-redesign.md` §3). It replaces `destinations.json` and the per-
/// destination JSONL event log; its `runs` table also holds scheduled-backup history.
///
/// Four tables hold all state:
/// - `destinations` — attached destination roots (identity + path).
/// - `folders` — configured source folders (schedule, exclusions, replica count).
/// - `folder_replicas` — which stores currently hold each folder's replica (the pinning).
/// - `runs` — informational operation history (never used to derive state).
///
/// All state is derivable by reading these tables directly — there is no replay and no compaction.
///
/// The store is the app's critical state, so opening it is non-optional: a database that cannot be
/// opened traps (a local app cannot meaningfully run without its state). Thread-safety comes from
/// SQLite's serialized threading mode (`SQLITE_OPEN_FULLMUTEX`) plus an internal lock around
/// multi-statement transactions.
public final class LocalStore {
    public let dbPath: String
    private let db: OpaquePointer
    private let lock = NSLock()

    public init(dbPath: String) {
        self.dbPath = dbPath
        let dir = (dbPath as NSString).deletingLastPathComponent
        try? FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)

        var handle: OpaquePointer?
        let flags = SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_FULLMUTEX
        guard sqlite3_open_v2(dbPath, &handle, flags, nil) == SQLITE_OK, let opened = handle else {
            if let handle { sqlite3_close(handle) }
            fatalError("OKDisk could not open its local database at \(dbPath)")
        }
        self.db = opened
        sqlite3_exec(db, "PRAGMA journal_mode=WAL", nil, nil, nil)
        sqlite3_exec(db, "PRAGMA foreign_keys=ON", nil, nil, nil)
        createSchema()
    }

    deinit {
        sqlite3_close(db)
    }

    /// Resolves the default local-database path for an environment, mirroring the old
    /// `DestinationConfigStore` config-dir logic so the DB sits beside the (now retired)
    /// `destinations.json` for the same environment. When a `configPath` (or the
    /// `OKDISK_DESTINATIONS_CONFIG` override) is supplied, the DB lives next to it — this is what
    /// keeps per-test databases isolated and stable across a "restart" within a test.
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
            return home + "/Library/Application Support/OKDisk/okdisk.db"
        case .development:
            return home + "/Library/Application Support/OKDisk-Dev/okdisk.db"
        case .test:
            return FileManager.default.temporaryDirectory
                .appendingPathComponent("okdisk-test-\(UUID().uuidString)/okdisk.db").path
        }
    }

    private static func pathBeside(_ configPath: String) -> String {
        let dir = (configPath as NSString).deletingLastPathComponent
        return dir + "/okdisk.db"
    }

    // MARK: - Schema

    private func createSchema() {
        let sql = """
        CREATE TABLE IF NOT EXISTS destinations (
            store_id    TEXT PRIMARY KEY,
            root_path   TEXT NOT NULL UNIQUE,
            attached_at TEXT NOT NULL
        );

        CREATE TABLE IF NOT EXISTS folders (
            folder_id         TEXT PRIMARY KEY,
            source_path       TEXT NOT NULL,
            excluded_patterns TEXT NOT NULL DEFAULT '[]',
            replica_count     INTEGER NOT NULL DEFAULT 1,
            schedule          TEXT NOT NULL DEFAULT '{"kind":"disabled"}',
            created_at        TEXT NOT NULL,
            updated_at        TEXT NOT NULL
        );

        CREATE TABLE IF NOT EXISTS folder_replicas (
            folder_id TEXT NOT NULL REFERENCES folders(folder_id) ON DELETE CASCADE,
            store_id  TEXT NOT NULL REFERENCES destinations(store_id) ON DELETE CASCADE,
            PRIMARY KEY (folder_id, store_id)
        );

        CREATE TABLE IF NOT EXISTS runs (
            id           TEXT PRIMARY KEY,
            kind         TEXT NOT NULL,
            trigger_kind TEXT,
            folder_id    TEXT,
            started_at   TEXT NOT NULL,
            finished_at  TEXT,
            outcome      TEXT,
            summary_json TEXT
        );
        CREATE INDEX IF NOT EXISTS idx_runs_folder_id ON runs (folder_id, started_at);

        CREATE TABLE IF NOT EXISTS virtual_folders (
            name             TEXT PRIMARY KEY,
            primary_store_id TEXT NOT NULL,
            created_at       TEXT NOT NULL,
            updated_at       TEXT NOT NULL
        );

        CREATE TABLE IF NOT EXISTS virtual_folder_replicas (
            name     TEXT NOT NULL REFERENCES virtual_folders(name) ON DELETE CASCADE,
            store_id TEXT NOT NULL REFERENCES destinations(store_id) ON DELETE CASCADE,
            PRIMARY KEY (name, store_id)
        );
        """
        var message: UnsafeMutablePointer<CChar>?
        if sqlite3_exec(db, sql, nil, nil, &message) != SQLITE_OK {
            let detail = message.map { String(cString: $0) } ?? "unknown error"
            sqlite3_free(message)
            fatalError("OKDisk could not create its local database schema: \(detail)")
        }
    }

    // MARK: - Destinations

    func upsertDestination(storeID: String, rootPath: String, attachedAt: String = okdiskNowUTC()) {
        lock.lock(); defer { lock.unlock() }
        let sql = """
        INSERT INTO destinations (store_id, root_path, attached_at) VALUES (?, ?, ?)
        ON CONFLICT(store_id) DO UPDATE SET root_path = excluded.root_path
        """
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, storeID)
        bindText(stmt, 2, rootPath)
        bindText(stmt, 3, attachedAt)
        sqlite3_step(stmt)
    }

    func removeDestination(rootPath: String) {
        lock.lock(); defer { lock.unlock() }
        let sql = "DELETE FROM destinations WHERE root_path = ?"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, rootPath)
        sqlite3_step(stmt)
    }

    /// All attached destination roots, in attachment order.
    func destinationRoots() -> [String] {
        lock.lock(); defer { lock.unlock() }
        let sql = "SELECT root_path FROM destinations ORDER BY attached_at, rowid"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return [] }
        defer { sqlite3_finalize(stmt) }
        var roots: [String] = []
        while sqlite3_step(stmt) == SQLITE_ROW {
            if let c = sqlite3_column_text(stmt, 0) { roots.append(String(cString: c)) }
        }
        return roots
    }

    /// The store_id recorded for a destination root, if any.
    func storeID(forRootPath rootPath: String) -> String? {
        lock.lock(); defer { lock.unlock() }
        let sql = "SELECT store_id FROM destinations WHERE root_path = ?"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return nil }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, rootPath)
        if sqlite3_step(stmt) == SQLITE_ROW, let c = sqlite3_column_text(stmt, 0) {
            return String(cString: c)
        }
        return nil
    }

    // MARK: - Folders

    /// Inserts or replaces a folder row and its replica pins atomically.
    func upsertFolder(_ folder: FolderConfig, replicaStoreIDs: [String]) {
        lock.lock(); defer { lock.unlock() }
        let now = okdiskNowUTC()
        let excludedJSON = String(decoding: (try? okdiskJSONEncoder().encode(folder.excludedPatterns)) ?? Data("[]".utf8), as: UTF8.self)
        let scheduleJSON = String(decoding: (try? okdiskJSONEncoder().encode(folder.schedule)) ?? Data("{\"kind\":\"disabled\"}".utf8), as: UTF8.self)

        runTransaction {
            let sql = """
            INSERT INTO folders (folder_id, source_path, excluded_patterns, replica_count, schedule, created_at, updated_at)
            VALUES (?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT(folder_id) DO UPDATE SET
                source_path = excluded.source_path,
                excluded_patterns = excluded.excluded_patterns,
                replica_count = excluded.replica_count,
                schedule = excluded.schedule,
                updated_at = excluded.updated_at
            """
            var stmt: OpaquePointer?
            guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return }
            bindText(stmt, 1, folder.folderID)
            bindText(stmt, 2, folder.sourcePath)
            bindText(stmt, 3, excludedJSON)
            sqlite3_bind_int(stmt, 4, Int32(folder.replicaCount))
            bindText(stmt, 5, scheduleJSON)
            bindText(stmt, 6, now)
            bindText(stmt, 7, now)
            sqlite3_step(stmt)
            sqlite3_finalize(stmt)

            replaceReplicasLocked(folderID: folder.folderID, storeIDs: replicaStoreIDs)
        }
    }

    func removeFolder(folderID: String) {
        lock.lock(); defer { lock.unlock() }
        // folder_replicas rows cascade off the folders delete (ON DELETE CASCADE).
        let sql = "DELETE FROM folders WHERE folder_id = ?"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, folderID)
        sqlite3_step(stmt)
    }

    /// All folders, reconstructed with the supplied `hostname` (the local DB only ever holds this
    /// host's folders, so the hostname is implicit and supplied by the engine).
    func allFolders(hostname: String) -> [FolderConfig] {
        lock.lock(); defer { lock.unlock() }
        let sql = """
        SELECT folder_id, source_path, excluded_patterns, replica_count, schedule
        FROM folders ORDER BY folder_id
        """
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return [] }
        defer { sqlite3_finalize(stmt) }
        var folders: [FolderConfig] = []
        while sqlite3_step(stmt) == SQLITE_ROW {
            folders.append(parseFolder(stmt, hostname: hostname))
        }
        return folders
    }

    func folder(folderID: String, hostname: String) -> FolderConfig? {
        lock.lock(); defer { lock.unlock() }
        let sql = """
        SELECT folder_id, source_path, excluded_patterns, replica_count, schedule
        FROM folders WHERE folder_id = ?
        """
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return nil }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, folderID)
        guard sqlite3_step(stmt) == SQLITE_ROW else { return nil }
        return parseFolder(stmt, hostname: hostname)
    }

    /// Replaces the replica pinning for a folder.
    func setReplicas(folderID: String, storeIDs: [String]) {
        lock.lock(); defer { lock.unlock() }
        runTransaction { replaceReplicasLocked(folderID: folderID, storeIDs: storeIDs) }
    }

    /// The pinned store IDs for a folder, in a stable (sorted) order.
    func replicaStoreIDs(folderID: String) -> [String] {
        lock.lock(); defer { lock.unlock() }
        return replicaStoreIDsLocked(folderID: folderID)
    }

    /// Non-locking variant for callers that already hold `lock`.
    private func replicaStoreIDsLocked(folderID: String) -> [String] {
        let sql = "SELECT store_id FROM folder_replicas WHERE folder_id = ? ORDER BY store_id"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return [] }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, folderID)
        var ids: [String] = []
        while sqlite3_step(stmt) == SQLITE_ROW {
            if let c = sqlite3_column_text(stmt, 0) { ids.append(String(cString: c)) }
        }
        return ids
    }

    /// The folder IDs pinned to a given store.
    func folderIDs(pinnedToStore storeID: String) -> [String] {
        lock.lock(); defer { lock.unlock() }
        let sql = "SELECT folder_id FROM folder_replicas WHERE store_id = ? ORDER BY folder_id"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return [] }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, storeID)
        var ids: [String] = []
        while sqlite3_step(stmt) == SQLITE_ROW {
            if let c = sqlite3_column_text(stmt, 0) { ids.append(String(cString: c)) }
        }
        return ids
    }

    // MARK: - Runs

    func insertRun(id: String, kind: String, triggerKind: String?, folderID: String?, startedAt: String, summaryJSON: String? = nil) {
        lock.lock(); defer { lock.unlock() }
        let sql = """
        INSERT INTO runs (id, kind, trigger_kind, folder_id, started_at, finished_at, outcome, summary_json)
        VALUES (?, ?, ?, ?, ?, NULL, NULL, ?)
        """
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, id)
        bindText(stmt, 2, kind)
        bindText(stmt, 3, triggerKind)
        bindText(stmt, 4, folderID)
        bindText(stmt, 5, startedAt)
        bindText(stmt, 6, summaryJSON)
        sqlite3_step(stmt)
        pruneRunsLocked(keep: 500)
    }

    func finishRun(id: String, outcome: String, summaryJSON: String?) {
        lock.lock(); defer { lock.unlock() }
        let sql = "UPDATE runs SET finished_at = ?, outcome = ?, summary_json = ? WHERE id = ?"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, okdiskNowUTC())
        bindText(stmt, 2, outcome)
        bindText(stmt, 3, summaryJSON)
        bindText(stmt, 4, id)
        sqlite3_step(stmt)
    }

    /// The most recent successful backup completion time for a folder (ISO-8601 UTC), used by the
    /// scheduler to decide whether a scheduled folder is due.
    func lastCompletedBackupAtUTC(folderID: String) -> String? {
        lock.lock(); defer { lock.unlock() }
        let sql = """
        SELECT finished_at FROM runs
        WHERE folder_id = ? AND kind = 'backup' AND outcome = 'succeeded' AND finished_at IS NOT NULL
        ORDER BY finished_at DESC LIMIT 1
        """
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return nil }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, folderID)
        if sqlite3_step(stmt) == SQLITE_ROW, let c = sqlite3_column_text(stmt, 0) {
            return String(cString: c)
        }
        return nil
    }

    /// One row from the `runs` table.
    struct RunRow {
        var id: String
        var kind: String
        var triggerKind: String?
        var folderID: String?
        var startedAt: String
        var finishedAt: String?
        var outcome: String?
        var summaryJSON: String?
    }

    /// Recent runs (newest first), optionally filtered by `kind` and/or `trigger_kind`. Used to source
    /// the GUI's scheduled-backup history (`kind = backup`, `trigger_kind = scheduled`).
    func recentRuns(kind: String? = nil, triggerKind: String? = nil, limit: Int) -> [RunRow] {
        lock.lock(); defer { lock.unlock() }
        var sql = "SELECT id, kind, trigger_kind, folder_id, started_at, finished_at, outcome, summary_json FROM runs"
        var clauses: [String] = []
        if kind != nil { clauses.append("kind = ?") }
        if triggerKind != nil { clauses.append("trigger_kind = ?") }
        if !clauses.isEmpty { sql += " WHERE " + clauses.joined(separator: " AND ") }
        sql += " ORDER BY started_at DESC, rowid DESC LIMIT ?"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return [] }
        defer { sqlite3_finalize(stmt) }
        var index: Int32 = 1
        if let kind { bindText(stmt, index, kind); index += 1 }
        if let triggerKind { bindText(stmt, index, triggerKind); index += 1 }
        sqlite3_bind_int(stmt, index, Int32(limit))
        var rows: [RunRow] = []
        while sqlite3_step(stmt) == SQLITE_ROW {
            rows.append(RunRow(
                id: text(stmt, 0) ?? "",
                kind: text(stmt, 1) ?? "",
                triggerKind: text(stmt, 2),
                folderID: text(stmt, 3),
                startedAt: text(stmt, 4) ?? "",
                finishedAt: text(stmt, 5),
                outcome: text(stmt, 6),
                summaryJSON: text(stmt, 7)
            ))
        }
        return rows
    }

    // MARK: - Virtual folders

    /// Inserts or replaces a virtual folder row and its replica pins (which include the primary
    /// store) atomically. Mirrors `upsertFolder` for the virtual-folder feature.
    func upsertVirtualFolder(_ config: VirtualFolderConfig, replicaStoreIDs: [String]) {
        lock.lock(); defer { lock.unlock() }
        let now = okdiskNowUTC()
        runTransaction {
            let sql = """
            INSERT INTO virtual_folders (name, primary_store_id, created_at, updated_at)
            VALUES (?, ?, ?, ?)
            ON CONFLICT(name) DO UPDATE SET
                primary_store_id = excluded.primary_store_id,
                updated_at = excluded.updated_at
            """
            var stmt: OpaquePointer?
            guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return }
            bindText(stmt, 1, config.name)
            bindText(stmt, 2, config.primaryStoreID)
            bindText(stmt, 3, config.createdAt.isEmpty ? now : config.createdAt)
            bindText(stmt, 4, now)
            sqlite3_step(stmt)
            sqlite3_finalize(stmt)

            replaceVirtualReplicasLocked(name: config.name, storeIDs: replicaStoreIDs)
        }
    }

    func removeVirtualFolder(name: String) {
        lock.lock(); defer { lock.unlock() }
        // virtual_folder_replicas rows cascade off the virtual_folders delete (ON DELETE CASCADE).
        let sql = "DELETE FROM virtual_folders WHERE name = ?"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, name)
        sqlite3_step(stmt)
    }

    /// All virtual folders, in a stable (name-sorted) order.
    func allVirtualFolders() -> [VirtualFolderConfig] {
        lock.lock(); defer { lock.unlock() }
        let sql = "SELECT name, primary_store_id, created_at, updated_at FROM virtual_folders ORDER BY name"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return [] }
        defer { sqlite3_finalize(stmt) }
        var configs: [VirtualFolderConfig] = []
        while sqlite3_step(stmt) == SQLITE_ROW {
            configs.append(parseVirtualFolder(stmt))
        }
        return configs
    }

    func virtualFolder(name: String) -> VirtualFolderConfig? {
        lock.lock(); defer { lock.unlock() }
        let sql = "SELECT name, primary_store_id, created_at, updated_at FROM virtual_folders WHERE name = ?"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return nil }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, name)
        guard sqlite3_step(stmt) == SQLITE_ROW else { return nil }
        return parseVirtualFolder(stmt)
    }

    // MARK: - Internals

    /// Replaces folder_replicas rows for a folder. Caller must hold `lock` and be inside a transaction.
    private func replaceReplicasLocked(folderID: String, storeIDs: [String]) {
        var deleteStmt: OpaquePointer?
        if sqlite3_prepare_v2(db, "DELETE FROM folder_replicas WHERE folder_id = ?", -1, &deleteStmt, nil) == SQLITE_OK {
            bindText(deleteStmt, 1, folderID)
            sqlite3_step(deleteStmt)
            sqlite3_finalize(deleteStmt)
        }
        var insertStmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, "INSERT OR IGNORE INTO folder_replicas (folder_id, store_id) VALUES (?, ?)", -1, &insertStmt, nil) == SQLITE_OK else { return }
        defer { sqlite3_finalize(insertStmt) }
        var seen = Set<String>()
        for storeID in storeIDs where seen.insert(storeID).inserted {
            sqlite3_reset(insertStmt)
            bindText(insertStmt, 1, folderID)
            bindText(insertStmt, 2, storeID)
            sqlite3_step(insertStmt)
        }
    }

    /// Keeps the runs table bounded (design §3: "keep last 500"). Caller must hold `lock`.
    private func pruneRunsLocked(keep: Int) {
        guard keep > 0 else { return }
        let sql = """
        DELETE FROM runs WHERE id NOT IN (
            SELECT id FROM (SELECT id FROM runs ORDER BY started_at DESC, rowid DESC LIMIT ?)
        )
        """
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return }
        defer { sqlite3_finalize(stmt) }
        sqlite3_bind_int(stmt, 1, Int32(keep))
        sqlite3_step(stmt)
    }

    private func runTransaction(_ body: () -> Void) {
        sqlite3_exec(db, "BEGIN IMMEDIATE", nil, nil, nil)
        body()
        sqlite3_exec(db, "COMMIT", nil, nil, nil)
    }

    private func parseFolder(_ stmt: OpaquePointer?, hostname: String) -> FolderConfig {
        let folderID = text(stmt, 0) ?? ""
        let sourcePath = text(stmt, 1) ?? ""
        let excludedJSON = text(stmt, 2) ?? "[]"
        let replicaCount = Int(sqlite3_column_int(stmt, 3))
        let scheduleJSON = text(stmt, 4) ?? "{\"kind\":\"disabled\"}"

        let excludedPatterns = (try? okdiskJSONDecoder().decode([String].self, from: Data(excludedJSON.utf8))) ?? [".DS_Store", ".okdisk/**"]
        let schedule = (try? okdiskJSONDecoder().decode(BackupSchedule.self, from: Data(scheduleJSON.utf8))) ?? .disabled
        let replicaStoreIDs = replicaStoreIDsLocked(folderID: folderID)

        return FolderConfig(
            folderID: folderID,
            hostname: hostname,
            sourcePath: sourcePath,
            replicaCount: replicaCount,
            replicaStoreIDs: replicaStoreIDs,
            excludedPatterns: excludedPatterns,
            removed: false,
            schedule: schedule
        )
    }

    /// Replaces virtual_folder_replicas rows for a virtual folder. Caller must hold `lock` and be
    /// inside a transaction.
    private func replaceVirtualReplicasLocked(name: String, storeIDs: [String]) {
        var deleteStmt: OpaquePointer?
        if sqlite3_prepare_v2(db, "DELETE FROM virtual_folder_replicas WHERE name = ?", -1, &deleteStmt, nil) == SQLITE_OK {
            bindText(deleteStmt, 1, name)
            sqlite3_step(deleteStmt)
            sqlite3_finalize(deleteStmt)
        }
        var insertStmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, "INSERT OR IGNORE INTO virtual_folder_replicas (name, store_id) VALUES (?, ?)", -1, &insertStmt, nil) == SQLITE_OK else { return }
        defer { sqlite3_finalize(insertStmt) }
        var seen = Set<String>()
        for storeID in storeIDs where seen.insert(storeID).inserted {
            sqlite3_reset(insertStmt)
            bindText(insertStmt, 1, name)
            bindText(insertStmt, 2, storeID)
            sqlite3_step(insertStmt)
        }
    }

    /// The replica store IDs for a virtual folder (including the primary), in a stable sorted order.
    /// Caller must hold `lock`.
    private func virtualReplicaStoreIDsLocked(name: String) -> [String] {
        let sql = "SELECT store_id FROM virtual_folder_replicas WHERE name = ? ORDER BY store_id"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return [] }
        defer { sqlite3_finalize(stmt) }
        bindText(stmt, 1, name)
        var ids: [String] = []
        while sqlite3_step(stmt) == SQLITE_ROW {
            if let c = sqlite3_column_text(stmt, 0) { ids.append(String(cString: c)) }
        }
        return ids
    }

    private func parseVirtualFolder(_ stmt: OpaquePointer?) -> VirtualFolderConfig {
        let name = text(stmt, 0) ?? ""
        let primaryStoreID = text(stmt, 1) ?? ""
        let createdAt = text(stmt, 2) ?? ""
        let updatedAt = text(stmt, 3) ?? ""
        return VirtualFolderConfig(
            name: name,
            primaryStoreID: primaryStoreID,
            replicaStoreIDs: virtualReplicaStoreIDsLocked(name: name),
            createdAt: createdAt,
            updatedAt: updatedAt
        )
    }

    private func bindText(_ stmt: OpaquePointer?, _ index: Int32, _ value: String?) {
        if let value {
            sqlite3_bind_text(stmt, index, value, -1, okdiskLocalSQLTransient)
        } else {
            sqlite3_bind_null(stmt, index)
        }
    }

    private func text(_ stmt: OpaquePointer?, _ index: Int32) -> String? {
        if let c = sqlite3_column_text(stmt, index) { return String(cString: c) }
        return nil
    }
}
