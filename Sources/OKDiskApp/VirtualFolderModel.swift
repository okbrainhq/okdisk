import Foundation
import OKDiskCore
import SwiftUI

/// The networking role this Mac takes for virtual folders, chosen in the Client/Server tab and
/// persisted across launches (see `VirtualFolderModel.mode`).
///
/// - `off`: no LAN sharing; only local virtual-folder management.
/// - `server`: exposes this Mac's virtual folders over the LAN (in-process server).
/// - `client`: mounts another Mac's virtual folders over the LAN. While in client mode the rest of
///   the app is gated, because a client host only supports remote virtual-folder mounts.
enum ClientServerMode: String, CaseIterable, Identifiable {
    case off
    case server
    case client

    var id: String { rawValue }

    var label: String {
        switch self {
        case .off: return "Off"
        case .server: return "Server"
        case .client: return "Client"
        }
    }
}

/// Owns the OKDiskCore virtual-folder objects and performs every (potentially blocking) operation
/// off the main actor.
///
/// The managers' mutating operations do synchronous disk I/O and take the destinations' `.okdisk.lock`
/// files, and a mount's initial sync copies a whole tree — so they must not run on the main thread.
/// Isolating them in an actor mirrors the existing `OperationCoordinator` actor, which already runs the
/// engine's blocking backup/restore work off the main actor. The `@MainActor VirtualFolderModel` is the
/// only thing that publishes UI state; this actor never touches SwiftUI.
/// A tiny thread-safe sink that forwards live-sync status changes from the watchers (background
/// queues) to whoever installs a handler (the model, on the main actor). Passing this into the
/// controller — rather than a closure that captures the controller `self` — sidesteps actor
/// definite-initialization/isolation restrictions in the controller's initializer.
final class VirtualFolderSyncStatusSink: @unchecked Sendable {
    private let lock = NSLock()
    private var handler: ((String, Bool, VirtualFolderSyncStatus) -> Void)?

    func setHandler(_ handler: ((String, Bool, VirtualFolderSyncStatus) -> Void)?) {
        lock.lock()
        self.handler = handler
        lock.unlock()
    }

    func emit(name: String, remote: Bool, status: VirtualFolderSyncStatus) {
        lock.lock()
        let handler = self.handler
        lock.unlock()
        handler?(name, remote, status)
    }
}

