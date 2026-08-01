import AppKit
import Foundation
import OKDiskCore
import SwiftUI

@MainActor
final class AppModel: ObservableObject {
    @Published var status = ServiceStatus(
        state: "starting",
        detail: "Starting OKDisk engine",
        destinationCount: 0,
        onlineDestinationCount: 0,
        folderCount: 0
    )
    @Published var destinations: [DestinationStatus] = []
    @Published var folders: [FolderConfig] = []
    @Published var folderScheduleInfo: [FolderScheduleInfo] = []
    /// Recent scheduled-backup history per folder (newest first), sourced from the local `runs` table.
    @Published var scheduleLogByFolder: [String: [ScheduledBackupRecord]] = [:]
    @Published var recentOperations: [OperationStatus] = []
    @Published var lastError: String?
    @Published var lastMessage: String?
    @Published var isWorking = false
    @Published var isRefreshing = false
    @Published var workingLabel: String?
    @Published var lastUpdated: Date?
    @Published var currentProgress: OperationProgress?

    let environmentName: String

    /// Model for the Virtual Folders tab. Built from the same engine the service uses, so virtual
    /// folders operate on the identical local database and destinations.
    let virtualFolderModel: VirtualFolderModel

    private let service: OKDiskServiceProtocol
    private let host: EngineHost?
    private var refreshTask: Task<Void, Never>?
    private var isDashboardVisible = false
    private var refreshInFlight = false
    private static let hiddenActivePollNanos: UInt64 = 3_000_000_000
    private static let hiddenIdlePollNanos: UInt64 = 300_000_000_000

    var statusLabel: String {
        if let workingLabel { return workingLabel }
        switch status.state {
        case "idle":
            return "Idle"
        case "operation_running":
            return "Operation Running"
        case "starting":
            return "Starting"
        default:
            // attention_needed means a configured destination is missing or offline.
            return "Destination Missing"
        }
    }

    var detail: String { status.detail }

    var hasWarning: Bool {
        lastError != nil || status.state == "attention_needed" ||
            (status.destinationCount > 0 && status.onlineDestinationCount < status.destinationCount)
    }

    var menuStatusIconName: String {
        if isWorking || status.state == "operation_running" { return "arrow.triangle.2.circlepath" }
        return "externaldrive"
    }

    var iconName: String {
        if isWorking || status.state == "operation_running" { return "arrow.triangle.2.circlepath" }
        if hasWarning { return "externaldrive.badge.exclamationmark" }
        return "externaldrive"
    }

    var canMutate: Bool {
        !isWorking && status.activeOperationID == nil
    }

    var canRunDataOperation: Bool {
        canMutate
    }

    init(service: OKDiskServiceProtocol? = nil, environmentName: String? = nil, startPolling: Bool = true) {
        if let service {
            self.service = service
            self.host = nil
            self.environmentName = environmentName ?? "Preview"
            // The injected-service preview path has no engine; virtual folders degrade gracefully.
            self.virtualFolderModel = VirtualFolderModel(engine: nil)
        } else {
            let rawEnvironment = Bundle.main.object(forInfoDictionaryKey: "OKDiskEnvironment") as? String
            let appEnvironment: OKDiskEnvironment = rawEnvironment == "prod" ? .production : .development
            let host = EngineHost(environment: appEnvironment)
            self.host = host
            self.service = host.service
            self.environmentName = rawEnvironment == "prod" ? "Production" : "Development"
            self.virtualFolderModel = VirtualFolderModel(engine: host.service.engine)
            host.startXPCListener()
            host.startScheduler()
        }

        if startPolling {
            refreshTask = Task { [weak self] in
                while !Task.isCancelled {
                    guard let self else { return }
                    if self.isDashboardVisible {
                        await self.autoRefresh()
                        try? await Task.sleep(nanoseconds: 3_000_000_000)
                    } else {
                        await self.refreshStatusBar()
                        let isActive = self.isWorking || self.status.activeOperationID != nil
                        let idleNanos = isActive ? Self.hiddenActivePollNanos : Self.hiddenIdlePollNanos
                        try? await Task.sleep(nanoseconds: idleNanos)
                    }
                }
            }
        }
    }

