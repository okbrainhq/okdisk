import CoreServices
import Foundation

/// The observable live-sync state of a mounted virtual folder, surfaced in the app's Virtual Folders
/// tab as the per-mount "saved" marker.
///
/// - `idle`: the watcher is running and the mount is quiescent (no outstanding work, no confirmed
///   save yet). Shown as "Watching".
/// - `syncing(pendingCount:)`: a settled batch of direct filesystem changes is being fanned out to
///   the primary + replicas right now; `pendingCount` is the number of changes in flight.
/// - `saved(timestamp:)`: the most recent batch landed on the destinations at `timestamp`
///   (ISO-8601 UTC). This is the "✓ All changes saved" state.
/// - `error(message:)`: the last propagation failed (e.g. the primary went offline). The watcher
///   keeps running and retries; a recovered destination is picked up automatically.
public enum VirtualFolderSyncStatus: Codable, Equatable, Sendable {
    case idle
    case syncing(pendingCount: Int)
    case saved(timestamp: String)
    case error(message: String)
}

/// A single settled change detected in a mounted directory, applied to the destinations by a
/// `VirtualFolderChangePropagator`. A rename surfaces as a `delete` of the old path plus a
/// `createFile`/`createDirectory` of the new one — propagating it that way is functionally identical
/// to a rename on every replica and avoids having to correlate FSEvents rename pairs by inode.
enum VirtualFolderChange: Equatable, Sendable {
    case createDirectory(relativePath: String)
    case createFile(relativePath: String, data: Data)
    case delete(relativePath: String)
}

/// Applies an ordered batch of settled changes to a virtual folder's destinations. Two concrete
/// implementations exist: a local one that drives `VirtualFolderManager` directly, and a remote one
/// that drives a `VirtualFolderClient` over the LAN (the server then fans out to the replicas). The
/// watcher is agnostic to which is used.
protocol VirtualFolderChangePropagator: AnyObject {
    func propagate(_ changes: [VirtualFolderChange]) async throws
}

/// Propagates changes by calling `VirtualFolderManager` directly (a local mount). Each call already
/// fans out to the primary + every online replica under the destinations' `.okdisk.lock` files, so
/// the propagator simply replays the batch in order. Offline non-primary replicas are skipped and
/// reported by the manager (not an error); an offline PRIMARY throws and is surfaced as a sync error.
final class LocalVirtualFolderPropagator: VirtualFolderChangePropagator {
    private let manager: VirtualFolderManager
    private let folderName: String

    init(manager: VirtualFolderManager, folderName: String) {
        self.manager = manager
        self.folderName = folderName
    }

    func propagate(_ changes: [VirtualFolderChange]) async throws {
        for change in changes {
            switch change {
            case .createDirectory(let relativePath):
                _ = try manager.mkdir(name: folderName, relativePath: relativePath)
            case .createFile(let relativePath, let data):
                _ = try manager.writeFile(name: folderName, relativePath: relativePath, data: data)
            case .delete(let relativePath):
                _ = try manager.delete(name: folderName, relativePath: relativePath)
            }
        }
    }
}

/// Propagates changes by sending them to a `VirtualFolderServer` over the LAN (a remote mount). The
/// server performs the primary + replica fan-out, exactly as the local propagator does in-process.
final class RemoteVirtualFolderPropagator: VirtualFolderChangePropagator {
    private let client: VirtualFolderClient
    private let folderName: String

    init(client: VirtualFolderClient, folderName: String) {
        self.client = client
        self.folderName = folderName
    }

    func propagate(_ changes: [VirtualFolderChange]) async throws {
        for change in changes {
            switch change {
            case .createDirectory(let relativePath):
                _ = try await client.mkdir(name: folderName, relativePath: relativePath)
            case .createFile(let relativePath, let data):
                _ = try await client.writeFile(name: folderName, relativePath: relativePath, data: data)
            case .delete(let relativePath):
                _ = try await client.delete(name: folderName, relativePath: relativePath)
            }
        }
    }
}

