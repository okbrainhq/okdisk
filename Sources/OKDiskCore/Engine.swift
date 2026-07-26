import Foundation

/// The state the engine derives on every read: which destinations are online, the configured
/// destination statuses (online + offline), and the folders from the local database. There are no
/// conflicts and no reference destination — the redesign removed all of that (design §2/§7).
struct LoadedState {
    var connected: [DestinationContext]
    var statuses: [DestinationStatus]
    var folders: [String: FolderConfig]

    var activeFolders: [FolderConfig] {
        folders.values.filter { !$0.removed }.sorted { $0.folderID < $1.folderID }
    }
}

public final class OKDiskEngine {
    /// The local SQLite database — OKDisk's only source of truth (design §3).
    public let localStore: LocalStore
    public let hostname: String

    public init(configPath: String? = nil, hostname: String = okdiskCurrentHostname(), environment: OKDiskEnvironment = .development) {
        self.localStore = LocalStore(dbPath: LocalStore.defaultDBPath(configPath: configPath, environment: environment))
        self.hostname = hostname.lowercased().trimmingCharacters(in: .whitespacesAndNewlines)
    }

    // MARK: - Reads

    public func getStatus(activeOperationID: String? = nil) -> ServiceStatus {
        do {
            let state = try loadState()
            // A configured destination that is not currently connected (e.g. its volume was
            // unmounted) is reported as `.offline` and escalates the global status to
            // `attention_needed` — the menu bar's "destination missing" state.
            let missingDestinations = state.connected.count < state.statuses.count
            let statusState = missingDestinations ? "attention_needed" : "idle"
            let detail: String
            if activeOperationID != nil {
                detail = "Operation running"
            } else if missingDestinations {
                detail = state.connected.isEmpty ? "Destination missing or offline" : "One or more destinations offline"
            } else if state.connected.isEmpty {
                detail = "No destinations attached"
            } else {
                detail = "Ready"
            }
            return ServiceStatus(
                state: activeOperationID == nil ? statusState : "operation_running",
                detail: detail,
                destinationCount: state.statuses.count,
                onlineDestinationCount: state.connected.count,
                folderCount: state.activeFolders.count,
                activeOperationID: activeOperationID
            )
        } catch {
            return ServiceStatus(
                state: "attention_needed",
                detail: error.localizedDescription,
                destinationCount: 0,
                onlineDestinationCount: 0,
                folderCount: 0,
                activeOperationID: activeOperationID
            )
        }
    }

    public func listDestinations() throws -> [DestinationStatus] {
        try loadState().statuses
    }

    public func listFolders(includeRemoved: Bool = false) throws -> [FolderConfig] {
        let folders = try loadState().folders.values.sorted { $0.folderID < $1.folderID }
        return includeRemoved ? folders : folders.filter { !$0.removed }
    }

    /// Scheduler-facing view of every active folder: its configured schedule plus the last completed
    /// backup time, read from the local `runs` table (design §5.7).
    public func folderScheduleInfo() throws -> [FolderScheduleInfo] {
        let state = try loadState()
        return state.activeFolders.map { folder in
            FolderScheduleInfo(
                folderID: folder.folderID,
                sourcePath: folder.sourcePath,
                schedule: folder.schedule,
                lastBackupAtUTC: localStore.lastCompletedBackupAtUTC(folderID: folder.folderID)
            )
        }
    }

    // MARK: - Destinations