actor VirtualFolderController {
    let manager: VirtualFolderManager
    let mountManager: MirroredVirtualFolderMountManager

    private var server: VirtualFolderServer?
    private var serverPort: UInt16 = 0

    private var client: VirtualFolderClient?
    private var remoteManager: RemoteVirtualFolderMountManager?
    private var remoteHost: String = ""
    private var remotePort: UInt16 = 0

    /// Forwards watcher status changes to the model. Captured (not `self`) by the mount managers'
    /// status closures so the controller's initializer never references `self` before it is ready.
    private let syncStatusSink: VirtualFolderSyncStatusSink

    init(engine: OKDiskEngine, syncStatusSink: VirtualFolderSyncStatusSink) {
        let manager = VirtualFolderManager(engine: engine)
        self.manager = manager
        self.syncStatusSink = syncStatusSink
        // Live sync ON for the app: direct Finder/terminal edits in a mount dir propagate to the
        // primary + replicas, and status changes flow to the model through the sink.
        self.mountManager = MirroredVirtualFolderMountManager(
            manager: manager,
            liveSync: true,
            onStatusChange: { name, status in
                syncStatusSink.emit(name: name, remote: false, status: status)
            }
        )
    }

    // MARK: - Folder lifecycle

    func listVirtualFolders() throws -> [VirtualFolderConfig] {
        try manager.listVirtualFolders()
    }

    @discardableResult
    func createVirtualFolder(name: String, replicaCount: Int) throws -> VirtualFolderConfig {
        try manager.createVirtualFolder(name: name, replicaCount: replicaCount)
    }

    /// Deletes a virtual folder and its data on every destination (primary + online replicas; the DB
    /// row is dropped). Offline non-primary replicas are skipped and reported.
    @discardableResult
    func deleteVirtualFolder(name: String) throws -> VirtualFolderOpResult {
        // Defense in depth: the UI already disables Delete while the folder is mounted, but a
        // programmatic delete while a live-sync watcher is running would orphan the watcher on a
        // deleted tree — reject it here too.
        guard !mountManager.isMounted(name: name) else {
            throw OKDiskError.invalidConfig("Virtual folder is mounted; unmount it before deleting: \(name)")
        }
        return try manager.deleteVirtualFolder(name: name)
    }

    /// Maps store ID → canonical destination path, for showing where a folder's primary/replicas live.
    func storePathMap() throws -> [String: String] {
        var map: [String: String] = [:]
        for status in try manager.engine.listDestinations() {
            if let storeID = status.storeID, let path = status.canonicalRootPath {
                map[storeID] = path
            }
        }
        return map
    }

    // MARK: - Local mounts

    func mountLocal(name: String, at path: String) throws -> MirroredVirtualFolderMountInfo {
        try mountManager.mount(name: name, at: path).info
    }

    func unmountLocal(name: String) throws {
        try mountManager.unmount(name: name)
    }

    func listLocalMounts() -> [MirroredVirtualFolderMountInfo] {
        mountManager.listMounts()
    }

    // MARK: - LAN server (in-process)

    func startServer(port: UInt16) async throws -> UInt16 {
        guard server == nil else { return serverPort }
        let server = VirtualFolderServer(manager: manager, port: port)
        let bound = try await server.start()
        self.server = server
        self.serverPort = bound
        return bound
    }

    func stopServer() {
        server?.stop()
        server = nil
        serverPort = 0
    }

    func serverStatus() -> (running: Bool, port: UInt16) {
        (server != nil, serverPort)
    }

    // MARK: - Client mode (remote mounts)

    func connectClient(host: String, port: UInt16) async throws -> [VirtualFolderConfig] {
        let client = VirtualFolderClient(host: host, port: port)
        try await client.connect()
        let folders: [VirtualFolderConfig]
        do {
            folders = try await client.listVirtualFolders()
        } catch {
            client.close()
            throw error
        }
        self.client = client
        let sink = self.syncStatusSink
        self.remoteManager = RemoteVirtualFolderMountManager(
            client: client,
            host: host,
            port: port,
            liveSync: true,
            onStatusChange: { name, status in
                sink.emit(name: name, remote: true, status: status)
            }
        )
        self.remoteHost = host
        self.remotePort = port
        return folders
    }

    func disconnectClient() {
        client?.close()
        client = nil
        remoteManager = nil
        remoteHost = ""
        remotePort = 0
    }

    func refreshRemoteFolders() async throws -> [VirtualFolderConfig] {
        guard let client else { throw OKDiskError.unrecoverable("Not connected to a virtual folder server") }
        return try await client.listVirtualFolders()
    }

    func remoteMount(name: String, at path: String) async throws -> RemoteVirtualFolderMountInfo {
        guard let remoteManager else { throw OKDiskError.unrecoverable("Not connected to a virtual folder server") }
        let mount = try await remoteManager.mount(name: name, at: path)
        return RemoteVirtualFolderMountInfo(
            name: mount.name,
            mountPath: mount.mountPath,
            host: remoteHost,
            port: remotePort,
            mountedAt: mount.mountedAt
        )
    }

    func remoteUnmount(name: String) throws {
        guard let remoteManager else { throw OKDiskError.unrecoverable("Not connected to a virtual folder server") }
        try remoteManager.unmount(name: name)
    }

    func listRemoteMounts() -> [RemoteVirtualFolderMountInfo] {
        remoteManager?.listMounts() ?? []
    }

    /// Stops the in-process server and closes any client connection. Called on app shutdown.
    func shutdown() {
        stopServer()
        disconnectClient()
    }
}

/// The UI-facing model for the Virtual Folders tab. A thin `@MainActor` wrapper over
/// `VirtualFolderController` that holds `@Published` state and mirrors `AppModel`'s
/// `isWorking` / `lastError` / `lastMessage` patterns. All blocking work is delegated to the controller
/// actor, so the UI thread is never blocked by disk or network I/O.
@MainActor
final class VirtualFolderModel: ObservableObject {
    // Local virtual folders + mounts.
    @Published var virtualFolders: [VirtualFolderConfig] = []
    @Published var localMounts: [MirroredVirtualFolderMountInfo] = []
    @Published var storePaths: [String: String] = [:]

    // Per-mount live-sync status (the "saved" marker), keyed by folder name. Updated live via the
    // controller's status handler and reconciled on refresh.
    @Published var localMountSync: [String: VirtualFolderSyncStatus] = [:]
    @Published var remoteMountSync: [String: VirtualFolderSyncStatus] = [:]

    // In-process LAN server.
    @Published var serverRunning = false
    @Published var serverPort: UInt16 = 0

