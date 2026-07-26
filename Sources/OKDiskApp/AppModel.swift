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
        folderCount: 0,
        conflicts: []
    )
    @Published var destinations: [DestinationStatus] = []
    @Published var folders: [FolderConfig] = []
    @Published var folderScheduleInfo: [FolderScheduleInfo] = []
    /// Recent scheduled-backup history per folder (newest first), from the local schedule-log DB.
    @Published var scheduleLogByFolder: [String: [ScheduleLogEntry]] = [:]
    @Published var conflicts: [DestinationStateConflict] = []
    @Published var metadataStats: [MetadataLogStats] = []
    @Published var recentOperations: [OperationStatus] = []
    @Published var lastError: String?
    @Published var lastMessage: String?
    @Published var isWorking = false
    @Published var isRefreshing = false
    @Published var workingLabel: String?
    @Published var lastUpdated: Date?
    @Published var currentProgress: OperationProgress?

    let environmentName: String

    private let service: OKDiskServiceProtocol
    private let host: EngineHost?
    private var refreshTask: Task<Void, Never>?
    /// Whether the dashboard window is currently visible. Drives adaptive polling: full refreshes run
    /// only while the window is on screen; otherwise a slow, lightweight status-only poll keeps the
    /// menu-bar icon honest while idle CPU usage stays effectively at zero.
    private var isDashboardVisible = false
    /// Guards against overlapping refresh cycles (a manual refresh and an automatic poll).
    private var refreshInFlight = false
    /// Hidden-window poll cadence while an operation is running: fast enough that the menu-bar icon
    /// tracks a CLI/GUI backup closely.
    private static let hiddenActivePollNanos: UInt64 = 3_000_000_000
    /// Hidden-window poll cadence when fully idle. A status poll still replays every destination's
    /// metadata log, so a slow cadence keeps idle CPU near zero; the icon still catches a newly
    /// started operation or conflict within this window.
    private static let hiddenIdlePollNanos: UInt64 = 300_000_000_000

    var statusLabel: String {
        if let workingLabel { return workingLabel }
        switch status.state {
        case "idle":
            return conflicts.isEmpty ? "Idle" : "Attention Needed"
        case "operation_running":
            return "Operation Running"
        case "starting":
            return "Starting"
        default:
            // attention_needed with no log conflicts means a configured destination is missing or
            // offline (the menu bar's "destination missing" state); log conflicts keep the generic
            // "Attention Needed" wording.
            return conflicts.isEmpty ? "Destination Missing" : "Attention Needed"
        }
    }

    var detail: String { status.detail }

    var hasWarning: Bool {
        lastError != nil || !conflicts.isEmpty || status.state == "attention_needed" ||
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
        canMutate && conflicts.isEmpty
    }

    var canReconcile: Bool {
        canMutate && !conflicts.isEmpty
    }

    init(service: OKDiskServiceProtocol? = nil, environmentName: String? = nil, startPolling: Bool = true) {
        if let service {
            self.service = service
            self.host = nil
            self.environmentName = environmentName ?? "Preview"
        } else {
            let rawEnvironment = Bundle.main.object(forInfoDictionaryKey: "OKDiskEnvironment") as? String
            let appEnvironment: OKDiskEnvironment = rawEnvironment == "prod" ? .production : .development
            let host = EngineHost(environment: appEnvironment)
            self.host = host
            self.service = host.service
            self.environmentName = rawEnvironment == "prod" ? "Production" : "Development"
            host.startXPCListener()
            host.startScheduler()
        }

        if startPolling {
            refreshTask = Task { [weak self] in
                while !Task.isCancelled {
                    guard let self else { return }
                    if self.isDashboardVisible {
                        // Window is on screen: keep the full dashboard state fresh.
                        await self.autoRefresh()
                        try? await Task.sleep(nanoseconds: 3_000_000_000)
                    } else {
                        // Window closed or backgrounded: only touch the cheap status endpoint so the
                        // menu-bar icon still reflects a running operation or a new conflict. The
                        // cadence adapts: fast while an operation is running (so the icon stays
                        // honest), slow when fully idle so CPU usage stays near zero.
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
    }

    /// User-initiated refresh (toolbar button, menu, window open). Shows the spinner.
    func refresh() async {
        await performRefresh(showSpinner: true)
    }

    /// Tells the model whether the dashboard window is visible so polling can adapt. Called from the
    /// window's `onAppear`/`onDisappear` and scene-phase changes. When the window becomes visible an
    /// immediate refresh runs so stale data is never shown.
    func setDashboardVisible(_ visible: Bool) {
        guard isDashboardVisible != visible else { return }
        isDashboardVisible = visible
        if visible {
            Task { await self.refresh() }
        }
    }

    /// Silent full refresh used by the automatic poll while the dashboard is visible. Identical to a
    /// manual refresh except it never touches `isRefreshing`, so the toolbar button does not flicker.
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
        changed = assignIfChanged(\.conflicts, nextStatus.conflicts) || changed

        // Surface live progress for any active operation, including ones started outside the GUI
        // (e.g. by okdiskctl). GUI-triggered operations also poll faster in runOperation().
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

        do {
            let nextStats = try await service.getMetadataLogStats()
            changed = assignIfChanged(\.metadataStats, nextStats) || changed
        } catch {
            changed = assignIfChanged(\.metadataStats, []) || changed
        }

        // Only bump the timestamp (and thus notify observers) when something actually changed, so an
        // idle dashboard does not re-render on every poll cycle.
        if changed {
            lastUpdated = Date()
        }
    }

    /// Cheap status-only poll used while the dashboard window is hidden. Reads just the service
    /// status (a single engine pass) and updates only the menu-bar-relevant state, so idle CPU stays
    /// near zero while the icon still reflects a running operation or a newly detected conflict.
    private func refreshStatusBar() async {
        guard !refreshInFlight else { return }
        refreshInFlight = true
        defer { refreshInFlight = false }

        let nextStatus = await service.getStatus()
        assignIfChanged(\.status, nextStatus)
        assignIfChanged(\.conflicts, nextStatus.conflicts)

        if nextStatus.activeOperationID != nil {
            let progress = await service.getCurrentProgress()
            assignIfChanged(\.currentProgress, progress)
        } else if !isWorking {
            assignIfChanged(\.currentProgress, nil)
        }
    }

    /// Assigns `newValue` to the given `@Published` property only when it differs from the current
    /// value, returning whether a change was made. Skipping no-op writes prevents `objectWillChange`
    /// from firing — and SwiftUI from re-diffing the whole view tree — on every poll cycle.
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
        guard conflicts.isEmpty else {
            lastError = "Resolve destination conflicts before pruning."
            return false
        }
        guard destination.state != .offline else {
            lastError = "Destination must be online before pruning."
            return false
        }
        guard confirm(
            title: "Prune Destination?",
            message: "OKDisk will delete backup tree directories on this destination that are no longer linked to any active source folder replica.\n\nThis cannot be undone.\n\n\(destination.rootPath)",
            confirmTitle: "Prune"
        ) else { return false }

        return await runOperation("Pruning destination") {
            try await service.startPruneDestination(PruneDestinationRequest(destinationRootPath: destination.rootPath, confirmed: true))
        }
    }

    @discardableResult
    func addFolder(path: String, replicaCount: Int, excludedPatterns: [String], schedule: BackupSchedule = .disabled) async -> Bool {
        guard conflicts.isEmpty else {
            lastError = "Resolve destination conflicts before changing folders."
            return false
        }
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
        guard conflicts.isEmpty else {
            lastError = "Resolve destination conflicts before changing folders."
            return false
        }
        return await runMutation("Updating folder schedule") {
            _ = try await service.updateFolder(UpdateFolderRequest(folderID: folderID, schedule: schedule))
        }
    }

    @discardableResult
    func updateFolderReplica(folderID: String, replicaCount: Int) async -> Bool {
        guard conflicts.isEmpty else {
            lastError = "Resolve destination conflicts before changing folders."
            return false
        }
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
        guard conflicts.isEmpty else {
            lastError = "Resolve destination conflicts before changing folders."
            return false
        }
        guard confirm(
            title: "Remove Folder?",
            message: "OKDisk will tombstone this source folder in destination metadata. Backup data is not deleted.\n\n\(folder.sourcePath)",
            confirmTitle: "Remove"
        ) else { return false }

        return await runMutation("Removing folder") {
            try await service.removeFolder(folderID: folder.folderID)
        }
    }

    @discardableResult
    func backupAll(deep: Bool = false) async -> Bool {
        guard conflicts.isEmpty else {
            lastError = "Resolve destination conflicts before running backup."
            return false
        }
        return await runOperation(deep ? "Deep backup" : "Backing up") {
            try await service.startBackup(BackupRequest(folderID: nil, deep: deep))
        }
    }

    @discardableResult
    func backup(folderID: String, deep: Bool = false) async -> Bool {
        guard conflicts.isEmpty else {
            lastError = "Resolve destination conflicts before running backup."
            return false
        }
        return await runOperation(deep ? "Deep backup" : "Backing up folder") {
            try await service.startBackup(BackupRequest(folderID: folderID, deep: deep))
        }
    }

    @discardableResult
    func verify(deep: Bool, folderID: String? = nil) async -> Bool {
        await runOperation(deep ? "Deep verification" : "Verification") {
            try await service.startVerification(VerifyRequest(deep: deep, folderID: folderID))
        }
    }

    @discardableResult
    func restore(folderID: String, destinationPath: String, scope: RestoreScope, relativePath: String?, overwriteConfirmed: Bool, deepVerify: Bool) async -> Bool {
        guard conflicts.isEmpty else {
            lastError = "Resolve destination conflicts before restoring."
            return false
        }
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
                overwriteConfirmed: overwriteConfirmed,
                deepVerify: deepVerify
            ))
        }
    }

    @discardableResult
    func reconcileConflicts() async -> Bool {
        guard canReconcile else {
            lastError = conflicts.isEmpty ? "There are no conflicts to reconcile." : "Another operation is running."
            return false
        }
        guard confirm(
            title: "Update Destinations to Latest?",
            message: "This copies the latest destination log to stale/diverged destinations and records an explicit reconciliation event.",
            confirmTitle: "Update"
        ) else { return false }

        return await runOperation("Reconciling destinations") {
            try await service.confirmUpdateDestinationsToLatest(ReconcileRequest(confirmed: true))
        }
    }

    /// Scheduler-facing info for a specific folder, if available.
    func scheduleInfo(for folderID: String) -> FolderScheduleInfo? {
        folderScheduleInfo.first { $0.folderID == folderID }
    }

    /// Recent scheduled-backup history for a specific folder (newest first), for the folder UI.
    func scheduleLog(for folderID: String) -> [ScheduleLogEntry] {
        scheduleLogByFolder[folderID] ?? []
    }

    /// Loads scheduled-backup history from the local schedule-log DB (real engine) or seeds sample
    /// rows in preview mode. Reading the log is best-effort: if the DB is missing or corrupt the
    /// store returns `[]` and core operations are unaffected.
    @discardableResult
    private func loadScheduleLog() async -> Bool {
        let grouped: [String: [ScheduleLogEntry]]
        if let scheduleLog = host?.scheduleLog {
            let entries = await scheduleLog.recentEntries(limit: 200)
            grouped = Self.groupScheduleLog(entries, perFolder: 5)
        } else {
            grouped = Self.previewScheduleLog
        }
        return assignIfChanged(\.scheduleLogByFolder, grouped)
    }

    /// Groups newest-first entries by folder, keeping at most `perFolder` per folder.
    static func groupScheduleLog(_ entries: [ScheduleLogEntry], perFolder: Int) -> [String: [ScheduleLogEntry]] {
        var grouped: [String: [ScheduleLogEntry]] = [:]
        for entry in entries {
            grouped[entry.folderID, default: []].append(entry)
        }
        for key in grouped.keys {
            grouped[key] = Array(grouped[key]!.prefix(perFolder))
        }
        return grouped
    }

    /// Sample scheduled-backup history for preview mode (no real engine).
    static var previewScheduleLog: [String: [ScheduleLogEntry]] {
        let now = Date()
        func utc(_ offset: TimeInterval) -> String { okdiskUTCString(from: now.addingTimeInterval(offset)) }
        let entries = [
            ScheduleLogEntry(
                id: 3, folderID: "preview-documents", sourcePath: "/Users/me/Documents",
                scheduleDescription: "Every 3 hours", triggeredAtUTC: utc(-3600), finishedAtUTC: utc(-3595),
                status: .succeeded, operationID: "preview-op-3", filesMirrored: 2, bytesMirrored: 2048,
                message: "Scheduled backup completed"
            ),
            ScheduleLogEntry(
                id: 2, folderID: "preview-documents", sourcePath: "/Users/me/Documents",
                scheduleDescription: "Every 3 hours", triggeredAtUTC: utc(-7200), finishedAtUTC: utc(-7190),
                status: .failed, operationID: nil, filesMirrored: 0, bytesMirrored: 0,
                message: "Destination offline"
            ),
            ScheduleLogEntry(
                id: 1, folderID: "preview-documents", sourcePath: "/Users/me/Documents",
                scheduleDescription: "Every 3 hours", triggeredAtUTC: utc(-10800), finishedAtUTC: utc(-10795),
                status: .succeeded, operationID: "preview-op-1", filesMirrored: 4, bytesMirrored: 4096,
                message: "Scheduled backup completed"
            )
        ]
        return ["preview-documents": entries]
    }

    /// Aggregate "needs compaction" verdict across all destinations, for the dashboard badge.
    var compactionRecommendation: String {
        if metadataStats.contains(where: { $0.recommendation == "strongly_recommended" }) {
            return "strongly_recommended"
        }
        if metadataStats.contains(where: { $0.recommendation == "recommended" }) {
            return "recommended"
        }
        return "not_needed"
    }

    var totalCompactableEvents: Int {
        metadataStats.reduce(0) { $0 + $1.compactableEvents }
    }

    @discardableResult
    func compactAllMetadataLogs() async -> Bool {
        guard conflicts.isEmpty else {
            lastError = "Resolve destination conflicts before compacting."
            return false
        }
        guard confirm(
            title: "Compact Metadata Logs?",
            message: "OKDisk will rewrite each destination's metadata log to drop superseded and old sync-run records. This preserves all backup state and never touches your backed-up files.\n\nThis cannot be undone, but is safe and reversible via the destination logs' own history.",
            confirmTitle: "Compact"
        ) else { return false }

        return await runOperation("Compacting metadata logs") {
            try await service.startCompaction(CompactRequest(destinationRootPath: nil, confirmed: true))
        }
    }

    @discardableResult
    func compactMetadataLog(destinationRootPath: String) async -> Bool {
        guard conflicts.isEmpty else {
            lastError = "Resolve destination conflicts before compacting."
            return false
        }
        guard confirm(
            title: "Compact Metadata Log?",
            message: "OKDisk will rewrite this destination's metadata log to drop superseded and old sync-run records. This preserves all backup state and never touches your backed-up files.\n\n\(destinationRootPath)",
            confirmTitle: "Compact"
        ) else { return false }

        return await runOperation("Compacting metadata log") {
            try await service.startCompaction(CompactRequest(destinationRootPath: destinationRootPath, confirmed: true))
        }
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

        // Poll the engine's live progress sink while the operation runs. The backup executes on the
        // coordinator actor, but getCurrentProgress() reads a lock-guarded sink directly, so this
        // gets real-time updates even though the operation itself hasn't returned yet.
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
    static let addFolder = "okdisk.folders.add"
    static let folderList = "okdisk.folders.list"
    static let folderScheduleSave = "okdisk.folders.schedule.save"
    static let folderScheduleLog = "okdisk.folders.schedule.log"
    static let restoreRun = "okdisk.restore.run"
    static let activityList = "okdisk.activity.list"
    static let reconcileButton = "okdisk.conflicts.reconcile"
    static let metadataHealth = "okdisk.metadata.health"
    static let compactAll = "okdisk.metadata.compactAll"
    static let compactDestination = "okdisk.metadata.compactDestination"
    static let backupProgress = "okdisk.backup.progress"
}

