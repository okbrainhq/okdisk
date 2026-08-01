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

/// The kind of a node returned by `listTree` (see `VirtualNodeKind` in `Models.swift`)./// A single entry in a virtual folder tree, as returned by `VirtualFolderManager.listTree`.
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

    /// Serializes the read-handle registry (`openRead`/`read`/`closeRead`/teardown).
    private let accessLock = NSLock()
    private var readHandles: [String: OpenReadHandle] = [:]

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

    /// Test-only fault injection for the M1 fan-out paths (mirrors the `BackupFault` precedent so the
    /// failure/cleanup/partial-commit branches stay covered). Stages fired by name:
    /// `create-temp`, `stream`, `rename`, `fsync-parent`, `mkdir`, `delete`, `copy-dir`. The handler
    /// receives the stage and the store ID being processed; throwing simulates a target failure.
    /// Not safe to mutate concurrently with in-flight operations.
    public let fault = VirtualFolderFault()

    /// Compatibility wrapper over the streamed commit path: stages `data` into a temporary spool and
    /// runs it through `commitStagedFile` (condition `.none`) so there is exactly one fan-out
    /// implementation with one durability contract. No dual write path is kept.
    @discardableResult
    public func writeFile(name: String, relativePath: String, data: Data) throws -> VirtualFolderOpResult {
        let stagedURL = try Self.stageWriteData(data)
        defer { try? FileManager.default.removeItem(at: stagedURL) }
        let commit = try commitStagedFile(name: name, relativePath: relativePath, stagedURL: stagedURL, condition: .none)
        return commit.operation
    }

    /// Stages in-memory data into a private spool file for the streamed commit path.
    private static func stageWriteData(_ data: Data) throws -> URL {
        let url = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-writefile-\(UUID().uuidString).tmp")
        let fd = open(url.path, O_WRONLY | O_CREAT | O_EXCL, 0o600)
        guard fd >= 0 else {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
        defer { close(fd) }
        try okdiskWriteAll(fd, data)
        if fsync(fd) != 0 {
            try? FileManager.default.removeItem(at: url)
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
        return url
    }

    /// Deletes `relativePath` (file or directory) from the primary and every online replica.
    ///
    /// `condition` is validated against the primary inside the destination lock scope;
    /// `requireExists` turns the legacy idempotent delete into a strict DAV-style 404 semantics
    /// (missing path throws `notFound`). Mutations on symlinks fail with `unsupportedNode`.
    /// Offline non-primary replicas are skipped and reported.
    @discardableResult
    public func delete(name: String, relativePath: String,
                       condition: VirtualWriteCondition = .none,
                       requireExists: Bool = false) throws -> VirtualFolderOpResult {
        let rel = try VirtualFolderPath(relativePath: relativePath, allowRoot: false)
        let targets = try resolveAccessTargets(name: name)
        var result = VirtualFolderOpResult(skippedOfflineStoreIDs: targets.offlineStoreIDs)
        try withLocks(for: targets.online) {
            let primaryContentRoot = VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: targets.config.name)
            // Resolve the primary path with no-follow semantics: a symlink/special node or a
            // symlinked parent component fails cleanly (never silently followed).
            let primaryKind: VirtualNodeKind?
            do {
                primaryKind = try Self.resolveKind(contentRoot: primaryContentRoot, path: rel)
            } catch VirtualFolderAccessError.notFound {
                primaryKind = nil
            }
            if let primaryKind {
                if primaryKind == .symlink {
                    throw VirtualFolderAccessError.unsupportedNode("Delete of a symlink is unsupported: \(rel.relativePath)")
                }
                try Self.validateCondition(condition, primaryStoreID: targets.config.primaryStoreID, contentRoot: primaryContentRoot, path: rel)
            } else if requireExists {
                throw VirtualFolderAccessError.notFound(rel.relativePath)
            }
            var committed: [String] = []
            var primaryCommitted = false
            for destination in Self.orderedFanOutTargets(targets) {
                do {
                    try fault.fire("delete", destination.storeID)
                    let destRoot = VirtualMarkerStore.contentRoot(destinationRoot: destination.canonicalRootPath, name: targets.config.name)
                    // Per-target no-follow resolution so a replica's symlinked component can never
                    // redirect the removal; removal itself is unlinkat-based (no follow).
                    let node: VirtualPathResolver.Resolved
                    do {
                        node = try VirtualPathResolver.resolve(contentRoot: destRoot, path: rel)
                    } catch VirtualFolderAccessError.notFound {
                        continue // idempotent per-target delete (legacy parity)
                    }
                    defer { close(node.parentFD) }
                    switch node.stat.kind {
                    case .symlink:
                        throw VirtualFolderAccessError.unsupportedNode("Delete of a symlink is unsupported: \(rel.relativePath)")
                    case .special:
                        throw VirtualFolderAccessError.unsupportedNode("Unsupported node type at \(rel.relativePath)")
                    case .directory, .regularFile:
                        break
                    }
                    guard let finalName = node.finalName else { continue }
                    try okdiskRemoveNodeNoFollow(parentFD: node.parentFD, name: finalName, kind: node.stat.kind)
                    let parentPath = rel.parentRelativePath.map { destRoot + "/" + $0 } ?? destRoot
                    okdiskFsyncDirectory(parentPath)
                    committed.append(destination.storeID)
                    if destination.storeID == targets.config.primaryStoreID { primaryCommitted = true }
                } catch {
                    throw VirtualFolderAccessError.partialCommit(
                        committedStoreIDs: committed.sorted(),
                        failedStoreID: destination.storeID,
                        primaryCommitted: primaryCommitted
                    )
                }
            }
            result.writtenStoreIDs = committed.sorted()
        }
        return result
    }

    /// Renames/moves `from` to `to` inside the virtual folder on the primary and every online
    /// replica, atomically (rename(2) + fsync of both parent dirs).
    ///
    /// T1.4 semantics: the destination parent must exist, `overwrite == false` conflicts with an
    /// existing destination, file↔directory mismatches and non-empty destination directories are
    /// rejected, a directory cannot be moved into itself, `from == to` is a no-op, and a case-only
    /// rename on a case-insensitive volume is allowed (same device/inode). Every online target is
    /// preflighted under the destination lock before anything is touched; symlinks are never
    /// followed or replaced. Offline non-primary replicas are skipped and reported.
    @discardableResult
    public func rename(name: String, from: String, to: String,
                       overwrite: Bool = true,
                       condition: VirtualWriteCondition = .none) throws -> VirtualFolderOpResult {
        let fromPath = try VirtualFolderPath(relativePath: from, allowRoot: false)
        let toPath = try VirtualFolderPath(relativePath: to, allowRoot: false)
        let targets = try resolveAccessTargets(name: name)
        var result = VirtualFolderOpResult(skippedOfflineStoreIDs: targets.offlineStoreIDs)
        if from == to {
            return result // source == destination: no-op success
        }
        let primaryContentRoot = VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: targets.config.name)
        try withLocks(for: targets.online) {
            // Primary source must exist; symlinks are unsupported.
            let srcKind = try Self.resolveKind(contentRoot: primaryContentRoot, path: fromPath)
            if srcKind == .symlink {
                throw VirtualFolderAccessError.unsupportedNode("Rename of a symlink is unsupported: \(from)")
            }
            try Self.validateCondition(condition, primaryStoreID: targets.config.primaryStoreID, contentRoot: primaryContentRoot, path: fromPath)
            // A directory cannot be moved into itself.
            if srcKind == .directory, toPath.relativePath.hasPrefix(fromPath.relativePath + "/") {
                throw VirtualFolderAccessError.invalidPath("Cannot move a directory into itself: \(from) -> \(to)")
            }
            // The destination parent must exist (strict; DAV MOVE 409 semantics).
            if let parent = toPath.parentRelativePath {
                let parentPath = try VirtualFolderPath(relativePath: parent, allowRoot: true)
                guard try Self.resolveKind(contentRoot: primaryContentRoot, path: parentPath) == .directory else {
                    throw VirtualFolderAccessError.notFound("Destination parent directory does not exist: \(parent)")
                }
            }
            // Preflight every online target under the same lock scope.
            for destination in targets.online {
                let destRoot = VirtualMarkerStore.contentRoot(destinationRoot: destination.canonicalRootPath, name: targets.config.name)
                _ = try Self.resolveKind(contentRoot: destRoot, path: fromPath) // replica divergence -> explicit
                let dstKind: VirtualNodeKind?
                do {
                    dstKind = try Self.resolveKind(contentRoot: destRoot, path: toPath)
                } catch VirtualFolderAccessError.notFound {
                    dstKind = nil
                }
                if let dstKind {
                    if dstKind == .symlink {
                        throw VirtualFolderAccessError.unsupportedNode("Rename destination is a symlink: \(to)")
                    }
                    let sameNode = try Self.nodeIdentity(contentRoot: destRoot, path: fromPath)
                        == Self.nodeIdentity(contentRoot: destRoot, path: toPath)
                    if sameNode { continue } // case-only rename on this target
                    guard overwrite else {
                        throw VirtualFolderAccessError.alreadyExists("Rename destination exists: \(to)")
                    }
                    if srcKind == .regularFile && dstKind == .directory {
                        throw VirtualFolderAccessError.isDirectory("Rename destination is a directory: \(to)")
                    }
                    if srcKind == .directory && dstKind == .regularFile {
                        throw VirtualFolderAccessError.notDirectory("Rename destination is not a directory: \(to)")
                    }
                    if srcKind == .directory && dstKind == .directory,
                       !(try Self.isEmptyDirectory(contentRoot: destRoot, path: toPath)) {
                        throw VirtualFolderAccessError.preconditionFailed("Rename destination directory is not empty: \(to)")
                    }
                }
            }
            // Apply: non-primary replicas first, primary last.
            var committed: [String] = []
            var primaryCommitted = false
            for destination in Self.orderedFanOutTargets(targets) {
                do {
                    try fault.fire("rename", destination.storeID)
                    let srcAbs = absolutePath(for: fromPath.relativePath, in: targets.config, on: destination)
                    let dstAbs = absolutePath(for: toPath.relativePath, in: targets.config, on: destination)
                    try okdiskRename(srcAbs, to: dstAbs)
                    committed.append(destination.storeID)
                    if destination.storeID == targets.config.primaryStoreID { primaryCommitted = true }
                } catch {
                    throw VirtualFolderAccessError.partialCommit(
                        committedStoreIDs: committed.sorted(),
                        failedStoreID: destination.storeID,
                        primaryCommitted: primaryCommitted
                    )
                }
            }
            result.writtenStoreIDs = committed.sorted()
        }
        return result
    }

    /// Creates a directory at `relativePath` on the primary and every online replica.
    ///
    /// `createIntermediates == true` (the default) preserves the legacy behavior: missing parent
    /// directories are created and an existing directory is a successful no-op. With
    /// `createIntermediates == false` (DAV `MKCOL`) only the final component may be created: the
    /// direct parent must exist and be a directory, and an existing final component is
    /// `alreadyExists`. Offline replicas are skipped.
    @discardableResult
    public func mkdir(name: String, relativePath: String, createIntermediates: Bool = true) throws -> VirtualFolderOpResult {
        let rel = try VirtualFolderPath(relativePath: relativePath, allowRoot: false)
        let targets = try resolveAccessTargets(name: name)
        var result = VirtualFolderOpResult(skippedOfflineStoreIDs: targets.offlineStoreIDs)
        try withLocks(for: targets.online) {
            let primaryContentRoot = VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: targets.config.name)
            if !createIntermediates {
                // Strict (MKCOL) preflight on the primary: an existing final is a conflict; the
                // direct parent must exist and be a directory. Symlink components fail cleanly.
                let primaryKind: VirtualNodeKind?
                do {
                    primaryKind = try Self.resolveKind(contentRoot: primaryContentRoot, path: rel)
                } catch VirtualFolderAccessError.notFound {
                    primaryKind = nil
                }
                if primaryKind != nil {
                    throw VirtualFolderAccessError.alreadyExists(rel.relativePath)
                }
                if let parent = rel.parentRelativePath {
                    let parentPath = try VirtualFolderPath(relativePath: parent, allowRoot: true)
                    guard try Self.resolveKind(contentRoot: primaryContentRoot, path: parentPath) == .directory else {
                        throw VirtualFolderAccessError.notDirectory("Parent of \(relativePath) is not a directory: \(parent)")
                    }
                }
            }
            var committed: [String] = []
            var primaryCommitted = false
            for destination in Self.orderedFanOutTargets(targets) {
                do {
                    try fault.fire("mkdir", destination.storeID)
                    let destRoot = VirtualMarkerStore.contentRoot(destinationRoot: destination.canonicalRootPath, name: targets.config.name)
                    try okdiskEnsureDirectoryTree(contentRoot: destRoot, path: rel, createIntermediates: createIntermediates)
                    committed.append(destination.storeID)
                    if destination.storeID == targets.config.primaryStoreID { primaryCommitted = true }
                } catch {
                    throw VirtualFolderAccessError.partialCommit(
                        committedStoreIDs: committed.sorted(),
                        failedStoreID: destination.storeID,
                        primaryCommitted: primaryCommitted
                    )
                }
            }
            result.writtenStoreIDs = committed.sorted()
        }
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

