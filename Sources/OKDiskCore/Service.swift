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

    func startBackup(folderID: String?) async throws -> String
    func startBackup(_ request: BackupRequest) async throws -> String
    func startRestore(_ request: RestoreRequest) async throws -> String
    func startVerification(_ request: VerifyRequest) async throws -> String
    func startRepair(_ request: RepairRequest) async throws -> String
    func startPruneDestination(_ request: PruneDestinationRequest) async throws -> String
    func startCompaction(_ request: CompactRequest) async throws -> String
    func getMetadataLogStats() async throws -> [MetadataLogStats]
    func getStateConflicts() async throws -> [DestinationStateConflict]
    func confirmUpdateDestinationsToLatest(_ request: ReconcileRequest) async throws -> String
    func cancelOperation(_ operationID: String) async throws
    func getOperation(_ operationID: String) async -> OperationStatus?
    /// Live progress for the currently running operation, if any. Reads straight from the engine's
    /// progress sink (not the busy coordinator actor), so it returns immediately mid-backup.
    func getCurrentProgress() async -> OperationProgress?
}

struct OperationPayload {
    var summary: OperationSummary?
    var verifyReport: VerifyReport?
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

    public func getStateConflicts() throws -> [DestinationStateConflict] {
        try engine.getStateConflicts()
    }

    public func getMetadataLogStats() throws -> [MetadataLogStats] {
        try engine.metadataLogStats()
    }

    func runOperation(kind: OperationKind, operationID: String = UUID().uuidString, progress: ProgressReporter? = nil, _ body: () throws -> OperationPayload) throws -> String {
        try ensureNoActiveOperation()
        let id = operationID
        activeOperationID = id
        // Register live-progress reporting only once we own the operation slot. Doing this after
        // ensureNoActiveOperation, inside the actor, means a concurrent caller that is rejected as
        // busy can never overwrite or clear the progress of the operation that is genuinely running.
        activeProgress.set(progress, operationID: id)
        operations[id] = OperationStatus(id: id, kind: kind, state: .running, startedAtUTC: okdiskNowUTC())
        defer { activeProgress.set(nil, operationID: nil) }
        do {
            let payload = try body()
            operations[id]?.state = .succeeded
            operations[id]?.completedAtUTC = okdiskNowUTC()
            operations[id]?.summary = payload.summary
            operations[id]?.verifyReport = payload.verifyReport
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
        // The coordinator registers `reporter` in the shared progress box only after its busy-check
        // passes, so a rejected concurrent caller can never disturb an in-flight backup's progress.
        return try await coordinator.runOperation(kind: .backup, operationID: operationID, progress: reporter) {
            OperationPayload(summary: try engine.backup(request, progress: reporter), verifyReport: nil)
        }
    }

    public func startRestore(_ request: RestoreRequest) async throws -> String {
        try await coordinator.runOperation(kind: .restore) {
            OperationPayload(summary: try engine.restore(request), verifyReport: nil)
        }
    }

    public func startVerification(_ request: VerifyRequest) async throws -> String {
        let operationID = UUID().uuidString
        let reporter = ProgressReporter(operationID: operationID, kind: .verification)
        return try await coordinator.runOperation(kind: .verification, operationID: operationID, progress: reporter) {
            let report = try engine.verify(request, progress: reporter)
            return OperationPayload(
                summary: OperationSummary(verificationIssues: report.issues.count, message: report.isHealthy ? "Verification healthy" : "Verification found issues"),
                verifyReport: report
            )
        }
    }

    public func startRepair(_ request: RepairRequest) async throws -> String {
        try await coordinator.runOperation(kind: .repair) {
            OperationPayload(summary: try engine.repair(request), verifyReport: nil)
        }
    }

    public func startPruneDestination(_ request: PruneDestinationRequest) async throws -> String {
        try await coordinator.runOperation(kind: .prune) {
            OperationPayload(summary: try engine.pruneDestination(request), verifyReport: nil)
        }
    }

    public func startCompaction(_ request: CompactRequest) async throws -> String {
        try await coordinator.runOperation(kind: .compaction) {
            OperationPayload(summary: try engine.compactMetadataLog(request), verifyReport: nil)
        }
    }

    public func getMetadataLogStats() async throws -> [MetadataLogStats] {
        try await coordinator.getMetadataLogStats()
    }

    public func getStateConflicts() async throws -> [DestinationStateConflict] {
        try await coordinator.getStateConflicts()
    }

    public func confirmUpdateDestinationsToLatest(_ request: ReconcileRequest) async throws -> String {
        try await coordinator.runOperation(kind: .reconcile) {
            OperationPayload(summary: try engine.confirmUpdateDestinationsToLatest(request), verifyReport: nil)
        }
    }

    public func cancelOperation(_ operationID: String) async throws {
        try await coordinator.cancelOperation(operationID)
    }

    public func getOperation(_ operationID: String) async -> OperationStatus? {
        var status = await coordinator.getOperation(operationID)
        // Overlay live progress for the active operation. This runs after the actor await (outside
        // the busy coordinator), so a running backup's progress is visible even while it executes.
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