    public func attachDestination(_ request: AttachDestinationRequest) throws -> DestinationStatus {
        let state = try loadState()
        // Reject a destination that overlaps any registered source folder BEFORE initializing the
        // store, so we never write OKDisk files inside a folder that is itself being backed up.
        let canonicalDestinationRoot = okdiskCanonicalPathAllowingMissing(request.rootPath)
        for folder in state.activeFolders {
            if okdiskPathsOverlap(canonicalDestinationRoot, folder.sourcePath) {
                throw OKDiskError.sourceDestinationOverlap("Destination \(canonicalDestinationRoot) overlaps source folder \(folder.sourcePath)")
            }
        }
        let existingRoots = Set(localStore.destinationRoots().map { okdiskCanonicalExistingPath($0) })
        if existingRoots.contains(canonicalDestinationRoot) || existingRoots.contains(okdiskStandardPath(request.rootPath)) {
            throw OKDiskError.duplicateDestination(canonicalDestinationRoot)
        }
        // Serialize store initialization on the new destination root.
        let lock = FileLock(path: canonicalDestinationRoot + "/.okdisk.lock")
        try lock.lock()
        defer { lock.unlock() }
        let context = try DestinationStore.initialize(rootPath: request.rootPath, hostname: hostname)
        localStore.upsertDestination(storeID: context.storeID, rootPath: context.canonicalRootPath)
        // Adopt pass (design §5.1): markers for folders already pinned to this store need nothing;
        // orphan trees are left for prune. Refresh markers for any folders pinned to this store so a
        // re-attached destination carries current markers.
        let refreshed = try loadState()
        for folder in refreshed.activeFolders where (folder.replicaStoreIDs ?? []).contains(context.storeID) {
            try? FolderMarkerStore.write(folder, toDestinationRoot: context.canonicalRootPath)
        }
        return try loadState().statuses.first { $0.canonicalRootPath == context.canonicalRootPath } ?? context.status
    }

    public func removeDestination(rootPath: String) throws {
        // The replica pins referencing this store cascade off the destinations row (design §3).
        localStore.removeDestination(rootPath: okdiskCanonicalExistingPath(rootPath))
    }

    // MARK: - Folders

    public func addFolder(_ request: AddFolderRequest) throws -> FolderConfig {
        let state = try loadState()
        guard request.replicaCount > 0 else {
            throw OKDiskError.insufficientReplicas(required: request.replicaCount, available: state.connected.count)
        }
        guard !state.connected.isEmpty else { throw OKDiskError.noDestinations }
        if let scheduleError = request.schedule.validationError {
            throw OKDiskError.invalidConfig(scheduleError)
        }
        let sourcePath = okdiskCanonicalExistingPath(request.sourcePath)
        guard okdiskIsDirectory(sourcePath) else { throw OKDiskError.sourceUnavailable(request.sourcePath) }
        // A source folder must never overlap a destination root in either direction.
        for status in state.statuses {
            let root = status.canonicalRootPath ?? status.rootPath
            let canonicalRoot = okdiskCanonicalExistingPath(root)
            if okdiskPathsOverlap(sourcePath, canonicalRoot) {
                throw OKDiskError.sourceDestinationOverlap("Source folder \(sourcePath) overlaps destination \(canonicalRoot)")
            }
        }
        let folderID = okdiskFolderID(hostname: hostname, sourcePath: sourcePath)
        // Deterministic placement (design §5.2): pin up to `replica_count` online stores, chosen by
        // sorted store_id. A shortfall (fewer online stores than requested) is reported at backup.
        let replicaStoreIDs = chooseReplicaStoreIDs(replicaCount: request.replicaCount, connected: state.connected, existing: [])
        let folder = FolderConfig(
            folderID: folderID,
            hostname: hostname,
            sourcePath: sourcePath,
            replicaCount: request.replicaCount,
            replicaStoreIDs: replicaStoreIDs,
            excludedPatterns: request.excludedPatterns,
            removed: false,
            schedule: request.schedule
        )
        localStore.upsertFolder(folder, replicaStoreIDs: replicaStoreIDs)
        writeMarkers(for: folder, toPinnedStoresIn: state.connected)
        return folder
    }

