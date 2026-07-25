import Foundation

struct LoadedState {
    var config: DestinationConfig
    var connected: [DestinationContext]
    var statuses: [DestinationStatus]
    var conflicts: [DestinationStateConflict]
    var reference: DestinationContext?
    var folders: [String: FolderConfig]

    var activeFolders: [FolderConfig] {
        folders.values.filter { !$0.removed }.sorted { $0.folderID < $1.folderID }
    }

    var maxLatestSyncRunSeq: Int {
        connected.map { $0.replay.latestSyncRunSeq }.max() ?? 0
    }

    func requireNoConflicts() throws {
        if !conflicts.isEmpty { throw OKDiskError.conflictsBlocked(conflicts) }
    }
}

private struct TreeReference: Hashable {
    var hostname: String
    var folderID: String

    init(hostname: String, folderID: String) {
        self.hostname = hostname.lowercased()
        self.folderID = folderID
    }
}

private struct StoredTreeCandidate {
    var reference: TreeReference
    var hostPath: String
    var folderPath: String
    var treePath: String
}

public final class OKDiskEngine {
    public let configStore: DestinationConfigStore
    public let hostname: String

    public init(configPath: String? = nil, hostname: String = okdiskCurrentHostname(), environment: OKDiskEnvironment = .development) {
        self.configStore = DestinationConfigStore(configPath: configPath, environment: environment)
        self.hostname = hostname.lowercased().trimmingCharacters(in: .whitespacesAndNewlines)
    }

