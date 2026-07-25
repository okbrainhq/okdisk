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

func expectThrows(_ message: String, _ operation: () async throws -> Void) async throws {
    do {
        try await operation()
    } catch {
        return
    }
    throw TestFailure(message: message)
}

/// Tracks the temp root of the currently running test so the runner can print
/// and preserve it on failure (per .agent/design/testing-strategy.md debugging requirement).
enum TestContext {
    static var currentTestRoot: String?
    static var currentTestName: String?
}

@main
struct OKDiskCoreTestRunner {
    static func main() async {
        let tests: [(String, () async throws -> Void)] = [
            ("folder ID uses hostname and canonical path", testFolderIDUsesHostnameAndCanonicalPath),
            ("folder ID is stable through a symlinked source path", testFolderIDStableThroughSymlink),
            ("restore rejects traversal paths", testRestoreRejectsTraversalPaths),
            ("restore normalizes dot segments and backslash separators", testRestoreNormalizesRelativePaths),
            ("metadata replay tolerates partial last line and reports corrupt line", testMetadataReplayStatus),
            ("metadata replay marks a corrupt middle line as corrupted and blocks backup", testMetadataCorruptMiddleLine),
            ("folder remove is replayed and hides the folder from listings", testFolderRemoveReplay),
            ("destination config stores only roots", testDestinationConfigStoresOnlyRoots),
            ("verify ignores excluded files in replica", testVerifyIgnoresExcludedFiles),
            ("exclusion patterns match basename at depth and directory prefixes", testExclusionPatternMatching),
            ("top-level data/ and tmp/ folders are backed up (data-loss regression)", testTopLevelDataAndTmpAreBackedUp),
            ("OKDisk-internal top-level names are still skipped", testOKDiskInternalTopLevelNamesStillSkipped),
            ("source/destination overlap is rejected in both directions", testSourceDestinationOverlapRejected),
            ("file lock is exclusive across holders", testFileLockIsExclusive),
            ("operations create a .okdisk.lock at the destination root", testLockFileCreatedDuringOperations),
            ("metadata append failure names the failed destination (partial write)", testPartialMetadataAppendNamesFailedDestination),
            ("replay dedupes duplicate event_ids so logs stay consistent", testReplayDedupesDuplicateEvents),
            ("reference selection tiebreaks on most recent sync_run.end emitted_at_utc", testReferenceTiebreakUsesMostRecentEmittedAtUTC),
            ("compaction preserves state, drops sync_run.start, and keeps agreement", testCompactionPreservesStateAndDropsStarts),
            ("compaction stats report compactable events and a recommendation", testCompactionStatsAndRecommendation),
            ("compaction requires explicit confirmation", testCompactionRequiresConfirmation),
            ("compaction is blocked while destinations conflict", testCompactionBlockedByConflicts),
            ("dangling sync_run.start is reported and cleared by compaction", testDanglingStartReportedAndCompactedAway),
            ("progress reporter advances monotonically to a complete fraction", testProgressReporterMonotonic)
        ]

        var failures = 0
        for (name, test) in tests {
            TestContext.currentTestName = name
            TestContext.currentTestRoot = nil
            do {
                try await test()
                print("✓ \(name)")
            } catch {
                failures += 1
                print("✗ \(name): \(error)")
                if let root = TestContext.currentTestRoot {
                    print("  temp root preserved for debugging: \(root)")
                }
            }
        }
        if failures > 0 {
            print("\n\(failures) core test(s) failed")
            exit(1)
        }
        print("\nAll core tests passed")
    }

    static func testFolderIDUsesHostnameAndCanonicalPath() async throws {
        let root = try makeTempRoot()
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)

        let canonical = okdiskCanonicalExistingPath(source)
        let idA = okdiskFolderID(hostname: "host-a", sourcePath: canonical)
        let idAAgain = okdiskFolderID(hostname: "HOST-A", sourcePath: source)
        let idB = okdiskFolderID(hostname: "host-b", sourcePath: canonical)