    public func updateFolder(_ request: UpdateFolderRequest) throws -> FolderConfig {
        let state = try loadState()
        guard var folder = state.folders[request.folderID], !folder.removed else { throw OKDiskError.folderNotFound(request.folderID) }
        var pins = folder.replicaStoreIDs ?? []
        if let replicaCount = request.replicaCount {
            guard replicaCount > 0 else {
                throw OKDiskError.insufficientReplicas(required: replicaCount, available: state.connected.count)
            }
            // Incremental, stable re-pinning (design §5.2): keep current pins where possible, add the
            // smallest unpinned online stores on increase, drop the largest pins on decrease.
            pins = chooseReplicaStoreIDs(replicaCount: replicaCount, connected: state.connected, existing: pins)
            folder.replicaCount = replicaCount
        }
        if let excluded = request.excludedPatterns { folder.excludedPatterns = excluded }
        if let schedule = request.schedule {
            if let scheduleError = schedule.validationError {
                throw OKDiskError.invalidConfig(scheduleError)
            }
            folder.schedule = schedule
        }
        folder.replicaStoreIDs = pins
        localStore.upsertFolder(folder, replicaStoreIDs: pins)
        writeMarkers(for: folder, toPinnedStoresIn: state.connected)
        return folder
    }

    public func removeFolder(folderID: String) throws {
        let state = try loadState()
        guard let folder = state.folders[folderID] else { throw OKDiskError.folderNotFound(folderID) }
        // Remove markers from online stores that held a replica, then drop the DB rows (replica pins
        // cascade off the folder delete). Trees are left as orphans for prune (design §5.2).
        for destination in state.connected where (folder.replicaStoreIDs ?? []).contains(destination.storeID) {
            FolderMarkerStore.remove(destinationRoot: destination.canonicalRootPath, hostname: folder.hostname, folderID: folder.folderID)
        }
        localStore.removeFolder(folderID: folderID)
    }

    // MARK: - Backup / Verify

    public func backup(_ request: BackupRequest = BackupRequest(), progress: ProgressReporter? = nil) throws -> OperationSummary {
        let state = try loadState()
        guard !state.connected.isEmpty else { throw OKDiskError.noDestinations }
        let folders = try foldersForMutation(state: state, folderID: request.folderID)
        let fault = FaultController(fault: request.fault)
        var summary = OperationSummary()
        try performBackup(folders: folders, state: state, deep: request.deep, runKind: "backup", triggerKind: request.triggerKind, fault: fault, progress: progress, summary: &summary)
        progress?.setPhase("Completed")
        summary.message = "Backup completed"
        return summary
    }

    /// Verify is a deep backup (design §5.5): one hashing pass that both detects and fixes drift.
    public func verify(_ request: VerifyRequest = VerifyRequest(), progress: ProgressReporter? = nil) throws -> OperationSummary {
        let state = try loadState()
        guard !state.connected.isEmpty else { throw OKDiskError.noDestinations }
        let folders = try foldersForRead(state: state, folderID: request.folderID)
        let fault = FaultController(fault: nil)
        var summary = OperationSummary()
        try performBackup(folders: folders, state: state, deep: true, runKind: "verify", triggerKind: "manual", fault: fault, progress: progress, summary: &summary)
        progress?.setPhase("Completed")
        let changed = summary.filesMirrored + summary.filesDeleted
        summary.message = changed == 0 ? "Verification healthy" : "Verification repaired \(changed) file(s)"
        return summary
    }

    // MARK: - Scheduled-backup history (sourced from the runs table)

    /// Recent scheduled-backup attempts (newest first) sourced from the local `runs` table
    /// (`kind = backup`, `trigger_kind = scheduled`), for the GUI's "Recent Scheduled Backups" panel.
    /// Includes succeeded, failed, and skipped attempts. Read-only; never mutates state.
    public func recentScheduledBackups(limit: Int = 200) -> [ScheduledBackupRecord] {
        localStore.recentRuns(kind: "backup", triggerKind: "scheduled", limit: limit).map { row in
            let summary = row.summaryJSON.flatMap { json in
                try? okdiskJSONDecoder().decode(BackupRunSummary.self, from: Data(json.utf8))
            }
            return ScheduledBackupRecord(
                id: row.id,
                folderID: row.folderID ?? "",
                startedAtUTC: row.startedAt,
                finishedAtUTC: row.finishedAt,
                outcome: row.outcome ?? "succeeded",
                filesMirrored: summary?.filesMirrored ?? 0,
                bytesMirrored: summary?.bytesMirrored ?? 0,
                message: summary?.message
            )
        }
    }

