import AppKit
import OKDiskCore
import SwiftUI

// MARK: - Tab container

struct VirtualFoldersWindow: View {
    @ObservedObject var model: AppModel
    @ObservedObject var vmodel: VirtualFolderModel

    @State private var showingCreate = false
    @State private var browsingFolder: FolderTarget?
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
                    subtitle: "Live, replicated folders that stay consistent across destinations on every write."
                )

                VirtualNotificationStrip(vmodel: vmodel)

                if !vmodel.isAvailable {
                    EmptyState(
                        title: "Virtual folders unavailable",
                        message: "This environment has no OKDisk engine to drive virtual folders."
                    )
                } else {
                    virtualFoldersCard
                    localMountsCard
                    serverCard
                    remoteCard
                }
            }
            .frame(maxWidth: .infinity, alignment: .topLeading)
        }
        .dashboardPaneLayout()
        .task { await vmodel.refresh() }
        .sheet(isPresented: $showingCreate) {
            CreateVirtualFolderSheet(vmodel: vmodel)
        }
        .sheet(item: $browsingFolder) { target in
            BrowseVirtualFolderSheet(vmodel: vmodel, folderName: target.name)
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
                            browsingFolder = FolderTarget(name: folder.name)
                        } onMount: {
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
        SectionCard("Local Mounts", systemImage: "externaldrive.badge.timemachine") {
            if vmodel.localMounts.isEmpty {
                EmptyState(
                    title: "No active local mounts",
                    message: "Mount a virtual folder to mirror it into a local directory with write-through to the destinations."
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

    // MARK: LAN server

    private var serverCard: some View {
        SectionCard("LAN Server", systemImage: "antenna.radiowaves.left.and.right") {
            ServerControls(vmodel: vmodel)
        }
    }

    // MARK: Remote (client mode)

    private var remoteCard: some View {
        SectionCard("Remote (Client Mode)", systemImage: "network") {
            RemoteControls(
                vmodel: vmodel,
                onRemoteMount: { name in remoteMountingFolder = FolderTarget(name: name) }
            )
        }
    }
}

// MARK: - Folder row

struct VirtualFolderRow: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let folder: VirtualFolderConfig
    let onBrowse: () -> Void
    let onMount: () -> Void

    private var isMounted: Bool { vmodel.localMount(for: folder.name) != nil }

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 8) {
                Image(systemName: "folder.fill")
                    .foregroundStyle(.blue)
                Text(folder.name)
                    .font(.headline)
                StatusBadge(text: "\(folder.replicaStoreIDs.count) replica\(folder.replicaStoreIDs.count == 1 ? "" : "s")", color: .blue)
                if isMounted {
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
                Button {
                    onBrowse()
                } label: {
                    Label("Browse", systemImage: "list.bullet")
                }
                .accessibilityIdentifier(OKDiskAX.vfolderBrowse)

                if isMounted {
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

                Spacer()
            }
        }
        .padding(12)
        .background(Color(nsColor: .controlBackgroundColor))
        .clipShape(RoundedRectangle(cornerRadius: 12))
        .accessibilityIdentifier("okdisk.vfolder.row")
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

struct LocalMountSheet: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let folderName: String
    @Environment(\.dismiss) private var dismiss
    @State private var mountPath = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(
                title: "Mount “\(folderName)”",
                subtitle: "Initial-syncs the primary into a local directory, then writes through to the destinations."
            )

            VStack(alignment: .leading, spacing: 8) {
                Text("Mount Path")
                    .font(.headline)
                HStack {
                    TextField("/Users/me/mounts/notes", text: $mountPath)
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
                Text("Must be an empty or non-existent directory; it is kept on unmount.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }

            VirtualNotificationStrip(vmodel: vmodel)

            HStack {
                Spacer()
                Button("Cancel") { dismiss() }
                Button("Mount") {
                    Task {
                        let ok = await vmodel.mountLocal(name: folderName, at: mountPath)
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

// MARK: - Browse sheet

struct BrowseVirtualFolderSheet: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let folderName: String
    @Environment(\.dismiss) private var dismiss

    @State private var nodes: [VirtualFileNode] = []
    @State private var showingNewFile = false
    @State private var showingNewFolder = false
    @State private var renamingNode: NodeTarget?
    @State private var deletingNode: NodeTarget?

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            WindowHeader(
                title: "Browse “\(folderName)”",
                subtitle: "Read from the primary. Writes fan out to the primary and every online replica."
            )

            HStack {
                Button {
                    showingNewFile = true
                } label: {
                    Label("New File…", systemImage: "doc.badge.plus")
                }
                .disabled(vmodel.isWorking)

                Button {
                    showingNewFolder = true
                } label: {
                    Label("New Folder…", systemImage: "folder.badge.plus")
                }
                .disabled(vmodel.isWorking)

                Button("Refresh") { Task { await reload() } }

                Spacer()

                Button("Done") { dismiss() }
            }

            VirtualNotificationStrip(vmodel: vmodel)

            if nodes.isEmpty {
                EmptyState(title: "Empty folder", message: "Use New File or New Folder to add content.")
            } else {
                List(nodes, id: \.relativePath) { node in
                    HStack(spacing: 8) {
                        Image(systemName: node.kind == .directory ? "folder.fill" : "doc")
                            .foregroundStyle(node.kind == .directory ? .blue : .secondary)
                        Text(node.relativePath)
                            .font(.system(.body, design: .monospaced))
                            .lineLimit(1)
                            .truncationMode(.middle)
                        Spacer()
                        if node.kind != .directory {
                            Text(ByteCountFormatter.string(fromByteCount: node.size, countStyle: .file))
                                .font(.caption)
                                .foregroundStyle(.secondary)
                        }
                    }
                    .contextMenu {
                        Button {
                            renamingNode = NodeTarget(node: node)
                        } label: {
                            Label("Rename…", systemImage: "pencil")
                        }
                        Button(role: .destructive) {
                            deletingNode = NodeTarget(node: node)
                        } label: {
                            Label("Delete", systemImage: "trash")
                        }
                    }
                }
                .listStyle(.inset)
            }
        }
        .padding(20)
        .frame(width: 640, height: 520)
        .task { await reload() }
        .accessibilityIdentifier(OKDiskAX.vfolderBrowse)
        .sheet(isPresented: $showingNewFile) {
            NewFileSheet(vmodel: vmodel, folderName: folderName) { await reload() }
        }
        .sheet(isPresented: $showingNewFolder) {
            NewFolderSheet(vmodel: vmodel, folderName: folderName) { await reload() }
        }
        .sheet(item: $renamingNode) { target in
            RenameSheet(vmodel: vmodel, folderName: folderName, from: target.node.relativePath) { await reload() }
        }
        .alert("Delete “\(deletingNode?.node.relativePath ?? "")”?", isPresented: deletePresented) {
            Button("Delete", role: .destructive) {
                if let node = deletingNode?.node {
                    Task {
                        await vmodel.delete(name: folderName, relativePath: node.relativePath)
                        await reload()
                    }
                }
            }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("This deletes the path on the primary and every online replica. This cannot be undone.")
        }
    }

    private var deletePresented: Binding<Bool> {
        Binding(
            get: { deletingNode != nil },
            set: { if !$0 { deletingNode = nil } }
        )
    }

    private func reload() async {
        nodes = await vmodel.loadTree(name: folderName)
    }
}

struct NewFileSheet: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let folderName: String
    let onDone: () async -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var relativePath = ""
    @State private var content = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(title: "New File", subtitle: "Written to the primary and every online replica.")

            TextField("Relative path (e.g. notes/todo.txt)", text: $relativePath)
                .textFieldStyle(.roundedBorder)

            VStack(alignment: .leading, spacing: 6) {
                Text("Content")
                    .font(.headline)
                TextEditor(text: $content)
                    .frame(height: 140)
                    .font(.system(.body, design: .monospaced))
                    .overlay(RoundedRectangle(cornerRadius: 6).stroke(Color.secondary.opacity(0.25)))
            }

            VirtualNotificationStrip(vmodel: vmodel)

            HStack {
                Spacer()
                Button("Cancel") { dismiss() }
                Button("Write") {
                    Task {
                        let ok = await vmodel.writeFile(name: folderName, relativePath: relativePath, text: content)
                        if ok {
                            await onDone()
                            dismiss()
                        }
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(vmodel.isWorking || relativePath.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        .padding(20)
        .frame(width: 480)
    }
}

struct NewFolderSheet: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let folderName: String
    let onDone: () async -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var relativePath = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(title: "New Folder", subtitle: "Created on the primary and every online replica.")

            TextField("Relative path (e.g. notes/archive)", text: $relativePath)
                .textFieldStyle(.roundedBorder)

            VirtualNotificationStrip(vmodel: vmodel)

            HStack {
                Spacer()
                Button("Cancel") { dismiss() }
                Button("Create") {
                    Task {
                        let ok = await vmodel.makeDirectory(name: folderName, relativePath: relativePath)
                        if ok {
                            await onDone()
                            dismiss()
                        }
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(vmodel.isWorking || relativePath.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        .padding(20)
        .frame(width: 440)
    }
}

struct RenameSheet: View {
    @ObservedObject var vmodel: VirtualFolderModel
    let folderName: String
    let from: String
    let onDone: () async -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var to: String

    init(vmodel: VirtualFolderModel, folderName: String, from: String, onDone: @escaping () async -> Void) {
        self.vmodel = vmodel
        self.folderName = folderName
        self.from = from
        self.onDone = onDone
        _to = State(initialValue: from)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            WindowHeader(title: "Rename", subtitle: "Applied on the primary and every online replica.")

            LabeledText(label: "From", value: from)
            TextField("New relative path", text: $to)
                .textFieldStyle(.roundedBorder)

            VirtualNotificationStrip(vmodel: vmodel)

            HStack {
                Spacer()
                Button("Cancel") { dismiss() }
                Button("Rename") {
                    Task {
                        let ok = await vmodel.rename(name: folderName, from: from, to: to)
                        if ok {
                            await onDone()
                            dismiss()
                        }
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(vmodel.isWorking || to.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || to == from)
            }
        }
        .padding(20)
        .frame(width: 440)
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
                Text("Must be an empty or non-existent directory; it is kept on unmount.")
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

/// Identifiable wrapper so a `VirtualFileNode` can drive `.sheet(item:)` (keyed by relative path).
struct NodeTarget: Identifiable {
    let node: VirtualFileNode
    var id: String { node.relativePath }
}