/// The FSEvents callback. A top-level function (no captured state) so it can be passed as a C
/// function pointer; the `DirectoryWatcher` is recovered from the stream context's `info` pointer.
private func okdiskFSEventsCallback(
    _ streamRef: ConstFSEventStreamRef,
    _ clientCallBackInfo: UnsafeMutableRawPointer?,
    _ numEvents: Int,
    _ eventPaths: UnsafeMutableRawPointer,
    _ eventFlags: UnsafePointer<FSEventStreamEventFlags>,
    _ eventIds: UnsafePointer<FSEventStreamEventId>
) {
    guard let clientCallBackInfo else { return }
    let watcher = Unmanaged<DirectoryWatcher>.fromOpaque(clientCallBackInfo).takeUnretainedValue()
    watcher.noteEvents()
}

/// A thin, recursive FSEvents wrapper. FSEvents is the right tool on macOS: it watches a directory
/// tree with a single kernel-managed stream, coalesces bursts (the `latency` parameter), and needs
/// no per-file descriptors (unlike kqueue/DispatchSource, which would require one source per file and
/// re-arming as the tree changes). We only need to know *that* something changed — the higher-level
/// `MirroredVirtualFolderWatcher` re-snapshots the tree and diffs it — so the event paths/flags are
/// ignored and `noteEvents` simply signals "activity happened".
final class DirectoryWatcher {
    private let path: String
    private let queue: DispatchQueue
    private let latency: TimeInterval
    private let onEvents: () -> Void
    private var stream: FSEventStreamRef?

    init(path: String, queue: DispatchQueue, latency: TimeInterval, onEvents: @escaping () -> Void) {
        self.path = path
        self.queue = queue
        self.latency = latency
        self.onEvents = onEvents
    }

    /// Creates and starts the stream. Events are delivered to `queue`. Only events from *now* onward
    /// are reported (`kFSEventStreamEventIdSinceNow`); the caller snapshots its baseline at the same
    /// moment, so the stream + baseline together cover the timeline without a gap for a fresh mount.
    func start() {
        guard stream == nil else { return }
        var context = FSEventStreamContext(
            version: 0,
            info: Unmanaged.passUnretained(self).toOpaque(),
            retain: nil,
            release: nil,
            copyDescription: nil
        )
        let flags = FSEventStreamCreateFlags(kFSEventStreamCreateFlagFileEvents)
        guard let stream = FSEventStreamCreate(
            nil,
            okdiskFSEventsCallback,
            &context,
            [path] as CFArray,
            FSEventStreamEventId(kFSEventStreamEventIdSinceNow),
            latency,
            flags
        ) else { return }
        self.stream = stream
        FSEventStreamSetDispatchQueue(stream, queue)
        FSEventStreamStart(stream)
    }

    /// Stops and releases the stream. Safe to call multiple times.
    func stop() {
        guard let stream else { return }
        FSEventStreamStop(stream)
        FSEventStreamInvalidate(stream)
        FSEventStreamRelease(stream)
        self.stream = nil
    }

    /// Invoked by the FSEvents callback (on `queue`); forwards to the owner's activity handler.
    fileprivate func noteEvents() {
        onEvents()
    }

    deinit {
        stop()
    }
}

