import Foundation

public protocol OKDiskServiceProtocol: AnyObject {
    func getStatus() async -> ServiceStatus
    func listDestinations() async throws -> [DestinationStatus]
    func attachDestination(_ request: AttachDestinationRequest) async throws -> DestinationStatus
    func removeDestination(rootPath: String) async throws

    func listFolders() async throws -> [FolderConfig]
    func addFolder(_ request: AddFolderRequest) async throws -> FolderConfig
    func updateFolder(_ request: UpdateFolderRequest) async throws -> FolderConfig
    func removeFolder(folderID: String) async throws
    /// Per-folder schedule plus last completed backup time, used by the scheduler (and the GUI's
    /// "next run" display). Read-only; does not mutate state.
    func getFolderScheduleInfo() async throws -> [FolderScheduleInfo]
    /// Recent scheduled-backup attempts (newest first) sourced from the `runs` table, for the GUI's
    /// "Recent Scheduled Backups" panel. Read-only; does not mutate state.
    func getRecentScheduledBackups(limit: Int) async -> [ScheduledBackupRecord]
    /// Records a failed/skipped scheduled-backup attempt in the `runs` table. Succeeded scheduled
    /// backups are recorded by the engine itself; the scheduler calls this for the other outcomes so
    /// the scheduled-backup history stays complete in one table.
    func recordScheduledBackupAttempt(folderID: String, outcome: String, message: String?) async

    func startBackup(folderID: String?) async throws -> String
    func startBackup(_ request: BackupRequest) async throws -> String
    func startRestore(_ request: RestoreRequest) async throws -> String
    func startVerification(_ request: VerifyRequest) async throws -> String
    func startPruneDestination(_ request: PruneDestinationRequest) async throws -> String
    func startRebuild(_ request: RebuildRequest) async throws -> String
    func cancelOperation(_ operationID: String) async throws
    func getOperation(_ operationID: String) async -> OperationStatus?
    /// Live progress for the currently running operation, if any.
    func getCurrentProgress() async -> OperationProgress?
}

struct OperationPayload {
    var summary: OperationSummary?
    var rebuildReport: RebuildReport?
}

public actor OperationCoordinator {
    private let engine: OKDiskEngine
    private let activeProgress: ActiveProgressBox
    private var operations: [String: OperationStatus] = [:]
    private var activeOperationID: String?

    init(engine: OKDiskEngine, activeProgress: ActiveProgressBox = ActiveProgressBox()) {
        self.engine = engine
        self.activeProgress = activeProgress
    }

    public func getStatus() -> ServiceStatus {
        engine.getStatus(activeOperationID: activeOperationID)
    }

    public func listDestinations() throws -> [DestinationStatus] {
        try engine.listDestinations()
    }

    public func attachDestination(_ request: AttachDestinationRequest) throws -> DestinationStatus {
        try ensureNoActiveOperation()
        return try engine.attachDestination(request)
    }

    public func removeDestination(rootPath: String) throws {
        try ensureNoActiveOperation()
        try engine.removeDestination(rootPath: rootPath)
    }

    public func listFolders() throws -> [FolderConfig] {
        try engine.listFolders()
    }

    public func getFolderScheduleInfo() throws -> [FolderScheduleInfo] {
        try engine.folderScheduleInfo()
    }

    public func getRecentScheduledBackups(limit: Int) -> [ScheduledBackupRecord] {
        engine.recentScheduledBackups(limit: limit)
    }

    /// Records a failed/skipped scheduled attempt. Deliberately does **not** call
    /// `ensureNoActiveOperation`: a skip happens precisely because another operation holds the slot,
    /// and recording the attempt must never itself throw.
    public func recordScheduledBackupAttempt(folderID: String, outcome: String, message: String?) {
        engine.recordScheduledBackupAttempt(folderID: folderID, outcome: outcome, message: message)
    }

    public func addFolder(_ request: AddFolderRequest) throws -> FolderConfig {
        try ensureNoActiveOperation()
        return try engine.addFolder(request)
    }

    public func updateFolder(_ request: UpdateFolderRequest) throws -> FolderConfig {
        try ensureNoActiveOperation()
        return try engine.updateFolder(request)
    }

    public func removeFolder(folderID: String) throws {
        try ensureNoActiveOperation()
        try engine.removeFolder(folderID: folderID)
    }

    func runOperation(kind: OperationKind, operationID: String = UUID().uuidString, progress: ProgressReporter? = nil, _ body: () throws -> OperationPayload) throws -> String {
        try ensureNoActiveOperation()
        let id = operationID
        activeOperationID = id
        activeProgress.set(progress, operationID: id)
        operations[id] = OperationStatus(id: id, kind: kind, state: .running, startedAtUTC: okdiskNowUTC())
        defer { activeProgress.set(nil, operationID: nil) }
        do {
            let payload = try body()
            operations[id]?.state = .succeeded
            operations[id]?.completedAtUTC = okdiskNowUTC()
            operations[id]?.summary = payload.summary
            operations[id]?.rebuildReport = payload.rebuildReport
            activeOperationID = nil
            return id
        } catch {
            operations[id]?.state = .failed
            operations[id]?.completedAtUTC = okdiskNowUTC()
            operations[id]?.errorMessage = error.localizedDescription
            activeOperationID = nil
            throw error
        }
    }

    public func cancelOperation(_ operationID: String) throws {
        guard activeOperationID == operationID else { return }
        throw OKDiskError.unrecoverable("Cancellation is cooperative and no cancellable operation is currently suspended")
    }

    public func getOperation(_ operationID: String) -> OperationStatus? {
        operations[operationID]
    }

    private func ensureNoActiveOperation() throws {
        if let activeOperationID { throw OKDiskError.operationBusy(activeOperationID) }
    }
}

