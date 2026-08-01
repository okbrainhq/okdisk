import Darwin
import Foundation

// MARK: - T3.2 Registry v2
//
// The persisted mount registry. Schema v2 entries describe BOTH on-demand local mounts
// (`onDemandLocal`) and legacy copy-mirror mounts (`legacyMirror`); legacy v1 remote records
// (host/port) are retained separately for the still-present `remote-mount` CLI until M4 replaces
// that path. The file lives beside `okdisk.db`, is written atomically with mode 0600, and never
// contains the session capability — only its SHA-256 hash.
//
// Owner identity is PID + process start time (never PID alone), so a reused PID can never cause a
// signal to the wrong process.

/// The kind of a persisted mount record.
public enum VirtualFolderMountRegistryMode: String, Codable, Sendable {
    /// A real on-demand WebDAV mount owned by a foreground gateway process.
    case onDemandLocal
    /// A real on-demand WebDAV mount backed by a remote RPC server (M4), owned by a foreground
    /// gateway process. `remoteHost`/`remotePort` identify the server; the token is never stored.
    case onDemandRemote
    /// A legacy copy-mirror mount (the pre-M3 behavior), managed via `mirror-*` commands.
    case legacyMirror
}

/// A registry v2/v3 entry. `capabilityHash` is SHA-256 of the mount source / capability — the
/// capability itself is never persisted. Remote on-demand entries carry the server host/port
/// (never the auth token) in `remoteHost`/`remotePort`.
///
/// M5 (broker-owned entries, `schemaVersion == 3`) adds the broker ownership fields: `brokerPID` +
/// `brokerProcessStartTime` (identity, never PID alone), `socketPath`, `backendKind`/`backendIdentity`
/// (local:<db-hash> or rpc:<serverID>), and `skippedReplicas`. v2 documents decode unchanged — the
/// new fields are all optional.
public struct VirtualFolderMountRegistryEntry: Codable, Equatable, Sendable {
    public var schemaVersion: Int
    public var sessionID: String
    public var name: String
    public var mode: VirtualFolderMountRegistryMode
    /// The path the user asked for.
    public var requestedPath: String
    /// The canonical path the filesystem is actually mounted at.
    public var actualMountPath: String
    public var ownerPID: Int32
    /// Boot-relative process start time (seconds + microseconds as a Double) — identity, not a date.
    public var ownerProcessStartTime: Double
    public var gatewayPort: UInt16
    public var capabilityHash: String
    public var mountedAt: String
    /// Registry state: `mounted`, `unmounting`, `stopped`, `failed`, `stale`.
    public var state: String
    public var failure: String?
    /// The RPC server host for `.onDemandRemote` entries (nil otherwise). Never a token.
    public var remoteHost: String?
    /// The RPC server port for `.onDemandRemote` entries (nil otherwise).
    public var remotePort: UInt16?
    // MARK: M5 broker ownership (schemaVersion 3)
    /// The owning BROKER's PID (set by the mount broker; nil for M3 foreground-gateway entries).
    public var brokerPID: Int32?
    /// The owning broker's boot-relative process start time — identity, never PID alone.
    public var brokerProcessStartTime: Double?
    /// The control socket the owning broker serves (validates reconciliation).
    public var socketPath: String?
    /// Backend kind: `local` or `remote`.
    public var backendKind: String?
    /// Stable backend identity: `local:<sha256(canonical-db-path)>` or `rpc:<serverID>`.
    public var backendIdentity: String?
    /// Replica store IDs skipped (offline) on the last mutation.
    public var skippedReplicas: [String]?

