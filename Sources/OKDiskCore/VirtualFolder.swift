import Darwin
import Foundation

/// A **virtual folder** is a real folder on disk at `<destRoot>/virtual/<name>/` on a PRIMARY
/// destination (the source of truth), with optional **replicas** at the same path on other
/// destinations. Unlike a backed-up source folder, there is no per-file database and no mirror pass:
/// the folder on disk IS the source of truth, and every mutating file operation fans out to the
/// primary plus all online replicas synchronously. Reads always come from the primary.
///
/// Folder-level config lives in the local DB's `virtual_folders` table; a self-describing
/// `virtual.json`-style marker is written as a **sibling** of the content folder (never inside it, so
/// `listTree`/`readFile` never see it), mirroring the `folder.json` marker pattern used by backups.
public struct VirtualFolderConfig: Codable, Equatable, Sendable {
    /// The virtual folder's name — a single safe path component under `<destRoot>/virtual/`.
    public var name: String
    /// The store that is the source of truth. Reads come from here; a write fails if it is offline.
    public var primaryStoreID: String
    /// Every store that holds a copy, **including the primary**. Writes fan out to the online ones.
    public var replicaStoreIDs: [String]
    public var createdAt: String
    public var updatedAt: String

    enum CodingKeys: String, CodingKey {
        case name
        case primaryStoreID = "primary_store_id"
        case replicaStoreIDs = "replica_store_ids"
        case createdAt = "created_at"
        case updatedAt = "updated_at"
    }

    public init(
        name: String,
        primaryStoreID: String,
        replicaStoreIDs: [String],
        createdAt: String = okdiskNowUTC(),
        updatedAt: String = okdiskNowUTC()
    ) {
        self.name = name
        self.primaryStoreID = primaryStoreID
        self.replicaStoreIDs = replicaStoreIDs
        self.createdAt = createdAt
        self.updatedAt = updatedAt
    }
}

/// The kind of a node returned by `listTree`.
public enum VirtualNodeKind: String, Codable, Sendable {
    case directory
    case regularFile
    case symlink
}

/// A single entry in a virtual folder tree, as returned by `VirtualFolderManager.listTree`.
public struct VirtualFileNode: Codable, Equatable, Sendable {
    public var relativePath: String
    public var kind: VirtualNodeKind
    public var size: Int64

    public init(relativePath: String, kind: VirtualNodeKind, size: Int64) {
        self.relativePath = relativePath
        self.kind = kind
        self.size = size
    }
}

/// The outcome of a mutating virtual-folder file operation across the primary + replicas.
///
/// `writtenStoreIDs` are the stores the operation was applied to (always includes the primary on
/// success). `skippedOfflineStoreIDs` are configured replicas that are currently offline and were
/// therefore skipped rather than failing the whole operation (design direction: "skip + report").
public struct VirtualFolderOpResult: Codable, Equatable, Sendable {
    public var writtenStoreIDs: [String]
    public var skippedOfflineStoreIDs: [String]

    public init(writtenStoreIDs: [String] = [], skippedOfflineStoreIDs: [String] = []) {
        self.writtenStoreIDs = writtenStoreIDs
        self.skippedOfflineStoreIDs = skippedOfflineStoreIDs
    }
}

/// The self-describing marker written as a **sibling** of each virtual folder's content directory on
/// a destination (`<destRoot>/virtual/<name>.virtual.json`). Mirrors `FolderMarker`/`folder.json`:
/// written atomically (tmp + rename) so a lost local database can be rebuilt by scanning destinations.
struct VirtualFolderMarker: Codable, Equatable {
    var version: Int
    var name: String
    var primaryStoreID: String
    var replicaStoreIDs: [String]
    var createdAt: String
    var updatedAt: String

    enum CodingKeys: String, CodingKey {
        case version
        case name
        case primaryStoreID = "primary_store_id"
        case replicaStoreIDs = "replica_store_ids"
        case createdAt = "created_at"
        case updatedAt = "updated_at"
    }