/// Test-only fault injection for the M1 fan-out paths (see `VirtualFolderManager.fault`). The
/// handler is lock-guarded so reads from operation threads and writes from tests do not race.
public final class VirtualFolderFault: @unchecked Sendable {
    private let lock = NSLock()
    private var _handler: ((_ stage: String, _ storeID: String) throws -> Void)?

    public init() {}

    public var handler: ((String, String) throws -> Void)? {
        get {
            lock.lock(); defer { lock.unlock() }
            return _handler
        }
        set {
            lock.lock(); defer { lock.unlock() }
            _handler = newValue
        }
    }

    /// Fires the hook for `stage`/`storeID`; a throwing handler simulates a target failure.
    public func fire(_ stage: String, _ storeID: String) throws {
        let handler = self.handler
        try handler?(stage, storeID)
    }
}

// MARK: - On-demand access core (M1: T1.1-T1.4)

extension VirtualFolderManager {

    /// Resolved access targets for the on-demand layer: like `resolveTargets`, but typed with
    /// `VirtualFolderAccessError` (an offline primary is `primaryUnavailable`, a missing folder is
    /// `notFound`) so the DAV/FSKit surface can map errors without string sniffing.
    private func resolveAccessTargets(name: String) throws -> ResolvedTargets {
        let validatedName = try Self.validateName(name)
        guard let config = engine.localStore.virtualFolder(name: validatedName) else {
            throw VirtualFolderAccessError.notFound("Virtual folder not found: \(validatedName)")
        }
        let state = try engine.loadState()
        let connectedByStoreID = Dictionary(uniqueKeysWithValues: state.connected.map { ($0.storeID, $0) })
        guard let primary = connectedByStoreID[config.primaryStoreID] else {
            throw VirtualFolderAccessError.primaryUnavailable("Virtual folder primary is offline: \(config.primaryStoreID)")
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
        if !online.contains(where: { $0.storeID == primary.storeID }) {
            online.insert(primary, at: 0)
        }
        return ResolvedTargets(config: config, primary: primary, online: online, offlineStoreIDs: offline.sorted())
    }

    /// Fan-out order: online non-primary replicas by store ID first, the primary LAST (mirrors the
    /// commit ordering so `primaryCommitted` in `.partialCommit` is meaningful).
    private static func orderedFanOutTargets(_ targets: ResolvedTargets) -> [DestinationContext] {
        targets.online.sorted { lhs, rhs in
            let lIsPrimary = lhs.storeID == targets.config.primaryStoreID
            let rIsPrimary = rhs.storeID == targets.config.primaryStoreID
            if lIsPrimary != rIsPrimary { return !lIsPrimary }
            return lhs.storeID < rhs.storeID
        }
    }

    // MARK: T1.1/T1.2 — metadata, listing, read handles

    /// Metadata of a node inside `name`, read from the PRIMARY destination only.
    public func metadata(name: String, relativePath: String? = nil) throws -> VirtualFileMetadata {
        let path = try VirtualFolderPath(relativePath: relativePath ?? "", allowRoot: true)
        let targets = try resolveAccessTargets(name: name)
        let contentRoot = VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: targets.config.name)
        return try VirtualMetadataBuilder.metadata(primaryStoreID: targets.config.primaryStoreID, contentRoot: contentRoot, path: path)
    }

