import Foundation

/// A description of an active local mount, as returned by `VirtualFolderMountManager.listMounts`.
public struct VirtualFolderMountInfo: Codable, Equatable, Sendable {
    /// The virtual folder name that is mounted.
    public var name: String
    /// The canonical local directory the virtual folder is mirrored at.
    public var mountPath: String
    /// When the mount was established (ISO-8601 UTC).
    public var mountedAt: String

    public init(name: String, mountPath: String, mountedAt: String = okdiskNowUTC()) {
        self.name = name
        self.mountPath = mountPath
        self.mountedAt = mountedAt
    }
}

/// A **local mount** of a virtual folder: a real directory on the local filesystem that mirrors the
/// virtual folder's content and stays in sync with the primary + replicas.
///
/// Real FUSE is impractical in OKDisk's sandboxed environment, so this is the agreed
/// **mirrored-local-directory** fallback. The model:
///
/// - **Mounting** creates the mount directory (which must be empty or absent) and does an *initial
///   sync* — a full copy of the tree from the PRIMARY destination (the source of truth) into the
///   mount directory.
/// - **Write-through**: every mutating operation performed *through this mount* (`writeFile`,
///   `delete`, `rename`, `mkdir`) is applied to the primary + all online replicas via
///   `VirtualFolderManager` FIRST, and only then mirrored into the local mount directory. The
///   destinations are authoritative: if the fan-out fails (e.g. the primary is offline) the local
///   mount directory is left untouched, so it can never diverge ahead of the source of truth.
/// - **Reads** (`readFile`) are served from the local mount directory, so they work even without
///   touching the destinations.
///
/// A mount is an in-memory handle tracked by `VirtualFolderMountManager`; it is not persisted.
public final class VirtualFolderMount {
    /// The mounted virtual folder's name.
    public let name: String
    /// The canonical local directory the virtual folder is mirrored at.
    public let mountPath: String
    /// When the mount was established (ISO-8601 UTC).
    public let mountedAt: String

    private let manager: VirtualFolderManager

    init(name: String, mountPath: String, manager: VirtualFolderManager, mountedAt: String = okdiskNowUTC()) {
        self.name = name
        self.mountPath = mountPath
        self.manager = manager
        self.mountedAt = mountedAt
    }

    public var info: VirtualFolderMountInfo {
        VirtualFolderMountInfo(name: name, mountPath: mountPath, mountedAt: mountedAt)
    }

    // MARK: - Write-through file operations (destinations first, then the local mirror)

    /// Writes `data` to `relativePath`: fans out to the primary + online replicas via the manager,
    /// then mirrors the write into the local mount directory.
    @discardableResult
    public func writeFile(relativePath: String, data: Data) throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let result = try manager.writeFile(name: name, relativePath: rel, data: data)
        try okdiskAtomicWrite(data, to: mountPath + "/" + rel)
        return result
    }

    /// Deletes `relativePath` (file or directory) on the primary + online replicas, then removes it
    /// from the local mount directory. Idempotent, like the manager's delete.
    @discardableResult
    public func delete(relativePath: String) throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let result = try manager.delete(name: name, relativePath: rel)
        let path = mountPath + "/" + rel
        try okdiskRemoveItemIfExists(path)
        okdiskFsyncDirectory(URL(fileURLWithPath: path).deletingLastPathComponent().path)
        return result
    }

    /// Renames/moves `from` to `to` on the primary + online replicas, then applies the same rename
    /// inside the local mount directory.
    @discardableResult
    public func rename(from: String, to: String) throws -> VirtualFolderOpResult {
        let fromRel = try okdiskValidateRelativePath(from)
        let toRel = try okdiskValidateRelativePath(to)
        let result = try manager.rename(name: name, from: fromRel, to: toRel)
        let src = mountPath + "/" + fromRel
        let dst = mountPath + "/" + toRel
        try okdiskEnsureDirectory(URL(fileURLWithPath: dst).deletingLastPathComponent().path)
        try okdiskRename(src, to: dst)
        return result
    }

    /// Creates a directory (with intermediates) at `relativePath` on the primary + online replicas,
    /// then in the local mount directory.
    @discardableResult
    public func mkdir(relativePath: String) throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let result = try manager.mkdir(name: name, relativePath: rel)
        try okdiskEnsureDirectory(mountPath + "/" + rel)
        return result
    }

    // MARK: - Reads (served from the local mount directory)

    /// Reads the file at `relativePath` from the LOCAL mount directory (not the destinations).
    public func readFile(relativePath: String) throws -> Data {
        let rel = try okdiskValidateRelativePath(relativePath)
        let path = mountPath + "/" + rel
        guard okdiskPathExists(path) else {
            throw OKDiskError.invalidPath("File not found in mount: \(rel)")
        }
        return try Data(contentsOf: URL(fileURLWithPath: path))
    }

    /// Lists the full tree of the local mount directory. Returned nodes are sorted by relative path.
    public func listTree() throws -> [VirtualFileNode] {
        let snapshot = try FileMirror.snapshotTree(rootPath: mountPath)
        return snapshot.nodes.values
            .map { VirtualFileNode(relativePath: $0.relativePath, kind: VirtualNodeKind(rawValue: $0.kind.rawValue) ?? .regularFile, size: $0.size) }
            .sorted { $0.relativePath < $1.relativePath }
    }
}