    init(config: VirtualFolderConfig) {
        self.version = 1
        self.name = config.name
        self.primaryStoreID = config.primaryStoreID
        self.replicaStoreIDs = config.replicaStoreIDs
        self.createdAt = config.createdAt
        self.updatedAt = config.updatedAt
    }
}

enum VirtualMarkerStore {
    /// The content directory for a virtual folder on a destination: `<destRoot>/virtual/<name>`.
    static func contentRoot(destinationRoot: String, name: String) -> String {
        destinationRoot + "/virtual/" + name
    }

    /// The marker path for a virtual folder on a destination: a sibling of the content directory,
    /// never inside it (so file ops and `listTree` never see it).
    static func markerPath(destinationRoot: String, name: String) -> String {
        destinationRoot + "/virtual/" + name + ".virtual.json"
    }

    /// Atomically writes (or refreshes) the marker for `config` on the destination rooted at
    /// `destinationRoot`. The parent `virtual/` directory is created if needed.
    static func write(_ config: VirtualFolderConfig, toDestinationRoot destinationRoot: String) throws {
        let marker = VirtualFolderMarker(config: config)
        let data = try okdiskJSONEncoder(pretty: true).encode(marker)
        try okdiskAtomicWrite(data, to: markerPath(destinationRoot: destinationRoot, name: config.name))
    }

    /// Reads the marker for a virtual folder on a destination, or `nil` if absent/unreadable.
    static func read(destinationRoot: String, name: String) -> VirtualFolderMarker? {
        let path = markerPath(destinationRoot: destinationRoot, name: name)
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else { return nil }
        return try? okdiskJSONDecoder().decode(VirtualFolderMarker.self, from: data)
    }

    /// Removes the marker for a virtual folder on a destination (best-effort).
    static func remove(destinationRoot: String, name: String) {
        try? okdiskRemoveItemIfExists(markerPath(destinationRoot: destinationRoot, name: name))
    }
}

/// Manages virtual folders: creation/listing plus replica-aware file operations.
///
/// Writes (`writeFile`, `delete`, `rename`, `mkdir`) fan out to the primary plus every **online**
/// replica, each applied atomically (tmp + rename + fsync) after relative-path validation. Offline
/// non-primary replicas are skipped and reported in the result rather than failing the operation.
/// The primary is the source of truth: if it is offline, a write fails, and reads (`readFile`,
/// `listTree`) always come from it.
public final class VirtualFolderManager {
    public let engine: OKDiskEngine

    public init(engine: OKDiskEngine) {
        self.engine = engine
    }

    // MARK: - Folder lifecycle

    /// Creates a virtual folder, choosing the primary deterministically (smallest online store ID)
    /// and pinning up to `replicaCount` online stores (including the primary). The content directory
    /// and marker are created on every pinned online store, and the config is persisted to the DB.
    @discardableResult
    public func createVirtualFolder(name: String, replicaCount: Int = 1) throws -> VirtualFolderConfig {
        let validatedName = try Self.validateName(name)
        let state = try engine.loadState()
        guard !state.connected.isEmpty else { throw OKDiskError.noDestinations }
        guard engine.localStore.virtualFolder(name: validatedName) == nil else {
            throw OKDiskError.invalidConfig("Virtual folder already exists: \(validatedName)")
        }

        // Deterministic placement mirroring backup pinning: sorted online store IDs, primary first,
        // pin up to `replicaCount` (a shortfall is allowed and reported at write time by skipping).
        let onlineIDs = state.connected.map(\.storeID).sorted()
        let primary = onlineIDs[0]
        let clampedCount = max(1, replicaCount)
        let selected = Array(onlineIDs.prefix(clampedCount)).sorted()

        let config = VirtualFolderConfig(
            name: validatedName,
            primaryStoreID: primary,
            replicaStoreIDs: selected
        )

        let connectedByStoreID = Dictionary(uniqueKeysWithValues: state.connected.map { ($0.storeID, $0) })
        let targets = selected.compactMap { connectedByStoreID[$0] }
        try withLocks(for: targets) {
            for destination in targets {
                try okdiskEnsureDirectory(VirtualMarkerStore.contentRoot(destinationRoot: destination.canonicalRootPath, name: config.name))
                okdiskFsyncDirectory(destination.canonicalRootPath + "/virtual")
                try VirtualMarkerStore.write(config, toDestinationRoot: destination.canonicalRootPath)
            }
        }
        engine.localStore.upsertVirtualFolder(config, replicaStoreIDs: selected)
        return config
    }