    public init(schemaVersion: Int, sessionID: String, name: String,
                mode: VirtualFolderMountRegistryMode, requestedPath: String,
                actualMountPath: String, ownerPID: Int32, ownerProcessStartTime: Double,
                gatewayPort: UInt16, capabilityHash: String, mountedAt: String,
                state: String, failure: String?, remoteHost: String? = nil, remotePort: UInt16? = nil,
                brokerPID: Int32? = nil, brokerProcessStartTime: Double? = nil,
                socketPath: String? = nil, backendKind: String? = nil,
                backendIdentity: String? = nil, skippedReplicas: [String]? = nil) {
        self.schemaVersion = schemaVersion
        self.sessionID = sessionID
        self.name = name
        self.mode = mode
        self.requestedPath = requestedPath
        self.actualMountPath = actualMountPath
        self.ownerPID = ownerPID
        self.ownerProcessStartTime = ownerProcessStartTime
        self.gatewayPort = gatewayPort
        self.capabilityHash = capabilityHash
        self.mountedAt = mountedAt
        self.state = state
        self.failure = failure
        self.remoteHost = remoteHost
        self.remotePort = remotePort
        self.brokerPID = brokerPID
        self.brokerProcessStartTime = brokerProcessStartTime
        self.socketPath = socketPath
        self.backendKind = backendKind
        self.backendIdentity = backendIdentity
        self.skippedReplicas = skippedReplicas
    }

    /// The owner identity the entry trusts: the broker when present (v3), else the M3 foreground
    /// gateway owner. Never PID alone — always paired with the process start time.
    public var ownerIdentity: (pid: Int32, startTime: Double?) {
        if let brokerPID {
            return (brokerPID, brokerProcessStartTime)
        }
        return (ownerPID, ownerProcessStartTime)
    }
}

/// A legacy v1 remote copy-mount record (LAN), kept until M4 replaces the remote path.
public struct VirtualFolderLegacyRemoteMountEntry: Codable, Equatable, Sendable {
    public var name: String
    public var mountPath: String
    public var host: String?
    public var port: UInt16?
    public var mountedAt: String

    public init(name: String, mountPath: String, host: String?, port: UInt16?, mountedAt: String) {
        self.name = name
        self.mountPath = mountPath
        self.host = host
        self.port = port
        self.mountedAt = mountedAt
    }
}

/// The on-disk registry document (schema v2).
public struct VirtualFolderMountRegistryDocument: Codable, Equatable, Sendable {
    public var version: Int
    public var entries: [VirtualFolderMountRegistryEntry]
    public var legacyRemoteEntries: [VirtualFolderLegacyRemoteMountEntry]

    public init(version: Int = 2,
                entries: [VirtualFolderMountRegistryEntry] = [],
                legacyRemoteEntries: [VirtualFolderLegacyRemoteMountEntry] = []) {
        self.version = version
        self.entries = entries
        self.legacyRemoteEntries = legacyRemoteEntries
    }
}

/// The v1 on-disk record (pre-M3 array format), used only for migration decoding.
private struct LegacyV1MountEntry: Codable {
    enum Mode: String, Codable { case local, remote }

    var name: String
    var mountPath: String
    var mode: Mode
    var host: String?
    var port: UInt16?
    var mountedAt: String
}

/// JSON-file-backed mount registry with atomic 0600 writes, v1→v2 migration, and stale pruning
/// guarded by PID + start-time identity.
public struct VirtualFolderMountRegistry: Sendable {
    public let path: String

    public init(path: String) {
        self.path = path
    }

    // MARK: - Load / save

    /// Loads the registry. Missing file → empty document. A v1 array → migrated (and rewritten in
    /// v2). A corrupt file → preserved for diagnostics (`<path>.corrupt-<ts>`) and replaced by an
    /// empty document — never fatal.
    public func load() -> VirtualFolderMountRegistryDocument {
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else {
            return VirtualFolderMountRegistryDocument()
        }
        if let document = try? JSONDecoder().decode(VirtualFolderMountRegistryDocument.self, from: data) {
            return document
        }
        if let legacy = try? JSONDecoder().decode([LegacyV1MountEntry].self, from: data) {
            let migrated = Self.migrate(legacy)
            try? save(migrated)
            return migrated
        }
        preserveCorrupt(data)
        return VirtualFolderMountRegistryDocument()
    }

