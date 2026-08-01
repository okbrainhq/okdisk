import Foundation

/// A description of an active **legacy mirror** mount, as returned by
/// `MirroredVirtualFolderMountManager.listMounts`.
public struct MirroredVirtualFolderMountInfo: Codable, Equatable, Sendable {
    /// The virtual folder name that is mirrored.
    public var name: String
    /// The canonical local directory the virtual folder is mirrored at.
    public var mountPath: String
    /// When the mirror was established (ISO-8601 UTC).
    public var mountedAt: String
    /// The live-sync state of the mirror (only meaningful when live sync is enabled; `.idle`
    /// otherwise).
    public var syncStatus: VirtualFolderSyncStatus

    public init(name: String, mountPath: String, mountedAt: String = okdiskNowUTC(), syncStatus: VirtualFolderSyncStatus = .idle) {
        self.name = name
        self.mountPath = mountPath
        self.mountedAt = mountedAt
        self.syncStatus = syncStatus
    }
}

/// A **legacy mirror mount** of a virtual folder: a real directory on the local filesystem that
/// mirrors the virtual folder's content and stays in sync with the primary + replicas.
///
/// This is the pre-M3 **mirrored-local-directory** fallback, kept under an explicitly named
/// `Mirrored*` type and the `mirror-*` CLI commands. A type or command named simply "mount" means
/// the on-demand WebDAV mount (`VirtualFolderMountSession`) after M3. The model:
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
/// A mirror is an in-memory handle tracked by `MirroredVirtualFolderMountManager`; it is not
/// persisted.
public final class MirroredVirtualFolderMount {
    /// The mirrored virtual folder's name.
    public let name: String
    /// The canonical local directory the virtual folder is mirrored at.
    public let mountPath: String
    /// When the mirror was established (ISO-8601 UTC).
    public let mountedAt: String

    private let manager: VirtualFolderManager

    /// The live-sync watcher for this mirror, when live sync is enabled (set by the mount manager
    /// after the initial sync). Write-through ops fold their mirror writes into the watcher's
    /// baseline via `absorbPaths` so those self-writes are not re-propagated. `nil` when live sync
    /// is off (e.g. the short-lived CLI), in which case write-through is the only propagation path.
    var watcher: MirroredVirtualFolderWatcher?

    init(name: String, mountPath: String, manager: VirtualFolderManager, mountedAt: String = okdiskNowUTC()) {
        self.name = name
        self.mountPath = mountPath
        self.manager = manager
        self.mountedAt = mountedAt
    }

    public var info: MirroredVirtualFolderMountInfo {
        MirroredVirtualFolderMountInfo(name: name, mountPath: mountPath, mountedAt: mountedAt)
    }

    // MARK: - Write-through file operations (destinations first, then the local mirror)

