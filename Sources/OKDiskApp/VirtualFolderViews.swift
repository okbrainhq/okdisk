import AppKit
import OKDiskCore
import SwiftUI

// MARK: - Tab container

struct VirtualFoldersWindow: View {
    @ObservedObject var model: AppModel
    @ObservedObject var vmodel: VirtualFolderModel

    @State private var showingCreate = false
    @State private var mountingFolder: FolderTarget?
    @State private var remoteMountingFolder: FolderTarget?

    init(model: AppModel) {
        self.model = model
        self.vmodel = model.virtualFolderModel
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                WindowHeader(
                    title: "Virtual Folders",
                    subtitle: vmodel.isClientMode
                        ? "Remote folders mounted from the connected server."
                        : "Live, replicated folders that stay consistent across destinations on every write."
                )

                VirtualNotificationStrip(vmodel: vmodel)

                if !vmodel.isAvailable {
                    EmptyState(
                        title: "Virtual folders unavailable",
                        message: "This environment has no OKDisk engine to drive virtual folders."
                    )
                } else if vmodel.isClientMode {
                    // Client mode: ONLY remote-mount UI. Local-only actions (create, local mount) and
                    // the server/client controls are hidden — the controls live in the Client/Server tab.
                    clientRemoteCard
                } else {
                    // Off / Server mode: normal local UI. The LAN server + client controls now live in
                    // the dedicated Client/Server tab, so they are not shown here.
                    virtualFoldersCard
                    onDemandMountsCard
                    localMountsCard
                }
            }
            .frame(maxWidth: .infinity, alignment: .topLeading)
        }
        .dashboardPaneLayout()
        .task { await vmodel.refresh() }
        .sheet(isPresented: $showingCreate) {
            CreateVirtualFolderSheet(vmodel: vmodel)
        }
        .sheet(item: $mountingFolder) { target in
            LocalMountSheet(vmodel: vmodel, folderName: target.name)
        }
        .sheet(item: $remoteMountingFolder) { target in
            RemoteMountSheet(vmodel: vmodel, folderName: target.name)
        }
    }

    // MARK: Virtual folders list + create

    private var virtualFoldersCard: some View {
        SectionCard("Virtual Folders", systemImage: "folder.badge.gearshape") {
            HStack {
                Button {
                    vmodel.clearNotifications()
                    showingCreate = true
                } label: {
                    Label("New Virtual Folder…", systemImage: "plus")
                }
                .buttonStyle(.borderedProminent)
                .disabled(vmodel.isWorking)
                .accessibilityIdentifier(OKDiskAX.vfolderAdd)

                Button("Refresh") { Task { await vmodel.refresh() } }

                Spacer()
            }

            if vmodel.virtualFolders.isEmpty {
                EmptyState(
                    title: "No virtual folders",
                    message: "Create one after attaching enough destinations for its replica count."
                )
            } else {
                VStack(spacing: 8) {
                    ForEach(vmodel.virtualFolders, id: \.name) { folder in
                        VirtualFolderRow(vmodel: vmodel, folder: folder) {
                            vmodel.clearNotifications()
                            mountingFolder = FolderTarget(name: folder.name)
                        }
                    }
                }
                .accessibilityIdentifier(OKDiskAX.vfolderList)
            }
        }
    }

    // MARK: Local mounts

    private var localMountsCard: some View {
        SectionCard("Legacy Mirrored Mounts", systemImage: "externaldrive.badge.timemachine") {
            if vmodel.localMounts.isEmpty {
                EmptyState(
                    title: "No legacy mirrored mounts",
                    message: "Legacy mirror mounts copy the primary into a local directory with write-through. Prefer an On-demand mount (real WebDAV, no initial copy)."
                )
            } else {
                VStack(spacing: 8) {
                    ForEach(vmodel.localMounts, id: \.name) { mount in
                        HStack(alignment: .top, spacing: 12) {
                            VStack(alignment: .leading, spacing: 4) {
                                Text(mount.name).font(.headline)
                                PathText(mount.mountPath)
                                Text("Mounted \(mount.mountedAt)")
                                    .font(.caption2)
                                    .foregroundStyle(.secondary)
                                SyncStatusView(status: vmodel.localMountSync[mount.name] ?? mount.syncStatus)
                            }
                            Spacer()
                            Button(role: .destructive) {
                                Task { await vmodel.unmountLocal(name: mount.name) }
                            } label: {
                                Label("Unmount", systemImage: "eject")
                            }
                            .disabled(vmodel.isWorking)
                        }
                        .padding(10)
                        .background(Color(nsColor: .controlBackgroundColor))
                        .clipShape(RoundedRectangle(cornerRadius: 10))
                    }
                }
                .accessibilityIdentifier(OKDiskAX.vfolderLocalMounts)
            }
        }
    }

    // MARK: On-demand mounts (broker)

    /// The M5 on-demand mount list: real WebDAV mounts owned by the long-lived broker, with the
    /// requested path shown separately from the discovered actual path (macOS may append `-1` under
    /// /Volumes), a live state badge, and Reveal / Unmount / Retry / Clear Cache / Mount Doctor.
    private var onDemandMountsCard: some View {
        SectionCard("On-demand Mounts", systemImage: "externaldrive.fill.badge.checkmark") {
            if !vmodel.brokerAlive {
                EmptyState(
                    title: "Mount broker not running",
                    message: "The long-lived mount broker is unavailable. Mount a folder to start it, or run Mount Doctor for diagnostics."
                )
            } else if vmodel.onDemandMounts.isEmpty {
                EmptyState(
                    title: "No on-demand mounts",
                    message: "On-demand mounts are real WebDAV filesystems served by the mount broker — no initial copy. Mount a virtual folder to get started."
                )
            } else {
                VStack(spacing: 8) {
                    ForEach(vmodel.onDemandMounts, id: \.name) { record in
                        OnDemandMountRow(vmodel: vmodel, record: record)
                    }
                }
                .accessibilityIdentifier(OKDiskAX.vfolderOnDemandMounts)
            }

            if !vmodel.onDemandMounts.isEmpty || vmodel.brokerAlive {
                HStack(spacing: 8) {
                    Button {
                        Task { await vmodel.clearMountCache() }
                    } label: {
                        Label("Clear Cache", systemImage: "trash")
                    }
                    .disabled(vmodel.isWorking)

                    Button {
                        Task { await vmodel.runMountDoctor() }
                    } label: {
                        Label("Run Mount Doctor", systemImage: "stethoscope")
                    }
                    .disabled(vmodel.isWorking)
                    Spacer()
                }
                .padding(.top, 4)
            }
        }
    }

    // MARK: Remote-only content (client mode)

    /// In client mode the Virtual Folders tab shows ONLY remote-mount UI: the connected server's
    /// folders plus remote mount/unmount with live-sync status. Local-only actions (create, local
    /// mount) are hidden, and connect/disconnect lives in the Client/Server tab.
    private var clientRemoteCard: some View {
        SectionCard("Remote Virtual Folders", systemImage: "network") {
            if vmodel.remoteConnected {
                HStack(spacing: 8) {
                    StatusBadge(text: "Connected", color: .green)
                    Text("\(vmodel.remoteHost):\(vmodel.remotePort)")
                        .font(.system(.body, design: .monospaced))
                    Spacer()
                    Button("Refresh Folders") { Task { await vmodel.refreshRemoteFolders() } }
                        .disabled(vmodel.isWorking)
                }
                RemoteMountListView(
                    vmodel: vmodel,
                    onRemoteMount: { name in
                        vmodel.clearNotifications()
                        remoteMountingFolder = FolderTarget(name: name)
                    }
                )
            } else {
                EmptyState(
                    title: "Not connected",
                    message: "Connect to a virtual folder server in the Client/Server tab to mount its folders here."
                )
            }
        }
        .accessibilityIdentifier(OKDiskAX.clientServerRemoteFolders)
    }
}