    /// Saves the document atomically (tmp + rename) with file mode 0600.
    public func save(_ document: VirtualFolderMountRegistryDocument) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        let data = try encoder.encode(document)
        let url = URL(fileURLWithPath: path)
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let tmp = url.appendingPathExtension("tmp-\(UUID().uuidString)")
        try data.write(to: tmp, options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: tmp.path)
        _ = try FileManager.default.replaceItemAt(url, withItemAt: tmp)
    }

    // MARK: - On-demand + legacy-mirror entries

    public func addEntry(_ entry: VirtualFolderMountRegistryEntry) throws {
        var document = load()
        document.entries.removeAll { $0.mode == entry.mode && $0.name == entry.name }
        document.entries.append(entry)
        document.entries.sort { ($0.mode.rawValue, $0.name) < ($1.mode.rawValue, $1.name) }
        try save(document)
    }

    @discardableResult
    public func removeEntry(name: String, mode: VirtualFolderMountRegistryMode) throws -> VirtualFolderMountRegistryEntry? {
        var document = load()
        guard let index = document.entries.firstIndex(where: { $0.mode == mode && $0.name == name }) else {
            return nil
        }
        let removed = document.entries.remove(at: index)
        try save(document)
        return removed
    }

    public func entry(name: String, mode: VirtualFolderMountRegistryMode) -> VirtualFolderMountRegistryEntry? {
        load().entries.first { $0.mode == mode && $0.name == name }
    }

    public func entries(mode: VirtualFolderMountRegistryMode) -> [VirtualFolderMountRegistryEntry] {
        load().entries.filter { $0.mode == mode }.sorted { $0.name < $1.name }
    }

    /// Updates the state (and optional failure) of an entry in place; no-op when absent.
    public func updateState(name: String, mode: VirtualFolderMountRegistryMode,
                            state: String, failure: String?) throws {
        var document = load()
        guard let index = document.entries.firstIndex(where: { $0.mode == mode && $0.name == name }) else {
            return
        }
        document.entries[index].state = state
        document.entries[index].failure = failure
        try save(document)
    }

    // MARK: - Legacy v1 remote records

    public func addLegacyRemote(_ entry: VirtualFolderLegacyRemoteMountEntry) throws {
        var document = load()
        document.legacyRemoteEntries.removeAll { $0.name == entry.name }
        document.legacyRemoteEntries.append(entry)
        document.legacyRemoteEntries.sort { $0.name < $1.name }
        try save(document)
    }

    @discardableResult
    public func removeLegacyRemote(name: String) throws -> VirtualFolderLegacyRemoteMountEntry? {
        var document = load()
        guard let index = document.legacyRemoteEntries.firstIndex(where: { $0.name == name }) else {
            return nil
        }
        let removed = document.legacyRemoteEntries.remove(at: index)
        try save(document)
        return removed
    }

    public func legacyRemote(name: String) -> VirtualFolderLegacyRemoteMountEntry? {
        load().legacyRemoteEntries.first { $0.name == name }
    }

    public func legacyRemoteEntries() -> [VirtualFolderLegacyRemoteMountEntry] {
        load().legacyRemoteEntries.sorted { $0.name < $1.name }
    }

    // MARK: - Stale pruning

    /// Removes on-demand entries whose owner process (broker or M3 foreground gateway) is dead AND
    /// whose mount is no longer live (a dead-owner entry with a still-live mount is kept so
    /// `unmount --force` can clean it up). Legacy mirror entries are user-managed and never
    /// auto-pruned. Before pruning, the previous registry file is preserved for diagnostics as
    /// `<path>.backup-<ts>`. Returns the pruned entries. Never kills anything — identity checks are
    /// read-only, and a reused PID is never trusted (start time must match).
    @discardableResult
    public func pruneStale(mountTable: any VirtualFolderMountTableVerifying = VirtualFolderMountTable()) throws -> [VirtualFolderMountRegistryEntry] {
        var document = load()
        var pruned: [VirtualFolderMountRegistryEntry] = []
        var kept: [VirtualFolderMountRegistryEntry] = []
        for entry in document.entries {
            if entry.mode == .legacyMirror {
                kept.append(entry)
                continue
            }
            let identity = entry.ownerIdentity
            let processAlive = okdiskOwnerIdentityMatches(pid: identity.pid, expectedStartTime: identity.startTime)
            let mountLive = !entry.actualMountPath.isEmpty && mountTable.isMounted(path: entry.actualMountPath)
            if !processAlive && !mountLive {
                pruned.append(entry)
            } else {
                kept.append(entry)
            }
        }
        guard !pruned.isEmpty else { return [] }
        backupForDiagnostics()
        document.entries = kept
        try save(document)
        return pruned
    }

    // MARK: - Internals

    private static func migrate(_ legacy: [LegacyV1MountEntry]) -> VirtualFolderMountRegistryDocument {
        var entries: [VirtualFolderMountRegistryEntry] = []
        var remotes: [VirtualFolderLegacyRemoteMountEntry] = []
        for old in legacy {
            switch old.mode {
            case .local:
                entries.append(VirtualFolderMountRegistryEntry(
                    schemaVersion: 2,
                    sessionID: UUID().uuidString,
                    name: old.name,
                    mode: .legacyMirror,
                    requestedPath: old.mountPath,
                    actualMountPath: old.mountPath,
                    ownerPID: 0,
                    ownerProcessStartTime: 0,
                    gatewayPort: 0,
                    capabilityHash: "",
                    mountedAt: old.mountedAt,
                    state: "mounted",
                    failure: nil
                ))
            case .remote:
                remotes.append(VirtualFolderLegacyRemoteMountEntry(
                    name: old.name, mountPath: old.mountPath,
                    host: old.host, port: old.port, mountedAt: old.mountedAt
                ))
            }
        }
        return VirtualFolderMountRegistryDocument(version: 2, entries: entries, legacyRemoteEntries: remotes)
    }

    /// Preserves a corrupt registry file for diagnostics (renamed, not deleted) before a fresh start.
    private func preserveCorrupt(_ data: Data) {
        let url = URL(fileURLWithPath: path)
        let stamp = okdiskFileSafeTimestampUTC()
        let backup = url.path + ".corrupt-\(stamp)"
        try? data.write(to: URL(fileURLWithPath: backup), options: .atomic)
    }

    /// Copies the current registry to `<path>.backup-<ts>` before a prune rewrites it.
    private func backupForDiagnostics() {
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else { return }
        let stamp = okdiskFileSafeTimestampUTC()
        try? data.write(to: URL(fileURLWithPath: path + ".backup-\(stamp)"), options: .atomic)
    }
}

