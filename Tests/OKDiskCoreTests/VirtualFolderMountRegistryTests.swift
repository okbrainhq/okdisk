import Darwin
import Foundation
import OKDiskCore

// MARK: - M3 T3.2 registry v2 tests
//
// JSON migration from the current local/remote v1 records, corrupt/stale non-fatality, 0600 atomic
// writes, and the PID + start-time identity guard that makes a reused PID un-killable.

extension OKDiskCoreTestRunner {

    // MARK: - v1 -> v2 migration

    static func testRegistryV1MigrationLocalAndRemote() async throws {
        let root = try makeTempRoot()
        let dir = root + "/reg"
        let path = dir + "/okdisk-vfolder-mounts.json"
        try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        // The pre-M3 file is a bare JSON array of {name, mountPath, mode, host?, port?, mountedAt}.
        let v1 = """
        [
          {"name": "notes", "mountPath": "/tmp/mnt/notes", "mode": "local", "mountedAt": "2026-07-01T00:00:00Z"},
          {"name": "docs", "mountPath": "/tmp/mnt/docs", "mode": "remote", "host": "127.0.0.1", "port": 9555, "mountedAt": "2026-07-02T00:00:00Z"}
        ]
        """
        try v1.write(toFile: path, atomically: true, encoding: .utf8)

        let registry = VirtualFolderMountRegistry(path: path)
        let document = registry.load()
        try expectEqual(document.version, 2, "migrated document should be schema v2")

        // v1 local -> legacyMirror entry.
        let mirror = try unwrap(document.entries.first { $0.name == "notes" }, "notes migrated entry")
        try expectEqual(mirror.mode, .legacyMirror, "v1 local must migrate to legacyMirror")
        try expectEqual(mirror.schemaVersion, 2, "entry schema version")
        try expectEqual(mirror.requestedPath, "/tmp/mnt/notes", "requested path preserved")
        try expectEqual(mirror.actualMountPath, "/tmp/mnt/notes", "actual path preserved")
        try expectEqual(mirror.mountedAt, "2026-07-01T00:00:00Z", "mountedAt preserved")

        // v1 remote -> legacyRemoteEntries (host/port preserved).
        let remote = try unwrap(document.legacyRemoteEntries.first { $0.name == "docs" }, "docs remote record")
        try expectEqual(remote.host, "127.0.0.1", "remote host preserved")
        try expectEqual(remote.port, 9555, "remote port preserved")

        // The file is rewritten in v2 on the next save path.
        let registry2 = VirtualFolderMountRegistry(path: path)
        _ = registry2.load() // idempotent: a v2 document decodes as-is
        let onDisk = try String(contentsOfFile: path, encoding: .utf8)
        try expect(onDisk.contains("\"version\" : 2"), "file should be rewritten as v2 after migration")
    }

    // MARK: - Corrupt / stale non-fatal

    static func testRegistryCorruptIsNonFatalAndPreserved() async throws {
        let root = try makeTempRoot()
        let dir = root + "/reg"
        let path = dir + "/okdisk-vfolder-mounts.json"
        try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        try "{ this is not json".write(toFile: path, atomically: true, encoding: .utf8)

        let registry = VirtualFolderMountRegistry(path: path)
        let document = registry.load()
        try expectEqual(document.version, 2, "corrupt registry should load an empty v2 document")
        try expectEqual(document.entries.count, 0, "no entries from a corrupt file")
        try expectEqual(document.legacyRemoteEntries.count, 0, "no remote records from a corrupt file")

        // The corrupt file is preserved for diagnostics (never deleted) as <path>.corrupt-<ts>.
        let files = try FileManager.default.contentsOfDirectory(atPath: dir)
        try expect(files.contains { $0.hasPrefix("okdisk-vfolder-mounts.json.corrupt-") },
                   "corrupt registry must be preserved for diagnostics, got: \(files)")

        // And the registry remains fully writable (non-fatal).
        try registry.addEntry(registryEntry(name: "a"))
        try expectEqual(registry.entry(name: "a", mode: .onDemandLocal)?.name, "a", "registry writable after corrupt load")
    }

    // MARK: - Pruning + PID identity

    static func testRegistryPruneStaleRemovesDeadOwnerWithoutKillingReusedPID() async throws {
        let root = try makeTempRoot()
        let dir = root + "/reg"
        let path = dir + "/okdisk-vfolder-mounts.json"
        try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        let registry = VirtualFolderMountRegistry(path: path)

        // An alive child process stands in for the "owner" gateway.
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: "/bin/sleep")
        proc.arguments = ["30"]
        try proc.run()
        let alivePID = proc.processIdentifier
        defer {
            kill(alivePID, SIGKILL)
            proc.waitUntilExit()
        }
        let aliveStart = try unwrap(okdiskProcessStartTime(pid: alivePID), "alive child start time")