    /// Records a scheduled-backup attempt that did not produce a normal succeeded run row — i.e. a
    /// failed preflight/backup, or a skip because another operation was busy. Succeeded scheduled
    /// backups are recorded by `performBackup` itself. Keeping all three outcomes in the one `runs`
    /// table is what lets the GUI's scheduled-backup history stay complete without a separate log.
    public func recordScheduledBackupAttempt(folderID: String, outcome: String, message: String?) {
        let id = UUID().uuidString
        let now = okdiskNowUTC()
        let summary = BackupRunSummary(message: message)
        let summaryJSON = String(decoding: (try? okdiskJSONEncoder().encode(summary)) ?? Data(), as: UTF8.self)
        localStore.insertRun(id: id, kind: "backup", triggerKind: "scheduled", folderID: folderID, startedAt: now, summaryJSON: summaryJSON)
        localStore.finishRun(id: id, outcome: outcome, summaryJSON: summaryJSON)
    }

    /// Shared backup engine for `backup` (fast or deep) and `verify` (always deep). For each folder it
    /// mirrors to every **online pinned** store, skipping offline pins with a `destination_missing`
    /// count rather than failing (design §5.3). A `runs` row is recorded per folder.
    private func performBackup(
        folders: [FolderConfig],
        state: LoadedState,
        deep: Bool,
        runKind: String,
        triggerKind: String,
        fault: FaultController,
        progress: ProgressReporter?,
        summary: inout OperationSummary
    ) throws {
        let connectedByStoreID = Dictionary(uniqueKeysWithValues: state.connected.map { ($0.storeID, $0) })

        // Walk each source once up front to size the job (files × online replicas) and reuse the
        // snapshot for mirroring.
        progress?.setPhase("Scanning")
        var planned: [(folder: FolderConfig, replicas: [DestinationContext], offline: Int, snapshot: Snapshot)] = []
        var totalFiles = 0
        var totalBytes: Int64 = 0
        for folder in folders {
            guard okdiskIsDirectory(folder.sourcePath) else { throw OKDiskError.sourceUnavailable(folder.sourcePath) }
            let pinned = folder.replicaStoreIDs ?? []
            let replicas = pinned.compactMap { connectedByStoreID[$0] }
            let offline = pinned.count - replicas.count
            let snapshot = try FileMirror.snapshotSource(rootPath: folder.sourcePath, excludedPatterns: folder.excludedPatterns)
            totalFiles += snapshot.fileCount * replicas.count
            totalBytes += snapshot.totalBytes * Int64(replicas.count)
            planned.append((folder, replicas, offline, snapshot))
        }
        progress?.setTotals(files: totalFiles, bytes: totalBytes)

        try withConnectedLocks(state) {
            for item in planned {
                let folder = item.folder
                summary.destinationMissing += item.offline
                if item.replicas.count < folder.replicaCount {
                    summary.insufficientReplicas = true
                }
                let runID = UUID().uuidString
                let runStartedAt = okdiskNowUTC()
                var folderSummary = BackupRunSummary()
                progress?.setPhase("Backing up \(URL(fileURLWithPath: folder.sourcePath).lastPathComponent)")
                for destination in item.replicas {
                    let mirror = try FileMirror.mirrorSource(
                        sourceRoot: folder.sourcePath,
                        treeRoot: destination.treeRoot(for: folder),
                        tmpRoot: destination.tmpRootPath,
                        syncRunID: runID,
                        excludedPatterns: folder.excludedPatterns,
                        fault: fault,
                        sourceSnapshot: item.snapshot,
                        progress: progress,
                        useFastPath: !deep
                    )
                    folderSummary.add(mirror)
                    try fault.beforeMarker()
                    // Refresh the self-describing marker now that this store's mirror is up to date.
                    try FolderMarkerStore.write(folder, toDestinationRoot: destination.canonicalRootPath)
                }
                summary.addBackup(folderSummary)

                // Informational history only (design §3). `kind` distinguishes scheduled/manual backups
                // (used by the scheduler's last-backup lookup) from verify runs.
                let summaryJSON = String(decoding: (try? okdiskJSONEncoder().encode(folderSummary)) ?? Data(), as: UTF8.self)
                localStore.insertRun(id: runID, kind: runKind, triggerKind: triggerKind, folderID: folder.folderID, startedAt: runStartedAt, summaryJSON: summaryJSON)
                localStore.finishRun(id: runID, outcome: "succeeded", summaryJSON: summaryJSON)
            }
        }
    }