    /// Immediate children of a directory, read from the PRIMARY, sorted by raw relative path.
    /// Opens exactly one directory; never recurses and never reads file contents.
    public func listDirectory(name: String, relativePath: String? = nil) throws -> [VirtualFileMetadata] {
        let path = try VirtualFolderPath(relativePath: relativePath ?? "", allowRoot: true)
        let targets = try resolveAccessTargets(name: name)
        let contentRoot = VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: targets.config.name)
        return try VirtualMetadataBuilder.listDirectory(primaryStoreID: targets.config.primaryStoreID, contentRoot: contentRoot, path: path)
    }

    /// Opens a read handle on a regular file on the primary: an `O_RDONLY | O_NOFOLLOW` descriptor
    /// plus its opening stat signature. The handle survives path renames at the descriptor level.
    public func openRead(name: String, relativePath: String) throws -> VirtualReadHandle {
        let rel = try VirtualFolderPath(relativePath: relativePath, allowRoot: false)
        let targets = try resolveAccessTargets(name: name)
        let contentRoot = VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: targets.config.name)
        let opened = try VirtualPathResolver.withResolvedPath(contentRoot: contentRoot, path: rel) { resolved -> OpenReadHandle in
            switch resolved.stat.kind {
            case .directory:
                throw VirtualFolderAccessError.isDirectory(rel.relativePath)
            case .symlink:
                throw VirtualFolderAccessError.unsupportedNode("Symlink reads are unsupported: \(rel.relativePath)")
            case .special:
                throw VirtualFolderAccessError.unsupportedNode("Unsupported node type at \(rel.relativePath)")
            case .regularFile:
                break
            }
            guard let finalName = resolved.finalName else {
                throw VirtualFolderAccessError.isDirectory(rel.relativePath)
            }
            let fd = openat(resolved.parentFD, finalName, O_RDONLY | O_NOFOLLOW)
            guard fd >= 0 else {
                throw VirtualFolderAccessError.primaryUnavailable(
                    "Cannot open \(rel.relativePath) for reading: \(String(cString: strerror(errno)))"
                )
            }
            var st = stat()
            guard fstat(fd, &st) == 0 else {
                let err = errno
                close(fd)
                throw VirtualFolderAccessError.primaryUnavailable(
                    "Cannot stat opened file \(rel.relativePath): \(String(cString: strerror(err)))"
                )
            }
            let sig = okdiskNodeStat(from: st)
            guard sig.kind == .regularFile else {
                close(fd)
                throw VirtualFolderAccessError.unsupportedNode("Opened node is not a regular file: \(rel.relativePath)")
            }
            let metadata = VirtualFileMetadata(
                relativePath: rel.relativePath,
                kind: .regularFile,
                size: sig.size,
                modifiedAtNanoseconds: sig.mtimeNs,
                createdAtNanoseconds: sig.birthNs,
                etag: okdiskVirtualETag(primaryStoreID: targets.config.primaryStoreID, stat: sig),
                fileID: okdiskVirtualFileID(primaryStoreID: targets.config.primaryStoreID, stat: sig),
                isReadable: (sig.mode & S_IRUSR) != 0,
                isWritable: (sig.mode & S_IWUSR) != 0,
                isExecutable: (sig.mode & S_IXUSR) != 0,
                childCount: nil
            )
            return OpenReadHandle(fd: fd, signature: sig, metadata: metadata)
        }
        let id = UUID().uuidString
        accessLock.lock()
        readHandles[id] = opened
        accessLock.unlock()
        return VirtualReadHandle(id: id, metadata: opened.metadata)
    }

    /// One bounded range read: `pread` on the handle's descriptor, capped at 4 MiB per call.
    /// offset == EOF returns an empty EOF chunk; attributes changing between open and read (checked
    /// before and after the read) yield `.staleRead` — never mixed-version bytes.
    public func read(_ handle: VirtualReadHandle, offset: UInt64, length: Int) throws -> VirtualReadChunk {
        guard length >= 0 else {
            throw VirtualFolderAccessError.invalidHandle("Read length must be non-negative: \(length)")
        }
        guard offset <= UInt64(Int64.max) else {
            throw VirtualFolderAccessError.invalidHandle("Read offset \(offset) exceeds the supported range")
        }
        accessLock.lock()
        defer { accessLock.unlock() }
        guard let state = readHandles[handle.id] else {
            throw VirtualFolderAccessError.invalidHandle("Unknown read handle: \(handle.id)")
        }
        func currentSignature() throws -> VirtualNodeStat {
            var st = stat()
            guard fstat(state.fd, &st) == 0 else {
                throw VirtualFolderAccessError.staleRead("Read handle no longer stat-able: \(handle.id)")
            }
            return okdiskNodeStat(from: st)
        }
        guard try currentSignature() == state.signature else {
            throw VirtualFolderAccessError.staleRead("File changed after openRead: \(handle.metadata.relativePath)")
        }
        let fileSize = UInt64(max(0, state.metadata.size))
        if offset >= fileSize {
            return VirtualReadChunk(offset: offset, data: Data(), eof: true, etag: state.metadata.etag)
        }
        let capped = min(length, 4 * 1024 * 1024)
        let toRead = min(UInt64(capped), fileSize - offset)
        var buffer = [UInt8](repeating: 0, count: Int(toRead))
        var n = -1
        repeat {
            n = buffer.withUnsafeMutableBytes { pread(state.fd, $0.baseAddress, Int(toRead), off_t(offset)) }
            if n < 0 && errno == EINTR { continue }
            break
        } while true
        if n < 0 {
            throw VirtualFolderAccessError.staleRead("Read failed: \(String(cString: strerror(errno)))")
        }
        // Post-read attribute check: a modification racing the pread is reported, not served.
        guard try currentSignature() == state.signature else {
            throw VirtualFolderAccessError.staleRead("File changed during read: \(handle.metadata.relativePath)")
        }
        let data = Data(buffer.prefix(max(0, n)))
        return VirtualReadChunk(
            offset: offset,
            data: data,
            eof: offset + UInt64(data.count) >= fileSize,
            etag: state.metadata.etag
        )
    }

    /// Closes a read handle. Idempotent.
    public func closeRead(_ handle: VirtualReadHandle) {
        accessLock.lock()
        if let state = readHandles.removeValue(forKey: handle.id) {
            close(state.fd)
        }
        accessLock.unlock()
    }

    /// Closes every read handle (backend teardown). Idempotent.
    public func closeAllReadHandles() {
        accessLock.lock()
        for state in readHandles.values { close(state.fd) }
        readHandles.removeAll()
        accessLock.unlock()
    }

    /// Throws `primaryUnavailable` (or `notFound`) when the virtual folder's primary is not online.
    /// Used by the upload path so staging fails before any spool is allocated.
    public func checkPrimaryOnline(name: String) throws {
        _ = try resolveAccessTargets(name: name)
    }

    // MARK: T1.3 — streamed authoritative commit

    /// Commits a staged spool as `relativePath` on the primary and every online replica.
    ///
    /// The write condition is validated against the primary **inside the destination lock scope**;
    /// sibling temporary files are created on every online target, the spool is streamed into them
    /// in bounded (4 MiB) chunks, fsynced, and renamed into place — online non-primary replicas
    /// first, the primary LAST, with parent-directory fsyncs. Offline non-primary replicas are
    /// skipped and reported. On any target failure the uncommitted temps are deleted and
    /// `.partialCommit(committedStoreIDs:failedStoreID:primaryCommitted:)` is thrown. The staged
    /// spool is consumed (removed) whether the commit succeeds or fails.
    public func commitStagedFile(name: String, relativePath: String, stagedURL: URL,
                                 condition: VirtualWriteCondition) throws -> VirtualCommitResult {
        defer { try? FileManager.default.removeItem(at: stagedURL) }
        let rel = try VirtualFolderPath(relativePath: relativePath, allowRoot: false)
        let targets = try resolveAccessTargets(name: name)
        var result = VirtualFolderOpResult(skippedOfflineStoreIDs: targets.offlineStoreIDs)
        try withLocks(for: targets.online) {
            let primaryContentRoot = VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: targets.config.name)
            // Condition against the PRIMARY, inside the lock.
            try Self.validateCondition(condition, primaryStoreID: targets.config.primaryStoreID, contentRoot: primaryContentRoot, path: rel)
            // Destination kind preflight on the primary (authoritative): a symlink or directory at
            // the destination, or a symlink component in the path, fails cleanly.
            let existingKind: VirtualNodeKind?
            do {
                existingKind = try Self.resolveKind(contentRoot: primaryContentRoot, path: rel)
            } catch VirtualFolderAccessError.notFound {
                existingKind = nil
            }
            if let existingKind {
                if existingKind == .directory {
                    throw VirtualFolderAccessError.isDirectory(rel.relativePath)
                }
                if existingKind == .symlink {
                    throw VirtualFolderAccessError.unsupportedNode("Write over a symlink is unsupported: \(rel.relativePath)")
                }
            }
            // Destination parents (legacy writeFile parity: missing parents are created, symlink-safe).
            for destination in targets.online {
                let destRoot = VirtualMarkerStore.contentRoot(destinationRoot: destination.canonicalRootPath, name: targets.config.name)
                if let parent = rel.parentRelativePath {
                    try okdiskEnsureDirectoryTree(
                        contentRoot: destRoot,
                        path: VirtualFolderPath(relativePath: parent, allowRoot: true),
                        createIntermediates: true
                    )
                }
            }
            let spoolFD = open(stagedURL.path, O_RDONLY | O_NOFOLLOW)
            guard spoolFD >= 0 else {
                throw VirtualFolderAccessError.invalidPath("Staged file is unreadable: \(stagedURL.path)")
            }
            defer { close(spoolFD) }
            result.writtenStoreIDs = try fanOutStream(
                sourceFD: spoolFD,
                relativePath: rel.relativePath,
                targets: targets,
                config: targets.config
            )
        }
        let md = try metadata(name: name, relativePath: rel.relativePath)
        return VirtualCommitResult(operation: result, metadata: md)
    }

    // MARK: T1.4 — DAV-ready mutations

    /// Copies `from` to `to` on the primary and every online replica.
    ///
    /// `overwrite == false` conflicts with an existing destination; file↔directory mismatches,
    /// non-empty destination directories, copying a directory into itself, and `from == to` are
    /// rejected. A regular-file copy streams the primary source through sibling temps (bounded
    /// chunks); a recursive directory copy builds a complete temporary tree per target and renames
    /// it into place only after it is complete, rejecting symlinks. Every online target is
    /// preflighted under the destination lock.
    @discardableResult
    public func copy(name: String, from: String, to: String,
                     overwrite: Bool = false,
                     condition: VirtualWriteCondition = .none) throws -> VirtualFolderOpResult {
        let fromPath = try VirtualFolderPath(relativePath: from, allowRoot: false)
        let toPath = try VirtualFolderPath(relativePath: to, allowRoot: false)
        let targets = try resolveAccessTargets(name: name)
        var result = VirtualFolderOpResult(skippedOfflineStoreIDs: targets.offlineStoreIDs)
        if from == to {
            throw VirtualFolderAccessError.invalidPath("Copy source equals destination: \(from)")
        }
        let primaryContentRoot = VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: targets.config.name)
        try withLocks(for: targets.online) {
            let srcKind = try Self.resolveKind(contentRoot: primaryContentRoot, path: fromPath)
            if srcKind == .symlink {
                throw VirtualFolderAccessError.unsupportedNode("Copy of a symlink is unsupported: \(from)")
            }
            try Self.validateCondition(condition, primaryStoreID: targets.config.primaryStoreID, contentRoot: primaryContentRoot, path: fromPath)
            if srcKind == .directory, toPath.relativePath.hasPrefix(fromPath.relativePath + "/") {
                throw VirtualFolderAccessError.invalidPath("Cannot copy a directory into itself: \(from) -> \(to)")
            }
            if let parent = toPath.parentRelativePath {
                let parentPath = try VirtualFolderPath(relativePath: parent, allowRoot: true)
                guard try Self.resolveKind(contentRoot: primaryContentRoot, path: parentPath) == .directory else {
                    throw VirtualFolderAccessError.notFound("Destination parent directory does not exist: \(parent)")
                }
            }
            // Preflight every online target.
            for destination in targets.online {
                let destRoot = VirtualMarkerStore.contentRoot(destinationRoot: destination.canonicalRootPath, name: targets.config.name)
                _ = try Self.resolveKind(contentRoot: destRoot, path: fromPath)
                let dstKind: VirtualNodeKind?
                do {
                    dstKind = try Self.resolveKind(contentRoot: destRoot, path: toPath)
                } catch VirtualFolderAccessError.notFound {
                    dstKind = nil
                }
                if let dstKind {
                    if dstKind == .symlink {
                        throw VirtualFolderAccessError.unsupportedNode("Copy destination is a symlink: \(to)")
                    }
                    let sameNode = try Self.nodeIdentity(contentRoot: destRoot, path: fromPath)
                        == Self.nodeIdentity(contentRoot: destRoot, path: toPath)
                    if sameNode {
                        throw VirtualFolderAccessError.invalidPath("Copy destination is the source file: \(to)")
                    }
                    guard overwrite else {
                        throw VirtualFolderAccessError.alreadyExists("Copy destination exists: \(to)")
                    }
                    if srcKind == .regularFile && dstKind == .directory {
                        throw VirtualFolderAccessError.isDirectory("Copy destination is a directory: \(to)")
                    }
                    if srcKind == .directory && dstKind == .regularFile {
                        throw VirtualFolderAccessError.notDirectory("Copy destination is not a directory: \(to)")
                    }
                    if srcKind == .directory && dstKind == .directory,
                       !(try Self.isEmptyDirectory(contentRoot: destRoot, path: toPath)) {
                        throw VirtualFolderAccessError.preconditionFailed("Copy destination directory is not empty: \(to)")
                    }
                }
            }
            if srcKind == .regularFile {
                let srcFD = try Self.openForRead(contentRoot: primaryContentRoot, path: fromPath)
                defer { close(srcFD) }
                result.writtenStoreIDs = try fanOutStream(
                    sourceFD: srcFD,
                    relativePath: toPath.relativePath,
                    targets: targets,
                    config: targets.config
                )
            } else {
                result.writtenStoreIDs = try copyDirectoryFanOut(
                    name: name,
                    fromPath: fromPath,
                    toPath: toPath,
                    targets: targets
                )
            }
        }
        return result
    }

    // MARK: Internals

    /// Validates a write condition against the primary's current metadata (inside the lock scope).
    private static func validateCondition(_ condition: VirtualWriteCondition, primaryStoreID: String,
                                          contentRoot: String, path: VirtualFolderPath) throws {
        switch condition {
        case .none:
            return
        case .ifMatch(let etag):
            let md: VirtualFileMetadata
            do {
                md = try VirtualMetadataBuilder.metadata(primaryStoreID: primaryStoreID, contentRoot: contentRoot, path: path)
            } catch VirtualFolderAccessError.notFound {
                throw VirtualFolderAccessError.preconditionFailed("ifMatch precondition failed: \(path.relativePath) does not exist")
            }
            guard md.etag == etag else {
                throw VirtualFolderAccessError.preconditionFailed(
                    "ifMatch precondition failed for \(path.relativePath): expected etag \(etag), current etag \(md.etag)"
                )
            }
        case .mustNotExist:
            do {
                _ = try VirtualMetadataBuilder.metadata(primaryStoreID: primaryStoreID, contentRoot: contentRoot, path: path)
                throw VirtualFolderAccessError.alreadyExists("mustNotExist precondition failed: \(path.relativePath) already exists")
            } catch VirtualFolderAccessError.notFound {
                return
            }
        }
    }

    /// Resolves a path on a destination and returns its public kind (throws `notFound` when missing).
    private static func resolveKind(contentRoot: String, path: VirtualFolderPath) throws -> VirtualNodeKind {
        try VirtualPathResolver.withResolvedPath(contentRoot: contentRoot, path: path) { resolved in
            switch resolved.stat.kind {
            case .directory: return .directory
            case .regularFile: return .regularFile
            case .symlink: return .symlink
            case .special:
                throw VirtualFolderAccessError.unsupportedNode("Unsupported node type at \(path.relativePath)")
            }
        }
    }

    /// Opens a regular file for reading with `O_RDONLY | O_NOFOLLOW` (used by copy).
    private static func openForRead(contentRoot: String, path: VirtualFolderPath) throws -> Int32 {
        try VirtualPathResolver.withResolvedPath(contentRoot: contentRoot, path: path) { resolved in
            guard resolved.stat.kind == .regularFile else {
                throw VirtualFolderAccessError.notDirectory("Not a regular file: \(path.relativePath)")
            }
            guard let name = resolved.finalName else {
                throw VirtualFolderAccessError.notDirectory("Not a regular file: \(path.relativePath)")
            }
            let fd = openat(resolved.parentFD, name, O_RDONLY | O_NOFOLLOW)
            guard fd >= 0 else {
                throw VirtualFolderAccessError.primaryUnavailable(
                    "Cannot open \(path.relativePath): \(String(cString: strerror(errno)))"
                )
            }
            return fd
        }
    }

    /// Device+inode identity of a resolved path (used to detect case-only renames and self-copies).
    private static func nodeIdentity(contentRoot: String, path: VirtualFolderPath) throws -> (dev: Int32, ino: UInt64) {
        try VirtualPathResolver.withResolvedPath(contentRoot: contentRoot, path: path) {
            ($0.stat.dev, $0.stat.ino)
        }
    }

    /// Whether a directory path contains no entries (used by overwrite preflight).
    private static func isEmptyDirectory(contentRoot: String, path: VirtualFolderPath) throws -> Bool {
        try VirtualPathResolver.withResolvedPath(contentRoot: contentRoot, path: path) { resolved in
            guard resolved.stat.kind == .directory else { return false }
            let dirFD: Int32
            if let name = resolved.finalName {
                dirFD = openat(resolved.parentFD, name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
            } else {
                dirFD = dup(resolved.parentFD)
            }
            guard dirFD >= 0 else { return false }
            defer { close(dirFD) }
            guard let dir = fdopendir(dup(dirFD)) else { return false }
            defer { closedir(dir) }
            while let entry = readdir(dir) {
                let name = okdiskDirentName(entry)
                if name != "." && name != ".." { return false }
            }
            return true
        }
    }

    /// Streams `sourceFD` into sibling temps on every online target and renames them into place
    /// (non-primary first, primary last), fsyncing parent directories. On any target failure it
    /// deletes uncommitted temps and throws `.partialCommit` with exact details. Returns the
    /// committed store IDs (sorted).
    private func fanOutStream(sourceFD: Int32, relativePath: String,
                              targets: ResolvedTargets, config: VirtualFolderConfig) throws -> [String] {
        var temps: [(storeID: String, tempPath: String, destPath: String, fd: Int32)] = []
        var committed: [String] = []
        var primaryCommitted = false

        // Phase 1: create sibling temps + stream + fsync + close.
        do {
            for destination in targets.online {
                do {
                    try fault.fire("create-temp", destination.storeID)
                    let destPath = absolutePath(for: relativePath, in: config, on: destination)
                    let parent = URL(fileURLWithPath: destPath).deletingLastPathComponent().path
                    let tempPath = parent + "/." + URL(fileURLWithPath: destPath).lastPathComponent + ".okdisk-tmp-" + UUID().uuidString
                    let fd = open(tempPath, O_WRONLY | O_CREAT | O_EXCL, 0o644)
                    guard fd >= 0 else {
                        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                    }
                    temps.append((destination.storeID, tempPath, destPath, fd))
                } catch {
                    throw FanOutFailure(storeID: destination.storeID, underlying: error)
                }
            }
            for t in temps {
                do {
                    try fault.fire("stream", t.storeID)
                } catch {
                    throw FanOutFailure(storeID: t.storeID, underlying: error)
                }
            }
            do {
                try okdiskStreamFile(from: sourceFD, to: temps.map { $0.fd }, chunkSize: 4 * 1024 * 1024)
            } catch {
                throw FanOutFailure(storeID: temps.first?.storeID ?? "", underlying: error)
            }
            for t in temps {
                do {
                    if fsync(t.fd) != 0 {
                        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                    }
                } catch {
                    throw FanOutFailure(storeID: t.storeID, underlying: error)
                }
            }
            for t in temps { close(t.fd) }
            temps = temps.map { (storeID: $0.storeID, tempPath: $0.tempPath, destPath: $0.destPath, fd: -1) }
        } catch {
            let failure = (error as? FanOutFailure) ?? FanOutFailure(storeID: temps.first?.storeID ?? "", underlying: error)
            for t in temps {
                if t.fd >= 0 { close(t.fd) }
                try? FileManager.default.removeItem(atPath: t.tempPath)
            }
            throw VirtualFolderAccessError.partialCommit(
                committedStoreIDs: [],
                failedStoreID: failure.storeID,
                primaryCommitted: false
            )
        }

        // Phase 2: rename online non-primary replicas first, primary last.
        for destination in Self.orderedFanOutTargets(targets) {
            guard let t = temps.first(where: { $0.storeID == destination.storeID }) else { continue }
            do {
                try fault.fire("rename", destination.storeID)
                try okdiskRename(t.tempPath, to: t.destPath)
                committed.append(destination.storeID)
                if destination.storeID == config.primaryStoreID { primaryCommitted = true }
                try fault.fire("fsync-parent", destination.storeID)
                okdiskFsyncDirectory(URL(fileURLWithPath: t.destPath).deletingLastPathComponent().path)
            } catch {
                for remaining in temps where !committed.contains(remaining.storeID) {
                    try? FileManager.default.removeItem(atPath: remaining.tempPath)
                }
                throw VirtualFolderAccessError.partialCommit(
                    committedStoreIDs: committed.sorted(),
                    failedStoreID: destination.storeID,
                    primaryCommitted: primaryCommitted
                )
            }
        }
        return committed.sorted()
    }

    /// Recursive directory copy: per target, builds a complete temporary tree (directories first,
    /// then streamed regular files from the primary), then renames it into place only after it is
    /// complete. Symlinks/special nodes were already rejected during tree collection. On failure the
    /// target's temp tree (and any uncommitted previous trees) are removed and `.partialCommit` is
    /// thrown with exact details.
    private func copyDirectoryFanOut(name: String, fromPath: VirtualFolderPath, toPath: VirtualFolderPath,
                                     targets: ResolvedTargets) throws -> [String] {
        let config = targets.config
        let primaryContentRoot = VirtualMarkerStore.contentRoot(destinationRoot: targets.primary.canonicalRootPath, name: config.name)
        let tree = try okdiskCollectTree(contentRoot: primaryContentRoot, path: fromPath)
        var tempRoots: [String: String] = [:]
        var committed: [String] = []
        var primaryCommitted = false

        for destination in targets.online {
            do {
                try fault.fire("create-temp", destination.storeID)
                let destAbs = absolutePath(for: toPath.relativePath, in: config, on: destination)
                let parentDir = URL(fileURLWithPath: destAbs).deletingLastPathComponent().path
                let tempRoot = parentDir + "/." + URL(fileURLWithPath: destAbs).lastPathComponent + ".okdisk-copy-" + UUID().uuidString
                try FileManager.default.createDirectory(atPath: tempRoot, withIntermediateDirectories: true)
                tempRoots[destination.storeID] = tempRoot
                for entry in tree.directories {
                    try FileManager.default.createDirectory(atPath: tempRoot + "/" + entry.relative, withIntermediateDirectories: true)
                }
                for entry in tree.files {
                    try fault.fire("stream", destination.storeID)
                    let srcRel = fromPath.relativePath.isEmpty
                        ? entry.relative
                        : fromPath.relativePath + "/" + entry.relative
                    let srcFD = try Self.openForRead(
                        contentRoot: primaryContentRoot,
                        path: VirtualFolderPath(relativePath: srcRel, allowRoot: false)
                    )
                    defer { close(srcFD) }
                    let dstTempPath = tempRoot + "/" + entry.relative
                    let dstFD = open(dstTempPath, O_WRONLY | O_CREAT | O_TRUNC, 0o644)
                    guard dstFD >= 0 else {
                        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                    }
                    defer { close(dstFD) }
                    try okdiskStreamFile(from: srcFD, to: [dstFD], chunkSize: 4 * 1024 * 1024)
                    if fsync(dstFD) != 0 {
                        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                    }
                }
                okdiskFsyncDirectory(tempRoot)
            } catch {
                for root in tempRoots.values {
                    try? FileManager.default.removeItem(atPath: root)
                }
                throw VirtualFolderAccessError.partialCommit(
                    committedStoreIDs: [],
                    failedStoreID: destination.storeID,
                    primaryCommitted: false
                )
            }
        }

        for destination in Self.orderedFanOutTargets(targets) {
            guard let tempRoot = tempRoots[destination.storeID] else { continue }
            do {
                try fault.fire("rename", destination.storeID)
                let destAbs = absolutePath(for: toPath.relativePath, in: config, on: destination)
                try okdiskRename(tempRoot, to: destAbs)
                committed.append(destination.storeID)
                if destination.storeID == config.primaryStoreID { primaryCommitted = true }
                try fault.fire("fsync-parent", destination.storeID)
                okdiskFsyncDirectory(URL(fileURLWithPath: destAbs).deletingLastPathComponent().path)
            } catch {
                for (storeID, root) in tempRoots where !committed.contains(storeID) {
                    try? FileManager.default.removeItem(atPath: root)
                }
                throw VirtualFolderAccessError.partialCommit(
                    committedStoreIDs: committed.sorted(),
                    failedStoreID: destination.storeID,
                    primaryCommitted: primaryCommitted
                )
            }
        }
        return committed.sorted()
    }

    /// Carries the store ID of a per-target failure through the fan-out phases.
    private struct FanOutFailure: Error {
        var storeID: String
        var underlying: Error
    }
}

/// One open read handle owned by a `VirtualFolderManager` (registry guarded by `accessLock`).
private struct OpenReadHandle {
    var fd: Int32
    var signature: VirtualNodeStat
    var metadata: VirtualFileMetadata
}