final class PreviewOKDiskService: OKDiskServiceProtocol {
    private var destinations: [DestinationStatus] = [
        DestinationStatus(
            rootPath: "/tmp/okdisk-preview/dest-a",
            canonicalRootPath: "/tmp/okdisk-preview/dest-a",
            storeID: "preview-store-a",
            state: .healthy,
            isWritable: true,
            latestSyncRunSeq: 3
        ),
        DestinationStatus(
            rootPath: "/tmp/okdisk-preview/dest-b",
            canonicalRootPath: "/tmp/okdisk-preview/dest-b",
            storeID: "preview-store-b",
            state: .healthy,
            isWritable: true,
            latestSyncRunSeq: 3
        )
    ]
    private var folders: [FolderConfig] = [
        FolderConfig(folderID: "preview-documents", hostname: "preview-mac", sourcePath: "/Users/me/Documents", replicaCount: 2, schedule: .interval(minutes: 180))
    ]
    private var operations: [String: OperationStatus] = [:]
    private var conflicts: [DestinationStateConflict] = []

    func getStatus() async -> ServiceStatus {
        ServiceStatus(
            state: conflicts.isEmpty ? "idle" : "attention_needed",
            detail: conflicts.isEmpty ? "Preview ready" : "Preview conflicts need reconciliation",
            destinationCount: destinations.count,
            onlineDestinationCount: destinations.filter { $0.state != .offline }.count,
            folderCount: folders.count,
            conflicts: conflicts
        )
    }