/// Tracks and manages the active local mounts of virtual folders.
///
/// Mounts are an in-memory registry (guarded by a lock): they are not persisted across process
/// restarts. Persistence / auto-remount is a concern for the later CLI/server tasks, not here.
public final class VirtualFolderMountManager {
    public let manager: VirtualFolderManager
    private let lock = NSLock()
    private var mounts: [String: VirtualFolderMount] = [:]

    public init(manager: VirtualFolderManager) {
        self.manager = manager
    }

    /// Mounts the virtual folder `name` at the local directory `localPath`.
    ///
    /// The mount directory must be absent or empty (a non-empty directory is rejected rather than
    /// implicitly overwritten). Mounting performs an initial sync: a full copy of the tree from the
    /// primary destination into the mount directory. The primary must therefore be online.
    ///
    /// Double-mounting the same name, or mounting any name at a path already used by an active
    /// mount, is rejected.
    @discardableResult
    public func mount(name: String, at localPath: String) throws -> VirtualFolderMount {
        let validatedName = try VirtualFolderManager.validateName(name)
        let trimmedPath = localPath.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedPath.isEmpty else { throw OKDiskError.invalidPath("Mount path is empty") }
        let mountPath = okdiskCanonicalPathAllowingMissing(trimmedPath)

        lock.lock()
        if mounts[validatedName] != nil {
            lock.unlock()
            throw OKDiskError.invalidConfig("Virtual folder already mounted: \(validatedName)")
        }
        if mounts.values.contains(where: { $0.mountPath == mountPath }) {
            lock.unlock()
            throw OKDiskError.invalidConfig("Mount path already in use by another mount: \(mountPath)")
        }
        lock.unlock()

        // The mount directory must be absent or empty: never implicitly overwrite existing content.
        if okdiskIsDirectory(mountPath) {
            let contents = (try? FileManager.default.contentsOfDirectory(atPath: mountPath)) ?? []
            guard contents.isEmpty else {
                throw OKDiskError.invalidConfig("Mount path is not empty: \(mountPath)")
            }
        }

        // Seed the mirror from the authoritative primary tree (throws if the folder is missing or
        // the primary is offline). Done outside the registry lock so a slow sync does not block
        // other mount operations.
        let primaryRoot = try manager.primaryContentRoot(name: validatedName)
        try Self.initialSync(primaryContentRoot: primaryRoot, mountPath: mountPath)

        let mount = VirtualFolderMount(name: validatedName, mountPath: mountPath, manager: manager)

        lock.lock()
        // Re-check after the (lock-free) sync in case of a concurrent mount of the same name/path.
        if mounts[validatedName] != nil || mounts.values.contains(where: { $0.mountPath == mountPath }) {
            lock.unlock()
            throw OKDiskError.invalidConfig("Virtual folder already mounted: \(validatedName)")
        }
        mounts[validatedName] = mount
        lock.unlock()
        return mount
    }

