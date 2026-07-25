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
            ("source/destination overlap is rejected in both directions", testSourceDestinationOverlapRejected)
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

    static func makeTempRoot() throws -> String {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("okdisk-core-tests-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        TestContext.currentTestRoot = url.path
        return url.path
    }
}

func unwrap<T>(_ value: T?, _ message: String) throws -> T {
    guard let value else { throw TestFailure(message: message) }
    return value
}
