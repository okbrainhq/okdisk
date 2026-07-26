import Darwin
import Foundation
import OKDiskCore

struct TestFailure: Error, CustomStringConvertible {
    let message: String
    var description: String { message }
}

func expect(_ condition: @autoclosure () -> Bool, _ message: String) throws {
    if !condition() { throw TestFailure(message: message) }
}

func expectEqual<T: Equatable>(_ lhs: T, _ rhs: T, _ message: String) throws {
    if lhs != rhs { throw TestFailure(message: "\(message) — left: \(lhs), right: \(rhs)") }
}

func unwrap<T>(_ value: T?, _ message: String) throws -> T {
    guard let value else { throw TestFailure(message: message) }
    return value
}

func expectThrows(_ message: String, _ operation: () async throws -> Void) async throws -> Error {
    do {
        try await operation()
    } catch {
        return error
    }
    throw TestFailure(message: message)
}

@main
struct OKDiskE2ETestRunner {
    /// Tracks the temp root of the currently running test so the runner can print and preserve it on
    /// failure (per .agent/design/testing-strategy.md debugging requirement).
    static var currentTestRoot: String?

    static func main() async {
        let tests: [(String, () async throws -> Void)] = [
            ("backup/restore/verify/incremental happy path", testBackupRestoreVerifyIncremental),
            ("folder.json markers are written on add/backup and survive verify+restore", testFolderMarkersWrittenAndSurviveVerifyRestore),
            ("deterministic replica placement pins sorted stores and is stable", testDeterministicReplicaPlacement),
            ("interrupted run self-corrects and verify repairs a damaged replica", testInterruptedRunSelfCorrectsAndVerifyRepairs),
            ("orphan sweep prunes trees no longer pinned to a destination", testOrphanSweepPrunesUnpinnedTrees),
            ("config isolation between two services", testConfigIsolationBetweenTwoServices),
            ("empty source folder backs up and verifies cleanly", testEmptySourceFolder),
            ("zero-byte and binary files round-trip exactly", testZeroByteAndBinaryFiles),
            ("same-size different-content edits are detected incrementally", testSameSizeDifferentContentIncremental),
            ("unicode, emoji, and spaced filenames round-trip without phantom diffs", testUnicodeFilenamesIdempotent),
            ("file/dir/symlink type changes re-mirror cleanly", testTypeChangesReMirrorCleanly),
            ("symlinks escaping the source root are mirrored as links, never followed", testSymlinkEscapeNeverFollowed),
            ("restore rejects directory-as-file, missing subfolder, and missing file", testRestoreEdgeCaseErrors),
            ("back-to-back restores produce distinct non-colliding output paths", testRestoreOutputPathsDoNotCollide),
            ("fault mid-backup self-corrects on the next backup", testFaultMidBackupSelfCorrects),
            ("offline pinned destination is skipped with destination_missing, healthy replica intact", testOfflineDestinationSkippedCleanly),
            ("changing exclusion patterns cleans up now-excluded replica files", testExclusionChangeCleansReplica),
            ("top-level data/ and tmp/ folders mirror, verify, and restore (data-loss regression)", testTopLevelDataAndTmpRoundTrip),
            ("source/destination overlap is rejected in both directions", testSourceDestinationOverlapRejectedE2E),
            ("replica_count increase/decrease re-pins deterministically and keeps stability", testReplicaCountRePinning),
            ("rebuild reconstructs folders and pins from destination markers", testRebuildFromDestinations),
            ("backup reports live progress that reaches completion", testBackupReportsProgressToCompletion),
            ("backup preserves source modification time on replicas", testBackupPreservesModificationTime),
            ("mtime-reset same-size edit is skipped by fast path but repaired by deep verify", testMtimeResetEditRepairedByDeepVerify),
            ("fast path self-heals replicas with stale mtimes without re-copying content", testFastPathSelfHealsStaleReplicaMtime),
            ("deep verify reports live progress that reaches completion", testDeepVerifyReportsProgressToCompletion)
        ]

        var failures = 0
        for (name, test) in tests {
            currentTestRoot = nil
            do {
                try await test()
                print("✓ \(name)")
            } catch {
                failures += 1
                print("✗ \(name): \(error)")
                if let root = currentTestRoot {
                    print("  temp root preserved for debugging: \(root)")
                }
            }
        }
        if failures > 0 {
            print("\n\(failures) e2e test(s) failed")
            exit(1)
        }
        print("\nAll e2e tests passed")
    }

    static func testBackupRestoreVerifyIncremental() async throws {
        let root = try makeTempRoot("happy-path")
        let config = root + "/config/destinations.json"
        let source = root + "/src/Documents"
        let destA = root + "/destinations/dest-a"
        let destB = root + "/destinations/dest-b"
        let restore = root + "/restore"
        try createFixture(at: source)

        let service = OKDiskService(configPath: config, hostname: "e2e-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))

        let backupID = try await service.startBackup(folderID: nil)
        let backup = await service.getOperation(backupID)
        try expectEqual(backup?.state, .succeeded, "initial backup should succeed")
        try expectEqual(backup?.summary?.filesDeleted, 0, "initial backup should not delete files")

        let treeA = okdiskTreeRoot(destinationRoot: destA, hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: destB, hostname: folder.hostname, folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)

        try await expectHealthyVerify(service)

        let fullRestoreID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: restore))
        let fullOutput = try unwrap((await service.getOperation(fullRestoreID))?.summary?.outputPath, "full restore should return output path")
        try expectTreesMatch(sourceRoot: source, treeRoot: fullOutput, excludedPatterns: folder.excludedPatterns)

