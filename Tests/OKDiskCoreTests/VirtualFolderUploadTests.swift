import Darwin
import Foundation
import OKDiskCore

// MARK: - T1.3 bounded upload store and streamed authoritative commit

extension OKDiskCoreTestRunner {

    /// A backend bound to a fresh upload root (isolated per test).
    static func makeUploadEnv(destinations: Int, limits: VirtualUploadLimits = VirtualUploadLimits())
        throws -> (env: VirtualEnv, backend: LocalVirtualFolderAccessBackend, uploadRoot: URL) {
        let env = try makeVirtualEnv(destinations: destinations)
        let uploadRoot = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-upload-tests-\(UUID().uuidString)", isDirectory: true)
        let backend = LocalVirtualFolderAccessBackend(manager: env.manager, uploadLimits: limits, uploadRoot: uploadRoot)
        return (env, backend, uploadRoot)
    }

    /// Ordered multi-chunk upload commits byte-identically to all online targets and returns fresh
    /// metadata/ETag (T1.3).
    static func testVirtualUploadOrderedChunksCommitByteIdentical() async throws {
        let (env, backend, _) = try makeUploadEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "docs", replicaCount: 2)
        let payload = Data((0..<(3 * 1024 * 1024)).map { UInt8($0 % 251) })

        let h = try await backend.beginUpload(folder: "docs", path: "up.bin", condition: .none, expectedSize: UInt64(payload.count))
        try expectEqual(h.maxChunkSize, 4 * 1024 * 1024, "handle advertises the 4 MiB chunk cap")
        try await backend.appendUpload(h, offset: 0, data: payload.subdata(in: 0..<(1024 * 1024)))
        try await backend.appendUpload(h, offset: UInt64(1024 * 1024), data: payload.subdata(in: (1024 * 1024)..<(2 * 1024 * 1024)))
        try await backend.appendUpload(h, offset: UInt64(2 * 1024 * 1024), data: payload.subdata(in: (2 * 1024 * 1024)..<(3 * 1024 * 1024)))

        let commit = try await backend.commitUpload(h)
        try expectEqual(commit.operation.writtenStoreIDs.count, 2, "commit lands on both replicas")
        try expect(commit.operation.skippedOfflineStoreIDs.isEmpty, "no offline replicas")
        try expectEqual(commit.metadata.size, Int64(payload.count), "commit returns new metadata size")