// MARK: - Folder row

struct VirtualFolderRow: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let folder: VirtualFolderConfig
    let onMount: () -> Void

    @State private var showingDeleteConfirmation = false

    private var onDemandRecord: VirtualFolderBrokerMountRecord? {
        vmodel.onDemandMounts.first { $0.name == folder.name }
    }

    private var isMounted: Bool {
        vmodel.localMount(for: folder.name) != nil || onDemandRecord != nil
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 8) {
                Image(systemName: "folder.fill")
                    .foregroundStyle(.blue)
                Text(folder.name)
                    .font(.headline)
                StatusBadge(text: "\(folder.replicaStoreIDs.count) replica\(folder.replicaStoreIDs.count == 1 ? "" : "s")", color: .blue)
                if let record = onDemandRecord {
                    StatusBadge(text: vmodel.mountStateLabel(record), color: vmodel.mountStateColor(record))
                } else if isMounted {
                    StatusBadge(text: "Mounted", color: .green)
                }
                Spacer()
            }

            LabeledText(label: "Primary", value: vmodel.describeStore(folder.primaryStoreID))
            LabeledText(
                label: "Replicas",
                value: folder.replicaStoreIDs.map { vmodel.describeStore($0) }.joined(separator: ", ")
            )

            HStack(spacing: 8) {
                if let record = onDemandRecord {
                    Button(role: .destructive) {
                        Task { await vmodel.unmountOnDemand(name: record.name) }
                    } label: {
                        Label("Unmount", systemImage: "eject")
                    }
                    .disabled(vmodel.isWorking)
                    Button {
                        NSWorkspace.shared.activateFileViewerSelecting([URL(fileURLWithPath: record.actualMountPath)])
                    } label: {
                        Label("Reveal in Finder", systemImage: "folder")
                    }
                    .disabled(vmodel.isWorking)
                } else if isMounted {
                    Button(role: .destructive) {
                        Task { await vmodel.unmountLocal(name: folder.name) }
                    } label: {
                        Label("Unmount", systemImage: "eject")
                    }
                    .disabled(vmodel.isWorking)
                } else {
                    Button {
                        onMount()
                    } label: {
                        Label("Mount…", systemImage: "externaldrive.badge.plus")
                    }
                    .disabled(vmodel.isWorking)
                }

                Button(role: .destructive) {
                    showingDeleteConfirmation = true
                } label: {
                    Label("Delete", systemImage: "trash")
                }
                .disabled(vmodel.isWorking || isMounted)
                .help(isMounted ? "Unmount this folder before deleting it." : "Delete the folder and its data from every destination.")
                .accessibilityIdentifier(OKDiskAX.vfolderDelete)

                Spacer()
            }
        }
        .padding(12)
        .background(Color(nsColor: .controlBackgroundColor))
        .clipShape(RoundedRectangle(cornerRadius: 12))
        .accessibilityIdentifier("okdisk.vfolder.row")
        .confirmationDialog(
            "Delete “\(folder.name)”?",
            isPresented: $showingDeleteConfirmation,
            titleVisibility: .visible
        ) {
            Button("Delete Folder", role: .destructive) {
                Task { await vmodel.deleteVirtualFolder(name: folder.name) }
            }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("The folder and all of its data will be permanently deleted from every destination. This cannot be undone.")
        }
    }
}