    func listDestinations() async throws -> [DestinationStatus] { destinations }

    func attachDestination(_ request: AttachDestinationRequest) async throws -> DestinationStatus {
        let destination = DestinationStatus(
            rootPath: request.rootPath,
            canonicalRootPath: request.rootPath,
            storeID: UUID().uuidString,
            state: .healthy,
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
        makeOperation(
            kind: .verification,
            summary: OperationSummary(verificationIssues: 0, message: "Preview verification healthy"),
            verifyReport: VerifyReport(deep: request.deep, checkedFolders: folders.count, checkedFiles: 4)
        )
    }

    func startRepair(_ request: RepairRequest) async throws -> String {
        makeOperation(kind: .repair, summary: OperationSummary(repairedFiles: 1, message: "Preview repair completed"))
    }

    func startPruneDestination(_ request: PruneDestinationRequest) async throws -> String {
        makeOperation(kind: .prune, summary: OperationSummary(filesDeleted: 2, prunedTrees: 1, message: "Preview prune completed"))
    }

    func startCompaction(_ request: CompactRequest) async throws -> String {
        makeOperation(kind: .compaction, summary: OperationSummary(compactedDestinations: destinations.count, metadataEventsRemoved: 12, metadataBytesReclaimed: 4096, message: "Preview compaction completed"))
    }

    func getMetadataLogStats() async throws -> [MetadataLogStats] {
        destinations.map { destination in
            MetadataLogStats(
                rootPath: destination.rootPath,
                storeID: destination.storeID,
                logFileSize: 8192,
                totalEvents: 42,
                folderUpsertCount: 1,
                folderRemoveCount: 0,
                syncRunStartCount: 20,
                syncRunEndCount: 20,
                stateReconcileCount: 1,
                compactableEvents: 20,
                retainedEvents: 22,
                compactableBytes: 3800,
                estimatedCompactedBytes: 4392,
                recommendation: "not_needed"
            )
        }
    }

    func getStateConflicts() async throws -> [DestinationStateConflict] { conflicts }

    func confirmUpdateDestinationsToLatest(_ request: ReconcileRequest) async throws -> String {
        conflicts.removeAll()
        return makeOperation(kind: .reconcile, summary: OperationSummary(reconciledDestinations: 1, message: "Preview reconciliation completed"))
    }

    func cancelOperation(_ operationID: String) async throws {}

    func getCurrentProgress() async -> OperationProgress? { nil }

    func getOperation(_ operationID: String) async -> OperationStatus? {
        operations[operationID]
    }

    private func makeOperation(kind: OperationKind, summary: OperationSummary? = nil, verifyReport: VerifyReport? = nil) -> String {
        let id = UUID().uuidString
        operations[id] = OperationStatus(
            id: id,
            kind: kind,
            state: .succeeded,
            startedAtUTC: nowUTC(),
            completedAtUTC: nowUTC(),
            summary: summary,
            verifyReport: verifyReport
        )
        return id
    }

    private func nowUTC() -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return formatter.string(from: Date())
    }
}