    deinit {
        refreshTask?.cancel()
        host?.stopScheduler()
        host?.stopXPCListener()
        // Stop the in-process virtual-folder server and close any client connection.
        let virtualFolders = virtualFolderModel
        Task { @MainActor in await virtualFolders.shutdown() }
    }

    func refresh() async {
        await performRefresh(showSpinner: true)
    }

    func setDashboardVisible(_ visible: Bool) {
        guard isDashboardVisible != visible else { return }
        isDashboardVisible = visible
        if visible {
            Task { await self.refresh() }
        }
    }

    private func autoRefresh() async {
        await performRefresh(showSpinner: false)
    }

    private func performRefresh(showSpinner: Bool) async {
        guard !refreshInFlight else { return }
        refreshInFlight = true
        if showSpinner { isRefreshing = true }
        defer {
            refreshInFlight = false
            if showSpinner { isRefreshing = false }
        }

        var changed = false

        let nextStatus = await service.getStatus()
        changed = assignIfChanged(\.status, nextStatus) || changed

        if nextStatus.activeOperationID != nil {
            let progress = await service.getCurrentProgress()
            changed = assignIfChanged(\.currentProgress, progress) || changed
        } else if !isWorking {
            changed = assignIfChanged(\.currentProgress, nil) || changed
        }

        do {
            let nextDestinations = try await service.listDestinations()
            changed = assignIfChanged(\.destinations, nextDestinations) || changed
        } catch {
            changed = assignIfChanged(\.destinations, []) || changed
            setError(error)
        }

        do {
            let nextFolders = try await service.listFolders()
            changed = assignIfChanged(\.folders, nextFolders) || changed
        } catch {
            changed = assignIfChanged(\.folders, []) || changed
            setError(error)
        }

        do {
            let nextScheduleInfo = try await service.getFolderScheduleInfo()
            changed = assignIfChanged(\.folderScheduleInfo, nextScheduleInfo) || changed
        } catch {
            changed = assignIfChanged(\.folderScheduleInfo, []) || changed
        }

        changed = (await loadScheduleLog()) || changed

        if changed {
            lastUpdated = Date()
        }
    }

    private func refreshStatusBar() async {
        guard !refreshInFlight else { return }
        refreshInFlight = true
        defer { refreshInFlight = false }

        let nextStatus = await service.getStatus()
        assignIfChanged(\.status, nextStatus)

        if nextStatus.activeOperationID != nil {
            let progress = await service.getCurrentProgress()
            assignIfChanged(\.currentProgress, progress)
        } else if !isWorking {
            assignIfChanged(\.currentProgress, nil)
        }
    }

    @discardableResult
    private func assignIfChanged<T: Equatable>(_ keyPath: ReferenceWritableKeyPath<AppModel, T>, _ newValue: T) -> Bool {
        if self[keyPath: keyPath] != newValue {
            self[keyPath: keyPath] = newValue
            return true
        }
        return false
    }

    func clearNotifications() {
        lastError = nil
        lastMessage = nil
    }