// MARK: - On-demand mount row

/// One broker-owned on-demand mount: requested path + actual volume path, live state badge, and
/// Reveal in Finder / Unmount / Retry actions.
struct OnDemandMountRow: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let record: VirtualFolderBrokerMountRecord

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 8) {
                Image(systemName: record.mode == "onDemandRemote" ? "network" : "externaldrive.fill")
                    .foregroundStyle(.blue)
                Text(record.name).font(.headline)
                StatusBadge(text: vmodel.mountStateLabel(record), color: vmodel.mountStateColor(record))
                Spacer()
            }

            LabeledText(label: "Requested path", value: record.requestedPath)
            LabeledText(label: "Actual path", value: record.actualMountPath)
            HStack(spacing: 12) {
                LabeledText(label: "Gateway", value: "127.0.0.1:\(record.gatewayPort)")
                if let host = record.remoteHost {
                    LabeledText(label: "Server", value: "\(host):\(record.remotePort ?? 0)")
                }
                LabeledText(label: "Mounted", value: record.mountedAt)
            }
            if let failure = record.failure, !failure.isEmpty {
                Text(failure)
                    .font(.caption)
                    .foregroundStyle(.red)
                    .lineLimit(3)
            }
            if !record.skippedReplicas.isEmpty {
                Text("Replica(s) offline and skipped: \(record.skippedReplicas.joined(separator: ", "))")
                    .font(.caption)
                    .foregroundStyle(.orange)
            }

            HStack(spacing: 8) {
                Button {
                    NSWorkspace.shared.activateFileViewerSelecting([URL(fileURLWithPath: record.actualMountPath)])
                } label: {
                    Label("Reveal in Finder", systemImage: "folder")
                }
                .disabled(vmodel.isWorking)

                Button(role: .destructive) {
                    Task { await vmodel.unmountOnDemand(name: record.name) }
                } label: {
                    Label("Unmount", systemImage: "eject")
                }
                .disabled(vmodel.isWorking)

                Button {
                    Task { await vmodel.retryOnDemandMount(record) }
                } label: {
                    Label("Retry", systemImage: "arrow.clockwise")
                }
                .disabled(vmodel.isWorking || record.state == "mounted")

                Spacer()
            }
        }
        .padding(12)
        .background(Color(nsColor: .controlBackgroundColor))
        .clipShape(RoundedRectangle(cornerRadius: 12))
    }
}