    // MARK: - Restore

    public func restore(_ request: RestoreRequest) throws -> OperationSummary {
        let state = try loadState()
        guard let folder = state.folders[request.folderID], !folder.removed else { throw OKDiskError.folderNotFound(request.folderID) }
        let connectedByStoreID = Dictionary(uniqueKeysWithValues: state.connected.map { ($0.storeID, $0) })
        let replicas = (folder.replicaStoreIDs ?? []).compactMap { connectedByStoreID[$0] }
        guard let sourceReplica = replicas.first(where: { okdiskIsDirectory($0.treeRoot(for: folder)) }) else {
            throw OKDiskError.unrecoverable("No readable replica tree for folder \(folder.folderID)")
        }
        let treeRoot = sourceReplica.treeRoot(for: folder)
        let restoreBase = okdiskStandardPath(request.destinationPath)
        try okdiskEnsureDirectory(restoreBase)
        let folderName = URL(fileURLWithPath: folder.sourcePath).lastPathComponent
        var outputRoot = restoreBase + "/\(folderName) - OKDisk Restore \(okdiskFileSafeTimestampUTC())"
        if okdiskPathExists(outputRoot) || lstatExists(outputRoot) {
            guard request.overwriteConfirmed else { throw OKDiskError.restoreCollision(outputRoot) }
            try okdiskRemoveItemIfExists(outputRoot)
        }
        outputRoot = okdiskStandardPath(outputRoot)
        let include: (String, FileNode) -> Bool
        switch request.scope {
        case .fullFolder:
            include = { _, _ in true }
        case .subfolder:
            guard let raw = request.relativePath else { throw OKDiskError.invalidPath("Subfolder restore requires relativePath") }
            let subpath = try okdiskValidateRelativePath(raw)
            include = { rel, _ in rel == subpath || rel.hasPrefix(subpath + "/") }
        case .singleFile:
            guard let raw = request.relativePath else { throw OKDiskError.invalidPath("Single-file restore requires relativePath") }
            let filePath = try okdiskValidateRelativePath(raw)
            include = { rel, node in rel == filePath && node.kind != .directory }
        }
        var result = try FileMirror.copySubset(
            sourceTreeRoot: treeRoot,
            outputRoot: outputRoot,
            include: include,
            overwriteConfirmed: request.overwriteConfirmed
        )
        result.message = "Restore completed"
        return result
    }

    // MARK: - Prune (orphan sweep)