/// Watches a mirrored (legacy) virtual-folder directory and propagates DIRECT filesystem changes
/// (Finder, terminal, any app — anything that does not go through the mirror's write-through API)
/// to the primary + replicas.
///
/// This is the legacy-mirror live-sync watcher: an on-demand WebDAV mount (`VirtualFolderMountSession`)
/// never starts one — the DAV gateway is the filesystem there.
///
/// Model:
/// - A `baseline` snapshot (relative path -> node) records the mount-dir state that is known to be in
///   sync with the destinations. It starts as the post-initial-sync tree.
/// - FSEvents activity is debounced (`settleDelay` after the last event). On settle, the tree is
///   re-snapshotted and diffed against `baseline`; the resulting ordered batch is handed to the
///   propagator. On success `baseline` adopts the snapshotted state and the status becomes `saved`.
/// - **No feedback loops.** Changes the mirror layer makes itself (initial sync, write-through mirror,
///   unmount emptying) must not re-propagate. Initial sync is handled by starting the watcher only
///   after the sync (baseline = synced tree). Unmount stops the watcher (and drains any in-flight
///   propagation) *before* emptying. Write-through ops call `absorbPaths` synchronously so the
///   mirrored paths are folded into `baseline` before any settle can diff them — a race-free, targeted
///   suppression (a full re-baseline would risk absorbing a concurrent genuine user edit).
/// - Settles are serialized on a private serial queue; at most one propagation is in flight, and a
///   settle requested mid-propagation is deferred and re-run afterwards. Errors never crash the
///   watcher: they set the `error` status and schedule a retry.
///
/// All mutable state is confined to the private serial `queue`; the class is marked
/// `@unchecked Sendable` so it can be referenced from the propagation `Task`/dispatch closures
/// without tripping Sendable diagnostics (the queue confinement is what actually makes it safe).
final class MirroredVirtualFolderWatcher: @unchecked Sendable {
    let mountPath: String
    private let propagator: VirtualFolderChangePropagator
    private let onStatus: ((VirtualFolderSyncStatus) -> Void)?
    private let queue: DispatchQueue
    private let settleDelay: TimeInterval
    private let retryDelay: TimeInterval
    private var directoryWatcher: DirectoryWatcher?
    private var settleTimer: DispatchSourceTimer?
    private var baseline: [String: FileNode] = [:]
    private var stopped = false
    private var isPropagating = false
    private var settleRequested = false
    private let propagationGroup = DispatchGroup()
    private var currentStatus: VirtualFolderSyncStatus = .idle

    init(
        mountPath: String,
        propagator: VirtualFolderChangePropagator,
        latency: TimeInterval = 0.3,
        settleDelay: TimeInterval = 0.2,
        retryDelay: TimeInterval = 2.0,
        onStatus: ((VirtualFolderSyncStatus) -> Void)? = nil
    ) {
        self.mountPath = mountPath
        self.propagator = propagator
        self.onStatus = onStatus
        self.settleDelay = settleDelay
        self.retryDelay = retryDelay
        self.queue = DispatchQueue(label: "okdisk.vfolder-watcher.\(okdiskSHA256Hex(mountPath).prefix(12))")
        self.directoryWatcher = DirectoryWatcher(path: mountPath, queue: queue, latency: latency, onEvents: { [weak self] in
            self?.eventsArrived()
        })
    }

    /// The latest status. Reads are cheap; the authoritative value lives on `queue`.
    var status: VirtualFolderSyncStatus {
        queue.sync { currentStatus }
    }

    /// Begins watching. Snapshots the baseline (the current, freshly-synced tree) and starts the
    /// FSEvents stream, both on the serial queue so no event is processed before the baseline exists.
    func start() {
        queue.sync {
            guard !stopped else { return }
            baseline = Self.snapshot(self.mountPath)
            directoryWatcher?.start()
            setStatusLocked(.saved(timestamp: okdiskNowUTC()))
        }
    }

    /// Stops watching and waits for any in-flight propagation to finish. MUST be called before the
    /// mount directory is emptied on unmount — otherwise the emptying's deletes would be diffed and
    /// propagated, wiping the folder on the primary + replicas. Idempotent.
    func stop() {
        queue.sync {
            guard !stopped else { return }
            stopped = true
            settleTimer?.cancel()
            settleTimer = nil
            directoryWatcher?.stop()
            directoryWatcher = nil
        }
        // Wait (off the queue) for an in-flight propagation so unmount never races a fan-out.
        propagationGroup.wait()
    }