// MARK: - Create sheet

struct CreateVirtualFolderSheet: View {
    @ObservedObject var vmodel: VirtualFolderModel
    @Environment(\.dismiss) private var dismiss
    @State private var name = ""
    @State private var replicaCount = 1

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(
                title: "New Virtual Folder",
                subtitle: "The primary is chosen automatically; writes fan out to the pinned replicas."
            )

            VStack(alignment: .leading, spacing: 8) {
                Text("Name")
                    .font(.headline)
                TextField("notes", text: $name)
                    .textFieldStyle(.roundedBorder)
                Text("A single path component (no slashes, not starting with '.').")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }

            Stepper("Replicas: \(replicaCount)", value: $replicaCount, in: 1...max(1, vmodel.storePaths.count))

            VirtualNotificationStrip(vmodel: vmodel)

            HStack {
                Spacer()
                Button("Cancel") { dismiss() }
                Button("Create") {
                    Task {
                        let ok = await vmodel.createVirtualFolder(name: name, replicaCount: replicaCount)
                        if ok { dismiss() }
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(vmodel.isWorking || name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                .accessibilityIdentifier(OKDiskAX.vfolderAdd)
            }
        }
        .padding(20)
        .frame(width: 460)
    }
}

// MARK: - Local mount sheet

/// The mount sheet: **On-demand mount** (default — a real WebDAV filesystem owned by the mount
/// broker, no initial copy) or **Legacy mirrored folder** (initial sync + write-through mirror).
struct LocalMountSheet: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let folderName: String
    @Environment(\.dismiss) private var dismiss

    enum MountType: String, CaseIterable, Identifiable {
        case onDemand
        case legacyMirror
        var id: String { rawValue }
        var label: String {
            switch self {
            case .onDemand: return "On-demand mount"
            case .legacyMirror: return "Legacy mirrored folder"
            }
        }
    }

    @State private var mountType: MountType = .onDemand
    @State private var pathMode: VirtualMountPathModePreference = .auto
    @State private var mountPath = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(
                title: "Mount “\(folderName)”",
                subtitle: mountType == .onDemand
                    ? "A real WebDAV filesystem served by the mount broker — no initial copy."
                    : "Initial-syncs the primary into a local directory, then writes through to the destinations."
            )

            Picker("Mount type", selection: $mountType) {
                ForEach(MountType.allCases) { type in
                    Text(type.label).tag(type)
                }
            }
            .pickerStyle(.segmented)
            .labelsHidden()

            VStack(alignment: .leading, spacing: 8) {
                Text("Mount Path")
                    .font(.headline)
                HStack {
                    TextField(mountType == .onDemand ? "/Users/me/mounts/notes" : "/Users/me/mounts/notes-mirror", text: $mountPath)
                        .textFieldStyle(.roundedBorder)
                    Button("Choose…") {
                        if let path = DirectoryPicker.pickDirectory(
                            title: "Choose Mount Directory",
                            message: "The directory must be empty or not yet created.",
                            prompt: "Mount"
                        ) {
                            mountPath = path
                        }
                    }
                }
            }

