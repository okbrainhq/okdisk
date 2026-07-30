import AppKit
import OKDiskCore
import SwiftUI

struct OKDiskMenuContent: View {
    @ObservedObject var model: AppModel
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Button {
                openDashboard()
            } label: {
                Label("Open Dashboard", systemImage: "rectangle.grid.2x2")
            }
            .keyboardShortcut("d")
            .accessibilityIdentifier(OKDiskAX.menuDashboard)

            Button("Quit") {
                NSApplication.shared.terminate(nil)
            }
            .keyboardShortcut("q")
        }
        .task { await model.refresh() }
    }

    private func openDashboard() {
        NSApplication.shared.activate(ignoringOtherApps: true)
        let dashboardWindows = NSApplication.shared.windows.filter { window in
            window.title == OKDiskWindow.dashboardTitle || window.identifier?.rawValue == OKDiskWindow.dashboard.rawValue
        }

        if let existingWindow = dashboardWindows.first {
            dashboardWindows.dropFirst().forEach { $0.close() }
            existingWindow.deminiaturize(nil)
            existingWindow.makeKeyAndOrderFront(nil)
            return
        }

        openWindow(id: OKDiskWindow.dashboard.rawValue)
    }
}

enum DashboardSection: String, Hashable {
    case dashboard
    case destinations
    case folders
    case restore
    case clientServer
    case virtualFolders

    /// Tabs that are gated while the app is in client mode. A client host only supports remote
    /// virtual-folder mounts, so only the Client/Server and Virtual Folders tabs stay enabled.
    var isDisabledInClientMode: Bool {
        switch self {
        case .clientServer, .virtualFolders:
            return false
        case .dashboard, .destinations, .folders, .restore:
            return true
        }
    }
}

struct DashboardWindow: View {
    @ObservedObject var model: AppModel
    @ObservedObject var vmodel: VirtualFolderModel
    @State private var selectedSection: DashboardSection = .dashboard
    @Environment(\.scenePhase) private var scenePhase

    init(model: AppModel) {
        self.model = model
        self.vmodel = model.virtualFolderModel
    }

    /// While in client mode the backup/destination/folder/restore tabs are gated (a client host only
    /// supports remote virtual-folder mounts).
    private var clientLocked: Bool { vmodel.isClientMode }

    var body: some View {
        TabView(selection: $selectedSection) {
            DashboardOverviewPane(model: model)
                .tabItem { Label("Dashboard", systemImage: "rectangle.grid.2x2") }
                .tag(DashboardSection.dashboard)
                .disabled(clientLocked)

            DestinationsWindow(model: model, selectedSection: $selectedSection)
                .tabItem { Label("Destinations", systemImage: "externaldrive") }
                .tag(DashboardSection.destinations)
                .disabled(clientLocked)

            FoldersWindow(model: model, selectedSection: $selectedSection)
                .tabItem { Label("Folders", systemImage: "folder") }
                .tag(DashboardSection.folders)
                .disabled(clientLocked)

            RestoreWindow(model: model)
                .tabItem { Label("Restore", systemImage: "arrow.down.doc") }
                .tag(DashboardSection.restore)
                .disabled(clientLocked)

            ClientServerWindow(model: model)
                .tabItem { Label("Client/Server", systemImage: "network") }
                .tag(DashboardSection.clientServer)

            VirtualFoldersWindow(model: model)
                .tabItem { Label("Virtual Folders", systemImage: "folder.badge.gearshape") }
                .tag(DashboardSection.virtualFolders)
        }
        .accessibilityIdentifier(OKDiskAX.dashboardTabs)
        .toolbar { RefreshToolbar(model: model) }
        .task { await model.refresh() }
        .onAppear { model.setDashboardVisible(true) }
        .onDisappear { model.setDashboardVisible(false) }
        .onChange(of: scenePhase) { phase in
            model.setDashboardVisible(phase != .background)
        }
        // Keep the selection on an allowed tab when client-mode gating engages.
        .onChange(of: clientLocked) { locked in
            if locked, selectedSection.isDisabledInClientMode {
                selectedSection = .virtualFolders
            }
        }
        // Defensive: revert any programmatic/keyboard selection that lands on a gated tab.
        .onChange(of: selectedSection) { newValue in
            if clientLocked, newValue.isDisabledInClientMode {
                selectedSection = .virtualFolders
            }
        }
    }
}

struct DashboardOverviewPane: View {
    @ObservedObject var model: AppModel

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                WindowHeader(
                    title: "OKDisk",
                    subtitle: "Manual backup to ordinary destination folders"
                )

                SectionCard("Status", systemImage: "waveform.path.ecg") {
                    HStack(spacing: 12) {
                        SummaryMetric(title: "Destinations", value: "\(model.status.onlineDestinationCount)/\(model.status.destinationCount)", caption: "online")
                        SummaryMetric(title: "Folders", value: "\(model.status.folderCount)", caption: "configured")
                    }

                    HStack {
                        StatusBadge(text: model.statusLabel, color: statusColor(model.status.state))
                        Text(model.detail)
                            .foregroundStyle(.secondary)
                        Spacer()
                    }
                    .accessibilityIdentifier(OKDiskAX.statusLabel)
                }

