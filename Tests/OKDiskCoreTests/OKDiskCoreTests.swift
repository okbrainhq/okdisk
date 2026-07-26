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

func unwrap<T>(_ value: T?, _ message: String) throws -> T {
    guard let value else { throw TestFailure(message: message) }
    return value
}

/// Tracks the temp root of the currently running test so the runner can print and preserve it on
/// failure (per .agent/design/testing-strategy.md debugging requirement).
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
            ("folder remove hides the folder and persists across restart", testFolderRemovePersists),
            ("local store serves destinations and folders, not the retired config file", testLocalStoreServesConfig),
            ("verify (deep backup) cleans stale excluded files from a replica", testVerifyCleansStaleExcludedFiles),
            ("exclusion patterns match basename at depth and directory prefixes", testExclusionPatternMatching),
            ("top-level data/ and tmp/ folders are backed up (data-loss regression)", testTopLevelDataAndTmpAreBackedUp),
            ("OKDisk-internal top-level names are still skipped", testOKDiskInternalTopLevelNamesStillSkipped),
            ("source/destination overlap is rejected in both directions", testSourceDestinationOverlapRejected),
            ("file lock is exclusive across holders", testFileLockIsExclusive),
            ("operations create a .okdisk.lock at the destination root", testLockFileCreatedDuringOperations),
            ("progress reporter advances monotonically to a complete fraction", testProgressReporterMonotonic),
            ("backup schedule Codable round-trips and uses documented keys", testScheduleCodableRoundTrip),
            ("backup schedule isDue handles interval/daily/disabled and catch-up", testScheduleIsDueLogic),
            ("backup schedule nextFireDate computes interval and daily fires", testScheduleNextFireDate),
            ("backup schedule validation rejects invalid cadences", testScheduleValidation),
            ("backup schedule human description is readable", testScheduleHumanDescription),
            ("addFolder rejects an invalid schedule", testAddFolderRejectsInvalidSchedule),
            ("folder schedule persists across restart via the local DB", testSchedulePersistsAcrossRestart),
            ("updateFolder sets, preserves, and disables the schedule", testUpdateFolderSchedule),
            ("folder schedule info reports the last backup time", testFolderScheduleInfoReportsLastBackup),
            ("scheduler tick triggers a backup for a due folder", testSchedulerTickTriggersDueBackup),
            ("scheduler tick skips a folder that is not yet due", testSchedulerTickSkipsFolderNotDue),
            ("scheduler ignores folders with a disabled schedule", testSchedulerIgnoresDisabledSchedule),
            ("scheduler catches up when the clock advances past the interval", testSchedulerCatchUpWithAdvancedClock),
            ("daily schedule fires at 11:47 when the 11:46 run has not happened (catch-up regression)", testDailyScheduleCatchUp),
            ("schedule log store records and reads entries newest-first", testScheduleLogStoreRoundTrip),
            ("schedule log store persists entries across reopen", testScheduleLogStorePersistsAcrossReopen),
            ("schedule log store recovers from a corrupt database file", testScheduleLogStoreRecoversFromCorruption),
            ("schedule log store bounds history per folder", testScheduleLogStorePrunesPerFolder),
            ("scheduler logs a succeeded scheduled backup", testSchedulerLogsSucceededOutcome),
            ("scheduler logs a failed scheduled backup", testSchedulerLogsFailedOutcome),
            ("scheduler idle delay tracks the interval remainder and refresh cap", testSchedulerIdleDelayInterval),
            ("scheduler idle delay ignores disabled folders and sleeps the refresh interval", testSchedulerIdleDelayDisabled),
            ("scheduler idle delay sleeps until the daily fire time", testSchedulerIdleDelayDaily),
            ("scheduler run cycle sleeps and skips a folder that is not due", testSchedulerRunCycleSkipsNotDue),
            ("scheduler run cycle fires a due folder then sleeps without re-firing", testSchedulerRunCycleFiresThenSleeps),
            ("scheduler run cycle retries a failing due folder on the short cadence, not a spin", testSchedulerRunCycleFailedDueUsesShortCadence)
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

        let idViaReal = okdiskFolderID(hostname: "host", sourcePath: realSource)
        let idViaLink = okdiskFolderID(hostname: "host", sourcePath: symlinkSource)
        try expectEqual(idViaLink, idViaReal, "folder ID must canonicalize symlinks")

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

        let dotID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "./a.txt"))
        let dotOutput = try unwrap((await service.getOperation(dotID))?.summary?.outputPath, "dot-segment restore should return output path")
        try expect(FileManager.default.fileExists(atPath: dotOutput + "/a.txt"), "./a.txt should restore a.txt")

        try await expectThrows("restore should reject any '..' component, even non-escaping") {
            _ = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "nested/../a.txt"))
        }

        let backslashID = try await service.startRestore(.init(folderID: folder.folderID, destinationPath: root + "/restore", scope: .singleFile, relativePath: "nested\\b.txt"))
        let backslashOutput = try unwrap((await service.getOperation(backslashID))?.summary?.outputPath, "backslash restore should return output path")
        try expect(FileManager.default.fileExists(atPath: backslashOutput + "/nested/b.txt"), "nested\\b.txt should restore nested/b.txt")
    }

    static func testFolderRemovePersists() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        try expectEqual(try await service.listFolders().map(\.folderID), [folder.folderID], "folder should be listed after add")

        try await service.removeFolder(folderID: folder.folderID)
        try expectEqual(try await service.listFolders().count, 0, "removed folder should not be listed")

        // A fresh service reading the same local database must also see the folder as removed.
        let replayed = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        try expectEqual(try await replayed.listFolders().count, 0, "removed folder should stay removed across restart")
    }

    static func testLocalStoreServesConfig() async throws {
        let root = try makeTempRoot()
        let configPath = root + "/config/destinations.json"
        let service = OKDiskService(configPath: configPath, hostname: "core-host", environment: .test)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))
        try await expectThrows("duplicate destination should be rejected") {
            _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        }
        try expectEqual(try await service.listDestinations().count, 2, "both destinations should be served from the local DB")

        // The retired destinations.json must not be created anymore.
        try expect(!FileManager.default.fileExists(atPath: configPath), "the retired destinations.json should not be written")
    }

    static func testVerifyCleansStaleExcludedFiles() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello".write(toFile: source + "/keep.txt", atomically: true, encoding: .utf8)

        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, excludedPatterns: [".DS_Store", ".okdisk/**"]))
        _ = try await service.startBackup(folderID: folder.folderID)

        // Inject an excluded file directly into the replica tree (simulating a stale .DS_Store).
        let treeRoot = okdiskCanonicalExistingPath(root + "/dest") + "/data/hosts/core-host/\(folder.folderID)/tree"
        try "stale".write(toFile: treeRoot + "/.DS_Store", atomically: true, encoding: .utf8)

        // Verify is a deep backup: it deletes the stale file that is absent from the source snapshot.
        let verifyID = try await service.startVerification(.init(folderID: folder.folderID))
        let verify = await service.getOperation(verifyID)
        try expectEqual(verify?.state, .succeeded, "verify should succeed")
        try expect((verify?.summary?.filesDeleted ?? 0) >= 1, "verify should delete the stale excluded file")
        try expect(!FileManager.default.fileExists(atPath: treeRoot + "/.DS_Store"), "stale excluded file should be gone after verify")
        try expect(FileManager.default.fileExists(atPath: treeRoot + "/keep.txt"), "real content should remain")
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
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, excludedPatterns: [".DS_Store", ".okdisk/**", "ignore.tmp", "build/**", "KEEP.TXT"]))
        _ = try await service.startBackup(folderID: folder.folderID)

        let treeRoot = okdiskCanonicalExistingPath(root + "/dest") + "/data/hosts/core-host/\(folder.folderID)/tree"
        try expect(FileManager.default.fileExists(atPath: treeRoot + "/keep.txt"), "non-matching-case pattern should NOT exclude keep.txt (matcher is case-sensitive)")
        try expect(!FileManager.default.fileExists(atPath: treeRoot + "/sub/ignore.tmp"), "basename pattern should exclude file at any depth")
        try expect(!FileManager.default.fileExists(atPath: treeRoot + "/build/output.bin"), "dir/** pattern should exclude directory contents")
    }

    static func testTopLevelDataAndTmpAreBackedUp() async throws {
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

        let verifyID = try await service.startVerification(.init())
        let verify = await service.getOperation(verifyID)
        try expectEqual(verify?.summary?.filesMirrored ?? -1, 0, "deep verify should change nothing when source and replica agree")
    }

    static func testOKDiskInternalTopLevelNamesStillSkipped() async throws {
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
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "core-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source + "/sub", withIntermediateDirectories: true)

        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        try await expectThrows("source equal to a destination root should be rejected") {
            _ = try await service.addFolder(.init(sourcePath: root + "/dest", replicaCount: 1))
        }
        try await expectThrows("source inside a destination root should be rejected") {
            _ = try await service.addFolder(.init(sourcePath: root + "/dest/data", replicaCount: 1))
        }
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        try expect(!folder.folderID.isEmpty, "sibling source should be accepted")
        try await expectThrows("destination inside a source folder should be rejected") {
            _ = try await service.attachDestination(.init(rootPath: source + "/nested-dest"))
        }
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

        let empty = ProgressReporter()
        try expect(empty.snapshot().fraction == nil, "fraction should be nil without totals")
    }

    // MARK: - Scheduled backup tests

    static func testScheduleCodableRoundTrip() async throws {
        let schedules: [BackupSchedule] = [
            .disabled,
            .interval(minutes: 5),
            .interval(minutes: 180),
            .daily(hour: 22, minute: 0),
            .daily(hour: 0, minute: 30)
        ]
        let encoder = JSONEncoder()
        let decoder = JSONDecoder()
        for schedule in schedules {
            let decoded = try decoder.decode(BackupSchedule.self, from: try encoder.encode(schedule))
            try expectEqual(decoded, schedule, "schedule should round-trip through JSON")
        }
        let intervalJSON = String(decoding: try encoder.encode(BackupSchedule.interval(minutes: 180)), as: UTF8.self)
        try expect(intervalJSON.contains("\"kind\":\"interval\""), "interval should encode its kind")
        try expect(intervalJSON.contains("\"interval_minutes\":180"), "interval should encode interval_minutes")
        let dailyJSON = String(decoding: try encoder.encode(BackupSchedule.daily(hour: 22, minute: 0)), as: UTF8.self)
        try expect(dailyJSON.contains("\"kind\":\"daily\""), "daily should encode its kind")
        try expect(dailyJSON.contains("\"hour\":22"), "daily should encode hour")
        try expect(dailyJSON.contains("\"minute\":0"), "daily should encode minute")
    }

    static func testScheduleIsDueLogic() async throws {
        let calendar = utcCalendar
        let now = fixedDate(2026, 7, 25, 12, 0, 0)

        try expect(!BackupSchedule.disabled.isDue(now: now, lastBackup: nil, calendar: calendar), "disabled should never be due")
        try expect(!BackupSchedule.disabled.isDue(now: now, lastBackup: fixedDate(2020, 1, 1), calendar: calendar), "disabled should never be due even with an old backup")

        try expect(BackupSchedule.interval(minutes: 60).isDue(now: now, lastBackup: nil, calendar: calendar), "interval with no backup should be due immediately")
        try expect(!BackupSchedule.interval(minutes: 60).isDue(now: now, lastBackup: fixedDate(2026, 7, 25, 11, 30, 0), calendar: calendar), "interval should not be due before the interval elapses")
        try expect(BackupSchedule.interval(minutes: 60).isDue(now: now, lastBackup: fixedDate(2026, 7, 25, 11, 0, 0), calendar: calendar), "interval should be due exactly one interval later")
        try expect(BackupSchedule.interval(minutes: 5).isDue(now: now, lastBackup: fixedDate(2026, 7, 25, 9, 0, 0), calendar: calendar), "interval should catch up when overdue")

        let dailyAt14 = BackupSchedule.daily(hour: 14, minute: 0)
        try expect(!dailyAt14.isDue(now: now, lastBackup: nil, calendar: calendar), "daily should not be due before today's fire time")

        let dailyAt10 = BackupSchedule.daily(hour: 10, minute: 0)
        try expect(dailyAt10.isDue(now: now, lastBackup: nil, calendar: calendar), "daily should be due after today's fire time with no backup")
        try expect(!dailyAt10.isDue(now: now, lastBackup: fixedDate(2026, 7, 25, 10, 5, 0), calendar: calendar), "daily should not be due again after today's backup")
        try expect(dailyAt10.isDue(now: now, lastBackup: fixedDate(2026, 7, 24, 10, 5, 0), calendar: calendar), "daily should catch up if the last backup was yesterday")

        let atNoon = BackupSchedule.daily(hour: 12, minute: 0)
        try expect(atNoon.isDue(now: now, lastBackup: fixedDate(2026, 7, 24, 12, 0, 0), calendar: calendar), "daily should be due exactly at the fire time")
    }

    static func testScheduleNextFireDate() async throws {
        let calendar = utcCalendar
        let now = fixedDate(2026, 7, 25, 12, 0, 0)

        try expectEqual(BackupSchedule.disabled.nextFireDate(after: now, calendar: calendar), nil, "disabled has no next fire")
        try expectDate(BackupSchedule.interval(minutes: 90).nextFireDate(after: now, calendar: calendar), fixedDate(2026, 7, 25, 13, 30, 0), "interval next fire should be reference + interval")
        try expectDate(BackupSchedule.daily(hour: 22, minute: 0).nextFireDate(after: now, calendar: calendar), fixedDate(2026, 7, 25, 22, 0, 0), "daily next fire should be later today")
        try expectDate(BackupSchedule.daily(hour: 10, minute: 0).nextFireDate(after: now, calendar: calendar), fixedDate(2026, 7, 26, 10, 0, 0), "daily next fire should be tomorrow when today's time passed")
        try expectDate(BackupSchedule.daily(hour: 12, minute: 0).nextFireDate(after: now, calendar: calendar), fixedDate(2026, 7, 25, 12, 0, 0), "daily next fire at exactly now should be today")
    }

    static func testScheduleValidation() async throws {
        try expectEqual(BackupSchedule.disabled.validationError, nil, "disabled is valid")
        try expectEqual(BackupSchedule.interval(minutes: 1).validationError, nil, "1-minute interval is valid")
        try expectEqual(BackupSchedule.interval(minutes: 180).validationError, nil, "180-minute interval is valid")
        try expect(BackupSchedule.interval(minutes: 0).validationError != nil, "0-minute interval is invalid")
        try expect(BackupSchedule.interval(minutes: -5).validationError != nil, "negative interval is invalid")
        try expectEqual(BackupSchedule.daily(hour: 0, minute: 0).validationError, nil, "midnight daily is valid")
        try expectEqual(BackupSchedule.daily(hour: 23, minute: 59).validationError, nil, "23:59 daily is valid")
        try expect(BackupSchedule.daily(hour: 24, minute: 0).validationError != nil, "hour 24 is invalid")
        try expect(BackupSchedule.daily(hour: -1, minute: 0).validationError != nil, "hour -1 is invalid")
        try expect(BackupSchedule.daily(hour: 10, minute: 60).validationError != nil, "minute 60 is invalid")
    }

    static func testScheduleHumanDescription() async throws {
        try expectEqual(BackupSchedule.disabled.humanDescription, "Off", "disabled description")
        try expectEqual(BackupSchedule.interval(minutes: 5).humanDescription, "Every 5 minutes", "5-minute description")
        try expectEqual(BackupSchedule.interval(minutes: 1).humanDescription, "Every 1 minute", "1-minute description")
        try expectEqual(BackupSchedule.interval(minutes: 180).humanDescription, "Every 3 hours", "3-hour description")
        try expectEqual(BackupSchedule.interval(minutes: 60).humanDescription, "Every 1 hour", "1-hour description")
        try expectEqual(BackupSchedule.interval(minutes: 90).humanDescription, "Every 90 minutes", "90-minute description")
        try expectEqual(BackupSchedule.daily(hour: 22, minute: 0).humanDescription, "Daily at 22:00", "daily description")
        try expectEqual(BackupSchedule.daily(hour: 9, minute: 5).humanDescription, "Daily at 09:05", "daily description should be zero-padded")
    }

    static func testAddFolderRejectsInvalidSchedule() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "sched-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))

        try await expectThrows("addFolder should reject a zero-minute interval") {
            _ = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 0)))
        }
        try await expectThrows("addFolder should reject an invalid daily hour") {
            _ = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .daily(hour: 99, minute: 0)))
        }
    }

    static func testSchedulePersistsAcrossRestart() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "persist-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-b"))

        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 2, schedule: .daily(hour: 22, minute: 30)))
        try expectEqual(folder.schedule, .daily(hour: 22, minute: 30), "added folder should carry its schedule")
        try expectEqual(try await service.listFolders().first?.schedule, .daily(hour: 22, minute: 30), "listed folder should carry its schedule")

        // The schedule is stored in the local DB and survives a restart.
        let replayed = OKDiskService(configPath: root + "/config/destinations.json", hostname: "persist-host", environment: .test)
        try expectEqual(try await replayed.listFolders().first?.schedule, .daily(hour: 22, minute: 30), "schedule should survive restart via the local DB")
    }

    static func testUpdateFolderSchedule() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "update-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))
        try expectEqual(folder.schedule, .disabled, "folder should default to a disabled schedule")

        let updated = try await service.updateFolder(.init(folderID: folder.folderID, schedule: .interval(minutes: 180)))
        try expectEqual(updated.schedule, .interval(minutes: 180), "updateFolder should set the schedule")
        try expectEqual(try await service.listFolders().first?.schedule, .interval(minutes: 180), "updated schedule should be listed")

        let updatedReplica = try await service.updateFolder(.init(folderID: folder.folderID, replicaCount: 1))
        try expectEqual(updatedReplica.schedule, .interval(minutes: 180), "updating replicas should preserve the schedule")

        let disabled = try await service.updateFolder(.init(folderID: folder.folderID, schedule: .disabled))
        try expectEqual(disabled.schedule, .disabled, "updateFolder should be able to disable the schedule")

        try await expectThrows("updateFolder should reject an invalid schedule") {
            _ = try await service.updateFolder(.init(folderID: folder.folderID, schedule: .interval(minutes: 0)))
        }
    }

    static func testFolderScheduleInfoReportsLastBackup() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "info-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 60)))

        let beforeInfo = try await service.getFolderScheduleInfo().first { $0.folderID == folder.folderID }
        try expectEqual(beforeInfo?.schedule, .interval(minutes: 60), "schedule info should carry the schedule")
        try expectEqual(beforeInfo?.lastBackupAtUTC, nil, "last backup should be nil before any backup")

        _ = try await service.startBackup(folderID: folder.folderID)

        let afterInfo = try await service.getFolderScheduleInfo().first { $0.folderID == folder.folderID }
        let lastString = try unwrap(afterInfo?.lastBackupAtUTC, "last backup time should be set after a backup")
        let lastDate = try unwrap(okdiskParseUTC(lastString), "last backup time should parse")
        try expect(abs(lastDate.timeIntervalSince(Date())) < 120, "last backup time should be recent")
    }

    static func testSchedulerTickTriggersDueBackup() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "scheduler-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 5)))

        let scheduler = BackupScheduler(service: service)
        await scheduler.tick()

        let info = try await service.getFolderScheduleInfo().first { $0.folderID == folder.folderID }
        try expect(info?.lastBackupAtUTC != nil, "scheduler tick should trigger a backup for a due folder")
        let tree = okdiskTreeRoot(destinationRoot: root + "/dest", hostname: folder.hostname, folderID: folder.folderID)
        try expect(FileManager.default.fileExists(atPath: tree + "/a.txt"), "scheduled backup should mirror files into the tree")
    }

    static func testSchedulerTickSkipsFolderNotDue() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "scheduler-skip-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 60)))

        _ = try await service.startBackup(folderID: folder.folderID)
        let before = try await lastBackup(service, folder.folderID)

        let scheduler = BackupScheduler(service: service)
        await scheduler.tick()

        let after = try await lastBackup(service, folder.folderID)
        try expectEqual(after, before, "scheduler tick should not back up a folder that is not yet due")
    }

    static func testSchedulerIgnoresDisabledSchedule() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "scheduler-disabled-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1))

        let scheduler = BackupScheduler(service: service)
        await scheduler.tick()

        let info = try await service.getFolderScheduleInfo().first { $0.folderID == folder.folderID }
        try expectEqual(info?.lastBackupAtUTC, nil, "scheduler should not back up a folder with a disabled schedule")
    }

    static func testSchedulerCatchUpWithAdvancedClock() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "scheduler-catchup-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 5)))

        _ = try await service.startBackup(folderID: folder.folderID)
        let before = try await lastBackup(service, folder.folderID)

        let nowScheduler = BackupScheduler(service: service)
        await nowScheduler.tick()
        let mid = try await lastBackup(service, folder.folderID)
        try expectEqual(mid, before, "should not be due immediately after a backup")

        let future = Date().addingTimeInterval(10 * 60)
        let futureScheduler = BackupScheduler(service: service, clock: { future })
        await futureScheduler.tick()
        let after = try await lastBackup(service, folder.folderID)
        try expect(after != before, "advancing the clock past the interval should trigger a catch-up backup")
    }

    static func testDailyScheduleCatchUp() async throws {
        let cal = utcCalendar
        func date(_ year: Int, _ month: Int, _ day: Int, _ hour: Int, _ minute: Int) -> Date {
            cal.date(from: DateComponents(year: year, month: month, day: day, hour: hour, minute: minute, second: 0))!
        }
        let schedule = BackupSchedule.daily(hour: 11, minute: 46)
        let yesterdayFire = date(2026, 7, 24, 11, 46)
        let todayFire = date(2026, 7, 25, 11, 46)

        try expect(
            schedule.isDue(now: date(2026, 7, 25, 11, 47), lastBackup: yesterdayFire, calendar: cal),
            "daily 11:46 schedule must be due at 11:47 when today's run has not happened yet"
        )
        try expect(
            schedule.isDue(now: date(2026, 7, 25, 11, 47), lastBackup: nil, calendar: cal),
            "daily 11:46 schedule with no prior backup must be due once past 11:46"
        )
        try expect(
            !schedule.isDue(now: date(2026, 7, 25, 11, 45), lastBackup: yesterdayFire, calendar: cal),
            "daily 11:46 schedule must not be due before 11:46"
        )
        try expect(
            !schedule.isDue(now: date(2026, 7, 25, 11, 47), lastBackup: todayFire, calendar: cal),
            "daily 11:46 schedule must not fire twice on the same day"
        )
    }

    static func testScheduleLogStoreRoundTrip() async throws {
        let root = try makeTempRoot()
        let store = ScheduleLogStore(dbPath: root + "/config/schedule_log.sqlite")
        let available = await store.isAvailable
        try expect(available, "store should open a fresh database")

        let id1 = await store.record(ScheduleLogEntry(
            folderID: "f1", sourcePath: "/src/f1", scheduleDescription: "Every 5 minutes",
            triggeredAtUTC: "2026-07-25T10:00:00.000Z", finishedAtUTC: "2026-07-25T10:00:05.000Z",
            status: .succeeded, operationID: "op-1", filesMirrored: 3, bytesMirrored: 300, message: "ok"
        ))
        let id2 = await store.record(ScheduleLogEntry(
            folderID: "f1", sourcePath: "/src/f1", scheduleDescription: "Every 5 minutes",
            triggeredAtUTC: "2026-07-25T10:05:00.000Z", finishedAtUTC: "2026-07-25T10:05:04.000Z",
            status: .failed, operationID: nil, filesMirrored: 0, bytesMirrored: 0, message: "destination offline"
        ))
        try expect(id1 != nil && id2 != nil, "records should return row ids")

        let entries = await store.recentEntries(folderID: "f1")
        try expectEqual(entries.count, 2, "both entries should be read back")
        let newest = try unwrap(entries.first, "newest entry")
        try expectEqual(newest.status, .failed, "newest entry should be first")
        try expectEqual(newest.message, "destination offline", "message should round-trip")
        let oldest = try unwrap(entries.last, "oldest entry")
        try expectEqual(oldest.filesMirrored, 3, "filesMirrored should round-trip")
        try expectEqual(oldest.bytesMirrored, 300, "bytesMirrored should round-trip")
        try expectEqual(oldest.operationID, "op-1", "operationID should round-trip")
        try expectEqual(oldest.scheduleDescription, "Every 5 minutes", "schedule description should round-trip")
    }

    static func testScheduleLogStorePersistsAcrossReopen() async throws {
        let root = try makeTempRoot()
        let dbPath = root + "/config/schedule_log.sqlite"
        let store1 = ScheduleLogStore(dbPath: dbPath)
        await store1.record(ScheduleLogEntry(
            folderID: "f1", sourcePath: "/src", scheduleDescription: "Daily at 22:00",
            triggeredAtUTC: "2026-07-25T22:00:00.000Z", finishedAtUTC: "2026-07-25T22:00:10.000Z",
            status: .succeeded, filesMirrored: 7, bytesMirrored: 700
        ))

        let store2 = ScheduleLogStore(dbPath: dbPath)
        let entries = await store2.recentEntries(folderID: "f1")
        try expectEqual(entries.count, 1, "entry should persist across reopen")
        try expectEqual(entries.first?.filesMirrored, 7, "persisted entry should keep its data")
        try expectEqual(entries.first?.status, .succeeded, "persisted entry should keep its status")
    }

    static func testScheduleLogStoreRecoversFromCorruption() async throws {
        let root = try makeTempRoot()
        let dbPath = root + "/config/schedule_log.sqlite"
        try FileManager.default.createDirectory(atPath: root + "/config", withIntermediateDirectories: true)
        try Data("this is not a sqlite database at all".utf8).write(to: URL(fileURLWithPath: dbPath))

        let store = ScheduleLogStore(dbPath: dbPath)
        let healed = await store.isAvailable
        try expect(healed, "store should heal a corrupt database and become available")
        let before = await store.recentEntries()
        try expect(before.isEmpty, "a healed database should start empty")

        await store.record(ScheduleLogEntry(
            folderID: "f1", sourcePath: "/src", scheduleDescription: "Every 5 minutes",
            triggeredAtUTC: "2026-07-25T10:00:00.000Z", status: .succeeded
        ))
        let after = await store.recentEntries()
        try expectEqual(after.count, 1, "store should accept writes after healing")
    }

    static func testScheduleLogStorePrunesPerFolder() async throws {
        let root = try makeTempRoot()
        let store = ScheduleLogStore(dbPath: root + "/config/schedule_log.sqlite", keepPerFolder: 10)
        for i in 0..<25 {
            await store.record(ScheduleLogEntry(
                folderID: "f1", sourcePath: "/src", scheduleDescription: "Every 5 minutes",
                triggeredAtUTC: "2026-07-25T10:\(String(format: "%02d", i)):00.000Z",
                status: .succeeded, filesMirrored: i
            ))
        }
        let entries = await store.recentEntries(folderID: "f1", limit: 100)
        try expectEqual(entries.count, 10, "history should be bounded to keepPerFolder per folder")
        try expectEqual(entries.first?.filesMirrored, 24, "newest entry should be retained after pruning")
    }

    static func testSchedulerLogsSucceededOutcome() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "sched-log-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 5)))

        let store = ScheduleLogStore(dbPath: root + "/config/schedule_log.sqlite")
        let scheduler = BackupScheduler(service: service, logStore: store)
        await scheduler.tick()

        let entries = await store.recentEntries(folderID: folder.folderID)
        try expectEqual(entries.count, 1, "one scheduled backup should be logged")
        let entry = try unwrap(entries.first, "log entry")
        try expectEqual(entry.status, .succeeded, "a completed scheduled backup should be logged as succeeded")
        try expect(entry.filesMirrored >= 1, "logged entry should report mirrored files")
        try expect(entry.operationID != nil, "logged entry should reference the operation")
        try expect(entry.finishedAtUTC != nil, "logged entry should have a finish time")
        try expectEqual(entry.scheduleDescription, "Every 5 minutes", "logged entry should carry the schedule label")
    }

    static func testSchedulerLogsFailedOutcome() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "sched-fail-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 5)))

        // Remove every destination so the due folder's backup fails preflight (noDestinations).
        try await service.removeDestination(rootPath: root + "/dest-a")

        let store = ScheduleLogStore(dbPath: root + "/config/schedule_log.sqlite")
        let scheduler = BackupScheduler(service: service, logStore: store)
        await scheduler.tick()

        let entries = await store.recentEntries(folderID: folder.folderID)
        try expectEqual(entries.count, 1, "the failed scheduled backup should be logged")
        let entry = try unwrap(entries.first, "log entry")
        try expectEqual(entry.status, .failed, "an impossible backup should be logged as failed")
        try expect(!(entry.message ?? "").isEmpty, "failed entry should carry an error message")
    }

    // MARK: - Time-driven scheduler (idle CPU) tests

    static func testSchedulerIdleDelayInterval() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "idle-interval-host", environment: .test)
        let now = fixedDate(2026, 7, 26, 12, 0, 0)

        let uncapped = BackupScheduler(service: service, refreshInterval: 100_000, calendar: utcCalendar, clock: { now })
        let info = FolderScheduleInfo(
            folderID: "f", sourcePath: "/src", schedule: .interval(minutes: 60),
            lastBackupAtUTC: okdiskUTCString(from: now.addingTimeInterval(-600))
        )
        let delay = uncapped.idleDelay(now: now, infos: [info])
        try expect(abs(delay - 3000) < 2, "idle delay should be the ~3000s interval remainder, got \(delay)")

        let capped = BackupScheduler(service: service, refreshInterval: 300, calendar: utcCalendar, clock: { now })
        let cappedDelay = capped.idleDelay(now: now, infos: [info])
        try expect(abs(cappedDelay - 300) < 2, "idle delay should be capped at the refresh interval, got \(cappedDelay)")
    }

    static func testSchedulerIdleDelayDisabled() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "idle-disabled-host", environment: .test)
        let now = fixedDate(2026, 7, 26, 12, 0, 0)
        let scheduler = BackupScheduler(service: service, refreshInterval: 300, calendar: utcCalendar, clock: { now })

        let infos = [
            FolderScheduleInfo(folderID: "a", sourcePath: "/a", schedule: .disabled, lastBackupAtUTC: nil),
            FolderScheduleInfo(folderID: "b", sourcePath: "/b", schedule: .disabled, lastBackupAtUTC: okdiskUTCString(from: now))
        ]
        let delay = scheduler.idleDelay(now: now, infos: infos)
        try expect(abs(delay - 300) < 2, "disabled-only folders should sleep the full refresh interval, got \(delay)")
    }

    static func testSchedulerIdleDelayDaily() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "idle-daily-host", environment: .test)
        let now = fixedDate(2026, 7, 26, 8, 0, 0)
        let scheduler = BackupScheduler(service: service, refreshInterval: 100_000, calendar: utcCalendar, clock: { now })

        let info = FolderScheduleInfo(folderID: "f", sourcePath: "/src", schedule: .daily(hour: 11, minute: 46), lastBackupAtUTC: nil)
        let delay = scheduler.idleDelay(now: now, infos: [info])
        try expect(abs(delay - 13_560) < 2, "idle delay should be the ~13560s until the daily fire, got \(delay)")
    }

    static func testSchedulerRunCycleSkipsNotDue() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "cycle-skip-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 60)))

        _ = try await service.startBackup(folderID: folder.folderID)
        let before = try await lastBackup(service, folder.folderID)

        let scheduler = BackupScheduler(service: service, tickInterval: 30, refreshInterval: 300)
        let delayNanos = await scheduler.runCycle()

        let delay = TimeInterval(delayNanos) / 1_000_000_000
        try expect(delay > 100, "an idle cycle should sleep well past the short tick, got \(delay)s")
        let after = try await lastBackup(service, folder.folderID)
        try expectEqual(after, before, "an idle cycle must not run a backup")
    }

    static func testSchedulerRunCycleFiresThenSleeps() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "cycle-fire-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 5)))

        let scheduler = BackupScheduler(service: service, tickInterval: 30, refreshInterval: 300)

        let firstNanos = await scheduler.runCycle()
        let firstDelay = TimeInterval(firstNanos) / 1_000_000_000
        try expect(abs(firstDelay - 30) < 2, "a due cycle should re-check on the short tick, got \(firstDelay)s")
        let info = try await service.getFolderScheduleInfo().first { $0.folderID == folder.folderID }
        try expect(info?.lastBackupAtUTC != nil, "the due cycle should trigger a backup")
        let afterFire = try await lastBackup(service, folder.folderID)

        let secondNanos = await scheduler.runCycle()
        let secondDelay = TimeInterval(secondNanos) / 1_000_000_000
        try expect(secondDelay > 100, "after firing, the next cycle should sleep, got \(secondDelay)s")
        let afterSleep = try await lastBackup(service, folder.folderID)
        try expectEqual(afterSleep, afterFire, "the post-fire cycle must not re-run the backup")
    }

    static func testSchedulerRunCycleFailedDueUsesShortCadence() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "cycle-fail-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        _ = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 5)))

        // Remove every destination so the due folder stays due but its backup fails preflight each time.
        try await service.removeDestination(rootPath: root + "/dest-a")

        let scheduler = BackupScheduler(service: service, tickInterval: 30, refreshInterval: 300)
        let delayNanos = await scheduler.runCycle()
        let delay = TimeInterval(delayNanos) / 1_000_000_000
        try expect(abs(delay - 30) < 2, "a failing due folder should retry on the ~30s tick, got \(delay)s")
        try expect(delay >= 29, "a failing due folder must never approach the 1s idle floor, got \(delay)s")
    }

    // MARK: - Helpers

    /// The last completed backup time for a folder, from the scheduler-facing schedule info.
    static func lastBackup(_ service: OKDiskService, _ folderID: String) async throws -> String? {
        try await service.getFolderScheduleInfo().first { $0.folderID == folderID }?.lastBackupAtUTC
    }

    static func makeTempRoot() throws -> String {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("okdisk-core-tests-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        TestContext.currentTestRoot = url.path
        return url.path
    }

    static var utcCalendar: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(secondsFromGMT: 0)!
        return calendar
    }

    static func fixedDate(_ year: Int, _ month: Int, _ day: Int, _ hour: Int = 0, _ minute: Int = 0, _ second: Int = 0) -> Date {
        var calendar = utcCalendar
        calendar.timeZone = TimeZone(secondsFromGMT: 0)!
        return calendar.date(from: DateComponents(year: year, month: month, day: day, hour: hour, minute: minute, second: second))!
    }

    static func expectDate(_ lhs: Date?, _ rhs: Date?, _ message: String, tolerance: TimeInterval = 1.0) throws {
        guard let lhs, let rhs else {
            if lhs == nil && rhs == nil { return }
            throw TestFailure(message: "\(message) — one date is nil (lhs=\(String(describing: lhs)), rhs=\(String(describing: rhs)))")
        }
        if abs(lhs.timeIntervalSince(rhs)) > tolerance {
            throw TestFailure(message: "\(message) — left: \(lhs), right: \(rhs)")
        }
    }
}