    /// Re-attaches an **already-seeded** mount directory without re-running the initial sync, so a
    /// fresh process (e.g. a short-lived CLI command) can perform write-through operations on a mount
    /// that an earlier `mount` established. The mount directory must already exist (it is the mirror
    /// created by a prior `mount`); unlike `mount`, a non-empty directory is expected and accepted, and
    /// no copy from the primary is performed.
    ///
    /// This is the re-attach half of the mount lifecycle that `mount`/`unmount` defer to callers (the
    /// in-memory registry is not persisted by the core). The returned handle fans writes out to the
    /// primary + online replicas exactly like a freshly mounted one.
    @discardableResult
    public func attachExisting(name: String, at localPath: String) throws -> VirtualFolderMount {
        let validatedName = try VirtualFolderManager.validateName(name)
        let trimmedPath = localPath.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedPath.isEmpty else { throw OKDiskError.invalidPath("Mount path is empty") }
        let mountPath = okdiskCanonicalPathAllowingMissing(trimmedPath)
        guard okdiskIsDirectory(mountPath) else {
            throw OKDiskError.invalidConfig("Mount path does not exist or is not a directory: \(mountPath)")
        }
        // Fail fast with a clear error if the folder is unknown; writes would throw the same later.
        guard try manager.virtualFolder(name: validatedName) != nil else {
            throw OKDiskError.folderNotFound(validatedName)
        }

        let mount = VirtualFolderMount(name: validatedName, mountPath: mountPath, manager: manager)
        lock.lock()
        mounts[validatedName] = mount
        lock.unlock()
        return mount
    }

    /// Unmounts the virtual folder `name`, releasing its in-memory mount handle and EMPTYING the
    /// mount directory.
    ///
    /// The directory's contents are removed but the directory itself is kept (matching FUSE, where
    /// the mount-point directory survives unmount — now left empty). Because every write is
    /// synchronous write-through, nothing is pending at unmount time — the destinations already hold
    /// all data — so emptying the mirror discards no unique content, and no virtual-folder files
    /// remain visible at the mount path afterwards.
    public func unmount(name: String) throws {
        let validatedName = try VirtualFolderManager.validateName(name)
        lock.lock()
        let removed = mounts.removeValue(forKey: validatedName)
        lock.unlock()
        guard let removed else {
            throw OKDiskError.invalidConfig("Virtual folder is not mounted: \(validatedName)")
        }
        try okdiskEmptyMountDirectory(removed.mountPath)
    }

    /// All active mounts, in name order.
    public func listMounts() -> [VirtualFolderMountInfo] {
        lock.lock(); defer { lock.unlock() }
        return mounts.values.map(\.info).sorted { $0.name < $1.name }
    }

    /// Whether the virtual folder `name` is currently mounted.
    public func isMounted(name: String) -> Bool {
        lock.lock(); defer { lock.unlock() }
        return mounts[name] != nil
    }

    /// The active mount for `name`, or `nil` if it is not mounted.
    public func mount(for name: String) -> VirtualFolderMount? {
        lock.lock(); defer { lock.unlock() }
        return mounts[name]
    }

    /// Copies the full tree at `primaryContentRoot` into `mountPath` (creating it). An empty or
    /// missing source simply yields an empty mount directory (`FileMirror.copySubset` would throw on
    /// an empty selection, so that case is handled here).
    private static func initialSync(primaryContentRoot: String, mountPath: String) throws {
        try okdiskEnsureDirectory(mountPath)
        let snapshot = try FileMirror.snapshotTree(rootPath: primaryContentRoot)
        guard !snapshot.nodes.isEmpty else { return }
        _ = try FileMirror.copySubset(
            sourceTreeRoot: primaryContentRoot,
            outputRoot: mountPath,
            include: { _, _ in true },
            overwriteConfirmed: true
        )
    }
}