                NotificationStrip(model: model)

                if let progress = model.currentProgress {
                    BackupProgressCard(progress: progress)
                }

                SectionCard("Quick Actions", systemImage: "bolt") {
                    HStack {
                        Menu {
                            Button {
                                Task { await model.backupAll() }
                            } label: {
                                Label("Backup Now", systemImage: "arrow.up.circle")
                            }
                            Button {
                                Task { await model.backupAll(deep: true) }
                            } label: {
                                Label("Deep Backup", systemImage: "arrow.up.circle.fill")
                            }
                            .accessibilityIdentifier(OKDiskAX.menuDeepBackup)
                        } label: {
                            Label("Backup Now", systemImage: "arrow.up.circle")
                        }
                        .buttonStyle(.borderedProminent)
                        .disabled(!model.canRunDataOperation)
                        .accessibilityIdentifier(OKDiskAX.menuBackupNow)

                        Button {
                            Task { await model.verify() }
                        } label: {
                            Label("Verify", systemImage: "checkmark.seal")
                        }
                        .disabled(!model.canMutate)
                        .accessibilityIdentifier(OKDiskAX.menuVerify)

                        Spacer()
                    }
                }

                SectionCard("Recent Activity", systemImage: "clock.arrow.circlepath") {
                    if model.recentOperations.isEmpty {
                        EmptyState(title: "No GUI-triggered operations yet", message: "Run backup, verify, restore, prune, or rebuild from the app to see summaries here.")
                    } else {
                        VStack(spacing: 8) {
                            ForEach(model.recentOperations.prefix(3), id: \.id) { operation in
                                OperationRow(operation: operation)
                            }
                        }
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .topLeading)
        }
        .dashboardPaneLayout()
    }
}

struct DestinationsWindow: View {
    @ObservedObject var model: AppModel
    @Binding var selectedSection: DashboardSection

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(
                title: "Destinations",
                subtitle: "Attach ordinary folders or external volumes as OKDisk backup destinations."
            )

            HStack {
                Button {
                    chooseAndAttachDestination()
                } label: {
                    Label("Add Destination…", systemImage: "plus")
                }
                .buttonStyle(.borderedProminent)
                .disabled(!model.canMutate)
                .accessibilityIdentifier(OKDiskAX.addDestination)

                Button {
                    Task { await model.rebuildFromDestinations() }
                } label: {
                    Label("Rebuild from Destinations…", systemImage: "arrow.triangle.2.circlepath")
                }
                .disabled(!model.canMutate)
                .accessibilityIdentifier(OKDiskAX.rebuildDatabase)

                Button("Refresh") { Task { await model.refresh() } }
                    .accessibilityIdentifier(OKDiskAX.refreshButton)

                Spacer()
            }

            NotificationStrip(model: model) {
                selectedSection = .dashboard
            }

            if model.destinations.isEmpty {
                EmptyState(title: "No destinations attached", message: "Add a writable folder to initialize it as an OKDisk destination.")
            } else {
                ScrollView {
                    VStack(spacing: 10) {
                        ForEach(model.destinations, id: \.rootPath) { destination in
                            DestinationRow(model: model, destination: destination)
                        }
                    }
                    .accessibilityIdentifier(OKDiskAX.destinationList)
                }
            }
        }
        .dashboardPaneLayout()
    }

    private func chooseAndAttachDestination() {
        guard let path = DirectoryPicker.pickDirectory(
            title: "Choose Destination Folder",
            message: "OKDisk will create its data folders inside the selected directory.",
            prompt: "Add Destination"
        ) else { return }
        Task { await model.attachDestination(path: path) }
    }
}

struct DestinationRow: View {
    @ObservedObject var model: AppModel
    let destination: DestinationStatus

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            VStack(alignment: .leading, spacing: 6) {
                HStack {
                    StatusBadge(text: destination.state.rawValue.capitalized, color: destinationColor(destination.state))
                    if destination.isWritable {
                        StatusBadge(text: "Writable", color: .green)
                    } else {
                        StatusBadge(text: "Read-only", color: .orange)
                    }
                    Spacer()
                }

                PathText(destination.rootPath)

                if let canonicalRootPath = destination.canonicalRootPath, canonicalRootPath != destination.rootPath {
                    LabeledText(label: "Canonical", value: canonicalRootPath)
                }
                LabeledText(label: "Store ID", value: destination.storeID ?? "Unavailable")
                if let message = destination.message {
                    Text(message)
                        .font(.caption)
                        .foregroundStyle(.orange)
                }
            }

            VStack(alignment: .trailing, spacing: 8) {
                Button(role: .destructive) {
                    Task { await model.pruneDestination(destination) }
                } label: {
                    Label("Prune", systemImage: "trash")
                }
                .disabled(!model.canRunDataOperation || destination.state == .offline)
                .accessibilityIdentifier(OKDiskAX.pruneDestination)

                Button(role: .destructive) {
                    Task { await model.removeDestination(destination) }
                } label: {
                    Label("Remove", systemImage: "minus.circle")
                }
                .disabled(!model.canMutate)
            }
        }
        .padding(12)
        .background(Color(nsColor: .controlBackgroundColor))
        .clipShape(RoundedRectangle(cornerRadius: 12))
        .accessibilityIdentifier("okdisk.destination.row")
    }
}