    @discardableResult
    func attachDestination(path: String) async -> Bool {
        let trimmed = path.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            lastError = "Choose a destination folder first."
            return false
        }
        return await runMutation("Attaching destination") {
            _ = try await service.attachDestination(AttachDestinationRequest(rootPath: trimmed))
        }
    }

    @discardableResult
    func removeDestination(_ destination: DestinationStatus) async -> Bool {
        guard confirm(
            title: "Remove Destination?",
            message: "OKDisk will forget this destination path, but it will not delete backup data on disk.\n\n\(destination.rootPath)",
            confirmTitle: "Remove"
        ) else { return false }

        return await runMutation("Removing destination") {
            try await service.removeDestination(rootPath: destination.rootPath)
        }
    }

    @discardableResult
    func pruneDestination(_ destination: DestinationStatus) async -> Bool {
        guard destination.state != .offline else {
            lastError = "Destination must be online before pruning."
            return false
        }
        guard confirm(
            title: "Prune Destination?",
            message: "OKDisk will delete backup trees on this destination that are no longer pinned to any source folder replica.\n\nThis cannot be undone.\n\n\(destination.rootPath)",
            confirmTitle: "Prune"
        ) else { return false }

        return await runOperation("Pruning destination") {
            try await service.startPruneDestination(PruneDestinationRequest(destinationRootPath: destination.rootPath, confirmed: true))
        }
    }

    @discardableResult
    func rebuildFromDestinations() async -> Bool {
        guard confirm(
            title: "Rebuild Local Database?",
            message: "OKDisk will reconstruct its folders and replica pins by scanning the folder markers on your attached destinations. Use this after the local database is lost.\n\nFolders from other Macs are left untouched.",
            confirmTitle: "Rebuild"
        ) else { return false }

        return await runOperation("Rebuilding from destinations") {
            try await service.startRebuild(RebuildRequest(confirmed: true))
        }
    }

    @discardableResult
    func addFolder(path: String, replicaCount: Int, excludedPatterns: [String], schedule: BackupSchedule = .disabled) async -> Bool {
        let trimmed = path.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            lastError = "Choose a source folder first."
            return false
        }
        guard replicaCount > 0 else {
            lastError = "Replica count must be at least 1."
            return false
        }

        return await runMutation("Adding folder") {
            _ = try await service.addFolder(AddFolderRequest(
                sourcePath: trimmed,
                replicaCount: replicaCount,
                excludedPatterns: excludedPatterns,
                schedule: schedule
            ))
        }
    }

    @discardableResult
    func updateFolderSchedule(folderID: String, schedule: BackupSchedule) async -> Bool {
        return await runMutation("Updating folder schedule") {
            _ = try await service.updateFolder(UpdateFolderRequest(folderID: folderID, schedule: schedule))
        }
    }

    @discardableResult
    func updateFolderReplica(folderID: String, replicaCount: Int) async -> Bool {
        guard replicaCount > 0 else {
            lastError = "Replica count must be at least 1."
            return false
        }
        return await runMutation("Updating folder") {
            _ = try await service.updateFolder(UpdateFolderRequest(folderID: folderID, replicaCount: replicaCount))
        }
    }

    @discardableResult
    func removeFolder(_ folder: FolderConfig) async -> Bool {
        guard confirm(
            title: "Remove Folder?",
            message: "OKDisk will forget this source folder. Its backup trees are left on disk and can be removed with Prune.\n\n\(folder.sourcePath)",
            confirmTitle: "Remove"
        ) else { return false }

        return await runMutation("Removing folder") {
            try await service.removeFolder(folderID: folder.folderID)
        }
    }

    @discardableResult
    func backupAll(deep: Bool = false) async -> Bool {
        await runOperation(deep ? "Deep backup" : "Backing up") {
            try await service.startBackup(BackupRequest(folderID: nil, deep: deep))
        }
    }

    @discardableResult
    func backup(folderID: String, deep: Bool = false) async -> Bool {
        await runOperation(deep ? "Deep backup" : "Backing up folder") {
            try await service.startBackup(BackupRequest(folderID: folderID, deep: deep))
        }
    }

    /// Verify runs a deep backup that detects and repairs drift in one pass (design §5.5).
    @discardableResult
    func verify(folderID: String? = nil) async -> Bool {
        await runOperation("Verifying") {
            try await service.startVerification(VerifyRequest(folderID: folderID))
        }
    }

    @discardableResult
    func restore(folderID: String, destinationPath: String, scope: RestoreScope, relativePath: String?, overwriteConfirmed: Bool) async -> Bool {
        let output = destinationPath.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !folderID.isEmpty else {
            lastError = "Choose a folder to restore."
            return false
        }
        guard !output.isEmpty else {
            lastError = "Choose a restore destination folder."
            return false
        }

        let cleanRelative = relativePath?.trimmingCharacters(in: CharacterSet(charactersIn: "/").union(.whitespacesAndNewlines))
        if scope != .fullFolder, (cleanRelative ?? "").isEmpty {
            lastError = "Enter a relative path for subfolder or single-file restore."
            return false
        }

        return await runOperation("Restoring") {
            try await service.startRestore(RestoreRequest(
                folderID: folderID,
                destinationPath: output,
                scope: scope,
                relativePath: scope == .fullFolder ? nil : cleanRelative,
                overwriteConfirmed: overwriteConfirmed
            ))
        }
    }

    /// Scheduler-facing info for a specific folder, if available.
    func scheduleInfo(for folderID: String) -> FolderScheduleInfo? {
        folderScheduleInfo.first { $0.folderID == folderID }
    }

    /// Recent scheduled-backup history for a specific folder (newest first), for the folder UI.
    func scheduleLog(for folderID: String) -> [ScheduledBackupRecord] {
        scheduleLogByFolder[folderID] ?? []
    }

    @discardableResult
    private func loadScheduleLog() async -> Bool {
        let records = await service.getRecentScheduledBackups(limit: 200)
        let grouped = Self.groupScheduleLog(records, perFolder: 5)
        return assignIfChanged(\.scheduleLogByFolder, grouped)
    }

    static func groupScheduleLog(_ records: [ScheduledBackupRecord], perFolder: Int) -> [String: [ScheduledBackupRecord]] {
        var grouped: [String: [ScheduledBackupRecord]] = [:]
        for record in records {
            grouped[record.folderID, default: []].append(record)
        }
        for key in grouped.keys {
            grouped[key] = Array(grouped[key]!.prefix(perFolder))
        }
        return grouped
    }

    private func runMutation(_ label: String, body: () async throws -> Void) async -> Bool {
        guard canMutate else {
            lastError = "Another OKDisk operation is already running."
            return false
        }
        isWorking = true
        workingLabel = label
        lastError = nil
        lastMessage = "\(label)…"
        defer {
            isWorking = false
            workingLabel = nil
        }

        do {
            try await body()
            lastMessage = "\(label) completed."
            await refresh()
            return true
        } catch {
            setError(error)
            await refresh()
            return false
        }
    }

    private func runOperation(_ label: String, body: () async throws -> String) async -> Bool {
        guard canMutate else {
            lastError = "Another OKDisk operation is already running."
            return false
        }
        isWorking = true
        workingLabel = label
        lastError = nil
        lastMessage = "\(label)…"
        currentProgress = nil

        let pollTask = Task { @MainActor [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                self.currentProgress = await self.service.getCurrentProgress()
                try? await Task.sleep(nanoseconds: 300_000_000)
            }
        }
        defer {
            pollTask.cancel()
            currentProgress = nil
            isWorking = false
            workingLabel = nil
        }

        do {
            let operationID = try await body()
            if let operation = await service.getOperation(operationID) {
                upsertOperation(operation)
                lastMessage = completionMessage(for: operation)
            } else {
                lastMessage = "\(label) completed."
            }
            await refresh()
            return true
        } catch {
            setError(error)
            await refresh()
            return false
        }
    }

    private func upsertOperation(_ operation: OperationStatus) {
        if let index = recentOperations.firstIndex(where: { $0.id == operation.id }) {
            recentOperations[index] = operation
        } else {
            recentOperations.insert(operation, at: 0)
        }
        if recentOperations.count > 25 {
            recentOperations.removeLast(recentOperations.count - 25)
        }
    }

    private func completionMessage(for operation: OperationStatus) -> String {
        let title = operation.kind.rawValue.capitalized
        if let errorMessage = operation.errorMessage, !errorMessage.isEmpty {
            return "\(title) failed: \(errorMessage)"
        }
        if let message = operation.summary?.message, !message.isEmpty {
            return message
        }
        switch operation.state {
        case .succeeded: return "\(title) completed."
        case .failed: return "\(title) failed."
        case .running: return "\(title) is running."
        }
    }

    private func setError(_ error: Error) {
        lastError = error.localizedDescription
        lastMessage = nil
    }

    private func confirm(title: String, message: String, confirmTitle: String) -> Bool {
        NSApplication.shared.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.messageText = title
        alert.informativeText = message
        alert.alertStyle = .warning
        alert.addButton(withTitle: confirmTitle)
        alert.addButton(withTitle: "Cancel")
        return alert.runModal() == .alertFirstButtonReturn
    }
}