// MARK: - Process identity

/// The boot-relative start time (seconds + microseconds as a Double) of `pid`, or `nil` when the
/// process does not exist / cannot be inspected. Used with the registry's owner PID to distinguish
/// a live owner from an unrelated process that reused the PID.
public func okdiskProcessStartTime(pid: Int32) -> Double? {
    guard pid > 0 else { return nil }
    var info = kinfo_proc()
    var size = MemoryLayout<kinfo_proc>.stride
    var mib: [Int32] = [CTL_KERN, KERN_PROC, KERN_PROC_PID, pid]
    let result = sysctl(&mib, u_int(mib.count), &info, &size, nil, 0)
    guard result == 0, size > 0 else { return nil }
    let start = info.kp_proc.p_starttime
    return Double(start.tv_sec) + Double(start.tv_usec) / 1_000_000.0
}

/// Whether `pid` is a live process whose start time matches `expectedStartTime` (nil start time =
/// PID-alive is sufficient). This is the ONLY identity check allowed before signaling an owner.
public func okdiskOwnerIdentityMatches(pid: Int32, expectedStartTime: Double?) -> Bool {
    guard pid > 0 else { return false }
    guard let actual = okdiskProcessStartTime(pid: pid) else { return false }
    guard let expected = expectedStartTime else { return true }
    return abs(actual - expected) < 0.000_001
}