struct FoldersWindow: View {
    @ObservedObject var model: AppModel
    @Binding var selectedSection: DashboardSection
    @State private var showingAddFolder = false

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(
                title: "Folders",
                subtitle: "Manage source folders and replica counts stored in the local database."
            )

            HStack {
                Button {
                    showingAddFolder = true
                } label: {
                    Label("Add Source Folder…", systemImage: "plus")
                }
                .buttonStyle(.borderedProminent)
                .disabled(!model.canRunDataOperation)
                .accessibilityIdentifier(OKDiskAX.addFolder)

                Button("Refresh") { Task { await model.refresh() } }
                    .accessibilityIdentifier(OKDiskAX.refreshButton)

                Spacer()
            }

            NotificationStrip(model: model) {
                selectedSection = .dashboard
            }

            if model.folders.isEmpty {
                EmptyState(title: "No source folders configured", message: "Add a source folder after attaching enough destinations for its replica count.")
            } else {
                ScrollView {
                    VStack(spacing: 8) {
                        ForEach(model.folders, id: \.folderID) { folder in
                            FolderRow(model: model, folder: folder)
                                .id(folder.folderID + "-\(folder.replicaCount)-\(folder.schedule.humanDescription)")
                        }
                    }
                    .accessibilityIdentifier(OKDiskAX.folderList)
                }
            }
        }
        .dashboardPaneLayout()
        .sheet(isPresented: $showingAddFolder) {
            AddFolderSheet(model: model)
        }
    }
}

struct FolderRow: View {
    @ObservedObject var model: AppModel
    let folder: FolderConfig
    @State private var replicaCount: Int
    @State private var showingScheduleSheet = false

    init(model: AppModel, folder: FolderConfig) {
        self.model = model
        self.folder = folder
        _replicaCount = State(initialValue: folder.replicaCount)
    }

    private var nextRunLabel: String? {
        guard folder.schedule.isEnabled else { return nil }
        let lastBackup = model.scheduleInfo(for: folder.folderID)?.lastBackupAtUTC.flatMap(okdiskParseUTC)
        guard let next = folder.schedule.upcomingFireDate(now: Date(), lastBackup: lastBackup) else { return nil }
        let formatter = DateFormatter()
        formatter.dateStyle = .short
        formatter.timeStyle = .short
        return "Next: \(formatter.string(from: next))"
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(alignment: .center, spacing: 8) {
                CopyableHashBadge(hashID: folder.folderID)
                CopyableTruncatedPath(path: folder.sourcePath)
                    .frame(maxWidth: .infinity, minHeight: 22, maxHeight: 22, alignment: .leading)

                Button {
                    showingScheduleSheet = true
                } label: {
                    HStack(spacing: 4) {
                        Image(systemName: "clock")
                            .font(.caption2)
                        Text(folder.schedule.humanDescription)
                            .font(.caption.weight(.medium))
                        if let nextRunLabel {
                            Text("·")
                                .foregroundStyle(.tertiary)
                            Text(nextRunLabel)
                                .font(.caption2)
                        }
                        Image(systemName: "chevron.right")
                            .font(.caption2.weight(.semibold))
                            .foregroundStyle(.tertiary)
                    }
                    .foregroundStyle(folder.schedule.isEnabled ? .blue : .secondary)
                    .padding(.horizontal, 8)
                    .padding(.vertical, 3)
                    .background(
                        (folder.schedule.isEnabled ? Color.blue : Color.secondary)
                            .opacity(0.10),
                        in: Capsule()
                    )
                }
                .buttonStyle(.plain)
                .accessibilityLabel("Edit schedule: \(folder.schedule.humanDescription)")
            }
            if !folder.excludedPatterns.isEmpty {
                Text(folder.excludedPatterns.joined(separator: ", "))
                    .font(.caption2)
                    .foregroundStyle(.tertiary)
                    .lineLimit(1)
                    .truncationMode(.middle)
            }

            HStack(spacing: 8) {
                Stepper("Replicas: \(replicaCount)", value: $replicaCount, in: 1...max(1, model.destinations.count))
                    .fixedSize()
                Button("Save") {
                    Task { await model.updateFolderReplica(folderID: folder.folderID, replicaCount: replicaCount) }
                }
                .buttonStyle(.bordered)
                .controlSize(.small)
                .disabled(!model.canRunDataOperation || replicaCount == folder.replicaCount)

                Spacer()

                Menu {
                    Button {
                        Task { await model.backup(folderID: folder.folderID) }
                    } label: {
                        Label("Backup", systemImage: "arrow.up.circle")
                    }
                    Button {
                        Task { await model.backup(folderID: folder.folderID, deep: true) }
                    } label: {
                        Label("Deep Backup", systemImage: "arrow.up.circle.fill")
                    }
                } label: {
                    Label("Backup", systemImage: "arrow.up.circle")
                }
                .disabled(!model.canRunDataOperation)

                Button {
                    Task { await model.verify(folderID: folder.folderID) }
                } label: {
                    Label("Verify", systemImage: "checkmark.seal")
                }
                .disabled(!model.canMutate)

                Button(role: .destructive) {
                    Task { await model.removeFolder(folder) }
                } label: {
                    Label("Remove", systemImage: "minus.circle")
                }
                .disabled(!model.canRunDataOperation)
            }
        }
        .padding(12)
        .background(Color(nsColor: .controlBackgroundColor))
        .clipShape(RoundedRectangle(cornerRadius: 12))
        .accessibilityIdentifier("okdisk.folder.row")
        .sheet(isPresented: $showingScheduleSheet) {
            FolderScheduleSheet(model: model, folder: folder)
        }
    }
}