    public func getStatus(activeOperationID: String? = nil) -> ServiceStatus {
        do {
            let state = try loadState()
            // A configured destination that is not currently connected (e.g. its volume was
            // unmounted) is reported as `.offline` in `statuses` but is absent from `connected`.
            // That gap means a backup target is missing, so the global status must escalate to
            // `attention_needed` (the design's "destination missing" state) — otherwise the menu
            // bar would misleadingly read "Idle" while no backup destination is reachable.
            let missingDestinations = state.connected.count < state.statuses.count
            let needsAttention = !state.conflicts.isEmpty || missingDestinations
            let statusState = needsAttention ? "attention_needed" : "idle"
            let detail: String
            if activeOperationID != nil {
                detail = "Operation running"
            } else if !state.conflicts.isEmpty {
                detail = "Destination logs require reconciliation"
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
                activeOperationID: activeOperationID,
                conflicts: state.conflicts
            )
        } catch {
            return ServiceStatus(
                state: "attention_needed",
                detail: error.localizedDescription,
                destinationCount: 0,
                onlineDestinationCount: 0,
                folderCount: 0,
                activeOperationID: activeOperationID,
                conflicts: []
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
    /// backup time. The last backup time is derived from the reference destination's replayed
    /// `sync_run.end` records (the most recent `emitted_at_utc` per folder) — it is never persisted
    /// in folder config, so destination logs cannot diverge because of it.
    public func folderScheduleInfo() throws -> [FolderScheduleInfo] {
        let state = try loadState()
        var lastBackupByFolder: [String: String] = [:]
        if let reference = state.reference {
            for run in reference.replay.completedRuns {
                if let existing = lastBackupByFolder[run.folderID] {
                    // ISO-8601 UTC strings compare lexicographically as chronologically.
                    if run.emittedAtUTC > existing { lastBackupByFolder[run.folderID] = run.emittedAtUTC }
                } else {
                    lastBackupByFolder[run.folderID] = run.emittedAtUTC
                }
            }
        }
        return state.activeFolders.map { folder in
            FolderScheduleInfo(
                folderID: folder.folderID,
                sourcePath: folder.sourcePath,
                schedule: folder.schedule,
                lastBackupAtUTC: lastBackupByFolder[folder.folderID]
            )
        }
    }

    public func getStateConflicts() throws -> [DestinationStateConflict] {
        try loadState().conflicts
    }

    public func attachDestination(_ request: AttachDestinationRequest) throws -> DestinationStatus {
        let state = try loadState()
        try state.requireNoConflicts()
        // Reject a destination that overlaps any registered source folder BEFORE initializing the
        // store, so we never write OKDisk files inside a folder that is itself being backed up
        // (which would make backups recurse into their own replica tree).
        let canonicalDestinationRoot = okdiskCanonicalPathAllowingMissing(request.rootPath)
        for folder in state.activeFolders {
            if okdiskPathsOverlap(canonicalDestinationRoot, folder.sourcePath) {
                throw OKDiskError.sourceDestinationOverlap("Destination \(canonicalDestinationRoot) overlaps source folder \(folder.sourcePath)")
            }
        }
        // Serialize store initialization on the new destination root so two processes can't race to
        // create its identity/log files.
        let lock = FileLock(path: canonicalDestinationRoot + "/.okdisk.lock")
        try lock.lock()
        defer { lock.unlock() }
        let context = try DestinationStore.initialize(rootPath: request.rootPath, hostname: hostname)
        _ = try configStore.addRoot(context.canonicalRootPath)
        return try loadState().statuses.first { $0.canonicalRootPath == context.canonicalRootPath } ?? context.status
    }

    public func removeDestination(rootPath: String) throws {
        try configStore.removeRoot(rootPath)
    }

    public func addFolder(_ request: AddFolderRequest) throws -> FolderConfig {
        let state = try loadState()
        try state.requireNoConflicts()
        guard !state.connected.isEmpty else { throw OKDiskError.noDestinations }
        guard request.replicaCount > 0 else { throw OKDiskError.insufficientReplicas(required: request.replicaCount, available: state.connected.count) }
        guard state.connected.count >= request.replicaCount else {
            throw OKDiskError.insufficientReplicas(required: request.replicaCount, available: state.connected.count)
        }
        if let scheduleError = request.schedule.validationError {
            throw OKDiskError.invalidConfig(scheduleError)
        }
        let sourcePath = okdiskCanonicalExistingPath(request.sourcePath)
        guard okdiskIsDirectory(sourcePath) else { throw OKDiskError.sourceUnavailable(request.sourcePath) }
        // A source folder must never overlap a destination root in either direction. Mirroring a
        // source that contains a destination's `data/`/`tmp/` (or a destination placed inside a
        // source) would make backups recurse into their own replica tree and grow without bound.
        for destinationRoot in state.config.destinationRoots {
            let canonicalDestinationRoot = okdiskCanonicalExistingPath(destinationRoot)
            if okdiskPathsOverlap(sourcePath, canonicalDestinationRoot) {
                throw OKDiskError.sourceDestinationOverlap("Source folder \(sourcePath) overlaps destination \(canonicalDestinationRoot)")
            }
        }
        let folderID = okdiskFolderID(hostname: hostname, sourcePath: sourcePath)
        let replicaStoreIDs = try chooseRandomReplicaStoreIDs(
            replicaCount: request.replicaCount,
            connected: state.connected
        )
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
        let event = MetadataEvent(
            eventType: MetadataEventType.folderUpsert,
            hostname: folder.hostname,
            sourcePath: folder.sourcePath,
            folderID: folder.folderID,
            replicaCount: folder.replicaCount,
            replicaStoreIDs: folder.replicaStoreIDs,
            excludedPatterns: folder.excludedPatterns,
            schedule: folder.schedule
        )
        try withConnectedLocks(state) {
            try MetadataLog.append(event, to: state.connected)
        }
        return folder
    }

    public func updateFolder(_ request: UpdateFolderRequest) throws -> FolderConfig {
        let state = try loadState()
        try state.requireNoConflicts()
        guard var folder = state.folders[request.folderID], !folder.removed else { throw OKDiskError.folderNotFound(request.folderID) }
        if let replicaCount = request.replicaCount {
            guard replicaCount > 0, replicaCount <= state.connected.count else {
                throw OKDiskError.insufficientReplicas(required: replicaCount, available: state.connected.count)
            }
            folder.replicaStoreIDs = try chooseRandomReplicaStoreIDs(
                replicaCount: replicaCount,
                connected: state.connected
            )
            folder.replicaCount = replicaCount
        }
        if let excluded = request.excludedPatterns { folder.excludedPatterns = excluded }
        if let schedule = request.schedule {
            if let scheduleError = schedule.validationError {
                throw OKDiskError.invalidConfig(scheduleError)
            }
            folder.schedule = schedule
        }
        let event = MetadataEvent(
            eventType: MetadataEventType.folderUpsert,
            hostname: folder.hostname,
            sourcePath: folder.sourcePath,
            folderID: folder.folderID,
            replicaCount: folder.replicaCount,
            replicaStoreIDs: folder.replicaStoreIDs,
            excludedPatterns: folder.excludedPatterns,
            schedule: folder.schedule
        )
        try withConnectedLocks(state) {
            try MetadataLog.append(event, to: state.connected)
        }
        return folder
    }

    public func removeFolder(folderID: String) throws {
        let state = try loadState()
        try state.requireNoConflicts()
        guard let folder = state.folders[folderID] else { throw OKDiskError.folderNotFound(folderID) }
        let event = MetadataEvent(
            eventType: MetadataEventType.folderRemove,
            hostname: folder.hostname,
            sourcePath: folder.sourcePath,
            folderID: folder.folderID
        )
        try withConnectedLocks(state) {
            try MetadataLog.append(event, to: state.connected)
        }
    }

    public func backup(_ request: BackupRequest = BackupRequest(), progress: ProgressReporter? = nil) throws -> OperationSummary {
        let state = try loadState()
        try state.requireNoConflicts()
        guard !state.connected.isEmpty else { throw OKDiskError.noDestinations }
        let folders = try foldersForMutation(state: state, folderID: request.folderID)
        let fault = FaultController(fault: request.fault)
        var summary = OperationSummary()
        var nextSeq = state.maxLatestSyncRunSeq

        // Walk each source once up front to size the job (files × replica destinations) and reuse the
        // snapshot for mirroring. This keeps progress totals accurate and avoids a second directory
        // walk over potentially large folders such as a music library.
        progress?.setPhase("Scanning")
        var planned: [(folder: FolderConfig, replicas: [DestinationContext], snapshot: Snapshot)] = []
        var totalFiles = 0
        var totalBytes: Int64 = 0
        for folder in folders {
            guard okdiskIsDirectory(folder.sourcePath) else { throw OKDiskError.sourceUnavailable(folder.sourcePath) }
            let replicas = try selectedReplicas(for: folder, from: state.connected)
            let snapshot = try FileMirror.snapshotSource(rootPath: folder.sourcePath, excludedPatterns: folder.excludedPatterns)
            totalFiles += snapshot.fileCount * replicas.count
            totalBytes += snapshot.totalBytes * Int64(replicas.count)
            planned.append((folder, replicas, snapshot))
        }
        progress?.setTotals(files: totalFiles, bytes: totalBytes)

        try withConnectedLocks(state) {
        for item in planned {
            let folder = item.folder
            let replicas = item.replicas
            nextSeq += 1
            let syncRunID = UUID().uuidString
            let start = MetadataEvent(
                eventType: MetadataEventType.syncRunStart,
                syncRunID: syncRunID,
                syncRunSeq: nextSeq,
                hostname: folder.hostname,
                sourcePath: folder.sourcePath,
                folderID: folder.folderID,
                trigger: "manual"
            )
            try MetadataLog.append(start, to: state.connected)
            try fault.afterSyncStart()

            var folderSummary = BackupRunSummary()
            progress?.setPhase("Backing up \(URL(fileURLWithPath: folder.sourcePath).lastPathComponent)")
            for destination in replicas {
                let mirror = try FileMirror.mirrorSource(
                    sourceRoot: folder.sourcePath,
                    treeRoot: destination.treeRoot(for: folder),
                    tmpRoot: destination.tmpRootPath,
                    syncRunID: syncRunID,
                    excludedPatterns: folder.excludedPatterns,
                    fault: fault,
                    sourceSnapshot: item.snapshot,
                    progress: progress,
                    useFastPath: !request.deep
                )
                folderSummary.add(mirror)
            }
            try fault.beforeSyncEnd()
            let end = MetadataEvent(
                eventType: MetadataEventType.syncRunEnd,
                syncRunID: syncRunID,
                syncRunSeq: nextSeq,
                hostname: folder.hostname,
                sourcePath: folder.sourcePath,
                folderID: folder.folderID,
                summary: folderSummary
            )
            try MetadataLog.append(end, to: state.connected)
            summary.addBackup(folderSummary)
        }
        }

        progress?.setPhase("Completed")
        summary.message = "Backup completed"
        return summary
    }

    public func restore(_ request: RestoreRequest) throws -> OperationSummary {
        let state = try loadState()
        try state.requireNoConflicts()
        guard let folder = state.folders[request.folderID], !folder.removed else { throw OKDiskError.folderNotFound(request.folderID) }
        let replicas = try selectedReplicas(for: folder, from: state.connected)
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

    public func verify(_ request: VerifyRequest = VerifyRequest(), progress: ProgressReporter? = nil) throws -> VerifyReport {
        let state = try loadState()
        var report = VerifyReport(deep: request.deep)
        for conflict in state.conflicts {
            report.issues.append(VerificationIssue(kind: "conflict", destinationRoot: conflict.rootPath, message: conflict.message))
        }
        for status in state.statuses where status.state == .offline {
            report.issues.append(VerificationIssue(kind: "offline", destinationRoot: status.rootPath, message: status.message ?? "Destination offline"))
        }
        let folders = try foldersForRead(state: state, folderID: request.folderID)
        report.checkedFolders = folders.count

        // A resolved deep-verify unit: the expected tree plus every replica it must be compared against.
        struct DeepTask {
            let folder: FolderConfig
            let replicas: [DestinationContext]
            let expectedRoot: String
            let expected: Snapshot
        }

        // Quick verify is a near-instant directory-existence check; give it a folder-granularity bar.
        if !request.deep {
            progress?.setTotals(files: folders.count, bytes: 0)
        }
        progress?.setPhase("Scanning")

        // Scan pass: resolve replicas and (for deep) snapshot each expected tree once, sizing the job
        // so the expensive content hashing in the verify pass can report accurate live progress.
        var deepTasks: [DeepTask] = []
        var totalFiles = 0
        var totalBytes: Int64 = 0

        for folder in folders {
            let replicas: [DestinationContext]
            do {
                replicas = try selectedReplicas(for: folder, from: state.connected)
            } catch OKDiskError.insufficientReplicas {
                report.issues.append(VerificationIssue(kind: "replica_count", folderID: folder.folderID, sourcePath: folder.sourcePath, message: "Replica count cannot be satisfied"))
                continue
            }
            guard !replicas.isEmpty else {
                report.issues.append(VerificationIssue(kind: "replica_count", folderID: folder.folderID, sourcePath: folder.sourcePath, message: "No online replicas"))
                continue
            }
            if !request.deep {
                for replica in replicas where !okdiskIsDirectory(replica.treeRoot(for: folder)) {
                    report.issues.append(VerificationIssue(kind: "missing_tree", folderID: folder.folderID, sourcePath: folder.sourcePath, destinationRoot: replica.canonicalRootPath, message: "Missing tree mirror"))
                }
                progress?.advanceFile(folder.sourcePath, bytes: 0)
                continue
            }

            let expectedRoot: String
            let expected: Snapshot
            if okdiskIsDirectory(folder.sourcePath) {
                expectedRoot = okdiskCanonicalExistingPath(folder.sourcePath)
                expected = try FileMirror.snapshotSource(rootPath: folder.sourcePath, excludedPatterns: folder.excludedPatterns)
            } else if let referenceReplica = replicas.first(where: { okdiskIsDirectory($0.treeRoot(for: folder)) }) {
                expectedRoot = referenceReplica.treeRoot(for: folder)
                expected = try FileMirror.snapshotTree(rootPath: expectedRoot, excludedPatterns: folder.excludedPatterns)
            } else {
                report.issues.append(VerificationIssue(kind: "missing_tree", folderID: folder.folderID, sourcePath: folder.sourcePath, message: "No source or replica tree available"))
                continue
            }
            // Each replica comparison examines every expected file once.
            totalFiles += expected.fileCount * replicas.count
            totalBytes += expected.totalBytes * Int64(replicas.count)
            deepTasks.append(DeepTask(folder: folder, replicas: replicas, expectedRoot: expectedRoot, expected: expected))
        }

        guard request.deep else { return report }

        progress?.setTotals(files: totalFiles, bytes: totalBytes)
        progress?.setPhase("Verifying")
        for task in deepTasks {
            report.checkedFiles += task.expected.fileCount
            for replica in task.replicas {
                let actualRoot = replica.treeRoot(for: task.folder)
                guard okdiskIsDirectory(actualRoot) else {
                    report.issues.append(VerificationIssue(kind: "missing_tree", folderID: task.folder.folderID, sourcePath: task.folder.sourcePath, destinationRoot: replica.canonicalRootPath, message: "Missing tree mirror"))
                    continue
                }
                let actual = try FileMirror.snapshotTree(rootPath: actualRoot, excludedPatterns: task.folder.excludedPatterns)
                report.issues += try FileMirror.compare(
                    expectedRoot: task.expectedRoot,
                    expected: task.expected,
                    actualRoot: actualRoot,
                    actual: actual,
                    folderID: task.folder.folderID,
                    sourcePath: task.folder.sourcePath,
                    destinationRoot: replica.canonicalRootPath,
                    progress: progress
                )
            }
        }
        return report
    }

    public func repair(_ request: RepairRequest) throws -> OperationSummary {
        guard request.confirmed else { throw OKDiskError.repairNotConfirmed }
        let state = try loadState()
        try state.requireNoConflicts()
        let folders = try foldersForMutation(state: state, folderID: request.folderID)
        var summary = OperationSummary(message: "Repair completed")
        var changed = false

        try withConnectedLocks(state) {
        for folder in folders {
            let replicas = try selectedReplicas(for: folder, from: state.connected)
            guard let reference = try chooseRepairReference(folder: folder, replicas: replicas) else {
                throw OKDiskError.unrecoverable("No healthy replica available for \(folder.folderID)")
            }
            let referenceTree = reference.treeRoot(for: folder)
            for target in replicas where target.storeID != reference.storeID {
                let targetTree = target.treeRoot(for: folder)
                let matches = (try? FileMirror.snapshotsMatch(referenceTree, targetTree)) ?? false
                guard !matches else { continue }
                let repaired = try FileMirror.mirrorTree(sourceTreeRoot: referenceTree, targetTreeRoot: targetTree, tmpRoot: target.tmpRootPath)
                summary.filesMirrored += repaired.filesMirrored
                summary.filesDeleted += repaired.filesDeleted
                summary.bytesMirrored += repaired.bytesMirrored
                summary.repairedFiles += repaired.filesMirrored + repaired.filesDeleted
                changed = true
            }
        }

        if changed {
            let event = MetadataEvent(
                eventType: MetadataEventType.stateReconcile,
                approvedByUser: true,
                sourceLatestSyncRunID: state.reference?.replay.latestSyncRunID,
                sourceLatestSyncRunSeq: state.reference?.replay.latestSyncRunSeq,
                updatedStoreIDs: state.connected.map { $0.storeID },
                reason: "repair_from_healthy_replica"
            )
            try MetadataLog.append(event, to: state.connected)
        }
        }
        return summary
    }

    public func pruneDestination(_ request: PruneDestinationRequest) throws -> OperationSummary {
        guard request.confirmed else { throw OKDiskError.pruneNotConfirmed }
        let state = try loadState()
        try state.requireNoConflicts()
        guard !state.connected.isEmpty else { throw OKDiskError.noDestinations }

        let targets = try pruneTargets(for: request, state: state)
        var summary = OperationSummary()

        try withConnectedLocks(state) {
        for destination in targets {
            let linkedReferences = activeTreeReferences(for: destination, state: state)
            for candidate in try storedTreeCandidates(in: destination) where !linkedReferences.contains(candidate.reference) {
                let snapshot = try FileMirror.snapshotTree(rootPath: candidate.treePath)
                let deletedFiles = snapshot.nodes.values.filter { $0.kind != .directory }.count
                try okdiskRemoveItemIfExists(candidate.treePath)
                okdiskFsyncDirectory(candidate.folderPath)
                try removeDirectoryIfEmpty(candidate.folderPath)
                try removeDirectoryIfEmpty(candidate.hostPath)
                summary.filesDeleted += deletedFiles
                summary.prunedTrees += 1
            }
        }
        }

        summary.message = summary.prunedTrees == 0
            ? "No unlinked trees to prune"
            : "Pruned \(summary.prunedTrees) unlinked tree(s)"
        return summary
    }

    public func confirmUpdateDestinationsToLatest(_ request: ReconcileRequest) throws -> OperationSummary {
        guard request.confirmed else { throw OKDiskError.reconciliationNotConfirmed }
        let state = try loadState()
        guard !state.conflicts.isEmpty else {
            return OperationSummary(message: "No conflicts to reconcile")
        }
        guard let reference = state.reference else {
            throw OKDiskError.unrecoverable("No healthy reference destination available")
        }
        var updatedStoreIDs: [String] = []
        var summary = OperationSummary(message: "Reconciliation completed")
        try withConnectedLocks(state) {
        let referenceLog = try Data(contentsOf: URL(fileURLWithPath: reference.metadataLogPath))

        for target in state.connected where target.storeID != reference.storeID {
            try okdiskAtomicWrite(referenceLog, to: target.metadataLogPath)
            updatedStoreIDs.append(target.storeID)
            summary.reconciledDestinations += 1

            for folder in reference.replay.folders.values where !folder.removed {
                let replicas = try selectedReplicas(for: folder, from: state.connected)
                guard replicas.contains(where: { $0.storeID == target.storeID }) else { continue }
                guard let sourceReplica = replicas.first(where: { $0.storeID != target.storeID && okdiskIsDirectory($0.treeRoot(for: folder)) }) else { continue }
                let mirrored = try FileMirror.mirrorTree(
                    sourceTreeRoot: sourceReplica.treeRoot(for: folder),
                    targetTreeRoot: target.treeRoot(for: folder),
                    tmpRoot: target.tmpRootPath
                )
                summary.filesMirrored += mirrored.filesMirrored
                summary.filesDeleted += mirrored.filesDeleted
                summary.bytesMirrored += mirrored.bytesMirrored
            }
        }

        let reconcile = MetadataEvent(
            eventType: MetadataEventType.stateReconcile,
            approvedByUser: true,
            sourceLatestSyncRunID: reference.replay.latestSyncRunID,
            sourceLatestSyncRunSeq: reference.replay.latestSyncRunSeq,
            updatedStoreIDs: updatedStoreIDs,
            reason: "connected_logs_mismatched"
        )
        try MetadataLog.append(reconcile, to: state.connected)
        }
        return summary
    }

    /// Manually compacts destination metadata logs (design §12). Compaction is destination-local
    /// maintenance: it rewrites each target log to drop superseded folder events, all
    /// `sync_run.start` records, and `sync_run.end` records beyond the recent keep-window, while
    /// preserving the latest folder state, the latest completed run, and ALL reconcile records.
    /// Because the conflict-detection signature is preserved exactly, compacted destinations still
    /// agree with not-yet-compacted ones (no false conflicts). Requires no active conflicts.
    public func compactMetadataLog(_ request: CompactRequest) throws -> OperationSummary {
        guard request.confirmed else { throw OKDiskError.compactionNotConfirmed }
        let state = try loadState()
        try state.requireNoConflicts()
        guard !state.connected.isEmpty else { throw OKDiskError.noDestinations }
        let targets = try compactTargets(for: request, state: state)
        var summary = OperationSummary()

        for destination in targets {
            // Hold this destination's lock across the whole read-compact-replace cycle.
            let lock = FileLock(path: destination.lockPath)
            try lock.lock()
            defer { lock.unlock() }

            let before = try MetadataLog.replay(path: destination.metadataLogPath)
            let beforeSize = okdiskFileSize(destination.metadataLogPath)
            let retained = MetadataLog.compactedEvents(from: before.events)
            let compactedData = try MetadataLog.encodeEvents(retained)

            // Write the design's named temp file (fsync via atomic write), then atomically rename it
            // over the live log so a crash can never leave a half-written log.
            try okdiskAtomicWrite(compactedData, to: destination.metadataCompactTmpPath)
            if rename(destination.metadataCompactTmpPath, destination.metadataLogPath) != 0 {
                let err = errno
                throw POSIXError(POSIXErrorCode(rawValue: err) ?? .EIO)
            }
            okdiskFsyncDirectory(destination.canonicalRootPath)

            // Safety gate: compaction must not change the replay signature (design §12). If it ever
            // does, surface an unrecoverable error rather than risk fabricating conflicts.
            let after = try MetadataLog.replay(path: destination.metadataLogPath)
            guard after.signature == before.signature else {
                throw OKDiskError.unrecoverable("Compaction changed the replay signature for destination \(destination.storeID)")
            }
            let afterSize = okdiskFileSize(destination.metadataLogPath)
            summary.compactedDestinations += 1
            summary.metadataEventsRemoved += max(0, before.events.count - after.events.count)
            summary.metadataBytesReclaimed += max(0, beforeSize - afterSize)
        }

        summary.message = summary.compactedDestinations == 0
            ? "No destinations to compact"
            : "Compacted \(summary.compactedDestinations) destination log(s), removed \(summary.metadataEventsRemoved) event(s)"
        return summary
    }

    /// Per-destination metadata log health metrics, including a coarse "needs compaction" verdict.
    public func metadataLogStats(destinationRootPath: String? = nil) throws -> [MetadataLogStats] {
        let state = try loadState()
        let targets: [DestinationContext]
        if let rawPath = destinationRootPath?.trimmingCharacters(in: .whitespacesAndNewlines), !rawPath.isEmpty {
            let canonical = okdiskCanonicalExistingPath(rawPath)
            targets = state.connected.filter { $0.canonicalRootPath == canonical || okdiskCanonicalExistingPath($0.configuredRootPath) == canonical }
        } else {
            targets = state.connected
        }

        return targets.map { destination in
            let replay = destination.replay
            let events = replay.events
            var folderUpsert = 0, folderRemove = 0, syncStart = 0, syncEnd = 0, reconcile = 0
            for event in events {
                switch event.eventType {
                case MetadataEventType.folderUpsert: folderUpsert += 1
                case MetadataEventType.folderRemove: folderRemove += 1
                case MetadataEventType.syncRunStart: syncStart += 1
                case MetadataEventType.syncRunEnd: syncEnd += 1
                case MetadataEventType.stateReconcile: reconcile += 1
                default: break
                }
            }
            let retained = MetadataLog.compactedEvents(from: events)
            let estimatedCompactedBytes = Int64((try? MetadataLog.encodeEvents(retained))?.count ?? 0)
            let logFileSize = okdiskFileSize(destination.metadataLogPath)
            let compactableEvents = max(0, events.count - retained.count)
            return MetadataLogStats(
                rootPath: destination.canonicalRootPath,
                storeID: destination.storeID,
                logFileSize: logFileSize,
                totalEvents: events.count,
                folderUpsertCount: folderUpsert,
                folderRemoveCount: folderRemove,
                syncRunStartCount: syncStart,
                syncRunEndCount: syncEnd,
                stateReconcileCount: reconcile,
                corruptLineCount: replay.corruptLineCount,
                partialLastLineSkipped: replay.partialLastLineSkipped,
                danglingSyncRunStarts: MetadataLog.danglingSyncRunStartCount(events),
                compactableEvents: compactableEvents,
                retainedEvents: retained.count,
                compactableBytes: max(0, logFileSize - estimatedCompactedBytes),
                estimatedCompactedBytes: estimatedCompactedBytes,
                recommendation: MetadataLog.compactionRecommendation(totalEvents: events.count, compactableEvents: compactableEvents)
            )
        }
    }

    private func compactTargets(for request: CompactRequest, state: LoadedState) throws -> [DestinationContext] {
        guard let rawPath = request.destinationRootPath?.trimmingCharacters(in: .whitespacesAndNewlines), !rawPath.isEmpty else {
            return state.connected
        }
        let canonical = okdiskCanonicalExistingPath(rawPath)
        guard let destination = state.connected.first(where: { $0.canonicalRootPath == canonical || okdiskCanonicalExistingPath($0.configuredRootPath) == canonical }) else {
            throw OKDiskError.destinationUnavailable(rawPath)
        }
        return [destination]
    }

    func loadState() throws -> LoadedState {
        let config = try configStore.read()
        var connected: [DestinationContext] = []
        var statuses: [DestinationStatus] = []
        var corruptedContexts: [DestinationContext] = []

        for root in config.destinationRoots {
            guard okdiskIsDirectory(root) else {
                statuses.append(DestinationStatus(rootPath: root, state: .offline, message: "Destination path is missing or not a directory"))
                continue
            }
            do {
                let context = try DestinationStore.loadExisting(rootPath: root)
                if context.replay.corruptLineCount > 0 {
                    corruptedContexts.append(context)
                }
                connected.append(context)
                statuses.append(context.status)
            } catch {
                statuses.append(DestinationStatus(rootPath: root, canonicalRootPath: okdiskCanonicalExistingPath(root), state: .corrupted, message: error.localizedDescription))
            }
        }

        let valid = connected.filter { $0.replay.corruptLineCount == 0 }
        var reference = valid.sorted(by: referenceSort).last
        var conflicts: [DestinationStateConflict] = []
        var stateByStoreID: [String: DestinationState] = [:]
        var messageByStoreID: [String: String] = [:]

        for context in corruptedContexts {
            stateByStoreID[context.storeID] = .corrupted
            messageByStoreID[context.storeID] = "Destination metadata log has \(context.replay.corruptLineCount) corrupt record(s)"
            conflicts.append(DestinationStateConflict(
                rootPath: context.canonicalRootPath,
                storeID: context.storeID,
                state: .corrupted,
                message: messageByStoreID[context.storeID]!,
                latestSyncRunSeq: context.replay.latestSyncRunSeq,
                referenceStoreID: reference?.storeID
            ))
        }

        if let ref = reference {
            for context in valid {
                if context.storeID == ref.storeID {
                    stateByStoreID[context.storeID] = .healthy
                    continue
                }
                if context.replay.signature == ref.replay.signature {
                    stateByStoreID[context.storeID] = .healthy
                    continue
                }
                let kind: DestinationState = context.replay.latestSyncRunSeq < ref.replay.latestSyncRunSeq || context.replay.events.count < ref.replay.events.count ? .stale : .diverged
                let message = kind == .stale
                    ? "Destination is behind the latest healthy log"
                    : "Destination log diverged from the latest healthy log"
                stateByStoreID[context.storeID] = kind
                messageByStoreID[context.storeID] = message
                conflicts.append(DestinationStateConflict(
                    rootPath: context.canonicalRootPath,
                    storeID: context.storeID,
                    state: kind,
                    message: message,
                    latestSyncRunSeq: context.replay.latestSyncRunSeq,
                    referenceStoreID: ref.storeID
                ))
            }
        } else if !connected.isEmpty {
            for context in connected {
                let message = "No healthy destination log is available"
                stateByStoreID[context.storeID] = .corrupted
                messageByStoreID[context.storeID] = message
                conflicts.append(DestinationStateConflict(
                    rootPath: context.canonicalRootPath,
                    storeID: context.storeID,
                    state: .corrupted,
                    message: message,
                    latestSyncRunSeq: context.replay.latestSyncRunSeq,
                    referenceStoreID: nil
                ))
            }
        }

        for index in statuses.indices {
            guard let storeID = statuses[index].storeID, let state = stateByStoreID[storeID] else { continue }
            statuses[index].state = state
            if let message = messageByStoreID[storeID] { statuses[index].message = message }
        }
        for index in connected.indices {
            let storeID = connected[index].storeID
            if let state = stateByStoreID[storeID] { connected[index].status.state = state }
            if let message = messageByStoreID[storeID] { connected[index].status.message = message }
        }

        if reference == nil, let firstValid = valid.first { reference = firstValid }
        let folders = reference?.replay.folders ?? [:]
        return LoadedState(config: config, connected: connected, statuses: statuses, conflicts: conflicts, reference: reference, folders: folders)
    }

    /// Runs `body` while holding exclusive `.okdisk.lock` locks on every connected destination
    /// (design §7/§199). This serializes metadata and payload mutations across processes (e.g. the
    /// menu-bar app and `okdiskctl`). Locks are acquired in a deterministic order inside
    /// `DestinationLockScope` to avoid deadlocks, and released when the scope ends.
    private func withConnectedLocks<T>(_ state: LoadedState, _ body: () throws -> T) throws -> T {
        let scope = try DestinationLockScope(lockPaths: state.connected.map { $0.lockPath })
        defer { scope.unlock() }
        return try body()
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

    private func pruneTargets(for request: PruneDestinationRequest, state: LoadedState) throws -> [DestinationContext] {
        guard let rawPath = request.destinationRootPath?.trimmingCharacters(in: .whitespacesAndNewlines), !rawPath.isEmpty else {
            return state.connected
        }
        let canonical = okdiskCanonicalExistingPath(rawPath)
        guard let destination = state.connected.first(where: { $0.canonicalRootPath == canonical || okdiskCanonicalExistingPath($0.configuredRootPath) == canonical }) else {
            throw OKDiskError.destinationUnavailable(rawPath)
        }
        return [destination]
    }

    private func activeTreeReferences(for destination: DestinationContext, state: LoadedState) -> Set<TreeReference> {
        var references = Set<TreeReference>()
        for folder in state.activeFolders {
            let storeIDs = replicaStoreIDs(for: folder, from: state.connected)
            if storeIDs.contains(destination.storeID) {
                references.insert(TreeReference(hostname: folder.hostname, folderID: folder.folderID))
            }
        }
        return references
    }

    private func storedTreeCandidates(in destination: DestinationContext) throws -> [StoredTreeCandidate] {
        let hostsRoot = destination.dataRootPath + "/hosts"
        guard okdiskIsDirectory(hostsRoot) else { return [] }
        let fm = FileManager.default
        var candidates: [StoredTreeCandidate] = []

        for hostname in try fm.contentsOfDirectory(atPath: hostsRoot).sorted() {
            let hostPath = hostsRoot + "/" + hostname
            guard okdiskIsDirectory(hostPath) else { continue }
            for folderID in try fm.contentsOfDirectory(atPath: hostPath).sorted() {
                let folderPath = hostPath + "/" + folderID
                guard okdiskIsDirectory(folderPath) else { continue }
                let treePath = folderPath + "/tree"
                guard okdiskIsDirectory(treePath) else { continue }
                candidates.append(StoredTreeCandidate(
                    reference: TreeReference(hostname: hostname, folderID: folderID),
                    hostPath: hostPath,
                    folderPath: folderPath,
                    treePath: treePath
                ))
            }
        }
        return candidates
    }

    private func removeDirectoryIfEmpty(_ path: String) throws {
        guard okdiskIsDirectory(path) else { return }
        let contents = try FileManager.default.contentsOfDirectory(atPath: path)
        guard contents.isEmpty else { return }
        let parent = URL(fileURLWithPath: path).deletingLastPathComponent().path
        try FileManager.default.removeItem(atPath: path)
        okdiskFsyncDirectory(parent)
    }

    private func selectedReplicas(for folder: FolderConfig, from connected: [DestinationContext]) throws -> [DestinationContext] {
        guard folder.replicaCount > 0 else { throw OKDiskError.insufficientReplicas(required: folder.replicaCount, available: connected.count) }
        guard connected.count >= folder.replicaCount else {
            throw OKDiskError.insufficientReplicas(required: folder.replicaCount, available: connected.count)
        }

        let connectedByStoreID = Dictionary(uniqueKeysWithValues: connected.map { ($0.storeID, $0) })
        let storeIDs = replicaStoreIDs(for: folder, from: connected)
        let replicas = storeIDs.compactMap { connectedByStoreID[$0] }
        guard replicas.count >= folder.replicaCount else {
            throw OKDiskError.insufficientReplicas(required: folder.replicaCount, available: replicas.count)
        }
        return Array(replicas.prefix(folder.replicaCount))
    }

    private func replicaStoreIDs(for folder: FolderConfig, from connected: [DestinationContext]) -> [String] {
        if let replicaStoreIDs = folder.replicaStoreIDs, !replicaStoreIDs.isEmpty {
            return Array(uniqueStoreIDs(replicaStoreIDs).prefix(folder.replicaCount))
        }
        return legacyReplicaStoreIDs(for: folder, from: connected)
    }

    private func legacyReplicaStoreIDs(for folder: FolderConfig, from connected: [DestinationContext]) -> [String] {
        Array(connected.prefix(folder.replicaCount)).map(\.storeID)
    }

    private func chooseRandomReplicaStoreIDs(
        replicaCount: Int,
        connected: [DestinationContext]
    ) throws -> [String] {
        guard replicaCount > 0 else { throw OKDiskError.insufficientReplicas(required: replicaCount, available: connected.count) }
        guard connected.count >= replicaCount else {
            throw OKDiskError.insufficientReplicas(required: replicaCount, available: connected.count)
        }

        let selected = connected.shuffled().prefix(replicaCount).map(\.storeID)
        guard selected.count == replicaCount else {
            throw OKDiskError.insufficientReplicas(required: replicaCount, available: selected.count)
        }
        return selected
    }

    private func uniqueStoreIDs(_ storeIDs: [String]) -> [String] {
        var seen = Set<String>()
        var unique: [String] = []
        for storeID in storeIDs where seen.insert(storeID).inserted {
            unique.append(storeID)
        }
        return unique
    }

    private func chooseRepairReference(folder: FolderConfig, replicas: [DestinationContext]) throws -> DestinationContext? {
        if okdiskIsDirectory(folder.sourcePath) {
            for replica in replicas where okdiskIsDirectory(replica.treeRoot(for: folder)) {
                if (try? FileMirror.snapshotMatchesSource(treeRoot: replica.treeRoot(for: folder), sourceRoot: folder.sourcePath, excludedPatterns: folder.excludedPatterns)) == true {
                    return replica
                }
            }
        }
        return replicas
            .filter { okdiskIsDirectory($0.treeRoot(for: folder)) }
            .max { lhs, rhs in
                let lhsCount = (try? FileMirror.snapshotTree(rootPath: lhs.treeRoot(for: folder)).nodes.count) ?? 0
                let rhsCount = (try? FileMirror.snapshotTree(rootPath: rhs.treeRoot(for: folder)).nodes.count) ?? 0
                return lhsCount < rhsCount
            }
    }

    private func referenceSort(_ lhs: DestinationContext, _ rhs: DestinationContext) -> Bool {
        if lhs.replay.latestSyncRunSeq != rhs.replay.latestSyncRunSeq {
            return lhs.replay.latestSyncRunSeq < rhs.replay.latestSyncRunSeq
        }
        // Design §9.4: when destinations tie on sync_run_seq, the one with the most recent
        // `sync_run.end` `emitted_at_utc` wins. `emitted_at_utc` is an ISO-8601 UTC string with a
        // fixed millisecond fraction, so lexicographic order equals chronological order. The
        // `storeID` is only a final deterministic tiebreak when timestamps are identical/absent.
        let lhsEmitted = lhs.replay.latestSyncRunEmittedAtUTC ?? ""
        let rhsEmitted = rhs.replay.latestSyncRunEmittedAtUTC ?? ""
        if lhsEmitted != rhsEmitted {
            return lhsEmitted < rhsEmitted
        }
        return lhs.storeID < rhs.storeID
    }
}

public func okdiskTreeRoot(destinationRoot: String, hostname: String, folderID: String) -> String {
    okdiskCanonicalExistingPath(destinationRoot) + "/data/hosts/\(hostname.lowercased())/\(folderID)/tree"
}