    // Client mode (remote mounts).
    @Published var remoteConnected = false
    @Published var remoteHost: String = ""
    @Published var remotePort: UInt16 = 0
    @Published var remoteFolders: [VirtualFolderConfig] = []
    @Published var remoteMounts: [RemoteVirtualFolderMountInfo] = []

    /// The selected Client/Server role, persisted across launches via `UserDefaults`. The default
    /// value is loaded from the store (so `didSet` does not fire during initialization); subsequent
    /// changes are written back and apply role side-effects (stopping the server / disconnecting the
    /// client as appropriate for the new role).
    @Published var mode: ClientServerMode = VirtualFolderModel.loadStoredMode() {
        didSet {
            guard mode != oldValue else { return }
            UserDefaults.standard.set(mode.rawValue, forKey: VirtualFolderModel.modeDefaultsKey)
            applyModeSideEffects(from: oldValue)
        }
    }

    /// True when this Mac is configured as a client. While in client mode the rest of the app is
    /// gated and the Virtual Folders tab shows only remote-mount UI (a client host only supports
    /// remote virtual-folder mounts).
    var isClientMode: Bool { mode == .client }

    // Notification / busy state (mirrors AppModel).
    @Published var lastError: String?
    @Published var lastMessage: String?
    @Published var isWorking = false
    @Published var lastUpdated: Date?

    /// False only in the injected-service preview path, where there is no real engine to drive.
    let isAvailable: Bool

    private let controller: VirtualFolderController?

    /// `UserDefaults` key for the persisted Client/Server `mode`.
    private static let modeDefaultsKey = "okdisk.virtualFolder.clientServerMode"

    /// Loads the persisted `mode` (defaulting to `.off`). Used as the property's default value so the
    /// `didSet` observer does not fire during initialization.
    private static func loadStoredMode() -> ClientServerMode {
        guard let raw = UserDefaults.standard.string(forKey: modeDefaultsKey) else { return .off }
        return ClientServerMode(rawValue: raw) ?? .off
    }

    init(engine: OKDiskEngine?) {
        if let engine {
            let sink = VirtualFolderSyncStatusSink()
            let controller = VirtualFolderController(engine: engine, syncStatusSink: sink)
            self.controller = controller
            self.isAvailable = true
            // Watcher status changes arrive on background queues; publish them on the main actor.
            sink.setHandler { [weak self] name, remote, status in
                Task { @MainActor [weak self] in
                    guard let self else { return }
                    if remote {
                        self.remoteMountSync[name] = status
                    } else {
                        self.localMountSync[name] = status
                    }
                }
            }
        } else {
            self.controller = nil
            self.isAvailable = false
        }
    }

    func shutdown() async {
        await controller?.shutdown()
    }

    // MARK: - Refresh

    func refresh() async {
        guard let controller else { return }
        do {
            virtualFolders = try await controller.listVirtualFolders()
            storePaths = (try? await controller.storePathMap()) ?? [:]
        } catch {
            setError(error)
        }
        localMounts = await controller.listLocalMounts()
        let status = await controller.serverStatus()
        serverRunning = status.running
        serverPort = status.port
        remoteMounts = await controller.listRemoteMounts()
        // Reconcile the live-sync status maps with the current mount lists (also prunes entries for
        // folders that have since been unmounted).
        var localSync: [String: VirtualFolderSyncStatus] = [:]
        for mount in localMounts {
            localSync[mount.name] = localMountSync[mount.name] ?? mount.syncStatus
        }
        localMountSync = localSync
        var remoteSync: [String: VirtualFolderSyncStatus] = [:]
        for mount in remoteMounts {
            remoteSync[mount.name] = remoteMountSync[mount.name] ?? mount.syncStatus
        }
        remoteMountSync = remoteSync
        lastUpdated = Date()
    }

    // MARK: - Folder lifecycle

    @discardableResult
    func createVirtualFolder(name: String, replicaCount: Int) async -> Bool {
        await run("Creating virtual folder") {
            _ = try await self.requireController().createVirtualFolder(name: name, replicaCount: replicaCount)
        }
    }

    /// Deletes a virtual folder and its data on every destination. The UI requires the folder to be
    /// unmounted first, so no mount cleanup is needed here (the mount is a separate list).
    @discardableResult
    func deleteVirtualFolder(name: String) async -> Bool {
        await run("Deleting \(name)") {
            _ = try await self.requireController().deleteVirtualFolder(name: name)
        }
    }