struct FolderScheduleSheet: View {
    @ObservedObject var model: AppModel
    let folder: FolderConfig
    @Environment(\.dismiss) private var dismiss
    @State private var draftSchedule: BackupSchedule

    init(model: AppModel, folder: FolderConfig) {
        self.model = model
        self.folder = folder
        _draftSchedule = State(initialValue: folder.schedule)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(
                title: "Schedule",
                subtitle: folder.sourcePath
            )

            ScheduleEditor(schedule: $draftSchedule)

            let logEntries = model.scheduleLog(for: folder.folderID)
            if !logEntries.isEmpty {
                VStack(alignment: .leading, spacing: 6) {
                    Label("Recent Scheduled Backups", systemImage: "list.bullet.rectangle")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    VStack(alignment: .leading, spacing: 4) {
                        ForEach(logEntries) { entry in
                            ScheduleLogRow(entry: entry)
                        }
                    }
                }
                .accessibilityIdentifier(OKDiskAX.folderScheduleLog)
            }

            Divider()

            HStack {
                Spacer()
                Button("Cancel") { dismiss() }
                Button("Save Schedule") {
                    Task {
                        await model.updateFolderSchedule(folderID: folder.folderID, schedule: draftSchedule)
                        dismiss()
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(!model.canRunDataOperation || draftSchedule == folder.schedule)
                .accessibilityIdentifier(OKDiskAX.folderScheduleSave)
            }
        }
        .padding(20)
        .frame(width: 420)
    }
}

struct ScheduleLogRow: View {
    let entry: ScheduledBackupRecord

    private var statusIcon: String {
        switch entry.outcome {
        case "succeeded": return "checkmark.circle.fill"
        case "failed": return "xmark.circle.fill"
        case "skipped": return "arrow.uturn.forward.circle.fill"
        default: return "xmark.circle.fill"
        }
    }

    private var statusColor: Color {
        switch entry.outcome {
        case "succeeded": return .green
        case "failed": return .red
        case "skipped": return .orange
        default: return .red
        }
    }

    private var timeLabel: String {
        guard let date = okdiskParseUTC(entry.startedAtUTC) else { return entry.startedAtUTC }
        let formatter = DateFormatter()
        formatter.dateStyle = .short
        formatter.timeStyle = .short
        return formatter.string(from: date)
    }

    private var detailLine: String {
        switch entry.outcome {
        case "succeeded":
            let files = entry.filesMirrored
            return "Backed up \(files) file\(files == 1 ? "" : "s")"
        case "failed":
            return entry.message ?? "Failed"
        case "skipped":
            return entry.message ?? "Skipped"
        default:
            return entry.message ?? entry.outcome
        }
    }

    var body: some View {
        HStack(alignment: .top, spacing: 6) {
            Image(systemName: statusIcon)
                .foregroundStyle(statusColor)
                .font(.caption)
            VStack(alignment: .leading, spacing: 1) {
                Text(timeLabel)
                    .font(.caption)
                Text(detailLine)
                    .font(.caption2)
                    .foregroundStyle(.secondary)
                    .lineLimit(2)
            }
            Spacer(minLength: 0)
        }
        .accessibilityIdentifier("okdisk.folder.schedule.log.row")
    }
}

struct AddFolderSheet: View {
    @ObservedObject var model: AppModel
    @Environment(\.dismiss) private var dismiss
    @State private var sourcePath = ""
    @State private var replicaCount = 1
    @State private var excludedPatternsText = ".DS_Store\n.okdisk/**"
    @State private var schedule: BackupSchedule = .disabled

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(
                title: "Add Source Folder",
                subtitle: "Choose a folder and how many destination replicas OKDisk should maintain."
            )

            VStack(alignment: .leading, spacing: 8) {
                Text("Source Folder")
                    .font(.headline)
                HStack {
                    TextField("/Users/me/Documents", text: $sourcePath)
                        .textFieldStyle(.roundedBorder)
                    Button("Choose…") {
                        if let path = DirectoryPicker.pickDirectory(title: "Choose Source Folder", prompt: "Choose") {
                            sourcePath = path
                        }
                    }
                }
            }

            Stepper("Replicas: \(replicaCount)", value: $replicaCount, in: 1...max(1, model.destinations.count))