        try expectEqual(idA, idAAgain, "same hostname/path should produce same folder ID")
        try expect(idA != idB, "different hostname should produce different folder ID")
    }

    static func testFolderIDStableThroughSymlink() async throws {
        let root = try makeTempRoot()
        let realSource = root + "/real-source"
        try FileManager.default.createDirectory(atPath: realSource, withIntermediateDirectories: true)
        try "hello\n".write(toFile: realSource + "/a.txt", atomically: true, encoding: .utf8)
        let symlinkSource = root + "/link-source"
        try FileManager.default.createSymbolicLink(atPath: symlinkSource, withDestinationPath: realSource)

        // Folder ID computed through the symlink must equal the one through the real path.
        let idViaReal = okdiskFolderID(hostname: "host", sourcePath: realSource)
        let idViaLink = okdiskFolderID(hostname: "host", sourcePath: symlinkSource)
        try expectEqual(idViaLink, idViaReal, "folder ID must canonicalize symlinks")

        // Adding a folder through the symlink should record the canonical (real) source path.
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: symlinkSource, replicaCount: 1))
        try expectEqual(folder.sourcePath, okdiskCanonicalExistingPath(realSource), "folder sourcePath should be canonical real path")
        let backupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "backup through symlinked source should succeed")
    }

    static func testRestoreRejectsTraversalPaths() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        _ = try await service.startBackup(folderID: folder.folderID)

        try await expectThrows("restore should reject ../ traversal") {
            _ = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "../secret.txt"))
        }
        try await expectThrows("restore should reject nested ../ traversal") {
            _ = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "foo/../../secret.txt"))
        }
        try await expectThrows("restore should reject absolute paths") {
            _ = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "/absolute.txt"))
        }
        try await expectThrows("single-file restore should reject empty relativePath") {
            _ = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: ""))
        }
        try await expectThrows("subfolder restore should reject empty relativePath") {
            _ = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .subfolder, relativePath: ""))
        }
    }

    static func testRestoreNormalizesRelativePaths() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source + "/nested", withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        try "nested\n".write(toFile: source + "/nested/b.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        _ = try await service.startBackup(folderID: folder.folderID)

        // "./a.txt" should normalize to "a.txt" (single-dot segments are dropped).
        let dotID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "./a.txt"))
        let dotOutput = try unwrap((await service.getOperation(dotID))?.summary?.outputPath, "dot-segment restore should return output path")
        try expect(FileManager.default.fileExists(atPath: dotOutput + "/a.txt"), "./a.txt should restore a.txt")

        // Secure-by-default: ANY ".." component is rejected, even one that would
        // normalize back inside the root (e.g. "nested/../a.txt"). This is the
        // conservative, safe choice for a restore path validator.
        try await expectThrows("restore should reject any '..' component, even non-escaping") {
            _ = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "nested/../a.txt"))
        }

        // Backslash separators should be normalized to forward slashes.
        let backslashID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "nested\\b.txt"))
        let backslashOutput = try unwrap((await service.getOperation(backslashID))?.summary?.outputPath, "backslash restore should return output path")
        try expect(FileManager.default.fileExists(atPath: backslashOutput + "/nested/b.txt"), "nested\\b.txt should restore nested/b.txt")
    }

    static func testMetadataReplayStatus() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let log = okdiskCanonicalExistingPath(root + "/dest") + "/okdisk.metadata.jsonl"

        try "{partial".write(toFile: log, atomically: true, encoding: .utf8)
        var status = try await service.listDestinations()[0]
        try expectEqual(status.state, .healthy, "partial final record should not corrupt destination")
        try expect(status.skippedPartialRecord, "partial final record should be reported")
        try expectEqual(status.skippedCorruptRecords, 0, "partial final record should not count as corrupt")

        try "{bad}\n".write(toFile: log, atomically: true, encoding: .utf8)
        status = try await service.listDestinations()[0]
        try expectEqual(status.state, .corrupted, "complete malformed record should mark destination corrupted")
        try expectEqual(status.skippedCorruptRecords, 1, "corrupt complete record should be counted")
    }

    static func testMetadataCorruptMiddleLine() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        _ = try await service.startBackup(folderID: folder.folderID)

        // Inject a corrupt line into the MIDDLE of an otherwise valid log.
        let log = okdiskCanonicalExistingPath(root + "/dest") + "/okdisk.metadata.jsonl"
        var lines = try String(contentsOfFile: log, encoding: .utf8)
            .split(separator: "\n", omittingEmptySubsequences: false)
            .map(String.init)
        while lines.last == "" { lines.removeLast() }
        try expect(lines.count >= 2, "log should have multiple lines before corrupting the middle")
        lines.insert("{this is not valid json}", at: 1)
        try (lines.joined(separator: "\n") + "\n").write(toFile: log, atomically: true, encoding: .utf8)

        let status = try await service.listDestinations()[0]
        try expectEqual(status.state, .corrupted, "corrupt middle record should mark destination corrupted")
        try expect(status.skippedCorruptRecords >= 1, "corrupt middle record should be counted")

        let conflicts = try await service.getStateConflicts()
        try expect(!conflicts.isEmpty, "corrupt middle record should surface a conflict")

        // Backup must be blocked while the log is corrupted.
        try await expectThrows("backup should be blocked by a corrupt metadata log") {
            _ = try await service.startBackup(folderID: folder.folderID)
        }
    }

    static func testFolderRemoveReplay() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        try expectEqual(try await service.listFolders().map(\.folderID), [folder.folderID], "folder should be listed after add")

        try await service.removeFolder(folderID: folder.folderID)
        try expectEqual(try await service.listFolders().count, 0, "removed folder should not be listed")

        // A fresh service replaying the same destination log must also see the folder as removed.
        let replayed = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        try expectEqual(try await replayed.listFolders().count, 0, "removed folder should stay removed across restart")
    }

    static func testDestinationConfigStoresOnlyRoots() async throws {
        let root = try makeTempRoot()
        let configPath = root + "/config/destinations.json"
        let service = OKDiskService(configPath: configPath, hostname: "core-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        try await expectThrows("duplicate destination should be rejected") {
            _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        }

        let raw = try String(contentsOfFile: configPath, encoding: .utf8)
        try expect(raw.contains("destination_roots"), "config should contain destination_roots")
        try expect(!raw.contains("source_path"), "config must not contain source paths")
        try expect(!raw.contains("folder_id"), "config must not contain folder IDs")
    }

    static func testVerifyIgnoresExcludedFiles() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello".write(toFile: source + "/keep.txt", atomically: true, encoding: .utf8)

        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, excludedPatterns: [".DS_Store", ".okdisk/**"]))
        _ = try await service.startBackup(folderID: folder.folderID)

        // Inject an excluded file directly into the replica tree (simulating a stale .DS_Store)
        let treeRoot = okdiskCanonicalExistingPath(root + "/dest") + "/data/hosts/core-host/\(folder.folderID)/tree"
        try "stale".write(toFile: treeRoot + "/.DS_Store", atomically: true, encoding: .utf8)

        let opID = try await service.startVerification(VerifyRequest(deep: true))
        guard let op = await service.getOperation(opID), let report = op.verifyReport else {
            throw TestFailure(message: "verify operation or report missing")
        }
        try expect(report.isHealthy, "deep verify should report zero issues when excluded files exist in replica")

        // Also verify sourcePath is populated on the folder (basic shape check)
        try expect(folder.sourcePath.hasPrefix("/"), "folder sourcePath should be an absolute path")
    }

    static func testExclusionPatternMatching() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source + "/sub", withIntermediateDirectories: true)
        try FileManager.default.createDirectory(atPath: source + "/build", withIntermediateDirectories: true)
        try "keep\n".write(toFile: source + "/keep.txt", atomically: true, encoding: .utf8)
        try "ignore\n".write(toFile: source + "/sub/ignore.tmp", atomically: true, encoding: .utf8)
        try "artifact\n".write(toFile: source + "/build/output.bin", atomically: true, encoding: .utf8)

        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        // NOTE: APFS is case-insensitive, so we prove matcher case-sensitivity with a
        // pattern whose case differs from an existing file ("KEEP.TXT" vs "keep.txt")
        // rather than creating two case-variant files that would collide on disk.
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, excludedPatterns: [".DS_Store", ".okdisk/**", "ignore.tmp", "build/**", "KEEP.TXT"]))
        _ = try await service.startBackup(folderID: folder.folderID)

        let treeRoot = okdiskCanonicalExistingPath(root + "/dest") + "/data/hosts/core-host/\(folder.folderID)/tree"
        try expect(FileManager.default.fileExists(atPath: treeRoot + "/keep.txt"), "non-matching-case pattern should NOT exclude keep.txt (matcher is case-sensitive)")
        try expect(!FileManager.default.fileExists(atPath: treeRoot + "/sub/ignore.tmp"), "basename pattern should exclude file at any depth")
        try expect(!FileManager.default.fileExists(atPath: treeRoot + "/build/output.bin"), "dir/** pattern should exclude directory contents")
    }

    static func testTopLevelDataAndTmpAreBackedUp() async throws {
        // Regression guard for a former data-loss bug: snapshotSource used to skip top-level
        // entries named `data` and `tmp`, silently dropping legitimate user folders. Source
        // content is mirrored into the namespaced data/hosts/<host>/<id>/tree/ subtree, so these
        // names never collide with the destination layout and MUST be backed up.
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source + "/data/nested", withIntermediateDirectories: true)
        try FileManager.default.createDirectory(atPath: source + "/tmp", withIntermediateDirectories: true)
        try "keep\n".write(toFile: source + "/keep.txt", atomically: true, encoding: .utf8)
        try "important\n".write(toFile: source + "/data/important.txt", atomically: true, encoding: .utf8)
        try "deep\n".write(toFile: source + "/data/nested/deep.txt", atomically: true, encoding: .utf8)
        try "scratch\n".write(toFile: source + "/tmp/scratch.txt", atomically: true, encoding: .utf8)

        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        let backupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "backup with top-level data/tmp should succeed")

        let treeRoot = okdiskCanonicalExistingPath(root + "/dest") + "/data/hosts/core-host/\(folder.folderID)/tree"
        try expect(FileManager.default.fileExists(atPath: treeRoot + "/keep.txt"), "regular file should be mirrored")
        try expect(FileManager.default.fileExists(atPath: treeRoot + "/data/important.txt"), "top-level data/ MUST be mirrored (was a data-loss bug)")
        try expect(FileManager.default.fileExists(atPath: treeRoot + "/data/nested/deep.txt"), "nested content under data/ MUST be mirrored")
        try expect(FileManager.default.fileExists(atPath: treeRoot + "/tmp/scratch.txt"), "top-level tmp/ MUST be mirrored (was a data-loss bug)")

        // Deep verify must be healthy: source snapshot and replica tree agree, proving data/tmp are
        // consistently included on both sides (no phantom "missing" entries).
        let verifyID = try await service.startVerification(.init(deep: true))
        let verify = await service.getOperation(verifyID)
        try expect(verify?.verifyReport?.isHealthy == true, "deep verify should be healthy with top-level data/tmp: \(verify?.verifyReport?.issues.description ?? "missing")")
    }

    static func testOKDiskInternalTopLevelNamesStillSkipped() async throws {
        // Defense-in-depth: OKDisk's own internal artifact names remain excluded from a source
        // snapshot so live OKDisk state is never captured mid-write. These names are reserved;
        // real user data essentially never uses them at the top level.
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source + "/.okdisk", withIntermediateDirectories: true)
        try "keep\n".write(toFile: source + "/keep.txt", atomically: true, encoding: .utf8)
        try "state\n".write(toFile: source + "/okdisk.store.json", atomically: true, encoding: .utf8)
        try "log\n".write(toFile: source + "/okdisk.metadata.jsonl", atomically: true, encoding: .utf8)
        try "internal\n".write(toFile: source + "/.okdisk/internal.txt", atomically: true, encoding: .utf8)

        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        _ = try await service.startBackup(folderID: folder.folderID)

        let treeRoot = okdiskCanonicalExistingPath(root + "/dest") + "/data/hosts/core-host/\(folder.folderID)/tree"
        try expect(FileManager.default.fileExists(atPath: treeRoot + "/keep.txt"), "regular file should be mirrored")
        try expect(!FileManager.default.fileExists(atPath: treeRoot + "/okdisk.store.json"), "reserved okdisk.store.json is skipped")
        try expect(!FileManager.default.fileExists(atPath: treeRoot + "/okdisk.metadata.jsonl"), "reserved okdisk.metadata.jsonl is skipped")
        try expect(!FileManager.default.fileExists(atPath: treeRoot + "/.okdisk/internal.txt"), "reserved .okdisk/ is skipped")
    }

    static func testSourceDestinationOverlapRejected() async throws {
        // A source folder and a destination root must not overlap in either direction; allowing it
        // would make backups recurse into their own replica tree (unbounded growth).
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source + "/sub", withIntermediateDirectories: true)

        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        // Source equal to a destination root is rejected.
        try await expectThrows("source equal to a destination root should be rejected") {
            _ = try await service.addFolder(.init(sourcePath: root + "/dest", replicaCount: 1))
        }
        // Source inside a destination root is rejected.
        try await expectThrows("source inside a destination root should be rejected") {
            _ = try await service.addFolder(.init(sourcePath: root + "/dest/data", replicaCount: 1))
        }
        // A legitimate sibling source is accepted.
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        try expect(!folder.folderID.isEmpty, "sibling source should be accepted")
        // Destination inside an existing source folder is rejected.
        try await expectThrows("destination inside a source folder should be rejected") {
            _ = try await service.attachDestination(.init(rootPath: source + "/nested-dest"))
        }
        // Destination equal to an existing source folder is rejected.
        try await expectThrows("destination equal to a source folder should be rejected") {
            _ = try await service.attachDestination(.init(rootPath: source))
        }
    }

    static func testFileLockIsExclusive() async throws {
        let root = try makeTempRoot()
        let lockPath = root + "/dest/.okdisk.lock"
        let first = FileLock(path: lockPath)
        try first.lock()
        let second = FileLock(path: lockPath)
        let whileHeld = try second.tryLock()
        try expectEqual(whileHeld, false, "a second non-blocking lock attempt must fail while the lock is held")
        first.unlock()
        let afterRelease = try second.tryLock()
        try expectEqual(afterRelease, true, "the lock must be acquirable after the holder releases it")
        second.unlock()
    }

    static func testLockFileCreatedDuringOperations() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "lock-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        _ = try await service.startBackup(folderID: folder.folderID)
        let destinations = try await service.listDestinations()
        let rootA = try unwrap(destinations.first?.canonicalRootPath, "dest-a canonical root")
        try expect(FileManager.default.fileExists(atPath: rootA + "/.okdisk.lock"), ".okdisk.lock should be created at the destination root")
    }

    static func testPartialMetadataAppendNamesFailedDestination() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "partial-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let destinations = try await service.listDestinations()
        let destB = try unwrap(destinations.first { $0.rootPath.hasSuffix("dest-b") }, "dest-b status")
        let rootB = try unwrap(destB.canonicalRootPath, "dest-b canonical root")
        let storeB = try unwrap(destB.storeID, "dest-b store ID")
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)

        // Make dest-b's metadata log read-only so its append fails AFTER dest-a succeeds.
        try FileManager.default.setAttributes([.posixPermissions: 0o444], ofItemAtPath: rootB + "/okdisk.metadata.jsonl")
        defer { try? FileManager.default.setAttributes([.posixPermissions: 0o644], ofItemAtPath: rootB + "/okdisk.metadata.jsonl") }

        var caught: Error?
        do {
            _ = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        } catch {
            caught = error
        }
        let error = try unwrap(caught, "addFolder should fail when one destination cannot be written")
        guard case OKDiskError.partialMetadataAppend(let written, let failed, _) = error else {
            throw TestFailure(message: "expected partialMetadataAppend, got \(error)")
        }
        try expectEqual(failed, storeB, "the failed destination should be dest-b")
        try expectEqual(written.count, 1, "exactly one destination should have received the event before the failure")

        // The divergence (dest-a has the folder, dest-b does not) must surface on the next read.
        let conflicts = try await service.getStateConflicts()
        try expect(!conflicts.isEmpty, "a partial metadata write should surface a conflict on the next read")
    }

    static func testReplayDedupesDuplicateEvents() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "dedupe-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)

        let destinations = try await service.listDestinations()
        let rootA = try unwrap(destinations.first { $0.rootPath.hasSuffix("dest-a") }?.canonicalRootPath, "dest-a canonical root")
        let rootB = try unwrap(destinations.first { $0.rootPath.hasSuffix("dest-b") }?.canonicalRootPath, "dest-b canonical root")
        let logA = rootA + "/okdisk.metadata.jsonl"
        let logB = rootB + "/okdisk.metadata.jsonl"

        // Append an identical reconcile event to both logs so the signature includes a reconcile id
        // (the field most sensitive to duplicate counting).
        let reconcile = MetadataEvent(eventType: MetadataEventType.stateReconcile, eventID: "reconcile-1", approvedByUser: true, reason: "test")
        let reconcileLine = String(decoding: try JSONEncoder().encode(reconcile), as: UTF8.self) + "\n"
        try appendRawLine(logA, reconcileLine)
        try appendRawLine(logB, reconcileLine)
        let agreeConflicts = try await service.getStateConflicts()
        try expect(agreeConflicts.isEmpty, "destinations should agree after an identical reconcile append")

        // Duplicate every line in dest-b's log (same event_ids). Without event_id dedupe this would
        // double the reconcile-id set and fabricate a diverged conflict against dest-a.
        let original = try String(contentsOfFile: logB, encoding: .utf8)
        try (original + original).write(toFile: logB, atomically: true, encoding: .utf8)

        let conflicts = try await service.getStateConflicts()
        try expect(conflicts.isEmpty, "duplicated log lines (same event_ids) must dedupe and not create conflicts: \(conflicts.map { $0.message })")
        let statuses = try await service.listDestinations()
        try expect(statuses.allSatisfy { $0.state == .healthy }, "both destinations should remain healthy after log duplication")
    }

    static func testReferenceTiebreakUsesMostRecentEmittedAtUTC() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "tiebreak-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-c"))
        let destinations = try await service.listDestinations()
        func canonicalRoot(_ suffix: String) throws -> String {
            try unwrap(destinations.first { $0.rootPath.hasSuffix(suffix) }?.canonicalRootPath, "canonical root for \(suffix)")
        }
        let rootA = try canonicalRoot("dest-a")
        let rootB = try canonicalRoot("dest-b")
        let rootC = try canonicalRoot("dest-c")

        // Controlled store IDs: A is lexicographically LARGER than B, so the old storeID-based
        // tiebreak would wrongly pick A as reference. The correct emitted_at_utc tiebreak must pick
        // B (its latest sync_run.end is more recent).
        try writeStoreID(rootA, "zzz-store-a")
        try writeStoreID(rootB, "aaa-store-b")
        try writeStoreID(rootC, "mmm-store-c")

        let folder = MetadataEvent(eventType: MetadataEventType.folderUpsert, eventID: "folder-event-1", hostname: "tiebreak-host", sourcePath: "/tmp/tiebreak-src", folderID: "folder-1", replicaCount: 1)
        let runA = MetadataEvent(eventType: MetadataEventType.syncRunEnd, eventID: "run-a", emittedAtUTC: "2026-01-01T00:00:00.000Z", syncRunID: "run-1", syncRunSeq: 1, hostname: "tiebreak-host", sourcePath: "/tmp/tiebreak-src", folderID: "folder-1")
        let runB = MetadataEvent(eventType: MetadataEventType.syncRunEnd, eventID: "run-b", emittedAtUTC: "2026-01-02T00:00:00.000Z", syncRunID: "run-1", syncRunSeq: 1, hostname: "tiebreak-host", sourcePath: "/tmp/tiebreak-src", folderID: "folder-1")

        // A and B tie on seq=1 with the SAME latest run id but different emitted_at_utc; C is stale
        // (no completed run). The reference chosen for C's conflict must be B (most recent emitted).
        try writeLog(rootA, [folder, runA])
        try writeLog(rootB, [folder, runB])
        try writeLog(rootC, [folder])

        let conflicts = try await service.getStateConflicts()
        let conflictC = try unwrap(conflicts.first { $0.storeID == "mmm-store-c" }, "stale destination C should have a conflict")
        try expectEqual(conflictC.referenceStoreID, "aaa-store-b", "reference must be the destination with the most recent sync_run.end emitted_at_utc (B), not the largest storeID (A)")
    }

    static func testCompactionPreservesStateAndDropsStarts() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "compact-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))

        for i in 0..<3 {
            try "v\(i)\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
            _ = try await service.startBackup(folderID: folder.folderID)
        }

        let destinations = try await service.listDestinations()
        let destA = try unwrap(destinations.first { $0.rootPath.hasSuffix("dest-a") }, "dest-a status")
        let rootA = try unwrap(destA.canonicalRootPath, "dest-a canonical root")
        let logA = rootA + "/okdisk.metadata.jsonl"
        let beforeLines = try nonEmptyLines(logA)
        let seqBefore = destA.latestSyncRunSeq
        try expect(beforeLines.contains { $0.contains("\"event_type\":\"sync_run.start\"") }, "log should contain sync_run.start before compaction")

        let statsBefore = try await service.getMetadataLogStats()
        let statA = try unwrap(statsBefore.first { $0.rootPath == rootA }, "stats for dest-a")
        try expect(statA.compactableEvents > 0, "compaction should have events to drop")
        try expect(statA.syncRunStartCount >= 3, "stats should count sync_run.start events")

        let compactID = try await service.startCompaction(.init(confirmed: true))
        let compact = await service.getOperation(compactID)
        try expectEqual(compact?.state, .succeeded, "compaction should succeed")
        try expectEqual(compact?.summary?.compactedDestinations, 2, "compaction should cover both destinations")
        try expect((compact?.summary?.metadataEventsRemoved ?? 0) > 0, "compaction should report removed events")

        let afterLines = try nonEmptyLines(logA)
        try expect(afterLines.count < beforeLines.count, "compaction should reduce the line count")
        try expect(!afterLines.contains { $0.contains("\"event_type\":\"sync_run.start\"") }, "compaction should drop all sync_run.start events")

        try expectEqual(try await service.listFolders().map(\.folderID), [folder.folderID], "folder config should survive compaction")
        let destinationsAfter = try await service.listDestinations()
        let seqAfter = try unwrap(destinationsAfter.first { $0.rootPath.hasSuffix("dest-a") }?.latestSyncRunSeq, "seq after")
        try expectEqual(seqAfter, seqBefore, "latest sync seq must be preserved by compaction")
        let postCompactConflicts = try await service.getStateConflicts()
        try expect(postCompactConflicts.isEmpty, "compaction must not create conflicts")

        try "after-compact\n".write(toFile: source + "/b.txt", atomically: true, encoding: .utf8)
        let backupID = try await service.startBackup(folderID: folder.folderID)
        try expectEqual((await service.getOperation(backupID))?.state, .succeeded, "backup should work after compaction")
        let verifyID = try await service.startVerification(.init(deep: true))
        let verifyOp = await service.getOperation(verifyID)
        try expect(verifyOp?.verifyReport?.isHealthy == true, "verify should be healthy after compaction")
    }

    static func testCompactionStatsAndRecommendation() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "stats-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        let destinations = try await service.listDestinations()
        let rootA = try unwrap(destinations.first?.canonicalRootPath, "dest-a canonical root")

        // Synthetic log: 1 folder + 300 completed runs (start + end each).
        var events: [MetadataEvent] = [
            MetadataEvent(eventType: MetadataEventType.folderUpsert, eventID: "f1", hostname: "stats-host", sourcePath: "/tmp/stats-src", folderID: "folder-1", replicaCount: 1)
        ]
        for i in 1...300 {
            events.append(MetadataEvent(eventType: MetadataEventType.syncRunStart, eventID: "start-\(i)", emittedAtUTC: "2026-01-01T00:00:00.000Z", syncRunID: "run-\(i)", syncRunSeq: i, folderID: "folder-1"))
            events.append(MetadataEvent(eventType: MetadataEventType.syncRunEnd, eventID: "end-\(i)", emittedAtUTC: "2026-01-01T00:00:01.000Z", syncRunID: "run-\(i)", syncRunSeq: i, folderID: "folder-1"))
        }
        try writeLog(rootA, events)

        let stats = try await service.getMetadataLogStats()
        let stat = try unwrap(stats.first, "stats")
        try expectEqual(stat.totalEvents, 601, "total events should count folder + 300 starts + 300 ends")
        try expectEqual(stat.syncRunStartCount, 300, "should count 300 starts")
        try expectEqual(stat.syncRunEndCount, 300, "should count 300 ends")
        // Compaction keeps the folder + the most recent 100 ends; drops 300 starts + 200 old ends.
        try expectEqual(stat.compactableEvents, 500, "compactable should be 300 starts + 200 old ends")
        try expectEqual(stat.retainedEvents, 101, "retained should be 1 folder + 100 recent ends")
        try expect(stat.recommendation == "recommended" || stat.recommendation == "strongly_recommended", "500 compactable events should recommend compaction, got \(stat.recommendation)")
    }

    static func testCompactionRequiresConfirmation() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "confirm-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        var caught: Error?
        do { _ = try await service.startCompaction(.init(confirmed: false)) } catch { caught = error }
        let error = try unwrap(caught, "compaction without confirmation should fail")
        guard case OKDiskError.compactionNotConfirmed = error else {
            throw TestFailure(message: "expected compactionNotConfirmed, got \(error)")
        }
    }

    static func testCompactionBlockedByConflicts() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "block-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2))
        _ = try await service.startBackup(folderID: folder.folderID)

        let destinations = try await service.listDestinations()
        let rootB = try unwrap(destinations.first { $0.rootPath.hasSuffix("dest-b") }?.canonicalRootPath, "dest-b canonical root")
        try removeLastLine(rootB + "/okdisk.metadata.jsonl")
        let preConflicts = try await service.getStateConflicts()
        try expect(!preConflicts.isEmpty, "removing a log line should create a conflict")

        var caught: Error?
        do { _ = try await service.startCompaction(.init(confirmed: true)) } catch { caught = error }
        let error = try unwrap(caught, "compaction should be blocked while destinations conflict")
        guard case OKDiskError.conflictsBlocked = error else {
            throw TestFailure(message: "expected conflictsBlocked, got \(error)")
        }
    }

    static func testDanglingStartReportedAndCompactedAway() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "dangling-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        _ = try await service.startBackup(folderID: folder.folderID)

        // Fault right after sync_run.start to leave a dangling start (no matching end).
        var caught: Error?
        do { _ = try await service.startBackup(.init(folderID: folder.folderID, fault: .afterSyncStart)) } catch { caught = error }
        try expect(caught != nil, "faulted backup should fail")

        let destinations = try await service.listDestinations()
        let rootA = try unwrap(destinations.first?.canonicalRootPath, "dest-a canonical root")
        let stat = try unwrap((try await service.getMetadataLogStats()).first, "stats")
        try expect(stat.danglingSyncRunStarts >= 1, "stats should report at least one dangling sync_run.start")

        let compactID = try await service.startCompaction(.init(confirmed: true))
        try expectEqual((await service.getOperation(compactID))?.state, .succeeded, "compaction should succeed")
        let lines = try nonEmptyLines(rootA + "/okdisk.metadata.jsonl")
        try expect(!lines.contains { $0.contains("\"event_type\":\"sync_run.start\"") }, "compaction should remove the dangling sync_run.start")
        try expectEqual((try await service.getMetadataLogStats()).first?.danglingSyncRunStarts, 0, "no dangling starts should remain after compaction")
        let danglingConflicts = try await service.getStateConflicts()
        try expect(danglingConflicts.isEmpty, "compacting a dangling start must not create conflicts")
    }

    // MARK: - Helpers

    static func nonEmptyLines(_ path: String) throws -> [String] {
        try String(contentsOfFile: path, encoding: .utf8)
            .split(separator: "\n", omittingEmptySubsequences: false)
            .map(String.init)
            .filter { !$0.isEmpty }
    }

    static func removeLastLine(_ path: String) throws {
        var lines = try String(contentsOfFile: path, encoding: .utf8)
            .split(separator: "\n", omittingEmptySubsequences: false)
            .map(String.init)
        while lines.last == "" { lines.removeLast() }
        guard !lines.isEmpty else { return }
        lines.removeLast()
        try (lines.joined(separator: "\n") + "\n").write(toFile: path, atomically: true, encoding: .utf8)
    }

    static func appendRawLine(_ path: String, _ line: String) throws {
        let handle = try FileHandle(forWritingTo: URL(fileURLWithPath: path))
        try handle.seekToEnd()
        try handle.write(contentsOf: Data(line.utf8))
        try handle.close()
    }

    static func writeLog(_ root: String, _ events: [MetadataEvent]) throws {
        let encoder = JSONEncoder()
        var text = ""
        for event in events {
            text += String(decoding: try encoder.encode(event), as: UTF8.self) + "\n"
        }
        try text.write(toFile: root + "/okdisk.metadata.jsonl", atomically: true, encoding: .utf8)
    }

    static func writeStoreID(_ root: String, _ storeID: String) throws {
        let json = "{\"schema_version\":1,\"store_id\":\"\(storeID)\",\"created_at_utc\":\"2026-01-01T00:00:00.000Z\",\"created_by_hostname\":\"tiebreak-host\",\"app\":\"OKDisk\"}"
        try json.write(toFile: root + "/okdisk.store.json", atomically: true, encoding: .utf8)
    }

    static func makeTempRoot() throws -> String {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("okdisk-core-tests-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        TestContext.currentTestRoot = url.path
        return url.path
    }

    static func testProgressReporterMonotonic() async throws {
        let reporter = ProgressReporter(operationID: "op-1", kind: .backup)
        reporter.setPhase("Scanning")
        reporter.setTotals(files: 4, bytes: 1000)

        var last = reporter.snapshot()
        try expectEqual(last.fraction, 0.0, "progress should start at 0%")

        let steps: [(String, Int64)] = [("a.mp3", 100), ("b.mp3", 200), ("c.mp3", 300), ("d.mp3", 400)]
        for (name, bytes) in steps {
            reporter.advanceFile(name, bytes: bytes)
            let snap = reporter.snapshot()
            try expect(snap.filesProcessed >= last.filesProcessed, "filesProcessed must not decrease")
            try expect(snap.bytesProcessed >= last.bytesProcessed, "bytesProcessed must not decrease")
            try expectEqual(snap.currentFile, name, "currentFile should track the latest file")
            last = snap
        }

        let final = reporter.snapshot()
        try expectEqual(final.filesProcessed, final.totalFiles, "every file should be processed")
        try expectEqual(final.bytesProcessed, final.totalBytes, "every byte should be processed")
        try expectEqual(final.fraction, 1.0, "progress should reach 100%")
        try expectEqual(final.operationID, "op-1", "progress should carry its operation id")

        // With no totals the fraction is indeterminate rather than a divide-by-zero crash.
        let empty = ProgressReporter()
        try expect(empty.snapshot().fraction == nil, "fraction should be nil without totals")
    }
}

func unwrap<T>(_ value: T?, _ message: String) throws -> T {
    guard let value else { throw TestFailure(message: message) }
    return value
}