            if mountType == .onDemand {
                VStack(alignment: .leading, spacing: 6) {
                    Picker("Path mode", selection: $pathMode) {
                        Text("Auto").tag(VirtualMountPathModePreference.auto)
                        Text("Direct").tag(VirtualMountPathModePreference.direct)
                        Text("/Volumes fallback").tag(VirtualMountPathModePreference.volumes)
                    }
                    .pickerStyle(.segmented)
                    .labelsHidden()

                    Text("""
                    Regular files and directories only (no symlink/owner/mode fidelity). First use of a \
                    network volume may ask for confirmation. On macOS 26.4+ a direct custom path may be \
                    denied or prompt: Auto mounts under /Volumes and places a symlink at the requested path.
                    """)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
            } else {
                Text("The mirror is emptied on unmount; direct changes propagate via the live-sync watcher.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }

            VirtualNotificationStrip(vmodel: vmodel)

            HStack {
                Spacer()
                Button("Cancel") { dismiss() }
                Button("Mount") {
                    Task {
                        let ok: Bool
                        if mountType == .onDemand {
                            ok = await vmodel.mountOnDemand(name: folderName, at: mountPath, pathMode: pathMode)
                        } else {
                            ok = await vmodel.mountLocal(name: folderName, at: mountPath)
                        }
                        if ok { dismiss() }
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(vmodel.isWorking || mountPath.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        .padding(20)
        .frame(width: 560)
    }
}

// MARK: - Server controls

struct ServerControls: View {
    @ObservedObject var vmodel: VirtualFolderModel
    @State private var portText = "0"

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            if vmodel.serverRunning {
                HStack(spacing: 8) {
                    StatusBadge(text: "Running", color: .green)
                    Text("Listening on 127.0.0.1:\(vmodel.serverPort)")
                        .font(.system(.body, design: .monospaced))
                    Spacer()
                    Button(role: .destructive) {
                        Task { await vmodel.stopServer() }
                    } label: {
                        Label("Stop Server", systemImage: "stop.circle")
                    }
                    .disabled(vmodel.isWorking)
                }
                Text("The server exposes this Mac's virtual folders over the LAN (no authentication).")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            } else {
                HStack(spacing: 8) {
                    Text("Port")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    TextField("0 = auto", text: $portText)
                        .textFieldStyle(.roundedBorder)
                        .frame(width: 100)
                    Button {
                        Task { await vmodel.startServer(port: Self.parsePort(portText)) }
                    } label: {
                        Label("Start Server", systemImage: "play.circle")
                    }
                    .buttonStyle(.borderedProminent)
                    .disabled(vmodel.isWorking)
                    Spacer()
                }
                Text("Port 0 picks a free port; the bound port is shown once running.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
        }
        .accessibilityIdentifier(OKDiskAX.vfolderServer)
    }

    static func parsePort(_ raw: String) -> UInt16 {
        guard let value = Int(raw.trimmingCharacters(in: .whitespacesAndNewlines)),
              value >= 0, value <= 65535 else { return 0 }
        return UInt16(value)
    }
}

// MARK: - Remote (client) controls

struct RemoteControls: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let onRemoteMount: (String) -> Void
    @State private var hostText = "127.0.0.1"
    @State private var portText = "0"

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            if vmodel.remoteConnected {
                HStack(spacing: 8) {
                    StatusBadge(text: "Connected", color: .green)
                    Text("\(vmodel.remoteHost):\(vmodel.remotePort)")
                        .font(.system(.body, design: .monospaced))
                    Spacer()
                    Button("Refresh Folders") { Task { await vmodel.refreshRemoteFolders() } }
                        .disabled(vmodel.isWorking)
                    Button(role: .destructive) {
                        vmodel.disconnect()
                    } label: {
                        Label("Disconnect", systemImage: "xmark.circle")
                    }
                    .disabled(vmodel.isWorking)
                }

                RemoteMountListView(vmodel: vmodel, onRemoteMount: onRemoteMount)
            } else {
                HStack(spacing: 8) {
                    Text("Host")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    TextField("127.0.0.1", text: $hostText)
                        .textFieldStyle(.roundedBorder)
                        .frame(width: 180)
                    Text("Port")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    TextField("9555", text: $portText)
                        .textFieldStyle(.roundedBorder)
                        .frame(width: 90)
                    Button {
                        Task { await vmodel.connect(host: hostText, port: ServerControls.parsePort(portText)) }
                    } label: {
                        Label("Connect", systemImage: "link")
                    }
                    .buttonStyle(.borderedProminent)
                    .disabled(vmodel.isWorking)
                    Spacer()
                }
                Text("Connect to a Mac running the virtual folder server to mount its folders over the LAN.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
        }
        .accessibilityIdentifier(OKDiskAX.vfolderRemote)
    }
}

// MARK: - Shared remote folder/mount list

/// The connected server's virtual folders plus the active remote mounts (with remote mount/unmount
/// and live-sync status). Shared by the Client/Server tab (under its connection bar) and by the
/// Virtual Folders tab in client mode.
struct RemoteMountListView: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let onRemoteMount: (String) -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Server virtual folders")
                .font(.caption)
                .foregroundStyle(.secondary)
            if vmodel.remoteFolders.isEmpty {
                EmptyState(title: "No virtual folders on server", message: "The connected server has nothing to mount.")
            } else {
                VStack(spacing: 6) {
                    ForEach(vmodel.remoteFolders, id: \.name) { folder in
                        HStack(spacing: 8) {
                            Image(systemName: "folder.fill").foregroundStyle(.blue)
                            Text(folder.name).font(.headline)
                            StatusBadge(text: "\(folder.replicaStoreIDs.count) replica\(folder.replicaStoreIDs.count == 1 ? "" : "s")", color: .blue)
                            if vmodel.remoteMounts.contains(where: { $0.name == folder.name }) {
                                StatusBadge(text: "Mounted", color: .green)
                            }
                            Spacer()
                            Button {
                                onRemoteMount(folder.name)
                            } label: {
                                Label("Remote-Mount…", systemImage: "externaldrive.badge.plus")
                            }
                            .disabled(vmodel.isWorking || vmodel.remoteMounts.contains(where: { $0.name == folder.name }))
                        }
                        .padding(10)
                        .background(Color(nsColor: .controlBackgroundColor))
                        .clipShape(RoundedRectangle(cornerRadius: 10))
                    }
                }
            }

            if !vmodel.remoteMounts.isEmpty {
                Text("Active remote mounts")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                VStack(spacing: 6) {
                    ForEach(vmodel.remoteMounts, id: \.name) { mount in
                        HStack(alignment: .top, spacing: 12) {
                            VStack(alignment: .leading, spacing: 4) {
                                Text(mount.name).font(.headline)
                                PathText(mount.mountPath)
                                Text("from \(mount.host):\(mount.port)")
                                    .font(.caption2)
                                    .foregroundStyle(.secondary)
                                SyncStatusView(status: vmodel.remoteMountSync[mount.name] ?? mount.syncStatus)
                            }
                            Spacer()
                            Button(role: .destructive) {
                                Task { await vmodel.remoteUnmount(name: mount.name) }
                            } label: {
                                Label("Remote-Unmount", systemImage: "eject")
                            }
                            .disabled(vmodel.isWorking)
                        }
                        .padding(10)
                        .background(Color(nsColor: .controlBackgroundColor))
                        .clipShape(RoundedRectangle(cornerRadius: 10))
                    }
                }
            }
        }
    }
}

// MARK: - Client/Server tab

/// Dedicated tab for choosing this Mac's virtual-folder networking role (Off / Server / Client) and
/// driving the corresponding controls. The role is persisted (see `VirtualFolderModel.mode`); while
/// in client mode the rest of the app is gated by `DashboardWindow`.
struct ClientServerWindow: View {
    @ObservedObject var model: AppModel
    @ObservedObject var vmodel: VirtualFolderModel
    @State private var remoteMountingFolder: FolderTarget?

    init(model: AppModel) {
        self.model = model
        self.vmodel = model.virtualFolderModel
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                WindowHeader(
                    title: "Client / Server",
                    subtitle: "Choose how this Mac shares virtual folders over the LAN."
                )

                VirtualNotificationStrip(vmodel: vmodel)

                modeCard

                if !vmodel.isAvailable {
                    EmptyState(
                        title: "Virtual folders unavailable",
                        message: "This environment has no OKDisk engine to drive virtual folders."
                    )
                } else {
                    switch vmodel.mode {
                    case .off:
                        EmptyState(
                            title: "Networking is off",
                            message: "Switch to Server to expose this Mac's virtual folders, or Client to mount another Mac's folders."
                        )
                    case .server:
                        SectionCard("LAN Server", systemImage: "antenna.radiowaves.left.and.right") {
                            ServerControls(vmodel: vmodel)
                        }
                    case .client:
                        SectionCard("Remote (Client Mode)", systemImage: "network") {
                            if !vmodel.remoteConnected {
                                Text("While in Client mode the other tabs are disabled — this Mac only mounts remote virtual folders. Connect below to get started.")
                                    .font(.caption)
                                    .foregroundStyle(.secondary)
                            }
                            RemoteControls(
                                vmodel: vmodel,
                                onRemoteMount: { name in
                                    vmodel.clearNotifications()
                                    remoteMountingFolder = FolderTarget(name: name)
                                }
                            )
                        }
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .topLeading)
        }
        .dashboardPaneLayout()
        .task { await vmodel.refresh() }
        .sheet(item: $remoteMountingFolder) { target in
            RemoteMountSheet(vmodel: vmodel, folderName: target.name)
        }
    }

    private var modeCard: some View {
        SectionCard("Mode", systemImage: "switch.2") {
            Picker("Mode", selection: $vmodel.mode) {
                ForEach(ClientServerMode.allCases) { mode in
                    Text(mode.label).tag(mode)
                }
            }
            .pickerStyle(.segmented)
            .labelsHidden()
            .disabled(vmodel.isWorking)
            .accessibilityIdentifier(OKDiskAX.clientServerMode)

            Text("The mode is remembered across launches. Off runs only local virtual folders; Server shares this Mac's folders; Client mounts another Mac's folders (and locks the other tabs).")
                .font(.caption)
                .foregroundStyle(.secondary)
        }
    }
}

// MARK: - Remote mount sheet

struct RemoteMountSheet: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let folderName: String
    @Environment(\.dismiss) private var dismiss
    @State private var mountPath = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(
                title: "Remote-Mount “\(folderName)”",
                subtitle: "Initial-syncs the server-side folder into a local directory over the LAN."
            )

            VStack(alignment: .leading, spacing: 8) {
                Text("Mount Path")
                    .font(.headline)
                HStack {
                    TextField("/Users/me/mounts/remote-notes", text: $mountPath)
                        .textFieldStyle(.roundedBorder)
                    Button("Choose…") {
                        if let path = DirectoryPicker.pickDirectory(
                            title: "Choose Remote Mount Directory",
                            message: "The directory must be empty or not yet created.",
                            prompt: "Mount"
                        ) {
                            mountPath = path
                        }
                    }
                }
                Text("Must be an empty or non-existent directory; it is emptied on unmount.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }

            VirtualNotificationStrip(vmodel: vmodel)

            HStack {
                Spacer()
                Button("Cancel") { dismiss() }
                Button("Remote-Mount") {
                    Task {
                        let ok = await vmodel.remoteMount(name: folderName, at: mountPath)
                        if ok { dismiss() }
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(vmodel.isWorking || mountPath.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        .padding(20)
        .frame(width: 520)
    }
}

// MARK: - Notification strip + sheet targets

/// Error/message strip for the virtual-folder model, mirroring `NotificationStrip` (which is tied to
/// `AppModel`).
struct VirtualNotificationStrip: View {
    @ObservedObject var vmodel: VirtualFolderModel

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            if let message = vmodel.lastMessage {
                Label(message, systemImage: vmodel.lastError == nil ? "checkmark.circle" : "exclamationmark.triangle")
                    .font(.caption)
                    .foregroundStyle(vmodel.lastError == nil ? .green : .orange)
                    .lineLimit(3)
            }
            if let error = vmodel.lastError {
                Label(error, systemImage: "exclamationmark.triangle")
                    .font(.caption)
                    .foregroundStyle(.orange)
                    .lineLimit(4)
            }
        }
    }
}

/// Identifiable wrapper so `VirtualFolderConfig` (named by `name`) can drive `.sheet(item:)`.
struct FolderTarget: Identifiable {
    let name: String
    var id: String { name }
}

/// The per-mount live-sync "saved" marker. Native Finder copy progress comes free (the mount is a
/// real folder); this badge is the app-side indicator that direct changes have reached the
/// destinations: "Syncing… N pending" while a batch fans out, "✓ All changes saved" once it lands,
/// "Watching" when quiescent, and a warning when the last sync failed (it retries automatically).
struct SyncStatusView: View {
    let status: VirtualFolderSyncStatus

    var body: some View {
        Group {
            switch status {
            case .idle:
                StatusBadge(text: "Watching", color: .gray)
            case .syncing(let pendingCount):
                StatusBadge(text: "Syncing… \(pendingCount) pending", color: .orange)
            case .saved:
                StatusBadge(text: "✓ All changes saved", color: .green)
            case .error(let message):
                StatusBadge(text: "⚠ \(message)", color: .red)
            }
        }
        .accessibilityIdentifier(OKDiskAX.vfolderSyncStatus)
    }
}