            VStack(alignment: .leading, spacing: 8) {
                Text("Excluded Patterns")
                    .font(.headline)
                Text("One pattern per line. Defaults skip Finder metadata and OKDisk internals.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                TextEditor(text: $excludedPatternsText)
                    .frame(height: 90)
                    .font(.system(.body, design: .monospaced))
                    .overlay(RoundedRectangle(cornerRadius: 6).stroke(Color.secondary.opacity(0.25)))
            }

            VStack(alignment: .leading, spacing: 8) {
                Text("Scheduled Backup")
                    .font(.headline)
                Text("Off by default. Choose a cadence to back this folder up automatically while OKDisk is running.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                ScheduleEditor(schedule: $schedule)
            }

            NotificationStrip(model: model)

            HStack {
                Spacer()
                Button("Cancel") { dismiss() }
                Button("Add Folder") {
                    Task {
                        let ok = await model.addFolder(
                            path: sourcePath,
                            replicaCount: replicaCount,
                            excludedPatterns: excludedPatterns,
                            schedule: schedule
                        )
                        if ok { dismiss() }
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(!model.canRunDataOperation || sourcePath.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                .accessibilityIdentifier(OKDiskAX.addFolder)
            }
        }
        .padding(20)
        .frame(width: 560)
    }

    private var excludedPatterns: [String] {
        excludedPatternsText
            .split(whereSeparator: { $0.isNewline })
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
    }
}

enum ScheduleKindChoice: String, CaseIterable, Identifiable {
    case off
    case interval
    case daily

    var id: String { rawValue }

    var label: String {
        switch self {
        case .off: return "Off"
        case .interval: return "Every…"
        case .daily: return "Daily at…"
        }
    }
}

enum ScheduleIntervalUnit: String, CaseIterable, Identifiable {
    case minutes
    case hours

    var id: String { rawValue }

    var label: String {
        switch self {
        case .minutes: return "minutes"
        case .hours: return "hours"
        }
    }
}

struct ScheduleEditor: View {
    @Binding var schedule: BackupSchedule

    @State private var kind: ScheduleKindChoice
    @State private var intervalValue: Int
    @State private var intervalUnit: ScheduleIntervalUnit
    @State private var dailyTime: Date

    init(schedule: Binding<BackupSchedule>) {
        self._schedule = schedule
        switch schedule.wrappedValue {
        case .disabled:
            _kind = State(initialValue: .off)
            _intervalValue = State(initialValue: 5)
            _intervalUnit = State(initialValue: .minutes)
            _dailyTime = State(initialValue: ScheduleEditor.dateFrom(hour: 22, minute: 0))
        case .interval(let minutes):
            _kind = State(initialValue: .interval)
            if minutes >= 60, minutes % 60 == 0 {
                _intervalValue = State(initialValue: minutes / 60)
                _intervalUnit = State(initialValue: .hours)
            } else {
                _intervalValue = State(initialValue: max(1, minutes))
                _intervalUnit = State(initialValue: .minutes)
            }
            _dailyTime = State(initialValue: ScheduleEditor.dateFrom(hour: 22, minute: 0))
        case .daily(let hour, let minute):
            _kind = State(initialValue: .daily)
            _intervalValue = State(initialValue: 5)
            _intervalUnit = State(initialValue: .minutes)
            _dailyTime = State(initialValue: ScheduleEditor.dateFrom(hour: hour, minute: minute))
        }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Picker("Schedule", selection: $kind) {
                ForEach(ScheduleKindChoice.allCases) { choice in
                    Text(choice.label).tag(choice)
                }
            }
            .pickerStyle(.segmented)
            .onChange(of: kind) { _ in applySchedule() }

            if kind == .interval {
                HStack(spacing: 8) {
                    Text("Every")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    Stepper("\(intervalValue)", value: $intervalValue, in: 1...(intervalUnit == .hours ? 23 : 59))
                        .fixedSize()
                    Picker("Unit", selection: $intervalUnit) {
                        ForEach(ScheduleIntervalUnit.allCases) { unit in
                            Text(unit.label).tag(unit)
                        }
                    }
                    .pickerStyle(.segmented)
                    .fixedSize()
                    .onChange(of: intervalUnit) { newUnit in
                        let upper = newUnit == .hours ? 23 : 59
                        if intervalValue > upper { intervalValue = upper }
                        applySchedule()
                    }
                }
                .onChange(of: intervalValue) { _ in applySchedule() }
            }

            if kind == .daily {
                DatePicker("At", selection: $dailyTime, displayedComponents: .hourAndMinute)
                    .onChange(of: dailyTime) { _ in applySchedule() }
            }
        }
    }

    private func applySchedule() {
        switch kind {
        case .off:
            schedule = .disabled
        case .interval:
            let minutes = intervalUnit == .hours ? intervalValue * 60 : intervalValue
            schedule = .interval(minutes: max(1, minutes))
        case .daily:
            let components = Calendar.current.dateComponents([.hour, .minute], from: dailyTime)
            schedule = .daily(hour: components.hour ?? 22, minute: components.minute ?? 0)
        }
    }

    private static func dateFrom(hour: Int, minute: Int) -> Date {
        let calendar = Calendar.current
        let start = calendar.startOfDay(for: Date())
        return calendar.date(bySettingHour: hour, minute: minute, second: 0, of: start) ?? start
    }
}

struct RestoreWindow: View {
    @ObservedObject var model: AppModel
    @State private var selectedFolderID = ""
    @State private var scopeRawValue = RestoreScope.fullFolder.rawValue
    @State private var relativePath = ""
    @State private var destinationPath = ""
    @State private var overwriteConfirmed = false

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(
                title: "Restore",
                subtitle: "Restore a full folder, subfolder, or single file to a chosen output directory."
            )

            Form {
                Picker("Source Folder", selection: $selectedFolderID) {
                    Text("Choose folder").tag("")
                    ForEach(model.folders, id: \.folderID) { folder in
                        Text(folder.sourcePath).tag(folder.folderID)
                    }
                }
                .accessibilityIdentifier("okdisk.restore.folderPicker")

                Picker("Scope", selection: $scopeRawValue) {
                    Text("Full Folder").tag(RestoreScope.fullFolder.rawValue)
                    Text("Subfolder").tag(RestoreScope.subfolder.rawValue)
                    Text("Single File").tag(RestoreScope.singleFile.rawValue)
                }
                .pickerStyle(.segmented)
                .accessibilityIdentifier("okdisk.restore.scopePicker")

                TextField("Relative path inside the backed-up folder", text: $relativePath)
                    .disabled(scope == .fullFolder)
                    .accessibilityIdentifier("okdisk.restore.relativePath")

                HStack {
                    TextField("Restore destination folder", text: $destinationPath)
                        .textFieldStyle(.roundedBorder)
                    Button("Choose…") {
                        if let path = DirectoryPicker.pickDirectory(title: "Choose Restore Destination", prompt: "Choose") {
                            destinationPath = path
                        }
                    }
                }
                .accessibilityIdentifier("okdisk.restore.destination")

                Toggle("Allow overwrite if the generated output folder already exists", isOn: $overwriteConfirmed)
            }

            NotificationStrip(model: model)

            HStack {
                Button {
                    Task {
                        await model.restore(
                            folderID: selectedFolderID,
                            destinationPath: destinationPath,
                            scope: scope,
                            relativePath: relativePath,
                            overwriteConfirmed: overwriteConfirmed
                        )
                    }
                } label: {
                    Label("Run Restore", systemImage: "arrow.down.circle")
                }
                .buttonStyle(.borderedProminent)
                .disabled(!model.canRunDataOperation || selectedFolderID.isEmpty || destinationPath.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                .accessibilityIdentifier(OKDiskAX.restoreRun)

                Spacer()
            }
        }
        .dashboardPaneLayout()
        .onAppear { ensureFolderSelection(model.folders) }
        .onChange(of: model.folders) { folders in
            ensureFolderSelection(folders)
        }
    }

    private var scope: RestoreScope {
        RestoreScope(rawValue: scopeRawValue) ?? .fullFolder
    }

    private func ensureFolderSelection(_ folders: [FolderConfig]) {
        guard selectedFolderID.isEmpty || !folders.contains(where: { $0.folderID == selectedFolderID }) else { return }
        selectedFolderID = folders.first?.folderID ?? ""
    }
}

struct RefreshToolbar: ToolbarContent {
    @ObservedObject var model: AppModel