    /// Writes `data` to `relativePath`: fans out to the primary + online replicas via the manager,
    /// then mirrors the write into the local mount directory.
    @discardableResult
    public func writeFile(relativePath: String, data: Data) throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let result = try manager.writeFile(name: name, relativePath: rel, data: data)
        try okdiskAtomicWrite(data, to: mountPath + "/" + rel)
        watcher?.absorbPaths([rel])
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
        watcher?.absorbPaths([rel])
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
        watcher?.absorbPaths([fromRel, toRel])
        return result
    }

    /// Creates a directory (with intermediates) at `relativePath` on the primary + online replicas,
    /// then in the local mount directory.
    @discardableResult
    public func mkdir(relativePath: String) throws -> VirtualFolderOpResult {
        let rel = try okdiskValidateRelativePath(relativePath)
        let result = try manager.mkdir(name: name, relativePath: rel)
        try okdiskEnsureDirectory(mountPath + "/" + rel)
        watcher?.absorbPaths([rel])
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

/// Tracks and manages the active **legacy mirror** mounts of virtual folders.
///
/// Mirrors are an in-memory registry (guarded by a lock): they are not persisted across process
/// restarts. Persistence / auto-remount is a concern for the later CLI/server tasks, not here.
public final class MirroredVirtualFolderMountManager {
    public let manager: VirtualFolderManager
    private let lock = NSLock()
    private var mounts: [String: MirroredVirtualFolderMount] = [:]
    private var watchers: [String: MirroredVirtualFolderWatcher] = [:]
    private var mountStatuses: [String: VirtualFolderSyncStatus] = [:]

    /// When true, each mirror gets a filesystem watcher that propagates DIRECT changes in the mount
    /// directory (Finder/terminal/any app) to the primary + replicas. The long-lived app enables
    /// this; the short-lived CLI leaves it off (a watcher would die with the process anyway).
    private let liveSync: Bool
    private let liveSyncLatency: TimeInterval
    private let liveSyncSettleDelay: TimeInterval
    /// Invoked (on a watcher's background queue) whenever a mirror's sync status changes. The app
    /// forwards this to the main actor to drive the per-mount "saved" marker.
    private let onStatusChange: ((String, VirtualFolderSyncStatus) -> Void)?

    public init(
        manager: VirtualFolderManager,
        liveSync: Bool = false,
        liveSyncLatency: TimeInterval = 0.3,
        liveSyncSettleDelay: TimeInterval = 0.2,
        onStatusChange: ((String, VirtualFolderSyncStatus) -> Void)? = nil
    ) {
        self.manager = manager
        self.liveSync = liveSync
        self.liveSyncLatency = liveSyncLatency
        self.liveSyncSettleDelay = liveSyncSettleDelay
        self.onStatusChange = onStatusChange
    }

    /// Mirrors the virtual folder `name` at the local directory `localPath`.
    ///
    /// The mount directory must be absent or empty (a non-empty directory is rejected rather than
    /// implicitly overwritten). Mounting performs an initial sync: a full copy of the tree from the
    /// primary destination into the mount directory. The primary must therefore be online.
    ///
    /// Double-mounting the same name, or mounting any name at a path already used by an active
    /// mirror, is rejected.
    @discardableResult
    public func mount(name: String, at localPath: String) throws -> MirroredVirtualFolderMount {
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

        let mount = MirroredVirtualFolderMount(name: validatedName, mountPath: mountPath, manager: manager)

        lock.lock()
        // Re-check after the (lock-free) sync in case of a concurrent mount of the same name/path.
        if mounts[validatedName] != nil || mounts.values.contains(where: { $0.mountPath == mountPath }) {
            lock.unlock()
            throw OKDiskError.invalidConfig("Virtual folder already mounted: \(validatedName)")
        }
        mounts[validatedName] = mount
        lock.unlock()

        // Start live sync AFTER the initial sync so the watcher's baseline is the synced tree; direct
        // edits from here on propagate to the destinations.
        if liveSync {
            startWatcher(for: mount)
        }
        return mount
    }

    /// Re-attaches an **already-seeded** mirror directory without re-running the initial sync, so a
    /// fresh process (e.g. a short-lived CLI command) can perform write-through operations on a
    /// mirror that an earlier `mirror-mount` established. The mount directory must already exist (it
    /// is the mirror created by a prior mount); unlike `mount`, a non-empty directory is expected
    /// and accepted, and no copy from the primary is performed.
    ///
    /// This is the re-attach half of the mirror lifecycle that `mirror-mount`/`mirror-unmount`
    /// defer to callers (the in-memory registry is not persisted by the core). The returned handle
    /// fans writes out to the primary + online replicas exactly like a freshly mounted one.
    @discardableResult
    public func attachExisting(name: String, at localPath: String) throws -> MirroredVirtualFolderMount {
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

        let mount = MirroredVirtualFolderMount(name: validatedName, mountPath: mountPath, manager: manager)
        lock.lock()
        mounts[validatedName] = mount
        lock.unlock()

        // With live sync on, watch the re-attached directory; its current contents are taken as the
        // in-sync baseline and any subsequent direct edit propagates. (The short-lived CLI runs with
        // live sync off, so this is a no-op there.)
        if liveSync {
            startWatcher(for: mount)
        }
        return mount
    }

    /// Unmounts the virtual folder `name`, releasing its in-memory mirror handle and EMPTYING the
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
        let watcher = watchers.removeValue(forKey: validatedName)
        mountStatuses.removeValue(forKey: validatedName)
        lock.unlock()
        guard let removed else {
            throw OKDiskError.invalidConfig("Virtual folder is not mounted: \(validatedName)")
        }
        // CRITICAL: stop the watcher (and drain any in-flight propagation) BEFORE emptying the mount
        // directory — otherwise the emptying's deletes would be diffed and fanned out, wiping the
        // folder on the primary + replicas.
        watcher?.stop()
        try okdiskEmptyMountDirectory(removed.mountPath)
    }

    /// All active mirrors, in name order, each carrying its current live-sync status.
    public func listMounts() -> [MirroredVirtualFolderMountInfo] {
        lock.lock(); defer { lock.unlock() }
        return mounts.values.map { mount in
            var info = mount.info
            info.syncStatus = mountStatuses[mount.name] ?? .idle
            return info
        }.sorted { $0.name < $1.name }
    }

    /// Whether the virtual folder `name` is currently mirrored.
    public func isMounted(name: String) -> Bool {
        lock.lock(); defer { lock.unlock() }
        return mounts[name] != nil
    }

    /// The active mirror for `name`, or `nil` if it is not mounted.
    public func mount(for name: String) -> MirroredVirtualFolderMount? {
        lock.lock(); defer { lock.unlock() }
        return mounts[name]
    }

    /// Creates, starts, and registers a live-sync watcher for `mount`, wiring its status to
    /// `handleStatus` and folding its self-writes into the mount's write-through ops.
    private func startWatcher(for mount: MirroredVirtualFolderMount) {
        let propagator = LocalVirtualFolderPropagator(manager: manager, folderName: mount.name)
        let watcher = MirroredVirtualFolderWatcher(
            mountPath: mount.mountPath,
            propagator: propagator,
            latency: liveSyncLatency,
            settleDelay: liveSyncSettleDelay,
            onStatus: { [weak self] status in
                self?.handleStatus(mount.name, status)
            }
        )
        mount.watcher = watcher
        watcher.start()
        lock.lock()
        watchers[mount.name] = watcher
        mountStatuses[mount.name] = watcher.status
        lock.unlock()
    }

    /// Records a mirror's latest sync status and forwards it to the status callback (the app drives
    /// its UI from this). Invoked on a watcher's background queue.
    private func handleStatus(_ name: String, _ status: VirtualFolderSyncStatus) {
        lock.lock()
        // Ignore status updates for a mount that has since been unmounted.
        guard mounts[name] != nil else {
            lock.unlock()
            return
        }
        mountStatuses[name] = status
        lock.unlock()
        onStatusChange?(name, status)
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

// MARK: - Temporary deprecated compatibility aliases
//
// Source compatibility shims for the pre-M3 copy-mount names. Production callers (CLI, app, tests)
// have migrated to the explicit `Mirrored*` names; these exist only so external code compiles while
// transitioning and will be removed after M5.

@available(*, deprecated, renamed: "MirroredVirtualFolderMountInfo")
public typealias VirtualFolderMountInfo = MirroredVirtualFolderMountInfo

@available(*, deprecated, renamed: "MirroredVirtualFolderMount")
public typealias VirtualFolderMount = MirroredVirtualFolderMount

@available(*, deprecated, renamed: "MirroredVirtualFolderMountManager")
public typealias VirtualFolderMountManager = MirroredVirtualFolderMountManager