    /// Orphan sweep (design §5.6): for each online destination, any of this host's folder directories
    /// whose `folder_id` is not pinned to that store is an orphan; on confirmation its `tree/` and
    /// `folder.json` are deleted. This covers trees left behind by `removeFolder`, replica reductions,
    /// and removed destinations.
    public func pruneDestination(_ request: PruneDestinationRequest) throws -> OperationSummary {
        guard request.confirmed else { throw OKDiskError.pruneNotConfirmed }
        let state = try loadState()
        guard !state.connected.isEmpty else { throw OKDiskError.noDestinations }

        let targets: [DestinationContext]
        if let rawPath = request.destinationRootPath?.trimmingCharacters(in: .whitespacesAndNewlines), !rawPath.isEmpty {
            let canonical = okdiskCanonicalExistingPath(rawPath)
            guard let destination = state.connected.first(where: { $0.canonicalRootPath == canonical }) else {
                throw OKDiskError.destinationUnavailable(rawPath)
            }
            targets = [destination]
        } else {
            targets = state.connected
        }

        var summary = OperationSummary()
        try withConnectedLocks(state) {
            for destination in targets {
                let pinned = Set(localStore.folderIDs(pinnedToStore: destination.storeID))
                for candidate in try storedFolderDirs(in: destination) where !pinned.contains(candidate.folderID) {
                    let snapshot = try FileMirror.snapshotTree(rootPath: candidate.treePath)
                    let deletedFiles = snapshot.nodes.values.filter { $0.kind != .directory }.count
                    try okdiskRemoveItemIfExists(candidate.folderPath)
                    okdiskFsyncDirectory(candidate.hostPath)
                    try removeDirectoryIfEmpty(candidate.hostPath)
                    summary.filesDeleted += deletedFiles
                    summary.prunedTrees += 1
                }
            }
        }
        summary.message = summary.prunedTrees == 0
            ? "No orphan trees to prune"
            : "Pruned \(summary.prunedTrees) orphan tree(s)"
        return summary
    }

    // MARK: - Rebuild from destinations

    /// Rebuilds the local database by scanning the destinations' `folder.json` markers (design §6).
    /// Markers from other hostnames are counted but not imported. As a small concession to pre-redesign
    /// backups, a tree without a marker falls back to the latest `folder.upsert` in a legacy
    /// `okdisk.metadata.jsonl` if one exists at the destination root.
    public func rebuildDatabaseFromDestinations(_ request: RebuildRequest) throws -> RebuildReport {
        guard request.confirmed else { throw OKDiskError.rebuildNotConfirmed }
        var report = RebuildReport()
        let state = try loadState()

        var recovered: [String: FolderMarker] = [:]
        var pins: [String: Set<String>] = [:]
        var legacy: [String: FolderConfig] = [:]

        for destination in state.connected {
            report.scannedDestinations += 1
            let legacyByFolderID = loadLegacyFolders(destinationRoot: destination.canonicalRootPath)
            let hostsRoot = destination.dataRootPath + "/hosts"
            guard okdiskIsDirectory(hostsRoot) else { continue }
            for hostName in (try? FileManager.default.contentsOfDirectory(atPath: hostsRoot).sorted()) ?? [] {
                let hostPath = hostsRoot + "/" + hostName
                guard okdiskIsDirectory(hostPath) else { continue }
                let isThisHost = hostName.lowercased() == hostname
                for folderID in (try? FileManager.default.contentsOfDirectory(atPath: hostPath).sorted()) ?? [] {
                    let folderPath = hostPath + "/" + folderID
                    guard okdiskIsDirectory(folderPath) else { continue }

                    if let marker = FolderMarkerStore.read(destinationRoot: destination.canonicalRootPath, hostname: hostName, folderID: folderID) {
                        guard isThisHost else { report.otherHostMarkers += 1; continue }
                        if let existing = recovered[folderID] {
                            if marker.lastSyncedAt > existing.lastSyncedAt { recovered[folderID] = marker }
                        } else {
                            recovered[folderID] = marker
                        }
                        pins[folderID, default: []].insert(destination.storeID)
                    } else if isThisHost, let legacyFolder = legacyByFolderID[folderID] {
                        legacy[folderID] = legacyFolder
                        pins[folderID, default: []].insert(destination.storeID)
                    } else if isThisHost {
                        report.unknownOrphans += 1
                    }
                }
            }
        }

        for (folderID, marker) in recovered.sorted(by: { $0.key < $1.key }) {
            let storeIDs = Array(pins[folderID] ?? []).sorted()
            let folder = FolderConfig(
                folderID: folderID,
                hostname: hostname,
                sourcePath: marker.sourcePath,
                replicaCount: marker.replicaCount,
                replicaStoreIDs: storeIDs,
                excludedPatterns: marker.excludedPatterns,
                removed: false,
                schedule: .disabled
            )
            localStore.upsertFolder(folder, replicaStoreIDs: storeIDs)
            report.importedFolders += 1
            report.importedPins += storeIDs.count
        }
        for (folderID, var folder) in legacy.sorted(by: { $0.key < $1.key }) where recovered[folderID] == nil {
            let storeIDs = Array(pins[folderID] ?? []).sorted()
            folder.replicaStoreIDs = storeIDs
            localStore.upsertFolder(folder, replicaStoreIDs: storeIDs)
            report.importedFolders += 1
            report.legacyFallbackFolders += 1
            report.importedPins += storeIDs.count
        }

        report.message = "Rebuilt \(report.importedFolders) folder(s) from \(report.scannedDestinations) destination(s)"
        return report
    }