        let subRestoreID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: restore, scope: .subfolder, relativePath: "nested"))
        let subOutput = try unwrap((await service.getOperation(subRestoreID))?.summary?.outputPath, "subfolder restore should return output path")
        try expect(FileManager.default.fileExists(atPath: subOutput + "/nested/b.txt"), "subfolder restore should include nested/b.txt")
        try expect(!FileManager.default.fileExists(atPath: subOutput + "/a.txt"), "subfolder restore should not include a.txt")

        let fileRestoreID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: restore, scope: .singleFile, relativePath: "a.txt"))
        let fileOutput = try unwrap((await service.getOperation(fileRestoreID))?.summary?.outputPath, "file restore should return output path")
        try expectEqual(try String(contentsOfFile: fileOutput + "/a.txt", encoding: .utf8), "hello\n", "single file restore should match content")

        try "hello modified\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        try FileManager.default.removeItem(atPath: source + "/nested/b.txt")
        try "new file\n".write(toFile: source + "/nested/new.txt", atomically: true, encoding: .utf8)

        let incrementalID = try await service.startBackup(folderID: folder.folderID)
        let incremental = await service.getOperation(incrementalID)
        try expectEqual(incremental?.state, .succeeded, "incremental backup should succeed")
        try expect((incremental?.summary?.filesMirrored ?? 0) >= 2, "incremental should mirror changed files")
        try expect((incremental?.summary?.filesDeleted ?? 0) >= 2, "incremental should delete stale files on both replicas")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)

        try await expectHealthyVerify(service)
    }

    static func testFolderMarkersWrittenAndSurviveVerifyRestore() async throws {
        let root = try makeTempRoot("markers")
        let source = root + "/src/Documents"
        try createFixture(at: source)
        let destA = root + "/dest-a"
        let destB = root + "/dest-b"
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "marker-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))

        let rootA = okdiskCanonicalExistingPath(destA)
        let rootB = okdiskCanonicalExistingPath(destB)
        func markerPath(_ destRoot: String) -> String {
            destRoot + "/data/hosts/\(folder.hostname)/\(folder.folderID)/folder.json"
        }

        // Markers exist on both pinned destinations immediately after addFolder (before any backup).
        try expect(FileManager.default.fileExists(atPath: markerPath(rootA)), "marker should exist on dest-a after addFolder")
        try expect(FileManager.default.fileExists(atPath: markerPath(rootB)), "marker should exist on dest-b after addFolder")

        _ = try await service.startBackup(folderID: folder.folderID)

        let data = try Data(contentsOf: URL(fileURLWithPath: markerPath(rootA)))
        let json = try JSONSerialization.jsonObject(with: data) as? [String: Any]
        try expectEqual(json?["folder_id"] as? String, folder.folderID, "marker should carry the folder id")
        try expectEqual(json?["source_path"] as? String, folder.sourcePath, "marker should carry the source path")
        try expectEqual(json?["hostname"] as? String, folder.hostname, "marker should carry the hostname")
        try expectEqual(json?["replica_count"] as? Int, 2, "marker should carry the replica count")
        try expect((json?["last_synced_at"] as? String) != nil, "marker should carry a last_synced_at timestamp")

        // Verify (a deep backup) and restore must not disturb the marker, which lives as a sibling of
        // tree/, never inside it.
        try await expectHealthyVerify(service)
        let restoreID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore"))
        let restoreOutput = try unwrap((await service.getOperation(restoreID))?.summary?.outputPath, "restore should return output path")
        try expect(FileManager.default.fileExists(atPath: markerPath(rootA)), "marker should survive verify+restore on dest-a")
        try expect(FileManager.default.fileExists(atPath: markerPath(rootB)), "marker should survive verify+restore on dest-b")
        try expect(!FileManager.default.fileExists(atPath: restoreOutput + "/folder.json"), "marker must never appear inside the restored tree")
    }

    static func testDeterministicReplicaPlacement() async throws {
        let root = try makeTempRoot("deterministic-replicas")
        let config = root + "/config/destinations.json"
        let sourceA = root + "/src/Documents-A"
        let sourceB = root + "/src/Documents-B"
        let destA = root + "/dest-a"
        let destB = root + "/dest-b"
        let destC = root + "/dest-c"
        try createFixture(at: sourceA)
        try createFixture(at: sourceB)

        let service = OKDiskService(configPath: config, hostname: "det-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        _ = try await service.attachDestination(.init(rootPath: destC))
        let folderA = try await service.addFolder(.init(sourcePath: sourceA, replicaCount: 2))
        let folderB = try await service.addFolder(.init(sourcePath: sourceB, replicaCount: 2))

        let destinations = try await service.listDestinations()
        let storeIDs = Set(destinations.compactMap { $0.storeID })
        let twoSmallest = Array(storeIDs.sorted().prefix(2))

        for folder in [folderA, folderB] {
            let pins = try unwrap(folder.replicaStoreIDs, "folder should store replica pins")
            try expectEqual(pins.count, 2, "folder should select the requested replica count")
            try expectEqual(pins, pins.sorted(), "pins should be in canonical sorted order")
            try expectEqual(pins, twoSmallest, "deterministic placement should pin the two smallest store IDs")
        }

        // Placement is stable across a restart (read from the local DB).
        let replayed = OKDiskService(configPath: config, hostname: "det-host", environment: .test)
        let listedA = try await replayed.listFolders().first { $0.folderID == folderA.folderID }
        try expectEqual(listedA?.replicaStoreIDs, twoSmallest, "replica placement should persist via the local DB")

        // Backup mirrors only to the pinned stores; the unpinned destination gets no tree.
        let backupID = try await service.startBackup(folderID: nil)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "backup should succeed")
        let rootByStoreID = Dictionary(uniqueKeysWithValues: destinations.map { ($0.storeID!, $0.rootPath) })
        for (storeID, destinationRoot) in rootByStoreID {
            let tree = okdiskTreeRoot(destinationRoot: destinationRoot, hostname: folderA.hostname, folderID: folderA.folderID)
            if twoSmallest.contains(storeID) {
                try expectTreesMatch(sourceRoot: folderA.sourcePath, treeRoot: tree, excludedPatterns: folderA.excludedPatterns)
            } else {
                try expect(!FileManager.default.fileExists(atPath: tree), "unpinned destination should not receive a payload tree")
            }
        }
    }

    static func testInterruptedRunSelfCorrectsAndVerifyRepairs() async throws {
        let root = try makeTempRoot("crash-verify")
        let config = root + "/config/destinations.json"
        let source = root + "/src/Documents"
        let destA = root + "/dest-a"
        let destB = root + "/dest-b"
        try createFixture(at: source)
        try "larger payload\n".write(toFile: source + "/nested/large.txt", atomically: true, encoding: .utf8)

        let service = OKDiskService(configPath: config, hostname: "repair-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))

        let faultError = try await expectThrows("fault-injected backup should fail") {
            _ = try await service.startBackup(.init(folderID: folder.folderID, fault: .afterPayloadWrites(2)))
        }
        guard case OKDiskError.faultInjected = faultError else {
            throw TestFailure(message: "expected faultInjected, got \(faultError)")
        }

        // A normal backup self-corrects and converges both replicas to source.
        let recoveryID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(recoveryID))?.state, .succeeded, "recovery backup should succeed")
        let treeA = okdiskTreeRoot(destinationRoot: destA, hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: destB, hostname: folder.hostname, folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)

        // Damage a replica; verify (a deep backup) detects AND repairs the drift in one pass.
        try FileManager.default.removeItem(atPath: treeA + "/nested/large.txt")
        let verifyID = try await service.startVerification(.init(folderID: folder.folderID))
        let verify = await service.getOperation(verifyID)
        try expectEqual(verify?.state, .succeeded, "verify should succeed")
        try expect((verify?.summary?.filesMirrored ?? 0) >= 1, "verify should re-mirror the missing file")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)

        try await expectHealthyVerify(service)
    }

    static func testOrphanSweepPrunesUnpinnedTrees() async throws {
        let root = try makeTempRoot("orphan-sweep")
        let config = root + "/config/destinations.json"
        let source = root + "/src/Documents"
        let destA = root + "/dest-a"
        let destB = root + "/dest-b"
        let destC = root + "/dest-c"
        try createFixture(at: source)

        let service = OKDiskService(configPath: config, hostname: "prune-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        _ = try await service.attachDestination(.init(rootPath: destC))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 3))

        let initialBackupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(initialBackupID))?.state, .succeeded, "initial three-replica backup should succeed")
        let treeA = okdiskTreeRoot(destinationRoot: destA, hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: destB, hostname: folder.hostname, folderID: folder.folderID)
        let treeC = okdiskTreeRoot(destinationRoot: destC, hostname: folder.hostname, folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeC, excludedPatterns: folder.excludedPatterns)

        // Remove destC: its replica pin cascades off, leaving its tree an orphan.
        try await service.removeDestination(rootPath: destC)

        // Reduce to two replicas and back up; the orphaned treeC must not receive new payloads.
        try "after reducing replicas\n".write(toFile: source + "/after-reduction.txt", atomically: true, encoding: .utf8)
        let updatedFolder = try await service.updateFolder(.init(folderID: folder.folderID, replicaCount: 2))
        try expectEqual(updatedFolder.replicaCount, 2, "folder should now require two replicas")
        let reducedBackupID = try await service.startBackup(folderID: folder.folderID)
        let reduced = await service.getOperation(reducedBackupID)
        try expectEqual(reduced?.state, .succeeded, "backup should succeed after reducing replicas")
        try expect(!FileManager.default.fileExists(atPath: treeC + "/after-reduction.txt"), "removed destination should not receive reduced-replica payloads")

        // Reattach destC (same store id); the folder is still not pinned there, so its tree is an orphan.
        _ = try await service.attachDestination(.init(rootPath: destC))
        try expect(FileManager.default.fileExists(atPath: treeC), "old tree should still exist before prune")

        let pruneID = try await service.startPruneDestination(.init(destinationRootPath: destC, confirmed: true))
        let prune = await service.getOperation(pruneID)
        try expectEqual(prune?.state, .succeeded, "prune operation should succeed")
        try expectEqual(prune?.summary?.prunedTrees, 1, "prune should remove exactly the orphan tree")
        try expect(!FileManager.default.fileExists(atPath: treeC), "prune should remove the orphan tree")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: updatedFolder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: updatedFolder.excludedPatterns)

        try await expectHealthyVerify(service)

        // Backups after prune must not recreate the pruned tree (the folder is not pinned to destC).
        try "after prune\n".write(toFile: source + "/after-prune.txt", atomically: true, encoding: .utf8)
        let postPruneBackupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(postPruneBackupID))?.state, .succeeded, "backup should still succeed after prune")
        try expect(!FileManager.default.fileExists(atPath: treeC), "pruned destination should not get a tree recreated by later backups")
    }

    static func testConfigIsolationBetweenTwoServices() async throws {
        let rootA = try makeTempRoot("isolation-a")
        let rootB = try makeTempRoot("isolation-b")
        let sourceA = rootA + "/src"
        let sourceB = rootB + "/src"
        try FileManager.default.createDirectory(atPath: sourceA, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(atPath: sourceB, withIntermediateDirectories: true)
        try "a\n".write(toFile: sourceA + "/only-a.txt", atomically: true, encoding: .utf8)
        try "b\n".write(toFile: sourceB + "/only-b.txt", atomically: true, encoding: .utf8)

        let serviceA = OKDiskService(configPath: rootA + "/config/destinations.json", hostname: "host-a", environment: .test)
        let serviceB = OKDiskService(configPath: rootB + "/config/destinations.json", hostname: "host-b", environment: .test)
        _ = try await serviceA.attachDestination(.init(rootPath: rootA + "/dest"))
        _ = try await serviceB.attachDestination(.init(rootPath: rootB + "/dest"))
        let folderA = try await serviceA.addFolder(.init(sourcePath: sourceA, replicaCount: 1))
        let folderB = try await serviceB.addFolder(.init(sourcePath: sourceB, replicaCount: 1))
        _ = try await serviceA.startBackup(folderID: nil)
        _ = try await serviceB.startBackup(folderID: nil)

        try expect(folderA.folderID != folderB.folderID, "folder IDs should differ")
        try expectEqual(try await serviceA.listDestinations().count, 1, "service A should have one destination")
        try expectEqual(try await serviceB.listDestinations().count, 1, "service B should have one destination")
        try expectEqual(try await serviceA.listFolders().map(\.folderID), [folderA.folderID], "service A should see only folder A")
        try expectEqual(try await serviceB.listFolders().map(\.folderID), [folderB.folderID], "service B should see only folder B")
    }

    static func testEmptySourceFolder() async throws {
        let root = try makeTempRoot("empty-source")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "empty-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))

        let backupID = try await service.startBackup(folderID: folder.folderID)
        let backup = await service.getOperation(backupID)
        try expectEqual(backup?.state, .succeeded, "empty-source backup should succeed")
        try expectEqual(backup?.summary?.filesMirrored ?? -1, 0, "empty-source backup should mirror zero files")

        try await expectHealthyVerify(service)

        try "now present\n".write(toFile: source + "/added.txt", atomically: true, encoding: .utf8)
        let incID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(incID))?.state, .succeeded, "incremental from empty should succeed")
        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        try expect(FileManager.default.fileExists(atPath: treeA + "/added.txt"), "added file should be mirrored after empty start")
    }

    static func testZeroByteAndBinaryFiles() async throws {
        let root = try makeTempRoot("zero-binary")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        FileManager.default.createFile(atPath: source + "/empty.bin", contents: Data())
        let binaryBytes: [UInt8] = [0x00, 0x01, 0x02, 0xFF, 0xFE, 0x00, 0x80, 0x7F, 0x00]
        try Data(binaryBytes).write(to: URL(fileURLWithPath: source + "/binary.bin"))

        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "bin-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        let backupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "binary backup should succeed")

        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: root + "/dest-b", hostname: folder.hostname, folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: treeA + "/binary.bin")), Data(binaryBytes), "binary content should round-trip byte-for-byte")
        try expectEqual(try Data(contentsOf: URL(fileURLWithPath: treeA + "/empty.bin")), Data(), "zero-byte file should stay zero bytes")

        try await expectHealthyVerify(service)

        let noopID = try await service.startBackup(folderID: folder.folderID)
        let noop = await service.getOperation(noopID)
        try expectEqual(noop?.summary?.filesMirrored ?? -1, 0, "unchanged binary/empty files should not be re-mirrored")
    }

    static func testSameSizeDifferentContentIncremental() async throws {
        let root = try makeTempRoot("same-size")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "AAAAA\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "samesize-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)

        try "BBBBB\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        let incID = try await service.startBackup(folderID: folder.folderID)
        let inc = await service.getOperation(incID)
        try expectEqual(inc?.state, .succeeded, "same-size incremental should succeed")
        try expect((inc?.summary?.filesMirrored ?? 0) >= 1, "same-size content change must be detected and re-mirrored")

        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: root + "/dest-b", hostname: folder.hostname, folderID: folder.folderID)
        try expectEqual(try String(contentsOfFile: treeA + "/a.txt", encoding: .utf8), "BBBBB\n", "replica A should have new content")
        try expectEqual(try String(contentsOfFile: treeB + "/a.txt", encoding: .utf8), "BBBBB\n", "replica B should have new content")
        try await expectHealthyVerify(service)
    }

    static func testBackupPreservesModificationTime() async throws {
        let root = try makeTempRoot("mtime-preserve")
        let source = root + "/src/Music"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "fake-audio-bytes\n".write(toFile: source + "/song.mp3", atomically: true, encoding: .utf8)
        let past = Date(timeIntervalSince1970: 1_577_836_800) // 2020-01-01T00:00:00Z
        try setMtimeForTest(source + "/song.mp3", past)

        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "mtime-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        let backupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "backup should succeed")

        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let sourceMtime = try fileMtime(source + "/song.mp3")
        let destMtime = try fileMtime(treeA + "/song.mp3")
        try expect(abs(sourceMtime.timeIntervalSince(destMtime)) < 1.0, "replica mtime should be preserved from source")
        try expect(abs(destMtime.timeIntervalSince(past)) < 1.0, "replica mtime should equal the pinned past date")

        let noopID = try await service.startBackup(folderID: folder.folderID)
        let noop = await service.getOperation(noopID)
        try expectEqual(noop?.summary?.filesMirrored ?? -1, 0, "unchanged file should not be re-mirrored (fast path)")
    }

    static func testMtimeResetEditRepairedByDeepVerify() async throws {
        let root = try makeTempRoot("mtime-reset")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "AAAAA\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        let past = Date(timeIntervalSince1970: 1_577_836_800)
        try setMtimeForTest(source + "/a.txt", past)

        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "mtimereset-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)

        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: root + "/dest-b", hostname: folder.hostname, folderID: folder.folderID)
        let destMtime = try fileMtime(treeA + "/a.txt")

        // Same-size content edit, then rewind the source mtime to match the replica's preserved mtime:
        // the adversarial case the size+mtime fast path cannot detect.
        try "BBBBB\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        try setMtimeForTest(source + "/a.txt", destMtime)

        let fastID = try await service.startBackup(folderID: folder.folderID)
        let fast = await service.getOperation(fastID)
        try expectEqual(fast?.summary?.filesMirrored ?? -1, 0, "fast path should skip a same-size edit whose mtime was reset")
        try expectEqual(try String(contentsOfFile: treeA + "/a.txt", encoding: .utf8), "AAAAA\n", "fast path leaves the stale replica content in place")

        // Verify is a deep backup: it hashes every file, detects the difference, and repairs it.
        let verifyID = try await service.startVerification(.init(folderID: folder.folderID))
        let verify = await service.getOperation(verifyID)
        try expect((verify?.summary?.filesMirrored ?? 0) >= 1, "deep verify should re-mirror the corrupted file")
        try expectEqual(try String(contentsOfFile: treeA + "/a.txt", encoding: .utf8), "BBBBB\n", "deep verify should repair replica A")
        try expectEqual(try String(contentsOfFile: treeB + "/a.txt", encoding: .utf8), "BBBBB\n", "deep verify should repair replica B")

        try await expectHealthyVerify(service)
    }

    static func testFastPathSelfHealsStaleReplicaMtime() async throws {
        let root = try makeTempRoot("mtime-selfheal")
        let source = root + "/src/Music"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/song.mp3", atomically: true, encoding: .utf8)
        let past = Date(timeIntervalSince1970: 1_577_836_800)
        try setMtimeForTest(source + "/song.mp3", past)

        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "selfheal-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)

        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let stale = Date(timeIntervalSince1970: 1_000_000_000)
        try setMtimeForTest(treeA + "/song.mp3", stale)

        let healID = try await service.startBackup(folderID: folder.folderID)
        let heal = await service.getOperation(healID)
        try expectEqual(heal?.summary?.filesMirrored ?? -1, 0, "self-heal must not re-copy identical content")
        try expectEqual(try String(contentsOfFile: treeA + "/song.mp3", encoding: .utf8), "hello\n", "content must be untouched during mtime alignment")
        let healedMtime = try fileMtime(treeA + "/song.mp3")
        try expect(abs(healedMtime.timeIntervalSince(past)) < 1.0, "stale replica mtime should be aligned to the source mtime")

        let noopID = try await service.startBackup(folderID: folder.folderID)
        let noop = await service.getOperation(noopID)
        try expectEqual(noop?.summary?.filesMirrored ?? -1, 0, "aligned replica should be skipped by the fast path")
    }

    static func testUnicodeFilenamesIdempotent() async throws {
        let root = try makeTempRoot("unicode")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source + "/nested", withIntermediateDirectories: true)
        try "cafe\n".write(toFile: source + "/café.txt", atomically: true, encoding: .utf8)
        try "naive\n".write(toFile: source + "/naïve.txt", atomically: true, encoding: .utf8)
        try "rocket\n".write(toFile: source + "/🚀 rocket.txt", atomically: true, encoding: .utf8)
        try "nihongo\n".write(toFile: source + "/nested/日本語ファイル.txt", atomically: true, encoding: .utf8)

        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "unicode-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        let backupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "unicode backup should succeed")

        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: root + "/dest-b", hostname: folder.hostname, folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)

        let noopID = try await service.startBackup(folderID: folder.folderID)
        let noop = await service.getOperation(noopID)
        try expectEqual(noop?.summary?.filesMirrored ?? -1, 0, "unicode backup must be idempotent (no phantom adds)")
        try expectEqual(noop?.summary?.filesDeleted ?? -1, 0, "unicode backup must be idempotent (no phantom deletes)")

        try await expectHealthyVerify(service)
    }

    static func testTypeChangesReMirrorCleanly() async throws {
        let root = try makeTempRoot("type-change")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "target\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        try "i am a file\n".write(toFile: source + "/thing", atomically: true, encoding: .utf8)

        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "type-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)
        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)

        try FileManager.default.removeItem(atPath: source + "/thing")
        try FileManager.default.createDirectory(atPath: source + "/thing", withIntermediateDirectories: true)
        try "child\n".write(toFile: source + "/thing/child.txt", atomically: true, encoding: .utf8)
        _ = try await service.startBackup(folderID: folder.folderID)
        try expect(isDirectory(treeA + "/thing"), "file should be replaced by directory")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)

        try FileManager.default.removeItem(atPath: source + "/thing")
        try "now a file again\n".write(toFile: source + "/thing", atomically: true, encoding: .utf8)
        _ = try await service.startBackup(folderID: folder.folderID)
        try expect(!isDirectory(treeA + "/thing"), "directory should be replaced by file")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)

        try FileManager.default.removeItem(atPath: source + "/thing")
        try FileManager.default.createSymbolicLink(atPath: source + "/thing", withDestinationPath: "a.txt")
        _ = try await service.startBackup(folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectEqual(try FileManager.default.destinationOfSymbolicLink(atPath: treeA + "/thing"), "a.txt", "file should be replaced by symlink with correct target")

        try await expectHealthyVerify(service)
    }

    static func testSymlinkEscapeNeverFollowed() async throws {
        let root = try makeTempRoot("symlink-escape")
        let source = root + "/src/Documents"
        let outside = root + "/outside"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(atPath: outside, withIntermediateDirectories: true)
        try "secret\n".write(toFile: outside + "/secret.txt", atomically: true, encoding: .utf8)
        try "real\n".write(toFile: source + "/real.txt", atomically: true, encoding: .utf8)
        try FileManager.default.createSymbolicLink(atPath: source + "/escape-rel", withDestinationPath: "../../outside/secret.txt")
        try FileManager.default.createSymbolicLink(atPath: source + "/escape-abs", withDestinationPath: outside + "/secret.txt")
        try FileManager.default.createSymbolicLink(atPath: source + "/broken", withDestinationPath: "does-not-exist.txt")

        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "symlink-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        _ = try await service.startBackup(folderID: folder.folderID)

        let tree = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: tree, excludedPatterns: folder.excludedPatterns)
        try expect(!FileManager.default.fileExists(atPath: tree + "/secret.txt"), "symlink target content must not be copied into the tree")
        try expectEqual(try FileManager.default.destinationOfSymbolicLink(atPath: tree + "/escape-rel"), "../../outside/secret.txt", "relative escape symlink should preserve target verbatim")
        try expectEqual(try FileManager.default.destinationOfSymbolicLink(atPath: tree + "/escape-abs"), outside + "/secret.txt", "absolute escape symlink should preserve target verbatim")
        try expectEqual(try FileManager.default.destinationOfSymbolicLink(atPath: tree + "/broken"), "does-not-exist.txt", "broken symlink should preserve target verbatim")

        let restoreID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore"))
        let output = try unwrap((await service.getOperation(restoreID))?.summary?.outputPath, "restore should return output path")
        try expectEqual(try FileManager.default.destinationOfSymbolicLink(atPath: output + "/escape-rel"), "../../outside/secret.txt", "restored escape symlink should stay a symlink")
        try expectEqual(try FileManager.default.destinationOfSymbolicLink(atPath: output + "/broken"), "does-not-exist.txt", "restored broken symlink should stay a symlink")

        try await expectHealthyVerify(service)
    }

    static func testRestoreEdgeCaseErrors() async throws {
        let root = try makeTempRoot("restore-errors")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source + "/nested", withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        try "nested\n".write(toFile: source + "/nested/b.txt", atomically: true, encoding: .utf8)
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "restore-err-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        _ = try await service.startBackup(folderID: folder.folderID)

        _ = try await expectThrows("single-file restore of a directory should fail") {
            _ = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "nested"))
        }
        _ = try await expectThrows("subfolder restore of missing path should fail") {
            _ = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .subfolder, relativePath: "does-not-exist"))
        }
        _ = try await expectThrows("single-file restore of missing file should fail") {
            _ = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "missing.txt"))
        }
        _ = try await expectThrows("restore of unknown folder should fail") {
            _ = try await service.startRestore(.init(folderID: "no-such-folder", destinationPath: root + "/restore"))
        }
    }

    static func testRestoreOutputPathsDoNotCollide() async throws {
        let root = try makeTempRoot("restore-collision")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "collision-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        _ = try await service.startBackup(folderID: folder.folderID)

        let id1 = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore"))
        try await Task.sleep(nanoseconds: 3_000_000)
        let id2 = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore"))
        let out1 = try unwrap((await service.getOperation(id1))?.summary?.outputPath, "first restore output path")
        let out2 = try unwrap((await service.getOperation(id2))?.summary?.outputPath, "second restore output path")
        try expect(out1 != out2, "consecutive restores should not collide on the same output path")
        try expect(FileManager.default.fileExists(atPath: out1 + "/a.txt"), "first restore output should exist")
        try expect(FileManager.default.fileExists(atPath: out2 + "/a.txt"), "second restore output should exist")
    }

    static func testFaultMidBackupSelfCorrects() async throws {
        let root = try makeTempRoot("fault-midbackup")
        let source = root + "/src/Documents"
        try createFixture(at: source)
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "fault-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)
        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: root + "/dest-b", hostname: folder.hostname, folderID: folder.folderID)

        // Fault right after the first payload writes; the run aborts mid-mirror.
        try "mid\n".write(toFile: source + "/mid.txt", atomically: true, encoding: .utf8)
        let fault = try await expectThrows("after-payload-writes fault should fail the backup") {
            _ = try await service.startBackup(.init(folderID: folder.folderID, fault: .afterPayloadWrites(1)))
        }
        guard case OKDiskError.faultInjected = fault else { throw TestFailure(message: "expected faultInjected, got \(fault)") }

        // A normal backup must self-correct and converge both replicas to source.
        let recoveryID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(recoveryID))?.state, .succeeded, "recovery backup should succeed")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)
        try await expectHealthyVerify(service)
    }

    static func testOfflineDestinationSkippedCleanly() async throws {
        let root = try makeTempRoot("dest-offline")
        let source = root + "/src/Documents"
        try createFixture(at: source)
        let destA = root + "/dest-a"
        let destB = root + "/dest-b"
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "offline-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)
        let treeA = okdiskTreeRoot(destinationRoot: destA, hostname: folder.hostname, folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)

        // Simulate dest-b being unmounted/disappeared.
        try FileManager.default.removeItem(atPath: okdiskCanonicalExistingPath(destB))

        // Backup no longer blocks: it mirrors to the online replica and reports the offline one missing.
        try "while offline\n".write(toFile: source + "/while-offline.txt", atomically: true, encoding: .utf8)
        let backupID = try await service.startBackup(folderID: folder.folderID)
        let backup = await service.getOperation(backupID)
        try expectEqual(backup?.state, .succeeded, "backup should succeed with one destination offline")
        try expectEqual(backup?.summary?.destinationMissing ?? 0, 1, "offline pinned destination should be reported missing")
        try expectEqual(backup?.summary?.insufficientReplicas ?? false, true, "replica shortfall should be flagged")

        // The healthy replica is updated and intact.
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        let statuses = try await service.listDestinations()
        let stateA = statuses.first { $0.canonicalRootPath == okdiskCanonicalExistingPath(destA) }?.state
        try expectEqual(stateA, .online, "healthy destination should remain online")
        try expect(statuses.contains { $0.state == .offline }, "missing destination should be reported offline")

        let offlineGlobalStatus = await service.getStatus()
        try expectEqual(offlineGlobalStatus.state, "attention_needed", "missing destination should require attention")
        try expect(offlineGlobalStatus.onlineDestinationCount < offlineGlobalStatus.destinationCount, "online count should be below configured count when a destination is offline")
    }

    static func testExclusionChangeCleansReplica() async throws {
        let root = try makeTempRoot("exclusion-change")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "keep\n".write(toFile: source + "/keep.txt", atomically: true, encoding: .utf8)
        try "secret\n".write(toFile: source + "/secret.log", atomically: true, encoding: .utf8)
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "excl-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2, excludedPatterns: [".DS_Store", ".okdisk/**"]))
        _ = try await service.startBackup(folderID: folder.folderID)
        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: root + "/dest-b", hostname: folder.hostname, folderID: folder.folderID)
        try expect(FileManager.default.fileExists(atPath: treeA + "/secret.log"), "secret.log should be mirrored before exclusion")

        _ = try await service.updateFolder(.init(folderID: folder.folderID, excludedPatterns: [".DS_Store", ".okdisk/**", "secret.log"]))
        let incID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(incID))?.state, .succeeded, "backup after exclusion change should succeed")
        try expect(!FileManager.default.fileExists(atPath: treeA + "/secret.log"), "newly excluded file should be removed from replica A")
        try expect(!FileManager.default.fileExists(atPath: treeB + "/secret.log"), "newly excluded file should be removed from replica B")
        try expect(FileManager.default.fileExists(atPath: treeA + "/keep.txt"), "non-excluded file should remain")

        try await expectHealthyVerify(service)
    }

    static func testTopLevelDataAndTmpRoundTrip() async throws {
        let root = try makeTempRoot("data-tmp-roundtrip")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source + "/data/2026", withIntermediateDirectories: true)
        try FileManager.default.createDirectory(atPath: source + "/tmp/cache", withIntermediateDirectories: true)
        try "dataset\n".write(toFile: source + "/data/records.csv", atomically: true, encoding: .utf8)
        try "nested dataset\n".write(toFile: source + "/data/2026/jan.csv", atomically: true, encoding: .utf8)
        try "scratch\n".write(toFile: source + "/tmp/scratch.txt", atomically: true, encoding: .utf8)
        var binary = Data((0..<256).map { UInt8($0) })
        binary.append(Data((0..<1000).map { UInt8(($0 * 7) % 256) }))
        try binary.write(to: URL(fileURLWithPath: source + "/data/blob.bin"))
        try "top\n".write(toFile: source + "/top.txt", atomically: true, encoding: .utf8)

        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "datatmp-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        let backupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "backup with top-level data/tmp should succeed")

        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: root + "/dest-b", hostname: folder.hostname, folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)
        try expect(FileManager.default.fileExists(atPath: treeA + "/data/blob.bin"), "binary under data/ should be mirrored")

        try await expectHealthyVerify(service)

        let restoreID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore"))
        let restoreOutput = try unwrap((await service.getOperation(restoreID))?.summary?.outputPath, "restore should return output path")
        let restoredBinary = try Data(contentsOf: URL(fileURLWithPath: restoreOutput + "/data/blob.bin"))
        try expectEqual(restoredBinary, binary, "restored binary under data/ should match exactly")
        try expectEqual(try String(contentsOfFile: restoreOutput + "/tmp/scratch.txt", encoding: .utf8), "scratch\n", "restored tmp/ content should match")
    }

    static func testSourceDestinationOverlapRejectedE2E() async throws {
        let root = try makeTempRoot("overlap-e2e")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "x\n".write(toFile: source + "/x.txt", atomically: true, encoding: .utf8)
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "overlap-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))

        _ = try await expectThrows("source equal to a destination root should be rejected") {
            _ = try await service.addFolder(.init(sourcePath: root + "/dest-a", replicaCount: 1))
        }
        _ = try await expectThrows("source inside a destination root should be rejected") {
            _ = try await service.addFolder(.init(sourcePath: root + "/dest-a/data", replicaCount: 1))
        }
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        _ = try await service.startBackup(folderID: folder.folderID)
        _ = try await expectThrows("destination inside an existing source folder should be rejected") {
            _ = try await service.attachDestination(.init(rootPath: source + "/dest-inside"))
        }
    }

    static func testReplicaCountRePinning() async throws {
        let root = try makeTempRoot("repinning")
        let source = root + "/src/Documents"
        try createFixture(at: source)
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "repin-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-c"))
        let destinations = try await service.listDestinations()
        let sortedStoreIDs = destinations.compactMap { $0.storeID }.sorted()

        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        try expectEqual(folder.replicaStoreIDs, [sortedStoreIDs[0]], "replicaCount 1 should pin the smallest store")

        // Increase to 2: keeps the existing pin and adds the next smallest (stability).
        let increased = try await service.updateFolder(.init(folderID: folder.folderID, replicaCount: 2))
        try expectEqual(increased.replicaStoreIDs, [sortedStoreIDs[0], sortedStoreIDs[1]], "increase should keep the existing pin and add the next smallest")

        // Increase to 3: pins all three.
        let allThree = try await service.updateFolder(.init(folderID: folder.folderID, replicaCount: 3))
        try expectEqual(allThree.replicaStoreIDs, sortedStoreIDs, "increase to 3 should pin all stores")

        // Decrease to 2: drops the largest pin, keeps the two smallest (stability).
        let decreased = try await service.updateFolder(.init(folderID: folder.folderID, replicaCount: 2))
        try expectEqual(decreased.replicaStoreIDs, [sortedStoreIDs[0], sortedStoreIDs[1]], "decrease should drop the largest pin")

        // Backups remain stable across runs (pins do not change on their own).
        _ = try await service.startBackup(folderID: folder.folderID)
        let afterBackup = try await service.listFolders().first { $0.folderID == folder.folderID }
        try expectEqual(afterBackup?.replicaStoreIDs, [sortedStoreIDs[0], sortedStoreIDs[1]], "pins should be stable across backups")
    }

    static func testRebuildFromDestinations() async throws {
        let root = try makeTempRoot("rebuild")
        let config = root + "/config/destinations.json"
        let sourceA = root + "/src/Documents"
        let sourceB = root + "/src/Music"
        try createFixture(at: sourceA)
        try FileManager.default.createDirectory(atPath: sourceB, withIntermediateDirectories: true)
        try "song\n".write(toFile: sourceB + "/song.mp3", atomically: true, encoding: .utf8)
        let destA = root + "/dest-a"
        let destB = root + "/dest-b"

        let service = OKDiskService(configPath: config, hostname: "rebuild-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        let folderA = try await service.addFolder(.init(sourcePath: sourceA, replicaCount: 2))
        let folderB = try await service.addFolder(.init(sourcePath: sourceB, replicaCount: 1))
        _ = try await service.startBackup(folderID: nil)

        // Capture the original pins, then delete the entire local database.
        let originalPinsA = try unwrap(folderA.replicaStoreIDs, "folder A pins")
        let dbPath = LocalStore.defaultDBPath(configPath: config, environment: .test)
        for suffix in ["", "-wal", "-shm", "-journal"] {
            try? FileManager.default.removeItem(atPath: dbPath + suffix)
        }

        // A fresh engine sees an empty database; re-attach the destinations (reads existing store.json).
        let rebuilt = OKDiskService(configPath: config, hostname: "rebuild-host", environment: .test)
        try expectEqual(try await rebuilt.listFolders().count, 0, "fresh engine should start with no folders")
        _ = try await rebuilt.attachDestination(.init(rootPath: destA))
        _ = try await rebuilt.attachDestination(.init(rootPath: destB))

        // Rebuild from the destination markers.
        let rebuildID = try await rebuilt.startRebuild(.init(confirmed: true))
        let rebuildOp = await rebuilt.getOperation(rebuildID)
        try expectEqual(rebuildOp?.state, .succeeded, "rebuild should succeed")
        try expectEqual(rebuildOp?.rebuildReport?.importedFolders ?? 0, 2, "rebuild should import both folders")

        let folders = try await rebuilt.listFolders().sorted { $0.folderID < $1.folderID }
        try expectEqual(folders.count, 2, "both folders should be recovered")
        let recoveredA = try unwrap(folders.first { $0.folderID == folderA.folderID }, "folder A should be recovered")
        try expectEqual(recoveredA.sourcePath, folderA.sourcePath, "recovered folder A should keep its source path")
        try expectEqual(recoveredA.replicaCount, 2, "recovered folder A should keep its replica count")
        try expectEqual(recoveredA.replicaStoreIDs ?? [], originalPinsA, "recovered folder A should keep its pins")
        let recoveredB = try unwrap(folders.first { $0.folderID == folderB.folderID }, "folder B should be recovered")
        try expectEqual(recoveredB.sourcePath, folderB.sourcePath, "recovered folder B should keep its source path")

        // The rebuilt engine is fully functional: backup + verify work against the recovered state.
        try "after rebuild\n".write(toFile: sourceA + "/after-rebuild.txt", atomically: true, encoding: .utf8)
        let backupID = try await rebuilt.startBackup(folderID: folderA.folderID)
        try expectEqual((await rebuilt.getOperation(backupID))?.state, .succeeded, "backup should work after rebuild")
        try await expectHealthyVerify(rebuilt)
    }

    static func testBackupReportsProgressToCompletion() async throws {
        let root = try makeTempRoot("progress")
        let config = root + "/config/destinations.json"
        let source = root + "/src/Music"
        let destA = root + "/destinations/dest-a"
        let destB = root + "/destinations/dest-b"

        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        let payload = String(repeating: "okdisk-progress-fixture\n", count: 4096)
        for i in 0..<40 {
            try payload.write(toFile: source + "/track-\(i).audio", atomically: true, encoding: .utf8)
        }

        let service = OKDiskService(configPath: config, hostname: "e2e-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        _ = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))

        let idleProgress = await service.getCurrentProgress()
        try expect(idleProgress == nil, "no progress should be reported while idle")

        let reporter = ProgressReporter(operationID: "progress-engine", kind: .backup)
        _ = try service.engine.backup(BackupRequest(folderID: nil), progress: reporter)
        let final = reporter.snapshot()
        try expect(final.totalFiles > 0, "progress should have a non-zero file total")
        try expectEqual(final.filesProcessed, final.totalFiles, "every file should be processed")
        try expectEqual(final.bytesProcessed, final.totalBytes, "every byte should be accounted for")
        try expectEqual(final.fraction, 1.0, "progress should reach 100%")
        try expect(final.currentFile != nil, "progress should name the current file")

        let noopReporter = ProgressReporter(operationID: "progress-noop", kind: .backup)
        _ = try service.engine.backup(BackupRequest(folderID: nil), progress: noopReporter)
        let noopFinal = noopReporter.snapshot()
        try expectEqual(noopFinal.filesProcessed, noopFinal.totalFiles, "noop backup should still report full progress")
        try expectEqual(noopFinal.fraction, 1.0, "noop backup progress should reach 100%")

        let done = DoneFlag()
        let backupTask = Task { () throws -> String in
            let id = try await service.startBackup(folderID: nil)
            await done.finish()
            return id
        }
        var captured: [OperationProgress] = []
        var finished = false
        while !finished {
            if let sample = await service.getCurrentProgress() {
                captured.append(sample)
            }
            finished = await done.isFinished
            try? await Task.sleep(nanoseconds: 1_000_000)
        }
        let operationID = try await backupTask.value
        try expectEqual((await service.getOperation(operationID))?.state, .succeeded, "live-progress backup should succeed")
        let afterProgress = await service.getCurrentProgress()
        try expect(afterProgress == nil, "progress should clear once the operation completes")

        var previous = OperationProgress()
        for sample in captured {
            try expect(sample.filesProcessed >= previous.filesProcessed, "live progress files must not decrease")
            try expect(sample.bytesProcessed >= previous.bytesProcessed, "live progress bytes must not decrease")
            previous = sample
        }
        try expect(!captured.isEmpty, "live polling should observe at least one progress sample mid-backup")
    }

    static func testDeepVerifyReportsProgressToCompletion() async throws {
        let root = try makeTempRoot("verify-progress")
        let config = root + "/config/destinations.json"
        let source = root + "/src/Music"
        let destA = root + "/destinations/dest-a"
        let destB = root + "/destinations/dest-b"

        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        let payload = String(repeating: "okdisk-verify-progress-fixture\n", count: 4096)
        for i in 0..<50 {
            try payload.write(toFile: source + "/track-\(i).audio", atomically: true, encoding: .utf8)
        }

        let service = OKDiskService(configPath: config, hostname: "verify-progress-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        _ = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: nil)

        let idleProgress = await service.getCurrentProgress()
        try expect(idleProgress == nil, "no progress should be reported while idle")

        // Verify is a deep backup: it hashes every file against every replica, so its progress total
        // is the file count × replica count and it reaches 100%.
        let reporter = ProgressReporter(operationID: "verify-progress-engine", kind: .verification)
        let summary = try service.engine.verify(VerifyRequest(), progress: reporter)
        let final = reporter.snapshot()
        try expectEqual(summary.filesMirrored, 0, "verify of an already-healthy mirror should change nothing")
        try expect(final.totalFiles > 0, "verify should have a non-zero total")
        try expectEqual(final.filesProcessed, final.totalFiles, "every file×replica should be verified")
        try expectEqual(final.bytesProcessed, final.totalBytes, "every byte should be accounted for")
        try expectEqual(final.fraction, 1.0, "deep verify progress should reach 100%")
        try expectEqual(final.kind, OperationKind.verification.rawValue, "progress kind should be verification")

        let done = DoneFlag()
        let verifyTask = Task { () throws -> String in
            let id = try await service.startVerification(.init())
            await done.finish()
            return id
        }
        var captured: [OperationProgress] = []
        var finished = false
        while !finished {
            if let sample = await service.getCurrentProgress() {
                captured.append(sample)
            }
            finished = await done.isFinished
            try? await Task.sleep(nanoseconds: 1_000_000)
        }
        let operationID = try await verifyTask.value
        try expectEqual((await service.getOperation(operationID))?.state, .succeeded, "live-progress verify should succeed")
        let afterProgress = await service.getCurrentProgress()
        try expect(afterProgress == nil, "progress should clear once verification completes")

        var previous = OperationProgress()
        for sample in captured {
            try expect(sample.filesProcessed >= previous.filesProcessed, "live verify progress files must not decrease")
            try expect(sample.bytesProcessed >= previous.bytesProcessed, "live verify progress bytes must not decrease")
            previous = sample
        }
        try expect(!captured.isEmpty, "live polling should observe at least one progress sample mid-verify")
    }

    actor DoneFlag {
        private(set) var isFinished = false
        func finish() { isFinished = true }
    }

    // MARK: - Helpers

    /// Runs a deep verify and asserts it changed nothing (the mirror is already healthy).
    static func expectHealthyVerify(_ service: OKDiskService, folderID: String? = nil) async throws {
        let verifyID = try await service.startVerification(.init(folderID: folderID))
        let verify = await service.getOperation(verifyID)
        try expectEqual(verify?.state, .succeeded, "verify operation should succeed")
        try expectEqual(verify?.summary?.filesMirrored ?? -1, 0, "healthy verify should mirror nothing")
        try expectEqual(verify?.summary?.filesDeleted ?? -1, 0, "healthy verify should delete nothing")
    }

    static func makeTempRoot(_ name: String) throws -> String {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("okdisk-e2e-\(name)-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        currentTestRoot = url.path
        return url.path
    }

    static func createFixture(at source: String) throws {
        try FileManager.default.createDirectory(atPath: source + "/nested/deep", withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        try "nested\n".write(toFile: source + "/nested/b.txt", atomically: true, encoding: .utf8)
        try "deep\n".write(toFile: source + "/nested/deep/c.txt", atomically: true, encoding: .utf8)
        try FileManager.default.createSymbolicLink(atPath: source + "/link-to-a", withDestinationPath: "a.txt")
        try ".ignored\n".write(toFile: source + "/.DS_Store", atomically: true, encoding: .utf8)
    }
}

enum TestNodeKind: Equatable {
    case directory
    case regularFile
    case symlink(String)
}

struct TestNode: Equatable {
    var relativePath: String
    var kind: TestNodeKind
    var data: Data?
}

func expectTreesMatch(sourceRoot: String, treeRoot: String, excludedPatterns: [String]) throws {
    let source = try testSnapshot(rootPath: okdiskCanonicalExistingPath(sourceRoot), skipArtifacts: true, excludedPatterns: excludedPatterns)
    let tree = try testSnapshot(rootPath: okdiskCanonicalExistingPath(treeRoot), skipArtifacts: false, excludedPatterns: [])
    try expectEqual(Set(source.keys), Set(tree.keys), "tree paths should match source")
    for key in source.keys.sorted() {
        let lhs = source[key]!
        let rhs = tree[key]!
        try expectEqual(lhs.kind, rhs.kind, "kind should match for \(key)")
        try expectEqual(lhs.data, rhs.data, "content should match for \(key)")
    }
}

func testSnapshot(rootPath: String, skipArtifacts: Bool, excludedPatterns: [String]) throws -> [String: TestNode] {
    guard let enumerator = FileManager.default.enumerator(at: URL(fileURLWithPath: rootPath), includingPropertiesForKeys: nil, options: [], errorHandler: { _, _ in true }) else {
        throw TestFailure(message: "could not enumerate \(rootPath)")
    }
    var nodes: [String: TestNode] = [:]
    for case let url as URL in enumerator {
        let rel = try relativePath(path: url.path, base: rootPath)
        let node = try testNode(path: url.path, relativePath: rel)
        if skipArtifacts && shouldSkip(rel, excludedPatterns: excludedPatterns) {
            if case .directory = node.kind { enumerator.skipDescendants() }
            continue
        }
        nodes[rel] = node
    }
    return nodes
}

func relativePath(path: String, base: String) throws -> String {
    let prefix = base.hasSuffix("/") ? base : base + "/"
    guard path.hasPrefix(prefix) else { throw TestFailure(message: "\(path) is not under \(base)") }
    return String(path.dropFirst(prefix.count))
}

func shouldSkip(_ rel: String, excludedPatterns: [String]) -> Bool {
    if rel == ".okdisk" || rel.hasPrefix(".okdisk/") { return true }
    if rel == "okdisk.store.json" || rel == "okdisk.metadata.jsonl" { return true }
    let last = URL(fileURLWithPath: rel).lastPathComponent
    for pattern in excludedPatterns {
        if pattern == rel || pattern == last { return true }
        if pattern.hasSuffix("/**") {
            let prefix = String(pattern.dropLast(3))
            if rel == prefix || rel.hasPrefix(prefix + "/") { return true }
        }
    }
    return false
}

func testNode(path: String, relativePath: String) throws -> TestNode {
    var st = stat()
    if lstat(path, &st) != 0 { throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO) }
    let type = st.st_mode & S_IFMT
    if type == S_IFDIR { return TestNode(relativePath: relativePath, kind: .directory, data: nil) }
    if type == S_IFLNK {
        return TestNode(relativePath: relativePath, kind: .symlink(try FileManager.default.destinationOfSymbolicLink(atPath: path)), data: nil)
    }
    if type == S_IFREG {
        return TestNode(relativePath: relativePath, kind: .regularFile, data: try Data(contentsOf: URL(fileURLWithPath: path)))
    }
    throw TestFailure(message: "unsupported node at \(path)")
}

func isDirectory(_ path: String) -> Bool {
    var isDir: ObjCBool = false
    return FileManager.default.fileExists(atPath: path, isDirectory: &isDir) && isDir.boolValue
}

func fileMtime(_ path: String) throws -> Date {
    let attrs = try FileManager.default.attributesOfItem(atPath: path)
    guard let date = attrs[.modificationDate] as? Date else {
        throw TestFailure(message: "no modification date for \(path)")
    }
    return date
}

func setMtimeForTest(_ path: String, _ date: Date) throws {
    let interval = date.timeIntervalSince1970
    let seconds = floor(interval)
    let nanoseconds = Int((interval - seconds) * 1_000_000_000)
    let ts = timespec(tv_sec: Int(seconds), tv_nsec: nanoseconds)
    var times = [ts, ts]
    let result = path.withCString { utimensat(AT_FDCWD, $0, &times, 0) }
    if result != 0 {
        throw TestFailure(message: "utimensat failed for \(path)")
    }
}