        try registry.addEntry(registryEntry(name: "alive", pid: alivePID, startTime: aliveStart))
        try registry.addEntry(registryEntry(name: "stale", pid: 999_999, startTime: 123.0))
        // Same PID but a DIFFERENT start time = a reused PID: identity must not match.
        try registry.addEntry(registryEntry(name: "reused", pid: alivePID, startTime: aliveStart + 1.0))

        // Temp paths are never in the real mount table, so dead-owner entries are pruned.
        let pruned = try registry.pruneStale()
        let prunedNames = Set(pruned.map { $0.name })
        try expect(prunedNames.contains("stale"), "dead owner with no live mount should be pruned")
        try expect(prunedNames.contains("reused"), "a reused-PID entry (wrong start time) must be pruned as stale")
        try expect(!prunedNames.contains("alive"), "the alive owner entry must be kept")
        try expect(registry.entry(name: "alive", mode: .onDemandLocal) != nil, "alive entry remains in the registry")
        try expect(registry.entry(name: "stale", mode: .onDemandLocal) == nil, "stale entry removed from the registry")
        // The alive child is untouched: pruning never kills anything.
        try expect(okdiskOwnerIdentityMatches(pid: alivePID, expectedStartTime: aliveStart), "prune must never kill the alive child")
        // The pre-prune file is preserved for diagnostics.
        let files = try FileManager.default.contentsOfDirectory(atPath: dir)
        try expect(files.contains { $0.hasPrefix("okdisk-vfolder-mounts.json.backup-") },
                   "pre-prune registry should be preserved for diagnostics, got: \(files)")
    }

    static func testRegistryOwnerIdentityNeverKillsReusedPID() async throws {
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: "/bin/sleep")
        proc.arguments = ["30"]
        try proc.run()
        let pid = proc.processIdentifier
        defer {
            kill(pid, SIGKILL)
            proc.waitUntilExit()
        }
        let start = try unwrap(okdiskProcessStartTime(pid: pid), "child start time")

        try expect(okdiskOwnerIdentityMatches(pid: pid, expectedStartTime: start),
                   "correct PID + start time must match")
        try expect(!okdiskOwnerIdentityMatches(pid: pid, expectedStartTime: start + 1.0),
                   "same PID with a different start time (reused PID) must NOT match")
        try expect(!okdiskOwnerIdentityMatches(pid: 999_999, expectedStartTime: nil),
                   "a nonexistent PID never matches")
        try expect(!okdiskOwnerIdentityMatches(pid: 0, expectedStartTime: nil),
                   "PID 0 never matches")

        // After the child is reaped, the recorded identity no longer matches.
        kill(pid, SIGKILL)
        proc.waitUntilExit()
        try expect(!okdiskOwnerIdentityMatches(pid: pid, expectedStartTime: start),
                   "a dead process must never match its recorded identity")
    }

    // MARK: - Atomic 0600 writes

    static func testRegistryAtomicSaveMode0600() async throws {
        let root = try makeTempRoot()
        let dir = root + "/reg"
        let path = dir + "/okdisk-vfolder-mounts.json"
        try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        let registry = VirtualFolderMountRegistry(path: path)

        try registry.addEntry(registryEntry(name: "a"))
        let attributes = try FileManager.default.attributesOfItem(atPath: path)
        let permissions = (attributes[.posixPermissions] as? NSNumber)?.intValue ?? -1
        try expect(permissions == 0o600, "registry file mode must be 0600, got \(String(permissions, radix: 8))")
    }

    // MARK: - Helper

    static func registryEntry(name: String, pid: Int32 = 0, startTime: Double = 0) -> VirtualFolderMountRegistryEntry {
        VirtualFolderMountRegistryEntry(
            schemaVersion: 2,
            sessionID: UUID().uuidString,
            name: name,
            mode: .onDemandLocal,
            requestedPath: "/mnt/\(name)",
            actualMountPath: "/mnt/\(name)",
            ownerPID: pid,
            ownerProcessStartTime: startTime,
            gatewayPort: 0,
            capabilityHash: "hash",
            mountedAt: okdiskNowUTC(),
            state: "mounted",
            failure: nil
        )
    }
}