        for storeID in config.replicaStoreIDs {
            let root = env.rootsByStoreID[storeID]!
            let onDisk = try Data(contentsOf: URL(fileURLWithPath: root + "/virtual/docs/up.bin"))
            try expectEqual(onDisk, payload, "byte-identical fan-out on \(storeID)")
        }
        let md = try env.manager.metadata(name: "docs", relativePath: "up.bin")
        try expectEqual(md.etag, commit.metadata.etag, "commit metadata etag matches a fresh read")
        try expectEqual(md.fileID, commit.metadata.fileID, "commit metadata fileID matches a fresh read")
    }

    /// Wrong offset, oversized chunk/upload, expected-size mismatch, abort, idle expiry, restart
    /// cleanup, and quota errors (T1.3).
    static func testVirtualUploadStoreValidation() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("okdisk-store-tests-\(UUID().uuidString)", isDirectory: true)
        let limits = VirtualUploadLimits(
            maxChunkBytes: 64 * 1024,
            maxSingleUploadBytes: 1024 * 1024,
            maxSessionBytes: 200,
            minimumFreeBytes: 0,
            idleTimeout: 0.1
        )

        // Wrong offset.
        let store = VirtualFolderUploadStore(root: root, limits: limits)
        let h = try await store.begin(folder: "f", path: "x.bin", condition: .none, expectedSize: nil)
        try await store.append(h, offset: 0, data: Data([1, 2, 3]))
        do {
            try await store.append(h, offset: 5, data: Data([4]))
            throw TestFailure(message: "non-contiguous offset must throw")
        } catch VirtualFolderAccessError.invalidHandle {
        }
        // Oversized chunk.
        do {
            try await store.append(h, offset: 3, data: Data(repeating: 0, count: 100 * 1024))
            throw TestFailure(message: "oversized chunk must throw")
        } catch VirtualFolderAccessError.quotaExceeded {
        }
        await store.abort(h) // consume the session so the root can be asserted empty later
        // Oversized upload (expected size above the single-upload cap).
        do {
            _ = try await store.begin(folder: "f", path: "y.bin", condition: .none, expectedSize: 2 * 1024 * 1024)
            throw TestFailure(message: "expected size above the cap must throw")
        } catch VirtualFolderAccessError.quotaExceeded {
        }

        // Expected-size mismatch at finish.
        let h2 = try await store.begin(folder: "f", path: "z.bin", condition: .none, expectedSize: 10)
        try await store.append(h2, offset: 0, data: Data([1, 2, 3, 4]))
        do {
            _ = try await store.finish(h2)
            throw TestFailure(message: "expected-size mismatch at finish must throw")
        } catch VirtualFolderAccessError.preconditionFailed {
        }
        // Correct expected size finishes and the spool exists.
        try await store.append(h2, offset: 4, data: Data([5, 6, 7, 8, 9, 10]))
        let spoolURL = try await store.finish(h2)
        try expect(fileExists(spoolURL.path), "finished spool exists")
        do {
            try await store.append(h2, offset: 10, data: Data([11]))
            throw TestFailure(message: "append after finish must throw")
        } catch VirtualFolderAccessError.invalidHandle {
        }
        await store.abort(h2) // consume the finished session so the root can be asserted empty

        // Abort removes the session and its spool.
        let h3 = try await store.begin(folder: "f", path: "ab.bin", condition: .none, expectedSize: nil)
        try await store.append(h3, offset: 0, data: Data([9]))
        await store.abort(h3)
        do {
            try await store.append(h3, offset: 1, data: Data([8]))
            throw TestFailure(message: "append after abort must throw")
        } catch VirtualFolderAccessError.invalidHandle {
        }
        try expect((try? FileManager.default.contentsOfDirectory(atPath: root.path))?.isEmpty ?? false,
                   "aborted session must leave no spool files")

        // Idle expiry reaps the session.
        let h4 = try await store.begin(folder: "f", path: "idle.bin", condition: .none, expectedSize: nil)
        try await store.append(h4, offset: 0, data: Data([7]))
        try await Task.sleep(nanoseconds: 300_000_000)
        try expectEqual(await store.reapExpired(), 1, "idle session must be reaped")
        do {
            try await store.append(h4, offset: 1, data: Data([6]))
            throw TestFailure(message: "append after reap must throw")
        } catch VirtualFolderAccessError.invalidHandle {
        }

        // Restart cleanup: a fresh store instance removes abandoned *.tmp spools.
        let h5 = try await store.begin(folder: "f", path: "stale.bin", condition: .none, expectedSize: nil)
        try await store.append(h5, offset: 0, data: Data([5]))
        let staleURL = try await store.finish(h5)
        try expect(fileExists(staleURL.path), "spool exists before restart")
        _ = VirtualFolderUploadStore(root: root, limits: limits) // startup cleanup
        try expect(!fileExists(staleURL.path), "startup cleanup must remove abandoned *.tmp spools")

        // Low-space reserve.
        let fullLimits = VirtualUploadLimits(minimumFreeBytes: UInt64.max)
        let fullStore = VirtualFolderUploadStore(root: root, limits: fullLimits)
        do {
            _ = try await fullStore.begin(folder: "f", path: "nospace.bin", condition: .none, expectedSize: nil)
            throw TestFailure(message: "insufficient free space must throw")
        } catch VirtualFolderAccessError.quotaExceeded {
        }

        // Concurrent staging quota.
        let s1 = try await store.begin(folder: "f", path: "q1.bin", condition: .none, expectedSize: nil)
        try await store.append(s1, offset: 0, data: Data(repeating: 0, count: 150))
        let s2 = try await store.begin(folder: "f", path: "q2.bin", condition: .none, expectedSize: nil)
        do {
            try await store.append(s2, offset: 0, data: Data(repeating: 0, count: 100))
            throw TestFailure(message: "session quota must be enforced")
        } catch VirtualFolderAccessError.quotaExceeded {
        }
        await store.abort(s1)
        await store.abort(s2)
    }

    /// A payload several times larger than the 4 MiB chunk cap commits correctly; no sibling temps
    /// remain (T1.3).
    static func testVirtualUploadLargePayloadBoundedCommit() async throws {
        let (env, backend, _) = try makeUploadEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "big", replicaCount: 2)
        let payload = Data(repeating: 0x5A, count: 20 * 1024 * 1024) // 20 MiB, 5 chunks

        let h = try await backend.beginUpload(folder: "big", path: "payload.bin", condition: .none, expectedSize: UInt64(payload.count))
        var offset: UInt64 = 0
        while offset < UInt64(payload.count) {
            let end = min(Int(offset) + 3 * 1024 * 1024, payload.count)
            try await backend.appendUpload(h, offset: offset, data: payload.subdata(in: Int(offset)..<end))
            offset = UInt64(end)
        }
        let commit = try await backend.commitUpload(h)
        try expectEqual(commit.metadata.size, Int64(payload.count), "20 MiB commit")
        for storeID in config.replicaStoreIDs {
            let root = env.rootsByStoreID[storeID]!
            let onDisk = try Data(contentsOf: URL(fileURLWithPath: root + "/virtual/big/payload.bin"))
            try expectEqual(onDisk, payload, "large payload byte-identical on \(storeID)")
        }
        // No leftover fan-out temps anywhere.
        for storeID in config.replicaStoreIDs {
            let root = env.rootsByStoreID[storeID]!
            try expect(findPathContaining(root + "/virtual/big", ".okdisk-tmp-").isEmpty, "no temps on \(storeID)")
        }
    }

    /// Offline non-primary is skipped/reported; primary offline at begin or commit fails and leaves
    /// no published file (T1.3).
    static func testVirtualUploadOfflineReplicaAndPrimaryOffline() async throws {
        let (env, backend, uploadRoot) = try makeUploadEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "ha", replicaCount: 2)
        let primary = config.primaryStoreID
        let replica = try unwrap(config.replicaStoreIDs.first { $0 != primary }, "a non-primary replica")
        let replicaRoot = env.rootsByStoreID[replica]!
        let primaryRoot = env.rootsByStoreID[primary]!

        // Offline non-primary replica: skipped + reported.
        try FileManager.default.moveItem(atPath: replicaRoot, toPath: replicaRoot + "-offline")
        let h = try await backend.beginUpload(folder: "ha", path: "x.bin", condition: .none, expectedSize: 3)
        try await backend.appendUpload(h, offset: 0, data: Data("abc".utf8))
        let commit = try await backend.commitUpload(h)
        try expect(commit.operation.skippedOfflineStoreIDs.contains(replica), "offline replica reported skipped")
        try expectEqual(commit.operation.writtenStoreIDs, [primary], "primary written")
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: primaryRoot + "/virtual/ha/x.bin")), Data("abc".utf8), "primary content")

        // Primary offline at BEGIN fails before any staging.
        try FileManager.default.moveItem(atPath: primaryRoot, toPath: primaryRoot + "-offline")
        do {
            _ = try await backend.beginUpload(folder: "ha", path: "y.bin", condition: .none, expectedSize: nil)
            throw TestFailure(message: "beginUpload with an offline primary must throw")
        } catch VirtualFolderAccessError.primaryUnavailable {
        }

        // Primary offline at COMMIT fails and leaves no published file or spool.
        try FileManager.default.moveItem(atPath: primaryRoot + "-offline", toPath: primaryRoot)
        let h2 = try await backend.beginUpload(folder: "ha", path: "z.bin", condition: .none, expectedSize: 3)
        try await backend.appendUpload(h2, offset: 0, data: Data("zzz".utf8))
        try FileManager.default.moveItem(atPath: primaryRoot, toPath: primaryRoot + "-offline")
        do {
            _ = try await backend.commitUpload(h2)
            throw TestFailure(message: "commitUpload with an offline primary must throw")
        } catch VirtualFolderAccessError.primaryUnavailable {
        }
        try expect(!fileExists(replicaRoot + "/virtual/ha/z.bin"), "no published file on the online replica after failed commit")
        try expect((try? FileManager.default.contentsOfDirectory(atPath: uploadRoot.path))?.isEmpty ?? false,
                   "failed commit must clean up the spool")
    }

    /// Injected failures before and during destination renames: temp cleanup and exact
    /// partial-commit details (T1.3).
    static func testVirtualUploadPartialCommitDetails() async throws {
        let (env, backend, uploadRoot) = try makeUploadEnv(destinations: 3)
        let config = try env.manager.createVirtualFolder(name: "pc", replicaCount: 3)
        let primary = config.primaryStoreID
        let nonPrimary = config.replicaStoreIDs.filter { $0 != primary }.sorted()
        let a = nonPrimary[0]
        let b = nonPrimary[1]
        let primaryRoot = env.rootsByStoreID[primary]!
        let aRoot = env.rootsByStoreID[a]!
        let bRoot = env.rootsByStoreID[b]!
        let v1 = Data("version-one-content".utf8)
        _ = try env.manager.writeFile(name: "pc", relativePath: "f.txt", data: v1)

        func uploadV2() async throws {
            let h = try await backend.beginUpload(folder: "pc", path: "f.txt", condition: .none, expectedSize: 3)
            try await backend.appendUpload(h, offset: 0, data: Data("v2!".utf8))
            _ = try await backend.commitUpload(h)
        }

        // Case 1: temp creation fails on replica B (read-only parent) — before any rename.
        try expect(chmod(bRoot + "/virtual/pc", 0o555) == 0, "chmod B read-only")
        do {
            try await uploadV2()
            throw TestFailure(message: "commit with a read-only replica must throw")
        } catch VirtualFolderAccessError.partialCommit(let committed, let failed, let primaryCommitted) {
            try expectEqual(committed, [], "no store committed before temp failure")
            try expectEqual(failed, b, "failed store is B")
            try expectEqual(primaryCommitted, false, "primary not committed")
        }
        try expect(chmod(bRoot + "/virtual/pc", 0o755) == 0, "restore B perms")
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: primaryRoot + "/virtual/pc/f.txt")), v1, "primary unchanged")
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: aRoot + "/virtual/pc/f.txt")), v1, "replica A unchanged")
        try expect(findPathContaining(primaryRoot + "/virtual/pc", ".okdisk-tmp-").isEmpty
                    && findPathContaining(aRoot + "/virtual/pc", ".okdisk-tmp-").isEmpty
                    && findPathContaining(bRoot + "/virtual/pc", ".okdisk-tmp-").isEmpty,
                   "all temps cleaned after temp failure")

        // Case 2: stream failure injected on B — before any rename.
        env.manager.fault.handler = { stage, storeID in
            if stage == "stream" && storeID == b { throw TestFailure(message: "injected stream failure") }
        }
        do {
            try await uploadV2()
            throw TestFailure(message: "commit with a stream failure must throw")
        } catch VirtualFolderAccessError.partialCommit(let committed, let failed, let primaryCommitted) {
            try expectEqual(committed, [], "no store committed before stream failure")
            try expectEqual(failed, b, "failed store is B")
            try expectEqual(primaryCommitted, false, "primary not committed")
        }
        // The handler is scoped to this case only (no defer: later cases install their own).
        env.manager.fault.handler = nil
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: primaryRoot + "/virtual/pc/f.txt")), v1, "primary unchanged after stream failure")

        // Case 3: rename fails on replica B after A committed (B's destination is a non-empty dir).
        try FileManager.default.removeItem(atPath: bRoot + "/virtual/pc/f.txt")
        try FileManager.default.createDirectory(atPath: bRoot + "/virtual/pc/f.txt", withIntermediateDirectories: true)
        try "stray".write(toFile: bRoot + "/virtual/pc/f.txt/stray.txt", atomically: true, encoding: .utf8)
        do {
            try await uploadV2()
            throw TestFailure(message: "commit with a non-renamable replica must throw")
        } catch VirtualFolderAccessError.partialCommit(let committed, let failed, let primaryCommitted) {
            try expectEqual(committed, [a], "replica A renamed first")
            try expectEqual(failed, b, "rename failed on B")
            try expectEqual(primaryCommitted, false, "primary not committed")
        }
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: aRoot + "/virtual/pc/f.txt")), Data("v2!".utf8), "A has v2")
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: primaryRoot + "/virtual/pc/f.txt")), v1, "primary still v1")
        try expect(isDirectory(bRoot + "/virtual/pc/f.txt"), "B still has its directory")
        try expect(findPathContaining(primaryRoot + "/virtual/pc", ".okdisk-tmp-").isEmpty
                    && findPathContaining(aRoot + "/virtual/pc", ".okdisk-tmp-").isEmpty
                    && findPathContaining(bRoot + "/virtual/pc", ".okdisk-tmp-").isEmpty,
                   "all temps cleaned after rename failure")
        // Restore B so the primary-rename case below can commit replicas.
        try FileManager.default.removeItem(atPath: bRoot + "/virtual/pc/f.txt")
        try FileManager.default.createDirectory(atPath: bRoot + "/virtual/pc", withIntermediateDirectories: true)

        // Case 4: primary rename fails after both replicas committed (injected).
        env.manager.fault.handler = { stage, storeID in
            if stage == "rename" && storeID == primary { throw TestFailure(message: "injected primary rename failure") }
        }
        do {
            try await uploadV2()
            throw TestFailure(message: "commit with a primary rename failure must throw")
        } catch VirtualFolderAccessError.partialCommit(let committed, let failed, let primaryCommitted) {
            try expectEqual(committed.sorted(), nonPrimary, "both replicas committed before the primary")
            try expectEqual(failed, primary, "failed store is the primary")
            try expectEqual(primaryCommitted, false, "primary rename did not happen")
        }
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: primaryRoot + "/virtual/pc/f.txt")), v1, "primary still v1")
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: bRoot + "/virtual/pc/f.txt")), Data("v2!".utf8), "B has v2")
        env.manager.fault.handler = nil

        // Case 5: failure after the primary rename (parent fsync) reports primaryCommitted == true.
        env.manager.fault.handler = { stage, storeID in
            if stage == "fsync-parent" && storeID == primary { throw TestFailure(message: "injected post-rename fsync failure") }
        }
        do {
            try await uploadV2()
            throw TestFailure(message: "commit with a post-primary-rename failure must throw")
        } catch VirtualFolderAccessError.partialCommit(let committed, let failed, let primaryCommitted) {
            try expectEqual(committed.sorted(), config.replicaStoreIDs.sorted(), "all stores renamed")
            try expectEqual(failed, primary, "failed store is the primary")
            try expectEqual(primaryCommitted, true, "primary was committed before the failure")
        }
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: primaryRoot + "/virtual/pc/f.txt")), Data("v2!".utf8), "primary has v2")
        env.manager.fault.handler = nil

        // Spool cleanup on every failed commit.
        try expect((try? FileManager.default.contentsOfDirectory(atPath: uploadRoot.path))?.isEmpty ?? false,
                   "upload root must be empty after all partial commits")
    }

    /// `ifMatch`/`mustNotExist` are rechecked at commit, including a race where the primary changes
    /// after the upload begins (T1.3).
    static func testVirtualUploadConditionsRecheckedAtCommit() async throws {
        let (env, backend, uploadRoot) = try makeUploadEnv(destinations: 1)
        let config = try env.manager.createVirtualFolder(name: "cond", replicaCount: 1)
        let primaryRoot = env.rootsByStoreID[config.primaryStoreID]!
        _ = try env.manager.writeFile(name: "cond", relativePath: "c.txt", data: Data("v1".utf8))
        let etagV1 = try env.manager.metadata(name: "cond", relativePath: "c.txt").etag

        // Matching ifMatch commits.
        let h1 = try await backend.beginUpload(folder: "cond", path: "c.txt", condition: .ifMatch(etag: etagV1), expectedSize: 2)
        try await backend.appendUpload(h1, offset: 0, data: Data("ok".utf8))
        _ = try await backend.commitUpload(h1)
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: primaryRoot + "/virtual/cond/c.txt")), Data("ok".utf8), "ifMatch commit applied")

        // ifMatch rechecked at commit: primary changes after begin → preconditionFailed, nothing published.
        let etagV2 = try env.manager.metadata(name: "cond", relativePath: "c.txt").etag
        let h2 = try await backend.beginUpload(folder: "cond", path: "c.txt", condition: .ifMatch(etag: etagV2), expectedSize: 2)
        _ = try env.manager.writeFile(name: "cond", relativePath: "c.txt", data: Data("changed-race".utf8))
        try await backend.appendUpload(h2, offset: 0, data: Data("no".utf8))
        do {
            _ = try await backend.commitUpload(h2)
            throw TestFailure(message: "stale ifMatch at commit must throw")
        } catch VirtualFolderAccessError.preconditionFailed {
        }
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: primaryRoot + "/virtual/cond/c.txt")), Data("changed-race".utf8),
                        "stale ifMatch commit must not overwrite the raced change")

        // mustNotExist rechecked at commit: file created after begin → alreadyExists, nothing published.
        let h3 = try await backend.beginUpload(folder: "cond", path: "new.txt", condition: .mustNotExist, expectedSize: 2)
        _ = try env.manager.writeFile(name: "cond", relativePath: "new.txt", data: Data("racer".utf8))
        try await backend.appendUpload(h3, offset: 0, data: Data("xx".utf8))
        do {
            _ = try await backend.commitUpload(h3)
            throw TestFailure(message: "violated mustNotExist at commit must throw")
        } catch VirtualFolderAccessError.alreadyExists {
        }
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: primaryRoot + "/virtual/cond/new.txt")), Data("racer".utf8),
                        "violated mustNotExist commit must not replace the raced file")
        try expect((try? FileManager.default.contentsOfDirectory(atPath: uploadRoot.path))?.isEmpty ?? false,
                   "failed condition commits must clean their spools")
    }
}