enum DirectoryPicker {
    @MainActor
    static func pickDirectory(title: String, message: String? = nil, prompt: String = "Choose") -> String? {
        NSApplication.shared.activate(ignoringOtherApps: true)
        let panel = NSOpenPanel()
        panel.title = title
        panel.message = message ?? ""
        panel.prompt = prompt
        panel.canChooseFiles = false
        panel.canChooseDirectories = true
        panel.allowsMultipleSelection = false
        panel.canCreateDirectories = true
        return panel.runModal() == .OK ? panel.url?.path : nil
    }
}

enum OKDiskAX {
    static let menuIcon = "okdisk.menu.icon"
    static let menuBackupNow = "okdisk.menu.backupNow"
    static let menuDeepBackup = "okdisk.menu.deepBackup"
    static let menuVerify = "okdisk.menu.verify"
    static let menuDashboard = "okdisk.menu.dashboard"
    static let menuDestinations = "okdisk.menu.destinations"
    static let menuFolders = "okdisk.menu.folders"
    static let menuRestore = "okdisk.menu.restore"
    static let menuActivity = "okdisk.menu.activity"
    static let dashboardTabs = "okdisk.dashboard.tabs"
    static let statusLabel = "okdisk.status.label"
    static let statusDetail = "okdisk.status.detail"
    static let refreshButton = "okdisk.refresh"
    static let addDestination = "okdisk.destinations.add"
    static let destinationList = "okdisk.destinations.list"
    static let pruneDestination = "okdisk.destinations.prune"
    static let rebuildDatabase = "okdisk.destinations.rebuild"
    static let addFolder = "okdisk.folders.add"
    static let folderList = "okdisk.folders.list"
    static let folderScheduleSave = "okdisk.folders.schedule.save"
    static let folderScheduleLog = "okdisk.folders.schedule.log"
    static let restoreRun = "okdisk.restore.run"
    static let activityList = "okdisk.activity.list"
    static let backupProgress = "okdisk.backup.progress"
    static let vfolderList = "okdisk.vfolders.list"
    static let vfolderAdd = "okdisk.vfolders.add"
    static let vfolderDelete = "okdisk.vfolders.delete"
    static let vfolderLocalMounts = "okdisk.vfolders.localMounts"
    static let vfolderOnDemandMounts = "okdisk.vfolders.onDemandMounts"
    static let vfolderServer = "okdisk.vfolders.server"
    static let vfolderRemote = "okdisk.vfolders.remote"
    static let vfolderSyncStatus = "okdisk.vfolders.syncStatus"
    static let clientServerMode = "okdisk.clientServer.mode"
    static let clientServerRemoteFolders = "okdisk.clientServer.remoteFolders"
}

