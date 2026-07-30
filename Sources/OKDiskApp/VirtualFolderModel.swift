import Foundation
import OKDiskCore
import SwiftUI

/// Owns the OKDiskCore virtual-folder objects and performs every (potentially blocking) operation
/// off the main actor.
///
/// The managers' mutating operations do synchronous disk I/O and take the destinations' `.okdisk.lock`
/// files, and a mount's initial sync copies a whole tree — so they must not run on the main thread.
/// Isolating them in an actor mirrors the existing `OperationCoordinator` actor, which already runs the
/// engine's blocking backup/restore work off the main actor. The `@MainActor VirtualFolderModel` is the
/// only thing that publishes UI state; this actor never touches SwiftUI.
actor VirtualFolderController {
    let manager: VirtualFolderManager
    let mountManager: VirtualFolderMountManager

    private var server: VirtualFolderServer?
    private var serverPort: UInt16 = 0

    private var client: VirtualFolderClient?
    private var remoteManager: RemoteVirtualFolderMountManager?
    private var remoteHost: String = ""
    private var remotePort: UInt16 = 0

    init(engine: OKDiskEngine) {
        let manager = VirtualFolderManager(engine: engine)
        self.manager = manager
        self.mountManager = VirtualFolderMountManager(manager: manager)
    }

    // MARK: - Folder lifecycle

    func listVirtualFolders() throws -> [VirtualFolderConfig] {
        try manager.listVirtualFolders()
    }

    @discardableResult
    func createVirtualFolder(name: String, replicaCount: Int) throws -> VirtualFolderConfig {
        try manager.createVirtualFolder(name: name, replicaCount: replicaCount)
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

    // MARK: - Browsing + direct file operations (fan out to primary + replicas; no mount required)

    func listTree(name: String) throws -> [VirtualFileNode] {
        try manager.listTree(name: name)
    }

    @discardableResult
    func writeFile(name: String, relativePath: String, data: Data) throws -> VirtualFolderOpResult {
        try manager.writeFile(name: name, relativePath: relativePath, data: data)
    }

    @discardableResult
    func mkdir(name: String, relativePath: String) throws -> VirtualFolderOpResult {
        try manager.mkdir(name: name, relativePath: relativePath)
    }

    @discardableResult
    func delete(name: String, relativePath: String) throws -> VirtualFolderOpResult {
        try manager.delete(name: name, relativePath: relativePath)
    }

    @discardableResult
    func rename(name: String, from: String, to: String) throws -> VirtualFolderOpResult {
        try manager.rename(name: name, from: from, to: to)
    }

    // MARK: - Local mounts

    func mountLocal(name: String, at path: String) throws -> VirtualFolderMountInfo {
        try mountManager.mount(name: name, at: path).info
    }

    func unmountLocal(name: String) throws {
        try mountManager.unmount(name: name)
    }

    func listLocalMounts() -> [VirtualFolderMountInfo] {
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
        self.remoteManager = RemoteVirtualFolderMountManager(client: client, host: host, port: port)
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
    @Published var localMounts: [VirtualFolderMountInfo] = []
    @Published var storePaths: [String: String] = [:]

    // In-process LAN server.
    @Published var serverRunning = false
    @Published var serverPort: UInt16 = 0

    // Client mode (remote mounts).
    @Published var remoteConnected = false
    @Published var remoteHost: String = ""
    @Published var remotePort: UInt16 = 0
    @Published var remoteFolders: [VirtualFolderConfig] = []
    @Published var remoteMounts: [RemoteVirtualFolderMountInfo] = []

    // Notification / busy state (mirrors AppModel).
    @Published var lastError: String?
    @Published var lastMessage: String?
    @Published var isWorking = false
    @Published var lastUpdated: Date?

    /// False only in the injected-service preview path, where there is no real engine to drive.
    let isAvailable: Bool

    private let controller: VirtualFolderController?

    init(engine: OKDiskEngine?) {
        if let engine {
            self.controller = VirtualFolderController(engine: engine)
            self.isAvailable = true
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
        lastUpdated = Date()
    }

    // MARK: - Folder lifecycle

    @discardableResult
    func createVirtualFolder(name: String, replicaCount: Int) async -> Bool {
        await run("Creating virtual folder") {
            _ = try await self.requireController().createVirtualFolder(name: name, replicaCount: replicaCount)
        }
    }

    // MARK: - Browsing + file operations

    func loadTree(name: String) async -> [VirtualFileNode] {
        guard let controller else { return [] }
        do {
            return try await controller.listTree(name: name)
        } catch {
            setError(error)
            return []
        }
    }

    @discardableResult
    func writeFile(name: String, relativePath: String, text: String) async -> Bool {
        await run("Writing \(relativePath)") {
            _ = try await self.requireController().writeFile(name: name, relativePath: relativePath, data: Data(text.utf8))
        }
    }

    @discardableResult
    func makeDirectory(name: String, relativePath: String) async -> Bool {
        await run("Creating \(relativePath)") {
            _ = try await self.requireController().mkdir(name: name, relativePath: relativePath)
        }
    }

    @discardableResult
    func delete(name: String, relativePath: String) async -> Bool {
        await run("Deleting \(relativePath)") {
            _ = try await self.requireController().delete(name: name, relativePath: relativePath)
        }
    }

    @discardableResult
    func rename(name: String, from: String, to: String) async -> Bool {
        await run("Renaming \(from)") {
            _ = try await self.requireController().rename(name: name, from: from, to: to)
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

    func localMount(for name: String) -> VirtualFolderMountInfo? {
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