    /// Folds the mount layer's own write-through changes into the baseline so they are not
    /// re-propagated. Synchronous (blocks until applied on the serial queue) so a fast debounce can
    /// never diff a half-absorbed baseline. For each path: if it now exists, its node (and any missing
    /// ancestor directories) are recorded; if it is gone, it and any recorded descendants are removed
    /// (mirroring a recursive delete).
    func absorbPaths(_ relativePaths: [String]) {
        queue.sync {
            guard !stopped else { return }
            for rel in relativePaths {
                let absolute = mountPath + "/" + rel
                if let node = Self.node(at: absolute, relativePath: rel) {
                    baseline[rel] = node
                } else {
                    baseline.removeValue(forKey: rel)
                    let prefix = rel + "/"
                    for key in baseline.keys where key.hasPrefix(prefix) {
                        baseline.removeValue(forKey: key)
                    }
                }
            }
            // Ensure ancestor directories of present paths are in the baseline (a write-through file
            // write also creates its parent dirs in the mount dir).
            for rel in relativePaths {
                var components = rel.split(separator: "/").map(String.init)
                while components.count > 1 {
                    components.removeLast()
                    let ancestor = components.joined(separator: "/")
                    if baseline[ancestor] == nil, let node = Self.node(at: mountPath + "/" + ancestor, relativePath: ancestor) {
                        baseline[ancestor] = node
                    }
                }
            }
        }
    }

    /// Forces an immediate settle (diff + propagate) if there is pending activity. Used by tests to
    /// avoid waiting on the debounce; harmless in production.
    func flush() {
        queue.sync {
            guard !stopped, !isPropagating else { return }
            runSettleLocked()
        }
    }

    // MARK: - Internals (all on `queue` unless noted)

    private func eventsArrived() {
        guard !stopped else { return }
        scheduleSettleLocked(after: settleDelay)
    }

    private func scheduleSettleLocked(after delay: TimeInterval) {
        settleTimer?.cancel()
        let timer = DispatchSource.makeTimerSource(queue: queue)
        timer.schedule(deadline: .now() + delay)
        timer.setEventHandler { [weak self] in
            self?.beginSettle()
        }
        timer.resume()
        settleTimer = timer
    }

    private func beginSettle() {
        guard !stopped else { return }
        if isPropagating {
            // A propagation is in flight; remember to re-settle once it completes so changes that
            // arrived during it are not lost.
            settleRequested = true
            return
        }
        runSettleLocked()
    }

    private func runSettleLocked() {
        guard !stopped else { return }
        let current = Self.snapshot(mountPath)
        let changes = Self.diff(baseline: baseline, current: current, mountPath: mountPath)
        guard !changes.isEmpty else {
            if case .syncing = currentStatus {
                setStatusLocked(.saved(timestamp: okdiskNowUTC()))
            }
            return
        }

        isPropagating = true
        setStatusLocked(.syncing(pendingCount: changes.count))
        let adopt = current
        let group = propagationGroup
        let completionQueue = queue
        group.enter()
        Task { [weak self, propagator] in
            let outcome: Result<Void, Error>
            do {
                try await propagator.propagate(changes)
                outcome = .success(())
            } catch {
                outcome = .failure(error)
            }
            completionQueue.async {
                guard let self else {
                    group.leave()
                    return
                }
                switch outcome {
                case .success:
                    self.finishSettle(success: true, adopt: adopt, error: nil)
                case .failure(let error):
                    self.finishSettle(success: false, adopt: nil, error: error)
                }
                group.leave()
            }
        }
    }

    private func finishSettle(success: Bool, adopt: [String: FileNode]?, error: Error?) {
        isPropagating = false
        if success {
            if let adopt { baseline = adopt }
            setStatusLocked(.saved(timestamp: okdiskNowUTC()))
        } else {
            let message = (error as? OKDiskError)?.description ?? error?.localizedDescription ?? "Unknown sync error"
            setStatusLocked(.error(message: message))
            // Retry so a transient failure (e.g. the primary briefly offline) self-heals without
            // needing a fresh filesystem event. A new event also re-triggers a settle independently.
            scheduleSettleLocked(after: retryDelay)
        }
        if settleRequested {
            settleRequested = false
            runSettleLocked()
        }
    }