final class PreviewOKDiskService: OKDiskServiceProtocol {
    private var destinations: [DestinationStatus] = [
        DestinationStatus(
            rootPath: "/tmp/okdisk-preview/dest-a",
            canonicalRootPath: "/tmp/okdisk-preview/dest-a",
            storeID: "preview-store-a",
            state: .online,
            isWritable: true
        ),
        DestinationStatus(
            rootPath: "/tmp/okdisk-preview/dest-b",
            canonicalRootPath: "/tmp/okdisk-preview/dest-b",
            storeID: "preview-store-b",
            state: .online,
            isWritable: true
        )
    ]
    private var folders: [FolderConfig] = [
        FolderConfig(folderID: "preview-documents", hostname: "preview-mac", sourcePath: "/Users/me/Documents", replicaCount: 2, schedule: .interval(minutes: 180))
    ]
    private var operations: [String: OperationStatus] = [:]

    func getStatus() async -> ServiceStatus {
        ServiceStatus(
            state: "idle",
            detail: "Preview ready",
            destinationCount: destinations.count,
            onlineDestinationCount: destinations.filter { $0.state != .offline }.count,
            folderCount: folders.count
        )
    }

    func listDestinations() async throws -> [DestinationStatus] { destinations }

    func attachDestination(_ request: AttachDestinationRequest) async throws -> DestinationStatus {
        let destination = DestinationStatus(
            rootPath: request.rootPath,
            canonicalRootPath: request.rootPath,
            storeID: UUID().uuidString,
            state: .online,
            isWritable: true
        )
        destinations.append(destination)
        return destination
    }

    func removeDestination(rootPath: String) async throws {
        destinations.removeAll { $0.rootPath == rootPath }
    }

    func listFolders() async throws -> [FolderConfig] { folders }

    func addFolder(_ request: AddFolderRequest) async throws -> FolderConfig {
        let folder = FolderConfig(
            folderID: "preview-\(UUID().uuidString.prefix(8))",
            hostname: "preview-mac",
            sourcePath: request.sourcePath,
            replicaCount: request.replicaCount,
            excludedPatterns: request.excludedPatterns,
            schedule: request.schedule
        )
        folders.append(folder)
        return folder
    }