    // MARK: - State derivation

    func loadState() throws -> LoadedState {
        let roots = localStore.destinationRoots()
        var connected: [DestinationContext] = []
        var statuses: [DestinationStatus] = []
        for root in roots {
            guard okdiskIsDirectory(root) else {
                statuses.append(DestinationStatus(rootPath: root, canonicalRootPath: okdiskCanonicalExistingPath(root), state: .offline, message: "Destination path is missing or not a directory"))
                continue
            }
            do {
                let context = try DestinationStore.loadExisting(rootPath: root)
                connected.append(context)
                statuses.append(context.status)
            } catch {
                statuses.append(DestinationStatus(rootPath: root, canonicalRootPath: okdiskCanonicalExistingPath(root), state: .offline, message: error.localizedDescription))
            }
        }
        let folders = Dictionary(uniqueKeysWithValues: localStore.allFolders(hostname: hostname).map { ($0.folderID, $0) })
        return LoadedState(connected: connected, statuses: statuses, folders: folders)
    }

    /// Runs `body` while holding exclusive `.okdisk.lock` locks on every connected destination,
    /// serializing payload and marker mutations across processes.
    private func withConnectedLocks<T>(_ state: LoadedState, _ body: () throws -> T) throws -> T {
        let scope = try DestinationLockScope(lockPaths: state.connected.map { $0.lockPath })
        defer { scope.unlock() }
        return try body()
    }

    /// Refreshes the `folder.json` marker on every online destination that holds a replica of
    /// `folder` (design §4). Best-effort; called on add/update so markers exist before the first backup.
    private func writeMarkers(for folder: FolderConfig, toPinnedStoresIn connected: [DestinationContext]) {
        let pinned = Set(folder.replicaStoreIDs ?? [])
        for destination in connected where pinned.contains(destination.storeID) {
            try? FolderMarkerStore.write(folder, toDestinationRoot: destination.canonicalRootPath)
        }
    }

    private func foldersForMutation(state: LoadedState, folderID: String?) throws -> [FolderConfig] {
        let folders = try foldersForRead(state: state, folderID: folderID)
        guard !folders.isEmpty else { throw OKDiskError.folderNotFound(folderID ?? "<all>") }
        return folders
    }

    private func foldersForRead(state: LoadedState, folderID: String?) throws -> [FolderConfig] {
        if let folderID {
            guard let folder = state.folders[folderID], !folder.removed else { throw OKDiskError.folderNotFound(folderID) }
            return [folder]
        }
        return state.activeFolders
    }