    var body: some ToolbarContent {
        ToolbarItem {
            Button {
                Task { await model.refresh() }
            } label: {
                Label("Refresh", systemImage: "arrow.clockwise")
            }
            .disabled(model.isRefreshing)
            .accessibilityIdentifier(OKDiskAX.refreshButton)
        }
    }
}

extension View {
    func dashboardPaneLayout() -> some View {
        padding(20)
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
    }
}

struct WindowHeader: View {
    let title: String
    let subtitle: String

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(title)
                .font(.largeTitle.bold())
            Text(subtitle)
                .foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.top, 8)
        .padding(.bottom, 12)
    }
}

struct SectionCard<Content: View>: View {
    let title: String
    let systemImage: String
    private let content: Content

    init(_ title: String, systemImage: String, @ViewBuilder content: () -> Content) {
        self.title = title
        self.systemImage = systemImage
        self.content = content()
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Label(title, systemImage: systemImage)
                .font(.headline)
            content
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color(nsColor: .windowBackgroundColor))
        .overlay(RoundedRectangle(cornerRadius: 14).stroke(Color.secondary.opacity(0.18)))
        .clipShape(RoundedRectangle(cornerRadius: 14))
    }
}

struct SummaryMetric: View {
    let title: String
    let value: String
    let caption: String

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(title)
                .font(.caption)
                .foregroundStyle(.secondary)
            Text(value)
                .font(.title2.bold())
            Text(caption)
                .font(.caption2)
                .foregroundStyle(.secondary)
        }
        .padding(12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color(nsColor: .controlBackgroundColor))
        .clipShape(RoundedRectangle(cornerRadius: 12))
    }
}

struct NotificationStrip: View {
    @ObservedObject var model: AppModel
    var onViewActivity: (() -> Void)? = nil