    /// All virtual folders, in name order.
    public func listVirtualFolders() throws -> [VirtualFolderConfig] {
        engine.localStore.allVirtualFolders()
    }

    /// A single virtual folder's config, or `nil` if it does not exist.
    public func virtualFolder(name: String) throws -> VirtualFolderConfig? {
        engine.localStore.virtualFolder(name: try Self.validateName(name))
    }

    /// Deletes a virtual folder and its data on every destination: the content directory and its
    /// sibling marker are removed on the primary and every **online** replica (under the
    /// destinations' `.okdisk.lock`), then the DB row is dropped (replica pins cascade).
    ///
    /// Deletion is a primary-authoritative operation like every other mutation: an offline primary
    /// fails the delete outright (`destinationUnavailable`) and leaves the DB row and data intact.
    /// Offline non-primary replicas are skipped and reported in the result ("skip + report").
    /// Deleting a folder that does not exist throws `folderNotFound` — the operation is
    /// idempotent-friendly in that a missing folder is an error rather than a silent no-op.
    @discardableResult
    public func deleteVirtualFolder(name: String) throws -> VirtualFolderOpResult {
        let validatedName = try Self.validateName(name)
        // resolveTargets loads the config (throws folderNotFound if absent) and requires the primary
        // to be online (throws destinationUnavailable otherwise), then yields the online/offline split.
        let targets = try resolveTargets(name: validatedName)
        var result = VirtualFolderOpResult(skippedOfflineStoreIDs: targets.offlineStoreIDs)
        try withLocks(for: targets.online) {
            for destination in targets.online {
                try okdiskRemoveItemIfExists(VirtualMarkerStore.contentRoot(destinationRoot: destination.canonicalRootPath, name: targets.config.name))
                VirtualMarkerStore.remove(destinationRoot: destination.canonicalRootPath, name: targets.config.name)
                okdiskFsyncDirectory(destination.canonicalRootPath + "/virtual")
                result.writtenStoreIDs.append(destination.storeID)
            }
        }
        result.writtenStoreIDs.sort()
        engine.localStore.removeVirtualFolder(name: validatedName)
        return result
    }

    // MARK: - File operations (writes fan out; reads come from the primary)