    // MARK: - Local mounts

    @discardableResult
    func mountLocal(name: String, at path: String) async -> Bool {
        await run("Mounting \(name)") {
            _ = try await self.requireController().mountLocal(name: name, at: path)
        }
    }

    @discardableResult
    func unmountLocal(name: String) async -> Bool {
        await run("Unmounting \(name)") {
            try await self.requireController().unmountLocal(name: name)
        }
    }

    func localMount(for name: String) -> MirroredVirtualFolderMountInfo? {
        localMounts.first { $0.name == name }
    }

    // MARK: - LAN server

    @discardableResult
    func startServer(port: UInt16) async -> Bool {
        await run("Starting virtual folder server") {
            _ = try await self.requireController().startServer(port: port)
        }
    }

    @discardableResult
    func stopServer() async -> Bool {
        await run("Stopping virtual folder server") {
            await self.controller?.stopServer()
        }
    }

    // MARK: - Client mode

    @discardableResult
    func connect(host: String, port: UInt16) async -> Bool {
        guard let controller else { return false }
        let trimmed = host.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            lastError = "Enter a server host first."
            return false
        }
        isWorking = true
        lastError = nil
        lastMessage = "Connecting to \(trimmed):\(port)…"
        defer { isWorking = false }
        do {
            let folders = try await controller.connectClient(host: trimmed, port: port)
            remoteConnected = true
            remoteHost = trimmed
            remotePort = port
            remoteFolders = folders
            lastMessage = "Connected to \(trimmed):\(port)."
            await refresh()
            return true
        } catch {
            remoteConnected = false
            setError(error)
            await refresh()
            return false
        }
    }

    func disconnect() {
        Task { await controller?.disconnectClient() }
        remoteConnected = false
        remoteFolders = []
        remoteMounts = []
        lastMessage = "Disconnected."
    }

    @discardableResult
    func refreshRemoteFolders() async -> Bool {
        guard let controller else { return false }
        do {
            remoteFolders = try await controller.refreshRemoteFolders()
            return true
        } catch {
            setError(error)
            return false
        }
    }

    @discardableResult
    func remoteMount(name: String, at path: String) async -> Bool {
        await run("Remote-mounting \(name)") {
            _ = try await self.requireController().remoteMount(name: name, at: path)
        }
    }

    @discardableResult
    func remoteUnmount(name: String) async -> Bool {
        await run("Remote-unmounting \(name)") {
            try await self.requireController().remoteUnmount(name: name)
        }
    }

    // MARK: - Helpers

    /// Applies the side-effects of a `mode` change so the role stays consistent: leaving a role stops
    /// what that role was running. Each branch refreshes published state (via `stopServer`/`disconnect`)
    /// so the Client/Server UI never shows a stale running/connected state after a switch.
    private func applyModeSideEffects(from oldValue: ClientServerMode) {
        switch mode {
        case .off:
            if remoteConnected { disconnect() }
            if serverRunning { Task { await self.stopServer() } }
        case .server:
            // A server exposes its own folders; it is not simultaneously a client.
            if remoteConnected { disconnect() }
        case .client:
            // A client mounts remote folders; it does not simultaneously serve its own.
            if serverRunning { Task { await self.stopServer() } }
        }
    }

    /// Human-readable description of a store ID, appending its destination path when known.
    func describeStore(_ storeID: String) -> String {
        if let path = storePaths[storeID] { return "\(storeID) (\(path))" }
        return storeID
    }

    func clearNotifications() {
        lastError = nil
        lastMessage = nil
    }

    private func requireController() throws -> VirtualFolderController {
        guard let controller else { throw OKDiskError.unrecoverable("Virtual folders are unavailable in this environment") }
        return controller
    }

    /// Mirrors `AppModel.runMutation`: guards against overlapping work, sets the busy/notification
    /// state, runs the body, then refreshes. Errors surface through `lastError`.
    @discardableResult
    private func run(_ label: String, body: () async throws -> Void) async -> Bool {
        guard controller != nil else {
            lastError = "Virtual folders are unavailable in this environment."
            return false
        }
        guard !isWorking else {
            lastError = "Another virtual folder operation is already running."
            return false
        }
        isWorking = true
        lastError = nil
        lastMessage = "\(label)…"
        defer { isWorking = false }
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

    private func setError(_ error: Error) {
        if let okdisk = error as? OKDiskError {
            lastError = okdisk.description
        } else {
            lastError = error.localizedDescription
        }
        lastMessage = nil
    }
}