    func updateFolder(_ request: UpdateFolderRequest) async throws -> FolderConfig {
        guard let index = folders.firstIndex(where: { $0.folderID == request.folderID }) else {
            throw OKDiskError.folderNotFound(request.folderID)
        }
        if let replicaCount = request.replicaCount { folders[index].replicaCount = replicaCount }
        if let excludedPatterns = request.excludedPatterns { folders[index].excludedPatterns = excludedPatterns }
        if let schedule = request.schedule { folders[index].schedule = schedule }
        return folders[index]
    }

    func getFolderScheduleInfo() async throws -> [FolderScheduleInfo] {
        folders.map { folder in
            FolderScheduleInfo(folderID: folder.folderID, sourcePath: folder.sourcePath, schedule: folder.schedule, lastBackupAtUTC: nil)
        }
    }

    func getRecentScheduledBackups(limit: Int) async -> [ScheduledBackupRecord] {
        let now = Date()
        func utc(_ offset: TimeInterval) -> String { okdiskUTCString(from: now.addingTimeInterval(offset)) }
        return [
            ScheduledBackupRecord(
                id: "preview-3", folderID: "preview-documents", startedAtUTC: utc(-3600), finishedAtUTC: utc(-3595),
                outcome: "succeeded", filesMirrored: 2, bytesMirrored: 2048, message: "Scheduled backup completed"
            ),
            ScheduledBackupRecord(
                id: "preview-2", folderID: "preview-documents", startedAtUTC: utc(-7200), finishedAtUTC: utc(-7190),
                outcome: "failed", message: "Destination offline"
            ),
            ScheduledBackupRecord(
                id: "preview-1", folderID: "preview-documents", startedAtUTC: utc(-10800), finishedAtUTC: utc(-10795),
                outcome: "succeeded", filesMirrored: 4, bytesMirrored: 4096, message: "Scheduled backup completed"
            )
        ]
    }

    func recordScheduledBackupAttempt(folderID: String, outcome: String, message: String?) async {}

    func removeFolder(folderID: String) async throws {
        folders.removeAll { $0.folderID == folderID }
    }

    func startBackup(folderID: String?) async throws -> String {
        try await startBackup(BackupRequest(folderID: folderID))
    }

    func startBackup(_ request: BackupRequest) async throws -> String {
        makeOperation(kind: .backup, summary: OperationSummary(filesMirrored: 4, bytesMirrored: 4096, message: "Preview backup completed"))
    }

    func startRestore(_ request: RestoreRequest) async throws -> String {
        makeOperation(kind: .restore, summary: OperationSummary(filesRestored: 2, bytesRestored: 2048, outputPath: request.destinationPath, message: "Preview restore completed"))
    }

    func startVerification(_ request: VerifyRequest) async throws -> String {
        makeOperation(kind: .verification, summary: OperationSummary(filesMirrored: 0, message: "Preview verification healthy"))
    }

    func startPruneDestination(_ request: PruneDestinationRequest) async throws -> String {
        makeOperation(kind: .prune, summary: OperationSummary(filesDeleted: 2, prunedTrees: 1, message: "Preview prune completed"))
    }

    func startRebuild(_ request: RebuildRequest) async throws -> String {
        makeOperation(kind: .rebuild, summary: OperationSummary(message: "Preview rebuild completed"), rebuildReport: RebuildReport(scannedDestinations: 2, importedFolders: 1, importedPins: 2, message: "Preview rebuild completed"))
    }

    func cancelOperation(_ operationID: String) async throws {}

    func getCurrentProgress() async -> OperationProgress? { nil }

    func getOperation(_ operationID: String) async -> OperationStatus? {
        operations[operationID]
    }

    private func makeOperation(kind: OperationKind, summary: OperationSummary? = nil, rebuildReport: RebuildReport? = nil) -> String {
        let id = UUID().uuidString
        operations[id] = OperationStatus(
            id: id,
            kind: kind,
            state: .succeeded,
            startedAtUTC: nowUTC(),
            completedAtUTC: nowUTC(),
            summary: summary,
            rebuildReport: rebuildReport
        )
        return id
    }

    private func nowUTC() -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return formatter.string(from: Date())
    }
}