public final class OKDiskService: OKDiskServiceProtocol {
    public let engine: OKDiskEngine
    public let coordinator: OperationCoordinator
    private let activeProgress: ActiveProgressBox

    public init(configPath: String? = nil, hostname: String = okdiskCurrentHostname(), environment: OKDiskEnvironment = .development) {
        let engine = OKDiskEngine(configPath: configPath, hostname: hostname, environment: environment)
        self.engine = engine
        let activeProgress = ActiveProgressBox()
        self.activeProgress = activeProgress
        self.coordinator = OperationCoordinator(engine: engine, activeProgress: activeProgress)
    }

    public func getStatus() async -> ServiceStatus {
        await coordinator.getStatus()
    }

    public func listDestinations() async throws -> [DestinationStatus] {
        try await coordinator.listDestinations()
    }

    public func attachDestination(_ request: AttachDestinationRequest) async throws -> DestinationStatus {
        try await coordinator.attachDestination(request)
    }

    public func removeDestination(rootPath: String) async throws {
        try await coordinator.removeDestination(rootPath: rootPath)
    }

    public func listFolders() async throws -> [FolderConfig] {
        try await coordinator.listFolders()
    }

    public func getFolderScheduleInfo() async throws -> [FolderScheduleInfo] {
        try await coordinator.getFolderScheduleInfo()
    }

    public func getRecentScheduledBackups(limit: Int = 200) async -> [ScheduledBackupRecord] {
        await coordinator.getRecentScheduledBackups(limit: limit)
    }

    public func recordScheduledBackupAttempt(folderID: String, outcome: String, message: String?) async {
        await coordinator.recordScheduledBackupAttempt(folderID: folderID, outcome: outcome, message: message)
    }

    public func addFolder(_ request: AddFolderRequest) async throws -> FolderConfig {
        try await coordinator.addFolder(request)
    }

    public func updateFolder(_ request: UpdateFolderRequest) async throws -> FolderConfig {
        try await coordinator.updateFolder(request)
    }

    public func removeFolder(folderID: String) async throws {
        try await coordinator.removeFolder(folderID: folderID)
    }

    public func startBackup(folderID: String? = nil) async throws -> String {
        try await startBackup(BackupRequest(folderID: folderID))
    }

    public func startBackup(_ request: BackupRequest) async throws -> String {
        let operationID = UUID().uuidString
        let reporter = ProgressReporter(operationID: operationID, kind: .backup)
        return try await coordinator.runOperation(kind: .backup, operationID: operationID, progress: reporter) {
            OperationPayload(summary: try engine.backup(request, progress: reporter), rebuildReport: nil)
        }
    }

    public func startRestore(_ request: RestoreRequest) async throws -> String {
        try await coordinator.runOperation(kind: .restore) {
            OperationPayload(summary: try engine.restore(request), rebuildReport: nil)
        }
    }

    /// Verify runs a deep backup (design §5.5); its summary reports how much drift was repaired.
    public func startVerification(_ request: VerifyRequest) async throws -> String {
        let operationID = UUID().uuidString
        let reporter = ProgressReporter(operationID: operationID, kind: .verification)
        return try await coordinator.runOperation(kind: .verification, operationID: operationID, progress: reporter) {
            OperationPayload(summary: try engine.verify(request, progress: reporter), rebuildReport: nil)
        }
    }

    public func startPruneDestination(_ request: PruneDestinationRequest) async throws -> String {
        try await coordinator.runOperation(kind: .prune) {
            OperationPayload(summary: try engine.pruneDestination(request), rebuildReport: nil)
        }
    }

    public func startRebuild(_ request: RebuildRequest) async throws -> String {
        try await coordinator.runOperation(kind: .rebuild) {
            let report = try engine.rebuildDatabaseFromDestinations(request)
            return OperationPayload(summary: OperationSummary(message: report.message), rebuildReport: report)
        }
    }

    public func cancelOperation(_ operationID: String) async throws {
        try await coordinator.cancelOperation(operationID)
    }

    public func getOperation(_ operationID: String) async -> OperationStatus? {
        var status = await coordinator.getOperation(operationID)
        if var current = status, let progress = activeProgress.snapshot(forOperationID: operationID) {
            current.progress = progress
            status = current
        }
        return status
    }

    public func getCurrentProgress() async -> OperationProgress? {
        activeProgress.snapshot()
    }
}