    private var hasIssues: Bool {
        guard let latest = model.recentOperations.first else { return false }
        if latest.state == .failed { return true }
        if let msg = latest.errorMessage, !msg.isEmpty { return true }
        return false
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            if let message = model.lastMessage {
                HStack(spacing: 4) {
                    Label(message, systemImage: hasIssues ? "exclamationmark.triangle" : "checkmark.circle")
                        .font(.caption)
                        .foregroundStyle(hasIssues ? .orange : .green)
                        .lineLimit(3)
                    if hasIssues, let onViewActivity {
                        Button("View Activity") { onViewActivity() }
                            .font(.caption)
                            .buttonStyle(.link)
                    }
                }
            }
            if let error = model.lastError {
                Label(error, systemImage: "exclamationmark.triangle")
                    .font(.caption)
                    .foregroundStyle(.orange)
                    .lineLimit(4)
            }
        }
    }
}

struct BackupProgressCard: View {
    let progress: OperationProgress

    private var title: String {
        switch progress.kind {
        case OperationKind.backup.rawValue: return "Backup Progress"
        case OperationKind.verification.rawValue: return "Verification Progress"
        default: return "Operation Progress"
        }
    }

    private var icon: String {
        switch progress.kind {
        case OperationKind.backup.rawValue: return "arrow.up.circle"
        case OperationKind.verification.rawValue: return "checkmark.seal"
        default: return "arrow.up.circle"
        }
    }

    var body: some View {
        SectionCard(title, systemImage: icon) {
            VStack(alignment: .leading, spacing: 10) {
                HStack(spacing: 8) {
                    StatusBadge(text: progress.phase.isEmpty ? "Working" : progress.phase, color: .blue)
                    Spacer()
                    if let fraction = progress.fraction {
                        Text(fraction.formatted(.percent.precision(.fractionLength(0))))
                            .font(.caption.monospacedDigit())
                            .foregroundStyle(.secondary)
                    }
                }

                if let fraction = progress.fraction {
                    ProgressView(value: fraction)
                        .progressViewStyle(.linear)
                } else {
                    ProgressView()
                        .progressViewStyle(.linear)
                }

                HStack(spacing: 12) {
                    Text("\(progress.filesProcessed)/\(progress.totalFiles) files")
                    Text("\(ByteCountFormatter.string(fromByteCount: progress.bytesProcessed, countStyle: .file)) / \(ByteCountFormatter.string(fromByteCount: progress.totalBytes, countStyle: .file))")
                }
                .font(.caption)
                .foregroundStyle(.secondary)

                if let currentFile = progress.currentFile, !currentFile.isEmpty {
                    Text(currentFile)
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                        .truncationMode(.middle)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
            }
            .accessibilityIdentifier(OKDiskAX.backupProgress)
        }
    }
}

struct StatusBadge: View {
    let text: String
    let color: Color

    var body: some View {
        Text(text)
            .font(.caption)
            .fontWeight(.semibold)
            .foregroundStyle(color)
            .padding(.horizontal, 8)
            .padding(.vertical, 4)
            .background(color.opacity(0.14))
            .clipShape(Capsule())
    }
}

struct PathText: View {
    let path: String

    init(_ path: String) {
        self.path = path
    }

    var body: some View {
        Text(path)
            .font(.system(.body, design: .monospaced))
            .lineLimit(1)
            .truncationMode(.middle)
            .textSelection(.enabled)
    }
}

struct CopyableTruncatedPath: View {
    let path: String
    @State private var copied = false

    var body: some View {
        Button {
            copyToClipboard(path)
            showCopiedFeedback()
        } label: {
            GeometryReader { proxy in
                Text(shortenedPath(for: proxy.size.width))
                    .font(.system(.body, design: .monospaced))
                    .foregroundStyle(.primary)
                    .lineLimit(1)
                    .truncationMode(.middle)
                    .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .leading)
            }
        }
        .buttonStyle(.plain)
        .frame(maxWidth: .infinity, alignment: .leading)
        .contentShape(Rectangle())
        .help(copied ? "Copied full folder path" : "Copy full folder path")
        .accessibilityLabel("Folder path \(path)")
        .accessibilityHint(copied ? "Copied full folder path" : "Click to copy full folder path")
    }

    private func shortenedPath(for width: CGFloat) -> String {
        guard width.isFinite, width > 0 else { return path }
        let maxCharacters = max(12, Int(width / 7.3))
        guard path.count > maxCharacters else { return path }
        guard maxCharacters > 3 else { return "…" }

        let visibleCharacters = maxCharacters - 1
        let prefixCount = max(4, visibleCharacters / 2)
        let suffixCount = max(4, visibleCharacters - prefixCount)

        guard prefixCount + suffixCount + 1 < path.count else { return path }
        return String(path.prefix(prefixCount)) + "…" + String(path.suffix(suffixCount))
    }

    private func showCopiedFeedback() {
        copied = true
        DispatchQueue.main.asyncAfter(deadline: .now() + 1.4) {
            copied = false
        }
    }
}

struct CopyableHashBadge: View {
    let hashID: String
    @State private var copied = false

    private var shortHash: String {
        String(hashID.suffix(6))
    }

