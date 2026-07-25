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
    /// Tracks the temp root of the currently running test so the runner can print
    /// and preserve it on failure (per .agent/design/testing-strategy.md debugging requirement).
    static var currentTestRoot: String?

    static func main() async {
        let tests: [(String, () async throws -> Void)] = [
            ("backup/restore/verify/incremental metadata path", testBackupRestoreVerifyIncrementalAndMetadata),
            ("initial replica placement randomly selects destinations", testInitialReplicaPlacementRandomlySelectsDestinations),
            ("interrupted run self-corrects and repair uses healthy replica", testInterruptedRunSelfCorrectsAndRepairUsesHealthyReplica),
            ("log mismatch blocks backup until confirmed reconcile", testLogMismatchBlocksBackupUntilConfirmedReconcile),
            ("destination prune removes trees no longer linked to source replicas", testDestinationPruneRemovesUnlinkedTrees),
            ("config isolation between two services", testConfigIsolationBetweenTwoServices),
            ("empty source folder backs up and verifies cleanly", testEmptySourceFolder),
            ("zero-byte and binary files round-trip exactly", testZeroByteAndBinaryFiles),
            ("same-size different-content edits are detected incrementally", testSameSizeDifferentContentIncremental),
            ("unicode, emoji, and spaced filenames round-trip without phantom diffs", testUnicodeFilenamesIdempotent),
            ("file/dir/symlink type changes re-mirror cleanly", testTypeChangesReMirrorCleanly),
            ("symlinks escaping the source root are mirrored as links, never followed", testSymlinkEscapeNeverFollowed),
            ("restore rejects directory-as-file, missing subfolder, and missing file", testRestoreEdgeCaseErrors),
            ("back-to-back restores produce distinct non-colliding output paths", testRestoreOutputPathsDoNotCollide),
            ("corrupt middle metadata line blocks backup until reconcile", testCorruptMiddleLineBlocksUntilReconcile),
            ("incomplete runs (start without end) self-correct on next backup", testIncompleteRunSelfCorrects),
            ("destination going offline fails backup without corrupting healthy replica", testDestinationOfflineFailsCleanly),
            ("changing exclusion patterns cleans up now-excluded replica files", testExclusionChangeCleansReplica),
            ("top-level data/ and tmp/ folders mirror, verify, and restore (data-loss regression)", testTopLevelDataAndTmpRoundTrip),
            ("source/destination overlap is rejected in both directions", testSourceDestinationOverlapRejectedE2E),
            ("compaction preserves reconcile signatures and destination agreement end-to-end", testCompactionPreservesReconcileSignatureAcrossDestinations),
            ("backup reports live progress that reaches completion", testBackupReportsProgressToCompletion),
            ("backup preserves source modification time on replicas", testBackupPreservesModificationTime),
            ("mtime-reset same-size edit is skipped by fast path but caught by deep verify/backup", testMtimeResetEditCaughtByDeepPathOnly),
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

    static func testBackupRestoreVerifyIncrementalAndMetadata() async throws {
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
        try assertMetadataContainsOnlyControlEvents(destinationRoot: destA)
        try assertMetadataContainsOnlyControlEvents(destinationRoot: destB)

        let verifyID = try await service.startVerification(.init(deep: true))
        let verify = await service.getOperation(verifyID)
        try expectEqual(verify?.state, .succeeded, "verification operation should succeed")
        try expect(verify?.verifyReport?.isHealthy == true, "deep verification should be healthy: \(verify?.verifyReport?.issues.description ?? "missing report")")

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

        let finalVerifyID = try await service.startVerification(.init(deep: true))
        let finalVerify = await service.getOperation(finalVerifyID)
        try expect(finalVerify?.verifyReport?.isHealthy == true, "final verification should be healthy: \(finalVerify?.verifyReport?.issues.description ?? "missing report")")
    }

    static func testInitialReplicaPlacementRandomlySelectsDestinations() async throws {
        let root = try makeTempRoot("random-replicas")
        let config = root + "/config/destinations.json"
        let sourceA = root + "/src/Documents-A"
        let sourceB = root + "/src/Documents-B"
        let destA = root + "/dest-a"
        let destB = root + "/dest-b"
        let destC = root + "/dest-c"
        try createFixture(at: sourceA)
        try createFixture(at: sourceB)
        try "second source\n".write(toFile: sourceB + "/only-b.txt", atomically: true, encoding: .utf8)

        let service = OKDiskService(configPath: config, hostname: "random-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        _ = try await service.attachDestination(.init(rootPath: destC))
        let folderA = try await service.addFolder(.init(sourcePath: sourceA, replicaCount: 2))
        let folderB = try await service.addFolder(.init(sourcePath: sourceB, replicaCount: 2))
        let replicaIDsA = try replicaStoreIDs(folderA)
        let replicaIDsB = try replicaStoreIDs(folderB)

        let destinations = try await service.listDestinations()
        let rootByStoreID = Dictionary(uniqueKeysWithValues: try destinations.map { destination -> (String, String) in
            guard let storeID = destination.storeID else { throw TestFailure(message: "destination should have store ID") }
            return (storeID, destination.rootPath)
        })
        let storeIDs = Set(rootByStoreID.keys)
        for replicaIDs in [replicaIDsA, replicaIDsB] {
            try expectEqual(replicaIDs.count, 2, "folder should select the requested replica count")
            try expectEqual(Set(replicaIDs).count, 2, "folder should not select the same destination twice")
            try expect(Set(replicaIDs).isSubset(of: storeIDs), "selected replicas should be attached destinations")
        }

        let listedFolders = try await service.listFolders()
        try expectEqual(listedFolders.first { $0.folderID == folderA.folderID }?.replicaStoreIDs, replicaIDsA, "replica placement should replay from metadata")
        try expectEqual(listedFolders.first { $0.folderID == folderB.folderID }?.replicaStoreIDs, replicaIDsB, "replica placement should replay from metadata")

        let backupID = try await service.startBackup(folderID: nil)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "random replica backup should succeed")

        for folder in [folderA, folderB] {
            let selectedStoreIDs = Set(try replicaStoreIDs(folder))
            for (storeID, destinationRoot) in rootByStoreID {
                let tree = okdiskTreeRoot(destinationRoot: destinationRoot, hostname: folder.hostname, folderID: folder.folderID)
                if selectedStoreIDs.contains(storeID) {
                    try expectTreesMatch(sourceRoot: folder.sourcePath, treeRoot: tree, excludedPatterns: folder.excludedPatterns)
                } else {
                    try expect(!FileManager.default.fileExists(atPath: tree), "unselected destination should not receive payload tree")
                }
            }
        }
    }

    static func testInterruptedRunSelfCorrectsAndRepairUsesHealthyReplica() async throws {
        let root = try makeTempRoot("crash-repair")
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

        let recoveryID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(recoveryID))?.state, .succeeded, "recovery backup should succeed")
        let treeA = okdiskTreeRoot(destinationRoot: destA, hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: destB, hostname: folder.hostname, folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)

        try FileManager.default.removeItem(atPath: treeA + "/nested/large.txt")
        let brokenVerifyID = try await service.startVerification(.init(deep: true))
        let issues = (await service.getOperation(brokenVerifyID))?.verifyReport?.issues ?? []
        try expect(issues.contains { $0.kind == "missing" && $0.relativePath == "nested/large.txt" }, "verification should report missing large file")

        let repairID = try await service.startRepair(.init(folderID: folder.folderID, confirmed: true))
        try expectEqual((await service.getOperation(repairID))?.state, .succeeded, "repair should succeed")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)

        let healthyID = try await service.startVerification(.init(deep: true))
        let healthy = await service.getOperation(healthyID)
        try expect(healthy?.verifyReport?.isHealthy == true, "post-repair verification should be healthy: \(healthy?.verifyReport?.issues.description ?? "missing report")")
    }

    static func testLogMismatchBlocksBackupUntilConfirmedReconcile() async throws {
        let root = try makeTempRoot("reconcile")
        let config = root + "/config/destinations.json"
        let source = root + "/src/Documents"
        let destA = root + "/dest-a"
        let destB = root + "/dest-b"
        try createFixture(at: source)

        let service = OKDiskService(configPath: config, hostname: "reconcile-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)

        try removeLastMetadataLine(destinationRoot: destB)
        let conflictStatus = await service.getStatus()
        try expectEqual(conflictStatus.state, "attention_needed", "status should need attention")
        try expect(!conflictStatus.conflicts.isEmpty, "conflicts should be reported")

        let blocked = try await expectThrows("backup should be blocked by mismatched logs") {
            _ = try await service.startBackup(folderID: folder.folderID)
        }
        guard case OKDiskError.conflictsBlocked(let conflicts) = blocked else {
            throw TestFailure(message: "expected conflictsBlocked, got \(blocked)")
        }
        try expect(!conflicts.isEmpty, "blocked error should include conflicts")

        let reconcileID = try await service.confirmUpdateDestinationsToLatest(.init(confirmed: true))
        try expectEqual((await service.getOperation(reconcileID))?.state, .succeeded, "reconcile should succeed")
        let reconciledStatus = await service.getStatus()
        try expect(reconciledStatus.conflicts.isEmpty, "conflicts should clear after reconcile")
        try assertLogContains(destinationRoot: destA, eventType: MetadataEventType.stateReconcile)
        try assertLogContains(destinationRoot: destB, eventType: MetadataEventType.stateReconcile)

        try "after reconcile\n".write(toFile: source + "/after.txt", atomically: true, encoding: .utf8)
        let backupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "backup should work after reconcile")
    }

    static func testDestinationPruneRemovesUnlinkedTrees() async throws {
        let root = try makeTempRoot("prune-unlinked")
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
        let initialStatuses = try await service.listDestinations()
        let destCStoreID = try unwrap(
            initialStatuses.first { $0.canonicalRootPath == okdiskCanonicalExistingPath(destC) }?.storeID,
            "third destination should have a store ID"
        )

        let initialBackupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(initialBackupID))?.state, .succeeded, "initial three-replica backup should succeed")
        let treeA = okdiskTreeRoot(destinationRoot: destA, hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: destB, hostname: folder.hostname, folderID: folder.folderID)
        let treeC = okdiskTreeRoot(destinationRoot: destC, hostname: folder.hostname, folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeC, excludedPatterns: folder.excludedPatterns)

        try await service.removeDestination(rootPath: destC)
        let blocked = try await expectThrows("backup should fail while a required replica destination is removed") {
            _ = try await service.startBackup(folderID: folder.folderID)
        }
        guard case OKDiskError.insufficientReplicas(let required, let available) = blocked else {
            throw TestFailure(message: "expected insufficientReplicas after removing destination, got \(blocked)")
        }
        try expectEqual(required, 3, "blocked backup should still require three replicas")
        try expectEqual(available, 2, "only two destinations should be available after removing one")

        try "after reducing replicas\n".write(toFile: source + "/after-reduction.txt", atomically: true, encoding: .utf8)
        let updatedFolder = try await service.updateFolder(.init(folderID: folder.folderID, replicaCount: 2))
        try expectEqual(updatedFolder.replicaCount, 2, "folder should now require two replicas")
        try expect(!(updatedFolder.replicaStoreIDs ?? []).contains(destCStoreID), "updated folder should not target removed destination")
        let reducedBackupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(reducedBackupID))?.state, .succeeded, "backup should succeed after reducing replicas")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: updatedFolder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: updatedFolder.excludedPatterns)
        try expect(!FileManager.default.fileExists(atPath: treeC + "/after-reduction.txt"), "removed destination should not receive reduced-replica backup payloads")

        _ = try await service.attachDestination(.init(rootPath: destC))
        let staleStatus = await service.getStatus()
        try expect(!staleStatus.conflicts.isEmpty, "reattached destination should be stale before reconcile")
        let reconcileID = try await service.confirmUpdateDestinationsToLatest(.init(confirmed: true))
        try expectEqual((await service.getOperation(reconcileID))?.state, .succeeded, "reconcile should update stale destination metadata")
        let reconciledStatus = await service.getStatus()
        try expect(reconciledStatus.conflicts.isEmpty, "conflicts should clear after reconcile")

        try "after reattach\n".write(toFile: source + "/after-reattach.txt", atomically: true, encoding: .utf8)
        try expect(FileManager.default.fileExists(atPath: treeC), "old unlinked tree should still exist before prune")
        let reattachedBackupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(reattachedBackupID))?.state, .succeeded, "backup should succeed after reattach and reconcile")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: updatedFolder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: updatedFolder.excludedPatterns)
        try expect(!FileManager.default.fileExists(atPath: treeC + "/after-reduction.txt"), "reattached destination should not receive older two-replica payloads")
        try expect(!FileManager.default.fileExists(atPath: treeC + "/after-reattach.txt"), "reattached destination should not receive new payloads when no longer selected")

        let pruneID = try await service.startPruneDestination(.init(destinationRootPath: destC, confirmed: true))
        let prune = await service.getOperation(pruneID)
        try expectEqual(prune?.state, .succeeded, "prune operation should succeed")
        try expectEqual(prune?.summary?.prunedTrees, 1, "prune should remove exactly the unlinked tree")
        try expect(!FileManager.default.fileExists(atPath: treeC), "prune should remove the old unlinked tree")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: updatedFolder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: updatedFolder.excludedPatterns)

        let verifyID = try await service.startVerification(.init(deep: true))
        let verify = await service.getOperation(verifyID)
        try expect(verify?.verifyReport?.isHealthy == true, "verification should remain healthy after prune: \(verify?.verifyReport?.issues.description ?? "missing report")")

        try "after prune\n".write(toFile: source + "/after-prune.txt", atomically: true, encoding: .utf8)
        let postPruneBackupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(postPruneBackupID))?.state, .succeeded, "backup should still succeed after prune")
        try expect(!FileManager.default.fileExists(atPath: treeC), "pruned destination should not get a tree recreated by later backups")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: updatedFolder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: updatedFolder.excludedPatterns)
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

        let verifyID = try await service.startVerification(.init(deep: true))
        let verify = await service.getOperation(verifyID)
        try expect(verify?.verifyReport?.isHealthy == true, "empty-source deep verify should be healthy: \(verify?.verifyReport?.issues.description ?? "missing")")

        // Adding a file later should be picked up incrementally from an empty start.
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

        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "binary deep verify should be healthy")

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

        // Same length (6 bytes), different content. A size-only comparison would miss this.
        try "BBBBB\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        let incID = try await service.startBackup(folderID: folder.folderID)
        let inc = await service.getOperation(incID)
        try expectEqual(inc?.state, .succeeded, "same-size incremental should succeed")
        try expect((inc?.summary?.filesMirrored ?? 0) >= 1, "same-size content change must be detected and re-mirrored")

        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: root + "/dest-b", hostname: folder.hostname, folderID: folder.folderID)
        try expectEqual(try String(contentsOfFile: treeA + "/a.txt", encoding: .utf8), "BBBBB\n", "replica A should have new content")
        try expectEqual(try String(contentsOfFile: treeB + "/a.txt", encoding: .utf8), "BBBBB\n", "replica B should have new content")
        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "post same-size edit verify should be healthy")
    }

    static func testBackupPreservesModificationTime() async throws {
        let root = try makeTempRoot("mtime-preserve")
        let source = root + "/src/Music"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "fake-audio-bytes\n".write(toFile: source + "/song.mp3", atomically: true, encoding: .utf8)
        // Pin the source mtime to a fixed past date so preservation is distinguishable from copy time.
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
        try expect(abs(sourceMtime.timeIntervalSince(destMtime)) < 1.0, "replica mtime should be preserved from source (src=\(sourceMtime), dest=\(destMtime))")
        try expect(abs(destMtime.timeIntervalSince(past)) < 1.0, "replica mtime should equal the pinned past date, not the copy time")

        // A no-change backup must mirror nothing: the fast path trusts the preserved size+mtime.
        let noopID = try await service.startBackup(folderID: folder.folderID)
        let noop = await service.getOperation(noopID)
        try expectEqual(noop?.summary?.filesMirrored ?? -1, 0, "unchanged file should not be re-mirrored (fast path)")
    }

    static func testMtimeResetEditCaughtByDeepPathOnly() async throws {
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

        // Same-size content edit, then rewind the source mtime to match the replica's preserved mtime.
        // Size and mtime now both agree with the replica even though the content differs — the exact
        // adversarial case the size+mtime fast path cannot detect (rsync shares this blind spot).
        try "BBBBB\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        try setMtimeForTest(source + "/a.txt", destMtime)

        // The fast (default) backup trusts size+mtime and therefore skips the file.
        let fastID = try await service.startBackup(folderID: folder.folderID)
        let fast = await service.getOperation(fastID)
        try expectEqual(fast?.summary?.filesMirrored ?? -1, 0, "fast path should skip a same-size edit whose mtime was reset")
        try expectEqual(try String(contentsOfFile: treeA + "/a.txt", encoding: .utf8), "AAAAA\n", "fast path leaves the stale replica content in place")

        // Deep verification still catches the corruption by hashing every file.
        let verifyID = try await service.startVerification(.init(deep: true))
        let verify = await service.getOperation(verifyID)
        try expect(verify?.verifyReport?.isHealthy == false, "deep verify should detect the mtime-reset corruption")

        // A deep backup hashes every file, detects the difference, and repairs the replicas.
        let deepID = try await service.startBackup(.init(folderID: folder.folderID, deep: true))
        let deep = await service.getOperation(deepID)
        try expect((deep?.summary?.filesMirrored ?? 0) >= 1, "deep backup should re-mirror the corrupted file")
        try expectEqual(try String(contentsOfFile: treeA + "/a.txt", encoding: .utf8), "BBBBB\n", "deep backup should repair replica A")
        try expectEqual(try String(contentsOfFile: treeB + "/a.txt", encoding: .utf8), "BBBBB\n", "deep backup should repair replica B")

        let reverifyID = try await service.startVerification(.init(deep: true))
        let reverify = await service.getOperation(reverifyID)
        try expect(reverify?.verifyReport?.isHealthy == true, "deep verify should be healthy after a deep backup")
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
        // Simulate a replica written before mtime preservation existed: identical content, stale mtime.
        let stale = Date(timeIntervalSince1970: 1_000_000_000) // 2001-09-09
        try setMtimeForTest(treeA + "/song.mp3", stale)
        let staleMtime = try fileMtime(treeA + "/song.mp3")
        try expect(abs(staleMtime.timeIntervalSince(past)) > 1.0, "test setup: replica mtime should now differ from source")

        // A fast backup must NOT re-copy the identical content, but it should re-align the stale replica
        // mtime so subsequent runs can use the fast path. This is the migration path for replicas that
        // were created before mtime preservation existed.
        let healID = try await service.startBackup(folderID: folder.folderID)
        let heal = await service.getOperation(healID)
        try expectEqual(heal?.summary?.filesMirrored ?? -1, 0, "self-heal must not re-copy identical content")
        try expectEqual(try String(contentsOfFile: treeA + "/song.mp3", encoding: .utf8), "hello\n", "content must be untouched during mtime alignment")
        let healedMtime = try fileMtime(treeA + "/song.mp3")
        try expect(abs(healedMtime.timeIntervalSince(past)) < 1.0, "stale replica mtime should be aligned to the source mtime")

        // Now the fast path engages: another no-change backup mirrors nothing.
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

        // Idempotency guard: a second backup with no changes must mirror/delete nothing.
        // If APFS normalization caused phantom source-vs-tree name mismatches, these would be > 0.
        let noopID = try await service.startBackup(folderID: folder.folderID)
        let noop = await service.getOperation(noopID)
        try expectEqual(noop?.summary?.filesMirrored ?? -1, 0, "unicode backup must be idempotent (no phantom adds)")
        try expectEqual(noop?.summary?.filesDeleted ?? -1, 0, "unicode backup must be idempotent (no phantom deletes)")

        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "unicode deep verify should be healthy")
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

        // file -> directory (with a child)
        try FileManager.default.removeItem(atPath: source + "/thing")
        try FileManager.default.createDirectory(atPath: source + "/thing", withIntermediateDirectories: true)
        try "child\n".write(toFile: source + "/thing/child.txt", atomically: true, encoding: .utf8)
        _ = try await service.startBackup(folderID: folder.folderID)
        try expect(isDirectory(treeA + "/thing"), "file should be replaced by directory")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)

        // directory -> file
        try FileManager.default.removeItem(atPath: source + "/thing")
        try "now a file again\n".write(toFile: source + "/thing", atomically: true, encoding: .utf8)
        _ = try await service.startBackup(folderID: folder.folderID)
        try expect(!isDirectory(treeA + "/thing"), "directory should be replaced by file")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)

        // file -> symlink
        try FileManager.default.removeItem(atPath: source + "/thing")
        try FileManager.default.createSymbolicLink(atPath: source + "/thing", withDestinationPath: "a.txt")
        _ = try await service.startBackup(folderID: folder.folderID)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectEqual(try FileManager.default.destinationOfSymbolicLink(atPath: treeA + "/thing"), "a.txt", "file should be replaced by symlink with correct target")

        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "type-change deep verify should be healthy")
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

        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "symlink-escape deep verify should be healthy")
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

        // Two restores to the same base must land in distinct, timestamped output folders
        // (the millisecond timestamp guard prevents accidental overwrite collisions).
        let id1 = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore"))
        try await Task.sleep(nanoseconds: 3_000_000) // ensure a distinct millisecond timestamp
        let id2 = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore"))
        let out1 = try unwrap((await service.getOperation(id1))?.summary?.outputPath, "first restore output path")
        let out2 = try unwrap((await service.getOperation(id2))?.summary?.outputPath, "second restore output path")
        try expect(out1 != out2, "consecutive restores should not collide on the same output path")
        try expect(FileManager.default.fileExists(atPath: out1 + "/a.txt"), "first restore output should exist")
        try expect(FileManager.default.fileExists(atPath: out2 + "/a.txt"), "second restore output should exist")
    }

    static func testCorruptMiddleLineBlocksUntilReconcile() async throws {
        let root = try makeTempRoot("corrupt-middle")
        let source = root + "/src/Documents"
        try createFixture(at: source)
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "corrupt-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)

        let logB = okdiskCanonicalExistingPath(root + "/dest-b") + "/okdisk.metadata.jsonl"
        var lines = try String(contentsOfFile: logB, encoding: .utf8).split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        while lines.last == "" { lines.removeLast() }
        try expect(lines.count >= 2, "dest-b log should have multiple lines")
        lines.insert("{corrupt middle line", at: 1)
        try (lines.joined(separator: "\n") + "\n").write(toFile: logB, atomically: true, encoding: .utf8)

        let status = await service.getStatus()
        try expectEqual(status.state, "attention_needed", "corrupt middle line should require attention")
        try expect(!status.conflicts.isEmpty, "corrupt middle line should surface a conflict")

        let blocked = try await expectThrows("backup should be blocked by corrupt log") {
            _ = try await service.startBackup(folderID: folder.folderID)
        }
        guard case OKDiskError.conflictsBlocked = blocked else {
            throw TestFailure(message: "expected conflictsBlocked, got \(blocked)")
        }

        let reconcileID = try await service.confirmUpdateDestinationsToLatest(.init(confirmed: true))
        try expectEqual((await service.getOperation(reconcileID))?.state, .succeeded, "reconcile should recover from corrupt log")
        let statusAfterReconcile = await service.getStatus()
        try expect(statusAfterReconcile.conflicts.isEmpty, "conflicts should clear after reconcile")

        let backupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "backup should work after reconcile")
        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "verify should be healthy after reconcile")
    }

    static func testIncompleteRunSelfCorrects() async throws {
        let root = try makeTempRoot("incomplete-run")
        let source = root + "/src/Documents"
        try createFixture(at: source)
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "incomplete-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)
        let treeA = okdiskTreeRoot(destinationRoot: root + "/dest-a", hostname: folder.hostname, folderID: folder.folderID)
        let treeB = okdiskTreeRoot(destinationRoot: root + "/dest-b", hostname: folder.hostname, folderID: folder.folderID)

        // Case 1: fault right after sync_run.start (no payloads, no end event).
        try "after-start\n".write(toFile: source + "/after-start.txt", atomically: true, encoding: .utf8)
        let fault1 = try await expectThrows("after-sync-start fault should fail the backup") {
            _ = try await service.startBackup(.init(folderID: folder.folderID, fault: .afterSyncStart))
        }
        guard case OKDiskError.faultInjected = fault1 else { throw TestFailure(message: "expected faultInjected, got \(fault1)") }
        let statusAfterFault1 = await service.getStatus()
        try expect(statusAfterFault1.conflicts.isEmpty, "dangling sync_run.start should not create conflicts")

        // Case 2: fault before sync_run.end (payloads written, no end event).
        try "before-end\n".write(toFile: source + "/before-end.txt", atomically: true, encoding: .utf8)
        let fault2 = try await expectThrows("before-sync-end fault should fail the backup") {
            _ = try await service.startBackup(.init(folderID: folder.folderID, fault: .beforeSyncEnd))
        }
        guard case OKDiskError.faultInjected = fault2 else { throw TestFailure(message: "expected faultInjected, got \(fault2)") }
        let statusAfterFault2 = await service.getStatus()
        try expect(statusAfterFault2.conflicts.isEmpty, "dangling run without end should not create conflicts")

        // A normal backup must self-correct and converge both replicas to source.
        let recoveryID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(recoveryID))?.state, .succeeded, "recovery backup should succeed")
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)
        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "post-recovery verify should be healthy")
    }

    static func testDestinationOfflineFailsCleanly() async throws {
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

        let blocked = try await expectThrows("backup should fail when a required destination is offline") {
            _ = try await service.startBackup(folderID: folder.folderID)
        }
        guard case OKDiskError.insufficientReplicas(let required, let available) = blocked else {
            throw TestFailure(message: "expected insufficientReplicas, got \(blocked)")
        }
        try expectEqual(required, 2, "should still require two replicas")
        try expectEqual(available, 1, "only one destination should be available")

        // The healthy replica and its metadata must remain intact and uncorrupted.
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        let statuses = try await service.listDestinations()
        let stateA = statuses.first { $0.canonicalRootPath == okdiskCanonicalExistingPath(destA) }?.state
        try expectEqual(stateA, .healthy, "healthy destination should remain healthy")
        try expect(statuses.contains { $0.state == .offline }, "missing destination should be reported offline")

        // A missing destination must escalate the global status to attention_needed so the menu bar
        // surfaces the design's "destination missing" state instead of silently showing Idle.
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

        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "verify should be healthy after exclusion change")
    }

    static func testTopLevelDataAndTmpRoundTrip() async throws {
        // End-to-end regression guard for the former data-loss bug where top-level `data/` and
        // `tmp/` source folders were silently skipped. They must mirror, verify, and restore.
        let root = try makeTempRoot("data-tmp-roundtrip")
        let source = root + "/src/Documents"
        try FileManager.default.createDirectory(atPath: source + "/data/2026", withIntermediateDirectories: true)
        try FileManager.default.createDirectory(atPath: source + "/tmp/cache", withIntermediateDirectories: true)
        try "dataset\n".write(toFile: source + "/data/records.csv", atomically: true, encoding: .utf8)
        try "nested dataset\n".write(toFile: source + "/data/2026/jan.csv", atomically: true, encoding: .utf8)
        try "scratch\n".write(toFile: source + "/tmp/scratch.txt", atomically: true, encoding: .utf8)
        // Binary content under data/ to prove byte-exact mirroring of user data folders.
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
        // expectTreesMatch compares the FULL source (including data/tmp) against each replica tree.
        try expectTreesMatch(sourceRoot: source, treeRoot: treeA, excludedPatterns: folder.excludedPatterns)
        try expectTreesMatch(sourceRoot: source, treeRoot: treeB, excludedPatterns: folder.excludedPatterns)
        try expect(FileManager.default.fileExists(atPath: treeA + "/data/blob.bin"), "binary under data/ should be mirrored")

        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "deep verify should be healthy with top-level data/tmp")

        // Full restore must round-trip the data/tmp content byte-for-byte.
        let restoreID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore"))
        let restoreOutput = try unwrap((await service.getOperation(restoreID))?.summary?.outputPath, "restore should return output path")
        let restoredBinary = try Data(contentsOf: URL(fileURLWithPath: restoreOutput + "/data/blob.bin"))
        try expectEqual(restoredBinary, binary, "restored binary under data/ should match exactly")
        try expectEqual(try String(contentsOfFile: restoreOutput + "/tmp/scratch.txt", encoding: .utf8), "scratch\n", "restored tmp/ content should match")
    }

    static func testSourceDestinationOverlapRejectedE2E() async throws {
        // Overlap rejection must hold through the full service stack, in both directions.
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

    static func testCompactionPreservesReconcileSignatureAcrossDestinations() async throws {
        let root = try makeTempRoot("compact-reconcile")
        let config = root + "/config/destinations.json"
        let source = root + "/src/Documents"
        let destA = root + "/dest-a"
        let destB = root + "/dest-b"
        try createFixture(at: source)
        let service = OKDiskService(configPath: config, hostname: "compact-recon-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        for i in 0..<3 {
            try "v\(i)\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
            _ = try await service.startBackup(folderID: folder.folderID)
        }

        // Force a reconcile event so the signature includes reconcile ids — the hardest case for
        // compaction to preserve (dropping any reconcile id would fabricate a diverged conflict).
        try removeLastMetadataLine(destinationRoot: destB)
        _ = try await service.confirmUpdateDestinationsToLatest(.init(confirmed: true))
        let reconciledStatus = await service.getStatus()
        try expect(reconciledStatus.conflicts.isEmpty, "destinations should be reconciled before compaction")
        try assertLogContains(destinationRoot: destA, eventType: MetadataEventType.stateReconcile)

        let statsBefore = try await service.getMetadataLogStats()
        try expect(statsBefore.allSatisfy { $0.compactableEvents > 0 }, "each destination should have compactable events")

        let compactID = try await service.startCompaction(.init(confirmed: true))
        let compact = await service.getOperation(compactID)
        try expectEqual(compact?.state, .succeeded, "compaction should succeed")
        try expectEqual(compact?.summary?.compactedDestinations, 2, "compaction should cover both destinations")

        // Both destinations must still agree (signatures preserved, including reconcile ids).
        let statusAfter = await service.getStatus()
        try expect(statusAfter.conflicts.isEmpty, "compaction must not break destination agreement: \(statusAfter.conflicts.map { $0.message })")
        let statuses = try await service.listDestinations()
        try expect(statuses.allSatisfy { $0.state == .healthy }, "all destinations should stay healthy after compaction")

        // No sync_run.start records should remain, but the reconcile record must survive.
        let logA = try String(contentsOfFile: okdiskCanonicalExistingPath(destA) + "/okdisk.metadata.jsonl", encoding: .utf8)
        try expect(!logA.contains("\"event_type\":\"sync_run.start\""), "compaction should drop all sync_run.start records")
        try assertLogContains(destinationRoot: destA, eventType: MetadataEventType.stateReconcile)

        // The system remains fully functional after compaction.
        try "after\n".write(toFile: source + "/after.txt", atomically: true, encoding: .utf8)
        let backupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "backup should work after compaction")
        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "verify should be healthy after compaction")
    }

    static func testBackupReportsProgressToCompletion() async throws {
        let root = try makeTempRoot("progress")
        let config = root + "/config/destinations.json"
        let source = root + "/src/Music"
        let destA = root + "/destinations/dest-a"
        let destB = root + "/destinations/dest-b"

        // A folder big enough that mirroring takes measurable time, so live polling can observe it.
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        let payload = String(repeating: "okdisk-progress-fixture\n", count: 4096) // ~96 KB
        for i in 0..<40 {
            try payload.write(toFile: source + "/track-\(i).audio", atomically: true, encoding: .utf8)
        }

        let service = OKDiskService(configPath: config, hostname: "e2e-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        _ = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))

        // Idle service reports no progress.
        let idleProgress = await service.getCurrentProgress()
        try expect(idleProgress == nil, "no progress should be reported while idle")

        // Deterministic engine-level check: the reporter must reach exactly 100% on a real backup.
        let reporter = ProgressReporter(operationID: "progress-engine", kind: .backup)
        _ = try service.engine.backup(BackupRequest(folderID: nil), progress: reporter)
        let final = reporter.snapshot()
        try expect(final.totalFiles > 0, "progress should have a non-zero file total")
        try expectEqual(final.filesProcessed, final.totalFiles, "every file should be processed")
        try expectEqual(final.bytesProcessed, final.totalBytes, "every byte should be accounted for")
        try expectEqual(final.fraction, 1.0, "progress should reach 100%")
        try expect(final.currentFile != nil, "progress should name the current file")

        // A no-change incremental backup must still walk every file and reach 100%.
        let noopReporter = ProgressReporter(operationID: "progress-noop", kind: .backup)
        _ = try service.engine.backup(BackupRequest(folderID: nil), progress: noopReporter)
        let noopFinal = noopReporter.snapshot()
        try expectEqual(noopFinal.filesProcessed, noopFinal.totalFiles, "noop backup should still report full progress")
        try expectEqual(noopFinal.fraction, 1.0, "noop backup progress should reach 100%")

        // Service-level live path: getCurrentProgress() must be readable concurrently (it bypasses the
        // busy coordinator actor). Capture samples while a backup runs and assert they are monotonic.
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
            try? await Task.sleep(nanoseconds: 1_000_000) // 1 ms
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
        if let lastLive = captured.last {
            try expect(lastLive.totalFiles > 0, "live progress should expose totals")
        }
    }

    static func testDeepVerifyReportsProgressToCompletion() async throws {
        let root = try makeTempRoot("verify-progress")
        let config = root + "/config/destinations.json"
        let source = root + "/src/Music"
        let destA = root + "/destinations/dest-a"
        let destB = root + "/destinations/dest-b"

        // A folder big enough that deep verification (full hashing of both sides × replicas) takes
        // measurable time, so live polling can observe progress mid-run.
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        let payload = String(repeating: "okdisk-verify-progress-fixture\n", count: 4096) // ~120 KB
        for i in 0..<50 {
            try payload.write(toFile: source + "/track-\(i).audio", atomically: true, encoding: .utf8)
        }

        let service = OKDiskService(configPath: config, hostname: "verify-progress-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: destA))
        _ = try await service.attachDestination(.init(rootPath: destB))
        _ = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: nil)

        // Idle service reports no progress.
        let idleProgress = await service.getCurrentProgress()
        try expect(idleProgress == nil, "no progress should be reported while idle")

        // Deterministic engine-level check: deep verify must reach exactly 100%, counting every expected
        // file against every replica (checkedFiles × replica count).
        let reporter = ProgressReporter(operationID: "verify-progress-engine", kind: .verification)
        let report = try service.engine.verify(VerifyRequest(deep: true), progress: reporter)
        let final = reporter.snapshot()
        try expect(report.isHealthy, "fixture should verify healthy")
        try expect(report.checkedFiles > 0, "verify should check files")
        try expectEqual(final.totalFiles, report.checkedFiles * 2, "deep verify total should be checked files × replica count")
        try expectEqual(final.filesProcessed, final.totalFiles, "every file×replica should be verified")
        try expectEqual(final.bytesProcessed, final.totalBytes, "every byte should be accounted for")
        try expectEqual(final.fraction, 1.0, "deep verify progress should reach 100%")
        try expectEqual(final.kind, OperationKind.verification.rawValue, "progress kind should be verification")

        // Service-level live path: getCurrentProgress() is readable concurrently while a deep verify
        // runs (it bypasses the busy coordinator actor). Capture samples and assert they are monotonic.
        let done = DoneFlag()
        let verifyTask = Task { () throws -> String in
            let id = try await service.startVerification(.init(deep: true))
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
            try? await Task.sleep(nanoseconds: 1_000_000) // 1 ms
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

    static func replicaStoreIDs(_ folder: FolderConfig) throws -> [String] {
        guard let replicaStoreIDs = folder.replicaStoreIDs else {
            throw TestFailure(message: "folder should store selected replica destination IDs")
        }
        try expectEqual(replicaStoreIDs.count, folder.replicaCount, "replica store ID count should match replica count")
        try expectEqual(Set(replicaStoreIDs).count, replicaStoreIDs.count, "replica store IDs should be unique")
        return replicaStoreIDs
    }

    static func assertMetadataContainsOnlyControlEvents(destinationRoot: String) throws {
        try assertLogContains(destinationRoot: destinationRoot, eventType: MetadataEventType.folderUpsert)
        try assertLogContains(destinationRoot: destinationRoot, eventType: MetadataEventType.syncRunStart)
        try assertLogContains(destinationRoot: destinationRoot, eventType: MetadataEventType.syncRunEnd)
        let log = try String(contentsOfFile: okdiskCanonicalExistingPath(destinationRoot) + "/okdisk.metadata.jsonl", encoding: .utf8)
        try expect(!log.contains("file.upsert"), "metadata log should not contain file.upsert")
        try expect(!log.contains("file.delete"), "metadata log should not contain file.delete")
    }

    static func assertLogContains(destinationRoot: String, eventType: String) throws {
        let log = try String(contentsOfFile: okdiskCanonicalExistingPath(destinationRoot) + "/okdisk.metadata.jsonl", encoding: .utf8)
        try expect(log.contains("\"event_type\":\"\(eventType)\""), "missing \(eventType) in log")
    }

    static func removeLastMetadataLine(destinationRoot: String) throws {
        let path = okdiskCanonicalExistingPath(destinationRoot) + "/okdisk.metadata.jsonl"
        let text = try String(contentsOfFile: path, encoding: .utf8)
        var lines = text.split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        while lines.last == "" { lines.removeLast() }
        try expect(!lines.isEmpty, "metadata log should not be empty")
        lines.removeLast()
        try (lines.joined(separator: "\n") + "\n").write(toFile: path, atomically: true, encoding: .utf8)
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
    // Mirrors OKDiskCore.okdiskShouldSkipRelativePath: only OKDisk-internal artifact names are
    // skipped. `data`/`tmp` are NOT skipped — they are legitimate user folders (the source is
    // mirrored into the namespaced data/hosts/<host>/<id>/tree/ subtree, so there is no collision).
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

/// Read a file's modification time (for mtime fast-path assertions).
func fileMtime(_ path: String) throws -> Date {
    let attrs = try FileManager.default.attributesOfItem(atPath: path)
    guard let date = attrs[.modificationDate] as? Date else {
        throw TestFailure(message: "no modification date for \(path)")
    }
    return date
}

/// Set a file's mtime with nanosecond precision via `utimensat`, mirroring how OKDiskCore preserves
/// it. Used to pin source mtimes to known values and to simulate stale replica mtimes deterministically.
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