    /// Writes `data` to `relativePath` inside the virtual folder on the primary and every online
    /// replica, atomically (tmp + rename + fsync). Offline replicas are skipped and reported.
    @discardableResult
    public func writeFile(name: String, relativePath: String, data: Data) throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let targets = try resolveTargets(name: name)
        var result = VirtualFolderOpResult(skippedOfflineStoreIDs: targets.offlineStoreIDs)
        try withLocks(for: targets.online) {
            for destination in targets.online {
                let path = self.absolutePath(for: rel, in: targets.config, on: destination)
                try okdiskAtomicWrite(data, to: path)
                result.writtenStoreIDs.append(destination.storeID)
            }
        }
        result.writtenStoreIDs.sort()
        return result
    }

    /// Deletes `relativePath` (file or directory) from the primary and every online replica.
    /// Idempotent: a path that is already absent is not an error. Offline replicas are skipped.
    @discardableResult
    public func delete(name: String, relativePath: String) throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let targets = try resolveTargets(name: name)
        var result = VirtualFolderOpResult(skippedOfflineStoreIDs: targets.offlineStoreIDs)
        try withLocks(for: targets.online) {
            for destination in targets.online {
                let path = self.absolutePath(for: rel, in: targets.config, on: destination)
                try okdiskRemoveItemIfExists(path)
                okdiskFsyncDirectory(URL(fileURLWithPath: path).deletingLastPathComponent().path)
                result.writtenStoreIDs.append(destination.storeID)
            }
        }
        result.writtenStoreIDs.sort()
        return result
    }

    /// Renames/moves `from` to `to` inside the virtual folder on the primary and every online
    /// replica, atomically (rename(2) + fsync of both parent dirs). Both paths are validated.
    @discardableResult
    public func rename(name: String, from: String, to: String) throws -> VirtualFolderOpResult {
        let fromRel = try okdiskValidateRelativePath(from)
        let toRel = try okdiskValidateRelativePath(to)
        let targets = try resolveTargets(name: name)
        // The primary must have the source; online replicas are kept in sync, so a missing source on
        // any online replica is an error rather than a silent divergence.
        var result = VirtualFolderOpResult(skippedOfflineStoreIDs: targets.offlineStoreIDs)
        try withLocks(for: targets.online) {
            for destination in targets.online {
                let src = self.absolutePath(for: fromRel, in: targets.config, on: destination)
                let dst = self.absolutePath(for: toRel, in: targets.config, on: destination)
                guard okdiskPathExists(src) || (try? FileManager.default.destinationOfSymbolicLink(atPath: src)) != nil else {
                    throw OKDiskError.invalidPath("Rename source not found: \(fromRel)")
                }
                try okdiskEnsureDirectory(URL(fileURLWithPath: dst).deletingLastPathComponent().path)
                try okdiskRename(src, to: dst)
                result.writtenStoreIDs.append(destination.storeID)
            }
        }
        result.writtenStoreIDs.sort()
        return result
    }

    /// Creates a directory (with intermediates) at `relativePath` on the primary and every online
    /// replica. Offline replicas are skipped.
    @discardableResult
    public func mkdir(name: String, relativePath: String) throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let targets = try resolveTargets(name: name)
        var result = VirtualFolderOpResult(skippedOfflineStoreIDs: targets.offlineStoreIDs)
        try withLocks(for: targets.online) {
            for destination in targets.online {
                let path = self.absolutePath(for: rel, in: targets.config, on: destination)
                try okdiskEnsureDirectory(path)
                okdiskFsyncDirectory(URL(fileURLWithPath: path).deletingLastPathComponent().path)
                result.writtenStoreIDs.append(destination.storeID)
            }
        }
        result.writtenStoreIDs.sort()
        return result
    }

    /// Reads the file at `relativePath` from the PRIMARY destination (the source of truth).
    public func readFile(name: String, relativePath: String) throws -> Data {
        let rel = try okdiskValidateRelativePath(relativePath)
        let targets = try resolveTargets(name: name)
        let path = absolutePath(for: rel, in: targets.config, on: targets.primary)
        guard okdiskPathExists(path) else {
            throw OKDiskError.invalidPath("File not found in virtual folder: \(rel)")
        }
        return try Data(contentsOf: URL(fileURLWithPath: path))
    }

    /// Lists the full tree of the virtual folder, read from the PRIMARY destination. Returned nodes
    /// are sorted by relative path. The marker file is never inside the content tree, so it is absent.
    public func listTree(name: String) throws -> [VirtualFileNode] {
        let targets = try resolveTargets(name: name)
        let contentRoot = VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: targets.config.name)
        let snapshot = try FileMirror.snapshotTree(rootPath: contentRoot)
        return snapshot.nodes.values
            .map { VirtualFileNode(relativePath: $0.relativePath, kind: VirtualNodeKind(rawValue: $0.kind.rawValue) ?? .regularFile, size: $0.size) }
            .sorted { $0.relativePath < $1.relativePath }
    }

    /// The absolute content root of a virtual folder's PRIMARY destination (the source of truth):
    /// `<primaryRoot>/virtual/<name>`. Throws if the folder does not exist or the primary is offline.
    /// Used by the local-mount layer to seed a mirrored directory from the authoritative copy.
    func primaryContentRoot(name: String) throws -> String {
        let targets = try resolveTargets(name: name)
        return VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: targets.config.name)
    }

    // MARK: - Internals

    /// Resolved write targets for a virtual folder: its config, the (required-online) primary, every
    /// online replica, and the store IDs of configured replicas that are currently offline.
    private struct ResolvedTargets {
        var config: VirtualFolderConfig
        var primary: DestinationContext
        var online: [DestinationContext]
        var offlineStoreIDs: [String]
    }

    private func resolveTargets(name: String) throws -> ResolvedTargets {
        let validatedName = try Self.validateName(name)
        guard let config = engine.localStore.virtualFolder(name: validatedName) else {
            throw OKDiskError.folderNotFound(validatedName)
        }
        let state = try engine.loadState()
        let connectedByStoreID = Dictionary(uniqueKeysWithValues: state.connected.map { ($0.storeID, $0) })
        guard let primary = connectedByStoreID[config.primaryStoreID] else {
            throw OKDiskError.destinationUnavailable("Virtual folder primary is offline: \(config.primaryStoreID)")
        }
        var online: [DestinationContext] = []
        var offline: [String] = []
        for storeID in config.replicaStoreIDs {
            if let destination = connectedByStoreID[storeID] {
                online.append(destination)
            } else {
                offline.append(storeID)
            }
        }
        // The primary is authoritative and always participates, even if it were somehow not pinned.
        if !online.contains(where: { $0.storeID == primary.storeID }) {
            online.insert(primary, at: 0)
        }
        return ResolvedTargets(config: config, primary: primary, online: online, offlineStoreIDs: offline.sorted())
    }

    /// The absolute, validated path for a relative path inside a virtual folder on a destination.
    private func absolutePath(for relativePath: String, in config: VirtualFolderConfig, on destination: DestinationContext) -> String {
        VirtualMarkerStore.contentRoot(destinationRoot: destination.canonicalRootPath, name: config.name) + "/" + relativePath
    }

    /// Runs `body` while holding exclusive `.okdisk.lock` locks on the given destinations, serializing
    /// virtual-folder mutations with other OKDisk writers on the same destinations.
    private func withLocks<T>(for destinations: [DestinationContext], _ body: () throws -> T) throws -> T {
        let scope = try DestinationLockScope(lockPaths: destinations.map { $0.lockPath })
        defer { scope.unlock() }
        return try body()
    }

    /// Validates a virtual folder name: a single, non-empty path component that cannot escape the
    /// `virtual/` directory or collide with OKDisk internals.
    static func validateName(_ raw: String) throws -> String {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { throw OKDiskError.invalidPath("Virtual folder name is empty") }
        guard trimmed == raw else { throw OKDiskError.invalidPath("Virtual folder name has surrounding whitespace: \(raw)") }
        guard !trimmed.contains("/") && !trimmed.contains("\\") else {
            throw OKDiskError.invalidPath("Virtual folder name must be a single path component: \(raw)")
        }
        guard trimmed != "." && trimmed != ".." else {
            throw OKDiskError.invalidPath("Virtual folder name must not be '.' or '..'")
        }
        guard !trimmed.hasPrefix(".") else {
            throw OKDiskError.invalidPath("Virtual folder name must not start with '.': \(raw)")
        }
        return trimmed
    }
}

/// Atomically renames `src` to `dst` using `rename(2)` and fsyncs both parent directories so the
/// move is durable. The destination's parent directory must already exist.
func okdiskRename(_ src: String, to dst: String) throws {
    if rename(src, dst) != 0 {
        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
    }
    okdiskFsyncDirectory(URL(fileURLWithPath: src).deletingLastPathComponent().path)
    okdiskFsyncDirectory(URL(fileURLWithPath: dst).deletingLastPathComponent().path)
}