    /// Deterministic, stable replica placement (design §5.2). Keeps still-online existing pins, adds
    /// the smallest unpinned online store IDs up to `replicaCount`, and drops the largest pins when
    /// shrinking. The result is always sorted by store ID.
    private func chooseReplicaStoreIDs(replicaCount: Int, connected: [DestinationContext], existing: [String]) -> [String] {
        let onlineIDs = connected.map(\.storeID).sorted()
        let onlineSet = Set(onlineIDs)
        var pins = existing.filter { onlineSet.contains($0) }.sorted()
        if pins.count < replicaCount {
            let pinnedSet = Set(pins)
            for id in onlineIDs where !pinnedSet.contains(id) && pins.count < replicaCount {
                pins.append(id)
            }
            pins.sort()
        } else if pins.count > replicaCount {
            pins = Array(pins.prefix(replicaCount))
        }
        return pins
    }

    private struct StoredFolderDir {
        var folderID: String
        var folderPath: String
        var treePath: String
        var hostPath: String
    }

    /// This host's folder directories on a destination (`data/hosts/<hostname>/*/`).
    private func storedFolderDirs(in destination: DestinationContext) throws -> [StoredFolderDir] {
        let hostPath = destination.dataRootPath + "/hosts/" + hostname
        guard okdiskIsDirectory(hostPath) else { return [] }
        var result: [StoredFolderDir] = []
        for folderID in try FileManager.default.contentsOfDirectory(atPath: hostPath).sorted() {
            let folderPath = hostPath + "/" + folderID
            guard okdiskIsDirectory(folderPath) else { continue }
            result.append(StoredFolderDir(folderID: folderID, folderPath: folderPath, treePath: folderPath + "/tree", hostPath: hostPath))
        }
        return result
    }

    private func removeDirectoryIfEmpty(_ path: String) throws {
        guard okdiskIsDirectory(path) else { return }
        let contents = try FileManager.default.contentsOfDirectory(atPath: path)
        guard contents.isEmpty else { return }
        let parent = URL(fileURLWithPath: path).deletingLastPathComponent().path
        try FileManager.default.removeItem(atPath: path)
        okdiskFsyncDirectory(parent)
    }

    // MARK: - Legacy log fallback (rebuild only)

    private struct LegacyMetadataEvent: Codable {
        var eventType: String?
        var hostname: String?
        var sourcePath: String?
        var folderID: String?
        var replicaCount: Int?
        var excludedPatterns: [String]?

        enum CodingKeys: String, CodingKey {
            case eventType = "event_type"
            case hostname
            case sourcePath = "source_path"
            case folderID = "folder_id"
            case replicaCount = "replica_count"
            case excludedPatterns = "excluded_patterns"
        }
    }

    /// Best-effort recovery of folder configs from a pre-redesign `okdisk.metadata.jsonl` at a
    /// destination root (design §6 legacy fallback). Returns the latest `folder.upsert` per folder.
    private func loadLegacyFolders(destinationRoot: String) -> [String: FolderConfig] {
        let logPath = destinationRoot + "/okdisk.metadata.jsonl"
        guard let text = try? String(contentsOfFile: logPath, encoding: .utf8) else { return [:] }
        var folders: [String: FolderConfig] = [:]
        let decoder = okdiskJSONDecoder()
        for line in text.split(separator: "\n", omittingEmptySubsequences: true) {
            guard let event = try? decoder.decode(LegacyMetadataEvent.self, from: Data(line.utf8)) else { continue }
            guard event.eventType == "folder.upsert",
                  let folderID = event.folderID,
                  let sourcePath = event.sourcePath,
                  let replicaCount = event.replicaCount else { continue }
            folders[folderID] = FolderConfig(
                folderID: folderID,
                hostname: hostname,
                sourcePath: sourcePath,
                replicaCount: replicaCount,
                excludedPatterns: event.excludedPatterns ?? [".DS_Store", ".okdisk/**"],
                removed: false,
                schedule: .disabled
            )
        }
        return folders
    }
}

public func okdiskTreeRoot(destinationRoot: String, hostname: String, folderID: String) -> String {
    okdiskCanonicalExistingPath(destinationRoot) + "/data/hosts/\(hostname.lowercased())/\(folderID)/tree"
}