    private func setStatusLocked(_ status: VirtualFolderSyncStatus) {
        currentStatus = status
        onStatus?(status)
    }

    // MARK: - Snapshot + diff

    /// Snapshots the mount directory tree into a relative-path -> node map. A missing/non-directory
    /// path yields an empty map (so an externally-removed mount dir diffs as "everything deleted").
    private static func snapshot(_ mountPath: String) -> [String: FileNode] {
        (try? FileMirror.snapshotTree(rootPath: mountPath).nodes) ?? [:]
    }

    /// A single node at an absolute path, or `nil` if it does not exist / cannot be statted. Used by
    /// `absorbPaths` to fold self-writes into the baseline.
    private static func node(at absolutePath: String, relativePath: String) -> FileNode? {
        guard let info = try? FileMirror.nodeInfo(path: absolutePath) else { return nil }
        return FileNode(
            relativePath: relativePath,
            kind: info.kind,
            size: info.size,
            modifiedAt: info.modifiedAt,
            symlinkTarget: info.symlinkTarget
        )
    }

    /// Diffs `baseline` against `current` and returns an ordered batch of changes:
    /// deletes first (deepest paths first, redundant descendants of a deleted directory dropped),
    /// then directory creates (shallowest first), then file creates/updates (shallowest first).
    /// Symlinks are not propagated (their targets are not carried across replicas), matching the
    /// remote-mount initial-sync behavior. Unchanged files (same kind/size/mtime) produce no change.
    private static func diff(baseline: [String: FileNode], current: [String: FileNode], mountPath: String) -> [VirtualFolderChange] {
        // Deletions: in baseline, absent now.
        var deletes = baseline.keys.filter { current[$0] == nil }
        let deleteSet = Set(deletes)
        deletes = deletes.filter { rel in
            // Drop a delete if a strict ancestor is also deleted (the ancestor's recursive delete
            // already removes it on the destinations).
            var components = rel.split(separator: "/").map(String.init)
            while components.count > 1 {
                components.removeLast()
                if deleteSet.contains(components.joined(separator: "/")) { return false }
            }
            return true
        }

        // Creations / modifications: present now and new-or-changed vs baseline.
        var mkdirs: [String] = []
        var files: [(String, Data)] = []
        for (rel, node) in current {
            let old = baseline[rel]
            let changed = old == nil
                || old?.kind != node.kind
                || old?.size != node.size
                || old?.modifiedAt != node.modifiedAt
            guard changed else { continue }
            switch node.kind {
            case .directory:
                mkdirs.append(rel)
            case .regularFile:
                // Read at diff time; the settle delay means writes have finished. A transiently
                // unreadable file is skipped and reconciled by the next event/settle.
                if let data = try? Data(contentsOf: URL(fileURLWithPath: mountPath + "/" + rel)) {
                    files.append((rel, data))
                }
            case .symlink:
                continue
            }
        }

        var changes: [VirtualFolderChange] = []
        changes += deletes
            .sorted { depthThenReverse($0, $1) }
            .map { .delete(relativePath: $0) }
        changes += mkdirs
            .sorted { $0 < $1 }
            .map { .createDirectory(relativePath: $0) }
        changes += files
            .sorted { $0.0 < $1.0 }
            .map { .createFile(relativePath: $0.0, data: $0.1) }
        return changes
    }

    /// Sort key for deletes: deeper paths first (so children are removed before parents), ties broken
    /// reverse-lexicographically for determinism.
    private static func depthThenReverse(_ lhs: String, _ rhs: String) -> Bool {
        let ld = lhs.split(separator: "/").count
        let rd = rhs.split(separator: "/").count
        if ld != rd { return ld > rd }
        return lhs > rhs
    }

    deinit {
        stop()
    }
}