    var body: some View {
        Button {
            copyToClipboard(hashID)
            showCopiedFeedback()
        } label: {
            Text(shortHash)
                .font(.system(.caption2, design: .monospaced).weight(.semibold))
                .foregroundStyle(.secondary)
                .padding(.horizontal, 7)
                .padding(.vertical, 3)
                .background(Color.gray.opacity(0.18))
                .clipShape(Capsule())
        }
        .buttonStyle(.plain)
        .fixedSize()
        .help(copied ? "Copied full folder ID" : "Copy full folder ID")
        .accessibilityLabel("Folder ID \(hashID)")
        .accessibilityHint(copied ? "Copied full folder ID" : "Click to copy full folder ID")
    }

    private func showCopiedFeedback() {
        copied = true
        DispatchQueue.main.asyncAfter(deadline: .now() + 1.4) {
            copied = false
        }
    }
}

private func copyToClipboard(_ value: String) {
    NSPasteboard.general.clearContents()
    NSPasteboard.general.setString(value, forType: .string)
}

struct LabeledText: View {
    let label: String
    let value: String

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            Text(label + ":")
                .font(.caption)
                .foregroundStyle(.secondary)
                .frame(width: 110, alignment: .leading)
            Text(value)
                .font(.caption)
                .textSelection(.enabled)
                .lineLimit(2)
                .truncationMode(.middle)
        }
    }
}

struct EmptyState: View {
    let title: String
    let message: String

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(title)
                .font(.headline)
            Text(message)
                .foregroundStyle(.secondary)
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color(nsColor: .controlBackgroundColor))
        .clipShape(RoundedRectangle(cornerRadius: 12))
    }
}

struct OperationRow: View {
    let operation: OperationStatus

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(alignment: .firstTextBaseline) {
                StatusBadge(text: operation.kind.rawValue.capitalized, color: .blue)
                StatusBadge(text: operation.state.rawValue.capitalized, color: operationColor(operation.state))
                Spacer()
                Text(operation.startedAtUTC)
                    .font(.caption2)
                    .foregroundStyle(.secondary)
                    .textSelection(.enabled)
            }

            if let errorMessage = operation.errorMessage {
                Label(errorMessage, systemImage: "exclamationmark.triangle")
                    .font(.caption)
                    .foregroundStyle(.orange)
            }

            if let summary = operation.summary {
                OperationSummaryLine(summary: summary)
            }

            if let report = operation.rebuildReport {
                RebuildReportLine(report: report)
            }

            if let completedAtUTC = operation.completedAtUTC {
                LabeledText(label: "Completed UTC", value: completedAtUTC)
            }
        }
        .padding(12)
        .background(Color(nsColor: .controlBackgroundColor))
        .clipShape(RoundedRectangle(cornerRadius: 12))
    }
}

struct OperationSummaryLine: View {
    let summary: OperationSummary

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            if let message = summary.message {
                Text(message)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            HStack(spacing: 10) {
                if summary.filesMirrored > 0 { Text("Mirrored: \(summary.filesMirrored)") }
                if summary.filesDeleted > 0 { Text("Deleted: \(summary.filesDeleted)") }
                if summary.filesRestored > 0 { Text("Restored: \(summary.filesRestored)") }
                if summary.prunedTrees > 0 { Text("Pruned trees: \(summary.prunedTrees)") }
                if summary.destinationMissing > 0 { Text("Missing: \(summary.destinationMissing)") }
                if summary.insufficientReplicas { Text("Replica shortfall") }
                if summary.bytesMirrored > 0 { Text(ByteCountFormatter.string(fromByteCount: summary.bytesMirrored, countStyle: .file)) }
                if summary.bytesRestored > 0 { Text(ByteCountFormatter.string(fromByteCount: summary.bytesRestored, countStyle: .file)) }
            }
            .font(.caption)
            .foregroundStyle(.secondary)

            if let outputPath = summary.outputPath {
                HStack {
                    PathText(outputPath)
                    Button("Reveal") {
                        NSWorkspace.shared.activateFileViewerSelecting([URL(fileURLWithPath: outputPath)])
                    }
                }
            }
        }
    }
}

struct RebuildReportLine: View {
    let report: RebuildReport

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 10) {
                Text("Scanned: \(report.scannedDestinations)")
                Text("Folders: \(report.importedFolders)")
                Text("Pins: \(report.importedPins)")
                if report.legacyFallbackFolders > 0 { Text("Legacy: \(report.legacyFallbackFolders)") }
                if report.otherHostMarkers > 0 { Text("Other hosts: \(report.otherHostMarkers)") }
                if report.unknownOrphans > 0 { Text("Unknown: \(report.unknownOrphans)") }
            }
            .font(.caption)
            .foregroundStyle(.secondary)
        }
    }
}

private func statusColor(_ state: String) -> Color {
    switch state {
    case "idle": return .green
    case "operation_running": return .blue
    case "starting": return .secondary
    default: return .orange
    }
}

private func destinationColor(_ state: DestinationState) -> Color {
    switch state {
    case .online: return .green
    case .offline: return .secondary
    }
}

private func operationColor(_ state: OperationState) -> Color {
    switch state {
    case .running: return .blue
    case .succeeded: return .green
    case .failed: return .red
    }
}
