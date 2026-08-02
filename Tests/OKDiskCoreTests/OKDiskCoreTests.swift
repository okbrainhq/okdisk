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

/// Test-local filesystem checks (the OKDiskCore equivalents are internal to the module).
func fileExists(_ path: String) -> Bool {
    FileManager.default.fileExists(atPath: path)
}

func isDirectory(_ path: String) -> Bool {
    var isDir: ObjCBool = false
    return FileManager.default.fileExists(atPath: path, isDirectory: &isDir) && isDir.boolValue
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
            ("scheduler records a succeeded scheduled backup in the runs table", testSchedulerRecordsSucceededRun),
            ("scheduler records a failed scheduled backup in the runs table", testSchedulerRecordsFailedRun),
            ("scheduler yields silently and records nothing while another operation is busy", testSchedulerBusyYieldRecordsNothing),
            ("scheduler records a skipped row when backup submission is rejected as busy", testSchedulerRecordsSkippedWhenSubmissionIsBusy),
            ("scheduler idle delay tracks the interval remainder and refresh cap", testSchedulerIdleDelayInterval),
            ("scheduler idle delay ignores disabled folders and sleeps the refresh interval", testSchedulerIdleDelayDisabled),
            ("scheduler idle delay sleeps until the daily fire time", testSchedulerIdleDelayDaily),
            ("scheduler run cycle sleeps and skips a folder that is not due", testSchedulerRunCycleSkipsNotDue),
            ("scheduler run cycle fires a due folder then sleeps without re-firing", testSchedulerRunCycleFiresThenSleeps),
            ("scheduler run cycle retries a failing due folder on the short cadence, not a spin", testSchedulerRunCycleFailedDueUsesShortCadence),
            ("virtual folder create persists config, content dir, and marker on all replicas", testVirtualFolderCreateAndList),
            ("virtual folder write fans out to primary and all replicas on disk", testVirtualFolderWriteFansOutToAllReplicas),
            ("virtual folder mkdir/rename/delete propagate to all replicas", testVirtualFolderMkdirRenameDeletePropagate),
            ("virtual folder read comes from the primary", testVirtualFolderReadComesFromPrimary),
            ("virtual folder listTree reads the primary tree and hides the marker", testVirtualFolderListTreeFromPrimary),
            ("virtual folder offline replica is skipped and reported; offline primary fails", testVirtualFolderOfflineReplicaSkippedAndReported),
            ("virtual folder name and path validation rejects unsafe input", testVirtualFolderNameValidation),
            ("virtual folder delete removes config, content, and markers on all destinations", testVirtualFolderDeleteRemovesConfigAndContent),
            ("virtual folder mount does an initial sync from the primary", testVirtualFolderMountInitialSync),
            ("virtual folder mount write-through fans out to mount dir and all replicas", testVirtualFolderMountWriteThroughFansOut),
            ("virtual folder mount reads are served from the mount dir", testVirtualFolderMountReadsFromMountDir),
            ("virtual folder unmount empties the mount directory but keeps the dir", testVirtualFolderUnmountEmptiesDirectory),
            ("virtual folder double-mount and invalid mount paths are rejected", testVirtualFolderDoubleMountHandled),
            ("virtual folder LAN server exposes RPC methods and propagates errors", testVirtualFolderServerRPCAndErrors),
            ("virtual folder remote mount over LAN syncs and fans out to primary + replicas", testVirtualFolderRemoteMountOverLAN),
            ("virtual folder live sync propagates a direct file write to primary + replicas", testVirtualFolderLiveSyncDirectWritePropagates),
            ("virtual folder live sync propagates a direct delete and rename to all replicas", testVirtualFolderLiveSyncDirectDeleteAndRenamePropagate),
            ("virtual folder live sync debounces atomic saves and multi-file bursts", testVirtualFolderLiveSyncDebounceCoalescesAtomicSave),
            ("virtual folder live sync write-through does not feedback-loop and stays functional", testVirtualFolderLiveSyncNoFeedbackLoop),
            ("virtual folder live sync status transitions syncing -> saved and is observable", testVirtualFolderLiveSyncStatusTransitions),
            ("virtual folder remote live sync over LAN propagates direct changes to replicas", testVirtualFolderRemoteLiveSyncOverLAN),
            // M1 — on-demand virtual mounts core (T1.1-T1.4)
            ("virtual metadata covers root, nodes, zero-byte, unicode, and symlinks", testVirtualMetadataRootAndNodeKinds),
            ("virtual metadata reports exact sparse >4 GiB sizes without reading", testVirtualMetadataSparseOver4GiB),
            ("virtual metadata etag/fileID are stable and change on replacement or mtime", testVirtualMetadataETagAndFileIDStability),
            ("virtual metadata reads the primary only; offline primary is primaryUnavailable", testVirtualMetadataPrimaryOnlyAndOfflinePrimary),
            ("virtual paths reject unsafe and encoded forms and symlinked parents cannot escape", testVirtualPathSafetyAndSymlinkEscape),
            ("virtual listDirectory returns immediate children only with no content reads", testVirtualListImmediateChildrenOnly),
            ("virtual reads return exact first/middle/last/EOF ranges and 0-byte chunks", testVirtualReadExactRangesAndEOF),
            ("virtual reads cap at 4 MiB and reject invalid handles/lengths", testVirtualReadCapAndInvalidHandles),
            ("virtual read handles survive renames, go stale on in-place changes, never mix versions", testVirtualReadStaleAndHandleSurvival),
            ("virtual read handle lifecycle is independent, close is idempotent, teardown closes all", testVirtualReadHandleLifecycleAndTeardown),
            ("virtual range reads do not touch unrelated files", testVirtualReadDoesNotTouchUnrelatedFiles),
            ("virtual upload ordered chunks commit byte-identically with fresh metadata", testVirtualUploadOrderedChunksCommitByteIdentical),
            ("virtual upload store enforces offsets, sizes, quotas, expiry, abort, and cleanup", testVirtualUploadStoreValidation),
            ("virtual upload large payload commits with bounded chunks and no leftover temps", testVirtualUploadLargePayloadBoundedCommit),
            ("virtual upload offline replicas are skipped; offline primary fails clean", testVirtualUploadOfflineReplicaAndPrimaryOffline),
            ("virtual upload partial commit reports exact committed/failed/primary details", testVirtualUploadPartialCommitDetails),
            ("virtual upload ifMatch/mustNotExist are rechecked at commit", testVirtualUploadConditionsRecheckedAtCommit),
            ("virtual file copy fans out byte-identically to all targets", testVirtualFileCopyFansOutByteIdentical),
            ("virtual recursive directory copy publishes complete temp trees and rejects symlinks", testVirtualDirectoryCopyFansOutAndRejectsSymlinks),
            ("virtual rename preconditions and conflicts are enforced", testVirtualRenameConflictsAndPreconditions),
            ("virtual copy preconditions and conflicts are enforced", testVirtualCopyConflictsAndPreconditions),
            ("virtual case-only rename succeeds on case-insensitive APFS", testVirtualCaseOnlyRename),
            ("virtual delete preconditions and requireExists work incl. recursive dirs", testVirtualDeletePreconditionsAndRequireExists),
            ("virtual mkdir direct-parent (MKCOL) semantics and legacy intermediates", testVirtualMkdirDirectParentSemantics),
            ("virtual mutations skip offline replicas and fail explicitly online", testVirtualMutationsOfflineReplicasAndExplicitFailure),
            // M2 — loopback DAV gateway (T2.1-T2.4)
            ("http parser valid request at every byte boundary", testHTTPParserValidRequestAtEveryByteBoundary),
            ("http parser pipelines and coalesces multiple requests", testHTTPParserPipelinedAndCoalesced),
            ("http parser handles content-length bodies split everywhere", testHTTPParserContentLengthBodiesSplitEverywhere),
            ("http parser handles chunked bodies split everywhere", testHTTPParserChunkedBodiesSplitEverywhere),
            ("http parser rejects ambiguity, smuggling, and limit violations", testHTTPParserRejectsAmbiguityAndSmuggling),
            ("http parser exposes Expect: 100-continue", testHTTPParserExpectContinueFlag),
            ("http range parsing covers all forms and >4 GiB lengths", testHTTPRangeParsingForms),
            ("http RFC 1123 dates round trip in POSIX/GMT", testHTTPDateRoundTrip),
            ("http etag lists parse and match with strong/weak semantics", testHTTPETagListParsingAndMatching),
            ("http response serialization emits status, date, and ordered headers", testHTTPResponseSerialization),
            ("dav OPTIONS advertises DAV 1,2 and the full Allow list", testDAVOptionsAdvertisesClass2),
            ("dav PROPFIND allprop serves root and nested metadata", testDAVPropfindAllpropRootAndNested),
            ("dav PROPFIND Depth 1 is one metadata + one listing with zero reads", testDAVPropfindDepth1SingleListNoReads),
            ("dav PROPFIND propname and named/unknown properties", testDAVPropfindPropnameAndNamedUnknown),
            ("dav PROPFIND rejects Depth infinity with finite-depth error", testDAVPropfindRejectsInfinity),
            ("dav PROPFIND handles unicode and reserved characters in paths", testDAVPropfindUnicodeAndReservedPaths),
            ("dav HEAD performs no read", testDAVHeadDoesNoRead),
            ("dav GET opens only the requested file and closes its handle", testDAVGetOpensOnlyRequestedFileAndCloses),
            ("dav GET full and range responses are exact", testDAVGetFullAndRangeExact),
            ("dav GET zero-byte and sparse >4 GiB files", testDAVGetZeroByteAndSparseOver4GiB),
            ("dav GET unsatisfiable and multi-range map to 416", testDAVGetUnsatisfiable416),
            ("dav conditional If-Match/If-None-Match and 304", testDAVConditionalRequests),
            ("dav offline primary returns 503", testDAVOfflinePrimary503),
            ("dav missing/symlink/invalid paths map to 404/403/400", testDAVMissing404Symlink403InvalidPath400),
            ("dav keep-alive and pipelining preserve order", testDAVKeepAliveAndPipelining),
            ("dav GET on a collection is 405", testDAVGetOnCollection405),
            ("dav GET closes the read handle on client disconnect", testDAVCloseHandleOnDisconnect),
            ("cache first read misses, repeated and overlapping reads hit", testCacheFirstMissThenHitNoBackendRange),
            ("cache partial final segment and zero-byte files", testCachePartialFinalSegmentAndZeroByte),
            ("cache concurrent same-segment fills deduplicate", testCacheConcurrentSameSegmentFills),
            ("cache checksum corruption refills from the backend", testCacheChecksumCorruptionRefills),
            ("cache startup reconciliation and corrupt-index rebuild", testCacheStartupReconciliation),
            ("cache etag change misses old bytes", testCacheETagChangeMisses),
            ("cache invalidate path and recursive subtree", testCacheInvalidatePathAndRecursive),
            ("cache LRU evicts to low water and keeps active fills usable", testCacheLRUEvictionToLowWater),
            ("cache staging is never indexed and failed commits are not promoted", testCacheStagingNeverIndexedAndFailedCommitNotPromoted),
            ("dav cache hit avoids backend range calls but still opens/validates etag", testDAVCacheHitStillOpensAndValidatesETag),
            ("dav offline backend with cached bytes still returns 503", testDAVCacheOfflineBackend503EvenWithCachedBytes),
            ("dav cache misses after a mutation", testDAVCacheMissesAfterMutation),
            ("dav PUT create/replace status and fan-out", testDAVPutCreateReplaceStatus),
            ("dav chunked PUT with arbitrary fragmentation", testDAVPutChunkedFragmentation),
            ("dav PUT honors Expect: 100-continue", testDAVPutExpect100Continue),
            ("dav PUT quota failure is 507 with no partial promotion", testDAVPutQuota507),
            ("dav PUT disconnect aborts the upload", testDAVPutDisconnectAbort),
            ("dav PUT never acknowledges before the commit", testDAVPutNoAckBeforeCommit),
            ("dav PUT If-Match/If-None-Match conditions", testDAVPutIfMatchConditions),
            ("dav MKCOL parent rules", testDAVMkcolParentRules),
            ("dav DELETE pre-stat, recursive, and root guards", testDAVDelete),
            ("dav MOVE overwrite matrix and destination escape", testDAVMoveOverwriteMatrix),
            ("dav COPY file, recursive collection, and Depth 0", testDAVCopyFileAndRecursiveCollection),
            ("dav LOCK create/refresh/clamp/unlock lifecycle", testDAVLockCreateRefreshExpireUnlock),
            ("dav lock-null create and PUT transform", testDAVLockNullCreateAndTransform),
            ("dav lock conflicts return 423 on every mutating method", testDAVLockConflict423),
            ("dav depth-infinity ancestor lock enforcement", testDAVDepthInfinityAncestorLock),
            ("dav malformed If and If etag/Not conditions", testDAVMalformedIfAndETagConditions),
            ("dav Finder safe-save LOCK/PUT/MOVE/UNLOCK fans out exactly", testDAVFinderSafeSaveSequence),
            ("dav PROPPATCH returns valid 207 with per-property 403", testDAVProppatchAll403),
            ("dav mutations synchronously invalidate the cache", testDAVCacheInvalidatedAfterMutations),
            ("dav .DS_Store and ._AppleDouble are ordinary content", testDAVPutDotFilesOrdinary),
            // M3 — on-demand local mounts (T3.1-T3.2)
            ("mount session exact -S arguments and no lowercase -s", testMountSessionExactArgumentsUppercaseS),
            ("mount session stop order unmounts before gateway stop", testMountSessionStopOrderUnmountBeforeGateway),
            ("mount session forced stop uses -f and keeps order", testMountSessionForcedStopUsesForceFlagAndKeepsOrder),
            ("mount session helper failure stops gateway and fails", testMountSessionHelperFailureStopsGatewayAndFails),
            ("mount session verification failure unmounts best-effort", testMountSessionVerificationFailureUnmountsBestEffort),
            ("mount session rejects non-empty and already-mounted paths", testMountSessionRejectsNonEmptyAndAlreadyMountedPaths),
            ("mount session volumes mode mounts under /Volumes with a symlink", testMountSessionVolumesModeMountsAndSymlinks),
            ("mount session volumes path picks a free -N suffix", testMountSessionVolumesPathPicksFreeSuffix),
            ("mount session state transitions starting/mounted/unmounting/stopped", testMountSessionStateTransitions),
            ("mount session gateway-only serves DAV with zero helper invocations", testMountSessionGatewayOnlyServesDAVWithoutMount),
            ("mount session info JSON exposes the capability URL only in gateway-only mode", testGatewayOnlyInfoJSONExposesURLOnlyInTestMode),
            ("mount registry v1 local/remote records migrate to v2", testRegistryV1MigrationLocalAndRemote),
            ("mount registry corrupt file is non-fatal and preserved", testRegistryCorruptIsNonFatalAndPreserved),
            ("mount registry prune removes stale entries and never kills a reused PID", testRegistryPruneStaleRemovesDeadOwnerWithoutKillingReusedPID),
            ("mount registry owner identity matches PID + start time only", testRegistryOwnerIdentityNeverKillsReusedPID),
            ("mount registry writes atomically with mode 0600", testRegistryAtomicSaveMode0600),
            // M4 — LAN RPC v2 (T4.1 + T4.2)
            ("rpc v2 negotiation and capabilities", testRPCV2NegotiationAndCapabilities),
            ("rpc v2 missing and wrong token are rejected; v1 gated", testRPCV2MissingAndWrongTokenRejected),
            ("rpc v2 dev flag allows legacy v1", testRPCV2DevFlagAllowsLegacyV1),
            ("rpc v2 identity persists across restart and token stays secret", testRPCV2IdentityPersistenceAndTokenSecrecy),
            ("rpc v2 frames split/coalesced at every boundary and oversize closes", testRPCV2FrameSplitCoalescedAndOversize),
            ("rpc v2 typed errors round-trip end to end", testRPCV2TypedErrorsRoundTrip),
            ("rpc v2 partial-commit details survive the wire", testRPCV2PartialCommitDetailsRoundTrip),
            ("rpc v2 multi-chunk file uses no whole-file frame", testRPCV2MultiChunkFileNoWholeFrame),
            ("rpc v2 read handle close and idle expiry", testRPCV2ReadHandleCloseAndExpiry),
            ("rpc v2 upload abort/expiry/restart cleanup", testRPCV2UploadAbortExpiryRestartCleanup),
            ("rpc v2 upload quotas enforced", testRPCV2Quotas),
            ("rpc v2 connection loss releases locks and sessions", testRPCV2ConnectionLossReleasesLocksAndSessions),
            ("rpc v2 two clients contend on a file and a depth-infinity collection", testRPCV2TwoClientsContendFileAndDepthInfinity),
            ("rpc v2 primary disconnect fails range and commit", testRPCV2PrimaryDisconnectFailsRangeAndCommit),
            // M4 — remote on-demand DAV chain (T4.3)
            ("remote DAV Depth-1 PROPFIND causes no readRange", testRemoteDAVPropfindDepth1CausesNoReadRange),
            ("remote DAV GET fetches only requested ranges", testRemoteDAVGetOnlyRequestedRanges),
            ("remote DAV chunked PUT, safe-save MOVE, recursive COPY, skipped replica", testRemoteDAVChunkedPutSafeSaveMoveCopyAndSkippedReplica),
            ("remote DAV shared locks contend across gateways", testRemoteDAVSharedLocksAcrossGateways),
            ("remote DAV cache hit validates with server and server loss fails", testRemoteDAVCacheHitStillValidatesAndServerLossFails),
            // M5 — durable broker lifecycle (T5.1-T5.3)
            ("broker protocol framing round-trips and rejects oversize frames", testBrokerProtocolFramingRoundTrip),
            ("broker control socket round-trip mounts/lists/unmounts/shuts down in-process", testBrokerControlRoundTripInProcess),
            ("broker reconcile validates registry against PID/start-time and mount table", testBrokerReconcileValidatesRegistry),
            ("broker reconcile treats a corrupt registry as non-fatal", testBrokerReconcileCorruptRegistryNonFatal),
            ("broker doctor reports live sessions, stale mounts, and path state", testBrokerDoctorSyntheticStates),
            ("broker shutdown unmounts first and keeps the entry when unmount fails", testBrokerShutdownUnmountsFirstAndKeepsEntryOnFailure),
            ("broker control client maps connection failures and rejections", testBrokerControlClientErrors),
            ("broker gateway-only lifecycle keeps sessions in memory with no registry entry", testBrokerGatewayOnlyControlLifecycle)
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

    static func testSchedulerRecordsSucceededRun() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "sched-log-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 5)))

        let scheduler = BackupScheduler(service: service)
        await scheduler.tick()

        let records = await service.getRecentScheduledBackups(limit: 10)
        try expectEqual(records.count, 1, "one scheduled backup run should be recorded")
        let record = try unwrap(records.first, "scheduled run record")
        try expectEqual(record.folderID, folder.folderID, "record should reference the folder")
        try expectEqual(record.outcome, "succeeded", "a completed scheduled backup should be recorded as succeeded")
        try expect(record.filesMirrored >= 1, "record should report mirrored files")
        try expect(record.finishedAtUTC != nil, "record should have a finish time")

        // A manual backup must not appear in the scheduled history (trigger_kind filtering).
        _ = try await service.startBackup(folderID: folder.folderID)
        let afterManual = await service.getRecentScheduledBackups(limit: 10)
        try expectEqual(afterManual.count, 1, "a manual backup should not appear in the scheduled history")
    }

    static func testSchedulerRecordsFailedRun() async throws {
        let root = try makeTempRoot()
        let service = OKDiskService(configPath: root + "/config/destinations.json", hostname: "sched-fail-host", environment: .test)
        let source = root + "/src"
        try FileManager.default.createDirectory(atPath: source, withIntermediateDirectories: true)
        try "hello\n".write(toFile: source + "/a.txt", atomically: true, encoding: .utf8)
        _ = try await service.attachDestination(.init(rootPath: root + "/dest-a"))
        let folder = try await service.addFolder(.init(sourcePath: source, replicaCount: 1, schedule: .interval(minutes: 5)))

        // Remove every destination so the due folder's backup fails preflight (noDestinations).
        try await service.removeDestination(rootPath: root + "/dest-a")

        let scheduler = BackupScheduler(service: service)
        await scheduler.tick()

        let records = await service.getRecentScheduledBackups(limit: 10)
        try expectEqual(records.count, 1, "the failed scheduled attempt should be recorded")
        let record = try unwrap(records.first, "scheduled run record")
        try expectEqual(record.folderID, folder.folderID, "record should reference the folder")
        try expectEqual(record.outcome, "failed", "an impossible backup should be recorded as failed")
        try expect(!(record.message ?? "").isEmpty, "failed record should carry an error message")
    }

    static func testSchedulerBusyYieldRecordsNothing() async throws {
        // A due folder, but another operation is already running: the tick's busy pre-check must
        // yield silently — no backup started and no scheduled-attempt row recorded (so a long-running
        // operation cannot flood the runs table with skips).
        let info = FolderScheduleInfo(folderID: "f", sourcePath: "/src", schedule: .interval(minutes: 5), lastBackupAtUTC: nil)
        let service = SchedulerProbeService(infos: [info], reportsActiveOperation: true)
        let scheduler = BackupScheduler(service: service)
        await scheduler.tick()
        try expectEqual(service.startBackupCalls, 0, "a busy tick must not start a backup")
        try expect(service.recordedAttempts.isEmpty, "a busy tick yields silently and records nothing")
    }

    static func testSchedulerRecordsSkippedWhenSubmissionIsBusy() async throws {
        // The pre-check sees idle, but the submission itself is rejected as busy (the race window):
        // the attempt is recorded as a single "skipped" row.
        let info = FolderScheduleInfo(folderID: "f", sourcePath: "/src", schedule: .interval(minutes: 5), lastBackupAtUTC: nil)
        let service = SchedulerProbeService(infos: [info], reportsActiveOperation: false, startBackupError: OKDiskError.operationBusy("other-op"))
        let scheduler = BackupScheduler(service: service)
        await scheduler.tick()
        try expectEqual(service.startBackupCalls, 1, "the due folder should attempt a backup")
        try expectEqual(service.recordedAttempts.count, 1, "a submission rejected as busy should be recorded")
        try expectEqual(service.recordedAttempts.first?.outcome, "skipped", "a busy-rejected submission should be recorded as skipped")
        try expectEqual(service.recordedAttempts.first?.folderID, "f", "the skipped record should reference the folder")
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

    // MARK: - Virtual folders

    static func testVirtualFolderCreateAndList() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "notes", replicaCount: 2)

        try expectEqual(config.name, "notes", "virtual folder name should round-trip")
        try expectEqual(config.replicaStoreIDs.count, 2, "both online destinations should be pinned")
        try expect(config.replicaStoreIDs.contains(config.primaryStoreID), "replicas must include the primary")

        let listed = try env.manager.listVirtualFolders()
        try expectEqual(listed.count, 1, "listVirtualFolders should return the created folder")
        try expectEqual(listed.first?.name, "notes", "listed virtual folder name")

        // The content dir + sibling marker exist on every pinned destination.
        for storeID in config.replicaStoreIDs {
            let root = try unwrap(env.rootsByStoreID[storeID], "destination root for store \(storeID)")
            try expect(isDirectory(root + "/virtual/notes"), "content dir should exist on \(storeID)")
            try expect(fileExists(root + "/virtual/notes.virtual.json"), "marker should exist on \(storeID)")
        }

        // Duplicate creation is rejected.
        try await expectThrows("creating a duplicate virtual folder should throw") {
            _ = try env.manager.createVirtualFolder(name: "notes")
        }
    }

    static func testVirtualFolderWriteFansOutToAllReplicas() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "docs", replicaCount: 2)

        let result = try env.manager.writeFile(name: "docs", relativePath: "hello.txt", data: Data("hello world\n".utf8))
        try expectEqual(result.writtenStoreIDs.count, 2, "write should land on both replicas")
        try expect(result.skippedOfflineStoreIDs.isEmpty, "no replica is offline")

        for storeID in config.replicaStoreIDs {
            let root = try unwrap(env.rootsByStoreID[storeID], "root for \(storeID)")
            let path = root + "/virtual/docs/hello.txt"
            try expect(fileExists(path), "written file should exist on \(storeID)")
            let onDisk = try Data(contentsOf: URL(fileURLWithPath: path))
            try expectEqual(String(decoding: onDisk, as: UTF8.self), "hello world\n", "content should match on \(storeID)")
        }
    }

    static func testVirtualFolderMkdirRenameDeletePropagate() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "proj", replicaCount: 2)
        let roots = config.replicaStoreIDs.map { env.rootsByStoreID[$0]! }

        // mkdir propagates.
        _ = try env.manager.mkdir(name: "proj", relativePath: "src/nested")
        for root in roots {
            try expect(isDirectory(root + "/virtual/proj/src/nested"), "mkdir should propagate to \(root)")
        }

        // A file written into the new dir, then renamed, then deleted — each step propagates.
        _ = try env.manager.writeFile(name: "proj", relativePath: "src/nested/a.txt", data: Data("A".utf8))
        _ = try env.manager.rename(name: "proj", from: "src/nested/a.txt", to: "src/b.txt")
        for root in roots {
            try expect(!fileExists(root + "/virtual/proj/src/nested/a.txt"), "rename source should be gone on \(root)")
            try expect(fileExists(root + "/virtual/proj/src/b.txt"), "rename target should exist on \(root)")
        }

        _ = try env.manager.delete(name: "proj", relativePath: "src/b.txt")
        for root in roots {
            try expect(!fileExists(root + "/virtual/proj/src/b.txt"), "delete should propagate to \(root)")
        }
    }

    static func testVirtualFolderReadComesFromPrimary() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "read", replicaCount: 2)
        _ = try env.manager.writeFile(name: "read", relativePath: "data.bin", data: Data([0x01, 0x02, 0x03]))

        let readBack = try env.manager.readFile(name: "read", relativePath: "data.bin")
        try expectEqual(readBack, Data([0x01, 0x02, 0x03]), "readFile should return the written bytes")

        // The primary's on-disk copy matches what readFile returns.
        let primaryRoot = try unwrap(env.rootsByStoreID[config.primaryStoreID], "primary root")
        let primaryOnDisk = try Data(contentsOf: URL(fileURLWithPath: primaryRoot + "/virtual/read/data.bin"))
        try expectEqual(readBack, primaryOnDisk, "readFile must read from the primary")

        try await expectThrows("reading a missing file should throw") {
            _ = try env.manager.readFile(name: "read", relativePath: "nope.txt")
        }
    }

    static func testVirtualFolderListTreeFromPrimary() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "tree", replicaCount: 1)
        _ = try env.manager.mkdir(name: "tree", relativePath: "dir")
        _ = try env.manager.writeFile(name: "tree", relativePath: "dir/a.txt", data: Data("a".utf8))
        _ = try env.manager.writeFile(name: "tree", relativePath: "top.txt", data: Data("t".utf8))

        let nodes = try env.manager.listTree(name: "tree")
        let paths = Set(nodes.map { $0.relativePath })
        try expect(paths.contains("dir"), "listTree should include the directory")
        try expect(paths.contains("dir/a.txt"), "listTree should include nested file")
        try expect(paths.contains("top.txt"), "listTree should include top-level file")
        try expect(!paths.contains { $0.contains("virtual.json") }, "the sibling marker must not appear in the tree")

        let dirNode = try unwrap(nodes.first { $0.relativePath == "dir" }, "dir node")
        try expectEqual(dirNode.kind, .directory, "dir node kind")
    }

    static func testVirtualFolderOfflineReplicaSkippedAndReported() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "ha", replicaCount: 2)

        // Take a NON-primary replica offline by moving its destination directory out of the way.
        let offlineStoreID = try unwrap(config.replicaStoreIDs.first { $0 != config.primaryStoreID }, "a non-primary replica")
        let offlineRoot = try unwrap(env.rootsByStoreID[offlineStoreID], "offline replica root")
        try FileManager.default.moveItem(atPath: offlineRoot, toPath: offlineRoot + "-offline")

        let result = try env.manager.writeFile(name: "ha", relativePath: "x.txt", data: Data("x".utf8))
        try expect(result.skippedOfflineStoreIDs.contains(offlineStoreID), "offline replica should be reported as skipped")
        try expect(result.writtenStoreIDs.contains(config.primaryStoreID), "primary should still be written")
        try expect(!result.writtenStoreIDs.contains(offlineStoreID), "offline replica must not be in written set")

        // The primary has the file on disk.
        let primaryRoot = try unwrap(env.rootsByStoreID[config.primaryStoreID], "primary root")
        try expect(fileExists(primaryRoot + "/virtual/ha/x.txt"), "primary should have the write on disk")

        // If the PRIMARY goes offline, writes fail outright (it is the source of truth).
        try FileManager.default.moveItem(atPath: primaryRoot, toPath: primaryRoot + "-offline")
        try await expectThrows("a write with an offline primary should throw") {
            _ = try env.manager.writeFile(name: "ha", relativePath: "y.txt", data: Data("y".utf8))
        }
    }

    static func testVirtualFolderNameValidation() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        for bad in ["", "  ", "a/b", "..", ".", ".hidden", "a\\b"] {
            try await expectThrows("name '\(bad)' should be rejected") {
                _ = try env.manager.createVirtualFolder(name: bad)
            }
        }
        // Path traversal in file ops is rejected too.
        _ = try env.manager.createVirtualFolder(name: "safe")
        try await expectThrows("writeFile should reject ../ traversal") {
            _ = try env.manager.writeFile(name: "safe", relativePath: "../escape.txt", data: Data())
        }
    }

    // MARK: - Virtual folder delete

    static func testVirtualFolderDeleteRemovesConfigAndContent() async throws {
        // Delete removes the DB row AND the content dir + marker on every pinned destination.
        let env = try makeVirtualEnv(destinations: 3)
        let config = try env.manager.createVirtualFolder(name: "scratch", replicaCount: 3)
        _ = try env.manager.mkdir(name: "scratch", relativePath: "sub")
        _ = try env.manager.writeFile(name: "scratch", relativePath: "a.txt", data: Data("a".utf8))
        _ = try env.manager.writeFile(name: "scratch", relativePath: "sub/b.txt", data: Data("b".utf8))

        let result = try env.manager.deleteVirtualFolder(name: "scratch")
        try expectEqual(result.writtenStoreIDs.count, 3, "delete should touch every pinned destination")
        try expect(result.writtenStoreIDs.contains(config.primaryStoreID), "delete must include the primary")
        try expect(result.skippedOfflineStoreIDs.isEmpty, "no replica is offline")

        // DB row gone.
        let listed = try env.manager.listVirtualFolders()
        try expect(!listed.contains { $0.name == "scratch" }, "delete should remove the DB row")

        // Content dir (incl. its files) AND marker removed on ALL destinations.
        for storeID in config.replicaStoreIDs {
            let root = try unwrap(env.rootsByStoreID[storeID], "destination root for \(storeID)")
            try expect(!fileExists(root + "/virtual/scratch"), "content dir should be removed on \(storeID)")
            try expect(!fileExists(root + "/virtual/scratch/a.txt"), "nested file should be gone on \(storeID)")
            try expect(!fileExists(root + "/virtual/scratch.virtual.json"), "marker should be removed on \(storeID)")
        }

        // Deleting again throws (a missing folder is an error, not a silent no-op).
        try await expectThrows("deleting an already-deleted folder should throw") {
            _ = try env.manager.deleteVirtualFolder(name: "scratch")
        }

        // A non-primary OFFLINE replica is skipped + reported; the primary + online replicas still delete.
        let env2 = try makeVirtualEnv(destinations: 2)
        let config2 = try env2.manager.createVirtualFolder(name: "partial", replicaCount: 2)
        _ = try env2.manager.writeFile(name: "partial", relativePath: "keep.txt", data: Data("k".utf8))
        let offlineStoreID = try unwrap(config2.replicaStoreIDs.first { $0 != config2.primaryStoreID }, "a non-primary replica")
        let offlineRoot = try unwrap(env2.rootsByStoreID[offlineStoreID], "offline replica root")
        try FileManager.default.moveItem(atPath: offlineRoot, toPath: offlineRoot + "-offline")

        let partial = try env2.manager.deleteVirtualFolder(name: "partial")
        try expect(partial.skippedOfflineStoreIDs.contains(offlineStoreID), "offline replica should be skipped + reported")
        try expect(partial.writtenStoreIDs.contains(config2.primaryStoreID), "primary should still be deleted")
        try expect(!partial.writtenStoreIDs.contains(offlineStoreID), "offline replica must not be in written set")

        let primaryRoot = try unwrap(env2.rootsByStoreID[config2.primaryStoreID], "primary root")
        try expect(!fileExists(primaryRoot + "/virtual/partial"), "primary content should be removed")
        try expect(!fileExists(primaryRoot + "/virtual/partial.virtual.json"), "primary marker should be removed")

        // An offline PRIMARY fails the delete outright, leaving the DB row + data intact.
        let env3 = try makeVirtualEnv(destinations: 1)
        _ = try env3.manager.createVirtualFolder(name: "locked", replicaCount: 1)
        let lockedRoot = try unwrap(env3.rootsByStoreID.values.first, "the only destination root")
        try FileManager.default.moveItem(atPath: lockedRoot, toPath: lockedRoot + "-offline")
        try await expectThrows("deleting with an offline primary should throw") {
            _ = try env3.manager.deleteVirtualFolder(name: "locked")
        }
        try FileManager.default.moveItem(atPath: lockedRoot + "-offline", toPath: lockedRoot)
        let stillThere = try env3.manager.listVirtualFolders()
        try expect(stillThere.contains { $0.name == "locked" }, "failed delete must leave the DB row intact")
    }

    // MARK: - Virtual folder local mounts

    static func testVirtualFolderMountInitialSync() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        _ = try env.manager.createVirtualFolder(name: "notes", replicaCount: 2)
        // Seed the virtual folder with a small tree (nested dir + files) via the manager.
        _ = try env.manager.mkdir(name: "notes", relativePath: "sub")
        _ = try env.manager.writeFile(name: "notes", relativePath: "top.txt", data: Data("top\n".utf8))
        _ = try env.manager.writeFile(name: "notes", relativePath: "sub/inner.txt", data: Data("inner\n".utf8))

        let mounts = MirroredVirtualFolderMountManager(manager: env.manager)
        let mountPath = env.root + "/mnt/notes"
        let mount = try mounts.mount(name: "notes", at: mountPath)

        try expectEqual(mount.name, "notes", "mount should carry the folder name")
        try expect(isDirectory(mountPath), "mount dir should be created")
        // The full tree from the primary is mirrored into the mount dir.
        try expect(fileExists(mountPath + "/top.txt"), "initial sync should copy top-level file")
        try expect(isDirectory(mountPath + "/sub"), "initial sync should copy nested dir")
        try expect(fileExists(mountPath + "/sub/inner.txt"), "initial sync should copy nested file")
        let synced = try String(contentsOfFile: mountPath + "/sub/inner.txt", encoding: .utf8)
        try expectEqual(synced, "inner\n", "initial sync content should match the primary")

        // The mount is tracked.
        try expect(mounts.isMounted(name: "notes"), "mounted folder should report as mounted")
        try expect(!mounts.isMounted(name: "other"), "an unmounted folder should not report as mounted")
        let listed = mounts.listMounts()
        try expectEqual(listed.count, 1, "listMounts should return the active mount")
        try expectEqual(listed.first?.name, "notes", "listed mount name")
        try expectEqual(listed.first?.mountPath, mount.mountPath, "listed mount path should be canonical")

        // Mounting an empty virtual folder yields an empty (but existing) mount dir, no throw.
        _ = try env.manager.createVirtualFolder(name: "empty", replicaCount: 1)
        let emptyMountPath = env.root + "/mnt/empty"
        _ = try mounts.mount(name: "empty", at: emptyMountPath)
        try expect(isDirectory(emptyMountPath), "mounting an empty folder should still create the dir")
        try expectEqual((try? FileManager.default.contentsOfDirectory(atPath: emptyMountPath))?.count ?? -1, 0, "empty folder mount should be empty")
    }

    static func testVirtualFolderMountWriteThroughFansOut() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "docs", replicaCount: 2)
        let roots = config.replicaStoreIDs.map { env.rootsByStoreID[$0]! }
        let mounts = MirroredVirtualFolderMountManager(manager: env.manager)
        let mountPath = env.root + "/mnt/docs"
        let mount = try mounts.mount(name: "docs", at: mountPath)

        // write: lands in the mount dir AND on disk in primary + all replicas.
        _ = try mount.writeFile(relativePath: "hello.txt", data: Data("hello\n".utf8))
        try expect(fileExists(mountPath + "/hello.txt"), "write should land in the mount dir")
        for root in roots {
            let onDisk = try String(contentsOfFile: root + "/virtual/docs/hello.txt", encoding: .utf8)
            try expectEqual(onDisk, "hello\n", "write should fan out to \(root)")
        }

        // mkdir: propagates to the mount dir and all replicas.
        _ = try mount.mkdir(relativePath: "dir/nested")
        try expect(isDirectory(mountPath + "/dir/nested"), "mkdir should land in the mount dir")
        for root in roots {
            try expect(isDirectory(root + "/virtual/docs/dir/nested"), "mkdir should fan out to \(root)")
        }

        // rename: propagates to the mount dir and all replicas.
        _ = try mount.writeFile(relativePath: "dir/nested/a.txt", data: Data("A".utf8))
        _ = try mount.rename(from: "dir/nested/a.txt", to: "dir/b.txt")
        try expect(!fileExists(mountPath + "/dir/nested/a.txt"), "rename source should be gone in the mount dir")
        try expect(fileExists(mountPath + "/dir/b.txt"), "rename target should exist in the mount dir")
        for root in roots {
            try expect(!fileExists(root + "/virtual/docs/dir/nested/a.txt"), "rename source should be gone on \(root)")
            try expect(fileExists(root + "/virtual/docs/dir/b.txt"), "rename target should exist on \(root)")
        }

        // delete: propagates to the mount dir and all replicas.
        _ = try mount.delete(relativePath: "dir/b.txt")
        try expect(!fileExists(mountPath + "/dir/b.txt"), "delete should remove from the mount dir")
        for root in roots {
            try expect(!fileExists(root + "/virtual/docs/dir/b.txt"), "delete should fan out to \(root)")
        }
    }

    static func testVirtualFolderMountReadsFromMountDir() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "read", replicaCount: 1)
        let mounts = MirroredVirtualFolderMountManager(manager: env.manager)
        let mountPath = env.root + "/mnt/read"
        let mount = try mounts.mount(name: "read", at: mountPath)

        // A write-through file is readable through the mount.
        _ = try mount.writeFile(relativePath: "data.bin", data: Data([0x01, 0x02, 0x03]))
        let readBack = try mount.readFile(relativePath: "data.bin")
        try expectEqual(readBack, Data([0x01, 0x02, 0x03]), "readFile should return the written bytes")

        // Prove reads come from the LOCAL mount dir, not the primary: drop a file directly into the
        // mount dir (bypassing the manager entirely) and confirm the mount serves it.
        try "local-only\n".write(toFile: mountPath + "/local.txt", atomically: true, encoding: .utf8)
        let localRead = try mount.readFile(relativePath: "local.txt")
        try expectEqual(String(decoding: localRead, as: UTF8.self), "local-only\n", "readFile must be served from the mount dir")
        // ...and that file is NOT on the primary (it was never fanned out).
        let primaryRoot = env.rootsByStoreID.values.first!
        try expect(!fileExists(primaryRoot + "/virtual/read/local.txt"), "a mount-dir-only file must not exist on the primary")

        try await expectThrows("reading a missing file through the mount should throw") {
            _ = try mount.readFile(relativePath: "nope.txt")
        }
    }

    static func testVirtualFolderUnmountEmptiesDirectory() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "keep", replicaCount: 1)
        let mounts = MirroredVirtualFolderMountManager(manager: env.manager)
        let mountPath = env.root + "/mnt/keep"
        _ = try mounts.mount(name: "keep", at: mountPath)
        _ = try mounts.mount(for: "keep")?.writeFile(relativePath: "a.txt", data: Data("a\n".utf8))
        _ = try mounts.mount(for: "keep")?.mkdir(relativePath: "sub")

        try mounts.unmount(name: "keep")

        // The mount is released from tracking...
        try expect(!mounts.isMounted(name: "keep"), "unmounted folder should not report as mounted")
        try expectEqual(mounts.listMounts().count, 0, "no mounts should be listed after unmount")
        try expect(mounts.mount(for: "keep") == nil, "mount(for:) should be nil after unmount")

        // ...and the mount directory is EMPTIED (contents removed) but the directory itself is kept.
        try expect(isDirectory(mountPath), "unmount should keep the mount directory itself")
        try expect(!fileExists(mountPath + "/a.txt"), "unmount should remove the mounted file")
        try expect(!isDirectory(mountPath + "/sub"), "unmount should remove nested directories")
        try expectEqual((try? FileManager.default.contentsOfDirectory(atPath: mountPath))?.count ?? -1, 0, "unmount should leave the mount directory empty")

        // Unmounting something that is not mounted is an error.
        try await expectThrows("unmounting a non-mounted folder should throw") {
            try mounts.unmount(name: "keep")
        }

        // After unmount the name can be mounted again — even at the same (now-empty) path — and the
        // initial sync re-materializes the content that still lives on the primary.
        let remount = try mounts.mount(name: "keep", at: mountPath)
        try expect(mounts.isMounted(name: "keep"), "remount after unmount should succeed")
        try expect(fileExists(remount.mountPath + "/a.txt"), "remount should re-sync existing content from the primary")
    }

    static func testVirtualFolderDoubleMountHandled() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "once", replicaCount: 1)
        _ = try env.manager.createVirtualFolder(name: "twice", replicaCount: 1)
        let mounts = MirroredVirtualFolderMountManager(manager: env.manager)
        let mountPath = env.root + "/mnt/once"
        _ = try mounts.mount(name: "once", at: mountPath)

        // Mounting the same name again is rejected.
        try await expectThrows("double-mounting the same name should throw") {
            _ = try mounts.mount(name: "once", at: env.root + "/mnt/once-again")
        }

        // Mounting a different name at an already-mounted path is rejected.
        try await expectThrows("mounting another name at an in-use path should throw") {
            _ = try mounts.mount(name: "twice", at: mountPath)
        }

        // Mounting at a non-empty directory is rejected (no implicit overwrite).
        let nonEmpty = env.root + "/mnt/nonempty"
        try FileManager.default.createDirectory(atPath: nonEmpty, withIntermediateDirectories: true)
        try "stray\n".write(toFile: nonEmpty + "/stray.txt", atomically: true, encoding: .utf8)
        try await expectThrows("mounting at a non-empty directory should throw") {
            _ = try mounts.mount(name: "twice", at: nonEmpty)
        }

        // Mounting a virtual folder that does not exist is rejected.
        try await expectThrows("mounting a nonexistent virtual folder should throw") {
            _ = try mounts.mount(name: "ghost", at: env.root + "/mnt/ghost")
        }

        // The original mount is still intact and tracked.
        try expect(mounts.isMounted(name: "once"), "the original mount should remain active")
        try expectEqual(mounts.listMounts().count, 1, "only the original mount should be tracked")
    }

    // MARK: - Virtual folder LAN server + client

    static func testVirtualFolderServerRPCAndErrors() async throws {
        let env = try makeVirtualEnv(destinations: 3)
        _ = try env.manager.createVirtualFolder(name: "docs", replicaCount: 3)

        let server = VirtualFolderServer(manager: env.manager, port: 0)
        let port = try await server.start()
        try expect(port > 0, "the server should bind an ephemeral port")
        defer { server.stop() }

        let client = VirtualFolderClient(host: "127.0.0.1", port: port)
        try await client.connect()
        defer { client.close() }

        // listVirtualFolders over the wire.
        let folders = try await client.listVirtualFolders()
        try expectEqual(folders.map(\.name), ["docs"], "listVirtualFolders should round-trip over RPC")

        // writeFile + readFile round-trip binary content (base64 in JSON).
        _ = try await client.writeFile(name: "docs", relativePath: "a.bin", data: Data([0x01, 0x02, 0x03, 0xFF]))
        let read = try await client.readFile(name: "docs", relativePath: "a.bin")
        try expectEqual(read, Data([0x01, 0x02, 0x03, 0xFF]), "readFile should round-trip binary bytes over RPC")

        // listTree over the wire sees the written file.
        let nodes = try await client.listTree(name: "docs")
        try expect(nodes.contains { $0.relativePath == "a.bin" }, "listTree over RPC should include the written file")

        // mkdir/delete/rename over the wire all succeed and return an op result naming the primary.
        let mkdirOp = try await client.mkdir(name: "docs", relativePath: "dir")
        try expect(!mkdirOp.writtenStoreIDs.isEmpty, "mkdir over RPC should report written stores")
        let renameOp = try await client.rename(name: "docs", from: "a.bin", to: "dir/moved.bin")
        try expect(!renameOp.writtenStoreIDs.isEmpty, "rename over RPC should report written stores")
        let deleteOp = try await client.delete(name: "docs", relativePath: "dir/moved.bin")
        try expect(!deleteOp.writtenStoreIDs.isEmpty, "delete over RPC should report written stores")

        // Server-side errors propagate to the client as thrown errors.
        try await expectThrows("reading a missing file over RPC should throw") {
            _ = try await client.readFile(name: "docs", relativePath: "nope.txt")
        }
        try await expectThrows("operating on a missing virtual folder over RPC should throw") {
            _ = try await client.mkdir(name: "ghost", relativePath: "x")
        }
    }

    static func testVirtualFolderRemoteMountOverLAN() async throws {
        let env = try makeVirtualEnv(destinations: 3)
        let config = try env.manager.createVirtualFolder(name: "notes", replicaCount: 3)
        // Seed a small tree directly through the manager (the server-side source of truth).
        _ = try env.manager.mkdir(name: "notes", relativePath: "sub")
        _ = try env.manager.writeFile(name: "notes", relativePath: "top.txt", data: Data("top\n".utf8))
        _ = try env.manager.writeFile(name: "notes", relativePath: "sub/inner.txt", data: Data("inner\n".utf8))

        // 1 primary + 2 replicas = 3 destinations, each with an on-disk root to assert against.
        let roots = config.replicaStoreIDs.map { env.rootsByStoreID[$0]! }
        try expectEqual(roots.count, 3, "the folder should span primary + 2 replicas")
        try expect(roots.contains(env.rootsByStoreID[config.primaryStoreID]!), "replicas must include the primary")

        let server = VirtualFolderServer(manager: env.manager, port: 0)
        let port = try await server.start()
        defer { server.stop() }

        let client = VirtualFolderClient(host: "127.0.0.1", port: port)
        try await client.connect()
        defer { client.close() }

        let mounts = RemoteVirtualFolderMountManager(client: client, host: "127.0.0.1", port: port)
        let mountPath = env.root + "/mnt/notes"
        let mount = try await mounts.mount(name: "notes", at: mountPath)

        // Initial sync pulled the whole tree from the server into the local mount dir.
        try expect(isDirectory(mountPath), "mount dir should be created")
        try expect(fileExists(mountPath + "/top.txt"), "initial sync should copy the top-level file")
        try expect(isDirectory(mountPath + "/sub"), "initial sync should recreate the nested dir")
        try expect(fileExists(mountPath + "/sub/inner.txt"), "initial sync should copy the nested file")
        try expectEqual(try String(contentsOfFile: mountPath + "/sub/inner.txt", encoding: .utf8), "inner\n", "initial sync content should match the server")

        // A client write lands in the mount dir AND on disk in the primary + both replicas.
        _ = try await mount.writeFile(relativePath: "hello.txt", data: Data("hello\n".utf8))
        try expect(fileExists(mountPath + "/hello.txt"), "write should land in the client mount dir")
        for root in roots {
            let onDisk = try String(contentsOfFile: root + "/virtual/notes/hello.txt", encoding: .utf8)
            try expectEqual(onDisk, "hello\n", "client write should fan out to \(root)")
        }

        // mkdir propagates to the mount dir and all replicas.
        _ = try await mount.mkdir(relativePath: "dir/nested")
        try expect(isDirectory(mountPath + "/dir/nested"), "mkdir should land in the mount dir")
        for root in roots {
            try expect(isDirectory(root + "/virtual/notes/dir/nested"), "mkdir should fan out to \(root)")
        }

        // rename propagates to the mount dir and all replicas.
        _ = try await mount.writeFile(relativePath: "dir/nested/a.txt", data: Data("A".utf8))
        _ = try await mount.rename(from: "dir/nested/a.txt", to: "dir/b.txt")
        try expect(!fileExists(mountPath + "/dir/nested/a.txt"), "rename source should be gone in the mount dir")
        try expect(fileExists(mountPath + "/dir/b.txt"), "rename target should exist in the mount dir")
        for root in roots {
            try expect(!fileExists(root + "/virtual/notes/dir/nested/a.txt"), "rename source should be gone on \(root)")
            try expect(fileExists(root + "/virtual/notes/dir/b.txt"), "rename target should exist on \(root)")
        }

        // delete propagates to the mount dir and all replicas.
        _ = try await mount.delete(relativePath: "dir/b.txt")
        try expect(!fileExists(mountPath + "/dir/b.txt"), "delete should remove from the mount dir")
        for root in roots {
            try expect(!fileExists(root + "/virtual/notes/dir/b.txt"), "delete should fan out to \(root)")
        }

        // Reads are served from the local mount dir.
        let readBack = try mount.readFile(relativePath: "hello.txt")
        try expectEqual(String(decoding: readBack, as: UTF8.self), "hello\n", "readFile should be served from the mount dir")
        let localNodes = try mount.listTree()
        try expect(localNodes.contains { $0.relativePath == "hello.txt" }, "mount listTree should see the written file")

        // The mount is tracked; double-mounting is rejected.
        try expect(mounts.isMounted(name: "notes"), "remote mount should report as mounted")
        try expectEqual(mounts.listMounts().count, 1, "one remote mount should be listed")
        try expectEqual(mounts.listMounts().first?.port, port, "listed mount should carry the server port")
        try await expectThrows("double-mounting the same name over LAN should throw") {
            _ = try await mounts.mount(name: "notes", at: env.root + "/mnt/notes-again")
        }
    }

    // MARK: - Virtual folder LIVE SYNC (direct filesystem operations propagate)

    /// A direct file write (plain FileManager, NOT the mount API) into a live-sync mount propagates
    /// to disk on the primary + every replica. Also covers a directly-created nested directory + file.
    static func testVirtualFolderLiveSyncDirectWritePropagates() async throws {
        let env = try makeVirtualEnv(destinations: 3)
        let config = try env.manager.createVirtualFolder(name: "notes", replicaCount: 3)
        let roots = config.replicaStoreIDs.map { env.rootsByStoreID[$0]! }

        let mounts = MirroredVirtualFolderMountManager(manager: env.manager, liveSync: true, liveSyncLatency: 0.1, liveSyncSettleDelay: 0.1)
        let mountPath = env.root + "/mnt/notes"
        _ = try mounts.mount(name: "notes", at: mountPath)

        // Write a file DIRECTLY into the mount dir (bypassing the mount API entirely).
        try "direct-hello\n".write(toFile: mountPath + "/hello.txt", atomically: true, encoding: .utf8)
        // Create a nested directory + file directly (mkdir -p semantics).
        try FileManager.default.createDirectory(atPath: mountPath + "/docs/guides", withIntermediateDirectories: true)
        try "guide\n".write(toFile: mountPath + "/docs/guides/g.md", atomically: true, encoding: .utf8)

        // The changes land on disk in the primary + every replica.
        for root in roots {
            try await waitFor("direct write to fan out to \(root)") {
                fileExists(root + "/virtual/notes/hello.txt")
                    && fileExists(root + "/virtual/notes/docs/guides/g.md")
            }
            try expectEqual(try String(contentsOfFile: root + "/virtual/notes/hello.txt", encoding: .utf8), "direct-hello\n", "direct write content on \(root)")
            try expectEqual(try String(contentsOfFile: root + "/virtual/notes/docs/guides/g.md", encoding: .utf8), "guide\n", "direct nested content on \(root)")
        }
    }

    /// A direct delete and a direct rename (move) in a live-sync mount propagate to all replicas.
    static func testVirtualFolderLiveSyncDirectDeleteAndRenamePropagate() async throws {
        let env = try makeVirtualEnv(destinations: 3)
        let config = try env.manager.createVirtualFolder(name: "notes", replicaCount: 3)
        let roots = config.replicaStoreIDs.map { env.rootsByStoreID[$0]! }
        // Seed content through the manager (the source of truth), then mount.
        _ = try env.manager.writeFile(name: "notes", relativePath: "a.txt", data: Data("A\n".utf8))
        _ = try env.manager.writeFile(name: "notes", relativePath: "b.txt", data: Data("B\n".utf8))

        let mounts = MirroredVirtualFolderMountManager(manager: env.manager, liveSync: true, liveSyncLatency: 0.1, liveSyncSettleDelay: 0.1)
        let mountPath = env.root + "/mnt/notes"
        _ = try mounts.mount(name: "notes", at: mountPath)
        try expect(fileExists(mountPath + "/a.txt") && fileExists(mountPath + "/b.txt"), "initial sync should seed the mount dir")

        // Delete a.txt and rename b.txt -> c.txt DIRECTLY in the mount dir.
        try FileManager.default.removeItem(atPath: mountPath + "/a.txt")
        try FileManager.default.moveItem(atPath: mountPath + "/b.txt", toPath: mountPath + "/c.txt")

        for root in roots {
            try await waitFor("direct delete+rename to fan out to \(root)") {
                !fileExists(root + "/virtual/notes/a.txt")
                    && !fileExists(root + "/virtual/notes/b.txt")
                    && fileExists(root + "/virtual/notes/c.txt")
            }
            try expectEqual(try String(contentsOfFile: root + "/virtual/notes/c.txt", encoding: .utf8), "B\n", "renamed content preserved on \(root)")
        }
    }

    /// Rapid events coalesce: an editor-style atomic save (tmp + rename) and a multi-file burst land
    /// as settled final state, and the transient tmp file never reaches the replicas.
    static func testVirtualFolderLiveSyncDebounceCoalescesAtomicSave() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "notes", replicaCount: 2)
        let roots = config.replicaStoreIDs.map { env.rootsByStoreID[$0]! }

        let mounts = MirroredVirtualFolderMountManager(manager: env.manager, liveSync: true, liveSyncLatency: 0.1, liveSyncSettleDelay: 0.15)
        let mountPath = env.root + "/mnt/notes"
        _ = try mounts.mount(name: "notes", at: mountPath)

        // Editor-style atomic save: write a temp file, then rename it over the real name.
        let tmp = mountPath + "/.final.txt.tmp-\(UUID().uuidString)"
        try "final-content\n".write(toFile: tmp, atomically: false, encoding: .utf8)
        try FileManager.default.moveItem(atPath: tmp, toPath: mountPath + "/final.txt")

        // A multi-file burst (paste-like): many files created back-to-back.
        for i in 0..<8 {
            try "file-\(i)\n".write(toFile: mountPath + "/burst-\(i).txt", atomically: true, encoding: .utf8)
        }

        // Everything settles onto the replicas.
        for root in roots {
            try await waitFor("atomic save + burst to settle on \(root)") {
                fileExists(root + "/virtual/notes/final.txt")
                    && (0..<8).allSatisfy { fileExists(root + "/virtual/notes/burst-\($0).txt") }
            }
            try expectEqual(try String(contentsOfFile: root + "/virtual/notes/final.txt", encoding: .utf8), "final-content\n", "atomic-save content on \(root)")
        }

        // The transient tmp file must NOT have propagated to any replica (nor remain in the mount).
        try await waitFor("sync to reach a quiescent (non-syncing) state") {
            !isSyncing(mounts.listMounts().first?.syncStatus)
        }
        for root in roots {
            let virtualDir = root + "/virtual/notes"
            let entries = (try? FileManager.default.contentsOfDirectory(atPath: virtualDir)) ?? []
            try expect(!entries.contains { $0.contains(".tmp-") }, "no transient tmp file should reach replica \(root)")
        }
        let mountEntries = (try? FileManager.default.contentsOfDirectory(atPath: mountPath)) ?? []
        try expect(!mountEntries.contains { $0.contains(".tmp-") }, "no transient tmp file should remain in the mount dir")
    }

    /// Write-through API operations do not cause a feedback loop: the mirror write is absorbed, the
    /// status settles to `saved`, the replicas stay correct and quiescent, and the watcher still
    /// propagates a subsequent DIRECT change.
    static func testVirtualFolderLiveSyncNoFeedbackLoop() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "notes", replicaCount: 2)
        let roots = config.replicaStoreIDs.map { env.rootsByStoreID[$0]! }

        let mounts = MirroredVirtualFolderMountManager(manager: env.manager, liveSync: true, liveSyncLatency: 0.1, liveSyncSettleDelay: 0.1)
        let mountPath = env.root + "/mnt/notes"
        let mount = try mounts.mount(name: "notes", at: mountPath)

        // A write THROUGH the mount API fans out + mirrors + absorbs. It must not loop.
        _ = try mount.writeFile(relativePath: "api.txt", data: Data("via-api\n".utf8))
        for root in roots {
            try expect(fileExists(root + "/virtual/notes/api.txt"), "API write should fan out to \(root)")
        }

        // The mount settles to a quiescent `saved` state (a feedback loop would keep it syncing).
        try await waitFor("mount to settle to saved after an API write") {
            if case .saved = mounts.listMounts().first?.syncStatus { return true }
            return false
        }

        // Quiescence: the primary tree is stable across a short window (no loop re-writing it).
        let primaryRoot = env.rootsByStoreID[config.primaryStoreID]!
        let before = (try? FileManager.default.subpathsOfDirectory(atPath: primaryRoot + "/virtual/notes")) ?? []
        try await Task.sleep(nanoseconds: 400_000_000)
        let after = (try? FileManager.default.subpathsOfDirectory(atPath: primaryRoot + "/virtual/notes")) ?? []
        try expectEqual(before.sorted(), after.sorted(), "the primary tree must be stable (no feedback loop)")

        // The watcher is still functional: a subsequent DIRECT change propagates.
        try "direct-after\n".write(toFile: mountPath + "/direct.txt", atomically: true, encoding: .utf8)
        for root in roots {
            try await waitFor("post-API direct write to fan out to \(root)") {
                fileExists(root + "/virtual/notes/direct.txt")
            }
        }
    }

    /// The observable sync status transitions idle/saved -> syncing -> saved as a direct change is
    /// propagated, and the per-mount status is surfaced via listMounts + the status callback.
    static func testVirtualFolderLiveSyncStatusTransitions() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "notes", replicaCount: 2)
        let roots = config.replicaStoreIDs.map { env.rootsByStoreID[$0]! }

        let collector = StatusCollector()
        let mounts = MirroredVirtualFolderMountManager(
            manager: env.manager, liveSync: true, liveSyncLatency: 0.1, liveSyncSettleDelay: 0.1,
            onStatusChange: { _, status in collector.append(status) }
        )
        let mountPath = env.root + "/mnt/notes"
        _ = try mounts.mount(name: "notes", at: mountPath)

        // A direct change drives a syncing -> saved transition.
        try "x\n".write(toFile: mountPath + "/x.txt", atomically: true, encoding: .utf8)

        // Wait until the change has actually propagated to a replica — this proves a non-empty batch
        // ran, and every non-empty batch passes through `.syncing` (captured synchronously).
        try await waitFor("direct change to propagate to a replica") {
            roots.contains { fileExists($0 + "/virtual/notes/x.txt") }
        }
        try expect(collector.statuses.contains { if case .syncing = $0 { return true }; return false },
                   "a syncing status should be observed during propagation")

        // ...and the mount settles to a quiescent `saved`.
        try await waitFor("status to settle to saved") {
            if case .saved = mounts.listMounts().first?.syncStatus { return true }
            return false
        }
        try expect(collector.statuses.contains { if case .saved = $0 { return true }; return false },
                   "a saved status should be observed after propagation")
    }

    /// A direct change in a REMOTE (client) live-sync mount propagates over the LAN to the server,
    /// which fans it out to the primary + all replicas on disk.
    static func testVirtualFolderRemoteLiveSyncOverLAN() async throws {
        let env = try makeVirtualEnv(destinations: 3)
        let config = try env.manager.createVirtualFolder(name: "notes", replicaCount: 3)
        let roots = config.replicaStoreIDs.map { env.rootsByStoreID[$0]! }

        let server = VirtualFolderServer(manager: env.manager, port: 0)
        let port = try await server.start()
        defer { server.stop() }

        let client = VirtualFolderClient(host: "127.0.0.1", port: port)
        try await client.connect()
        defer { client.close() }

        let mounts = RemoteVirtualFolderMountManager(client: client, host: "127.0.0.1", port: port, liveSync: true, liveSyncLatency: 0.1, liveSyncSettleDelay: 0.1)
        let mountPath = env.root + "/mnt/notes"
        _ = try await mounts.mount(name: "notes", at: mountPath)

        // Write DIRECTLY into the client mount dir; it should travel over the LAN to the replicas.
        try "remote-direct\n".write(toFile: mountPath + "/remote.txt", atomically: true, encoding: .utf8)
        try FileManager.default.createDirectory(atPath: mountPath + "/sub", withIntermediateDirectories: true)
        try "nested\n".write(toFile: mountPath + "/sub/n.txt", atomically: true, encoding: .utf8)

        for root in roots {
            try await waitFor("remote direct write to fan out to \(root)") {
                fileExists(root + "/virtual/notes/remote.txt")
                    && fileExists(root + "/virtual/notes/sub/n.txt")
            }
            try expectEqual(try String(contentsOfFile: root + "/virtual/notes/remote.txt", encoding: .utf8), "remote-direct\n", "remote direct content on \(root)")
        }

        // A direct delete propagates over the LAN too.
        try FileManager.default.removeItem(atPath: mountPath + "/remote.txt")
        for root in roots {
            try await waitFor("remote direct delete to fan out to \(root)") {
                !fileExists(root + "/virtual/notes/remote.txt")
            }
        }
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

    /// Polls `condition` every `interval` seconds until it returns true or `timeout` elapses. Used by
    /// the live-sync tests to wait for asynchronous FSEvents-driven propagation without fixed sleeps.
    static func waitFor(_ message: String, timeout: TimeInterval = 10, interval: TimeInterval = 0.05, _ condition: () throws -> Bool) async throws {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if try condition() { return }
            try await Task.sleep(nanoseconds: UInt64(interval * 1_000_000_000))
        }
        throw TestFailure(message: "Timed out waiting for: \(message)")
    }

    /// True when a sync status is `.syncing` (any pending count).
    static func isSyncing(_ status: VirtualFolderSyncStatus?) -> Bool {
        if case .syncing = status { return true }
        return false
    }

    /// Recursively finds paths under `root` whose name contains `needle` (used to assert that no
    /// sibling temps / temp trees remain after commits, copies, and partial failures).
    static func findPathContaining(_ root: String, _ needle: String) -> [String] {
        var found: [String] = []
        guard let enumerator = FileManager.default.enumerator(atPath: root) else { return found }
        for case let path as String in enumerator {
            if path.contains(needle) { found.append(path) }
        }
        return found
    }

    /// A virtual-folder test environment: an engine with `destinations` attached destinations, a
    /// `VirtualFolderManager` bound to it, and a store_id -> canonical-root map for on-disk asserts.
    struct VirtualEnv {
        var root: String
        var engine: OKDiskEngine
        var manager: VirtualFolderManager
        var rootsByStoreID: [String: String]
    }

    static func makeVirtualEnv(destinations: Int) throws -> VirtualEnv {
        let root = try makeTempRoot()
        let engine = OKDiskEngine(configPath: root + "/config/destinations.json", hostname: "vhost", environment: .test)
        for i in 1...destinations {
            _ = try engine.attachDestination(.init(rootPath: root + "/dest\(i)"))
        }
        var rootsByStoreID: [String: String] = [:]
        for status in try engine.listDestinations() {
            if let storeID = status.storeID, let canonical = status.canonicalRootPath {
                rootsByStoreID[storeID] = canonical
            }
        }
        return VirtualEnv(root: root, engine: engine, manager: VirtualFolderManager(engine: engine), rootsByStoreID: rootsByStoreID)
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

/// A scheduler test double that lets tests control what `getStatus` reports (idle vs. an in-flight
/// operation) and whether `startBackup` throws, then records any scheduled-backup attempts the
/// scheduler asks it to record. Used to exercise the busy/skipped paths deterministically.
final class SchedulerProbeService: OKDiskServiceProtocol {
    struct RecordedAttempt {
        var folderID: String
        var outcome: String
        var message: String?
    }

    var recordedAttempts: [RecordedAttempt] = []
    var startBackupCalls = 0
    var reportsActiveOperation: Bool
    var startBackupError: Error?
    private let infos: [FolderScheduleInfo]

    init(infos: [FolderScheduleInfo], reportsActiveOperation: Bool = false, startBackupError: Error? = nil) {
        self.infos = infos
        self.reportsActiveOperation = reportsActiveOperation
        self.startBackupError = startBackupError
    }

    func getStatus() async -> ServiceStatus {
        ServiceStatus(
            state: reportsActiveOperation ? "operation_running" : "idle",
            detail: "",
            destinationCount: 1,
            onlineDestinationCount: 1,
            folderCount: infos.count,
            activeOperationID: reportsActiveOperation ? "busy-op" : nil
        )
    }

    func getFolderScheduleInfo() async throws -> [FolderScheduleInfo] { infos }

    func getRecentScheduledBackups(limit: Int) async -> [ScheduledBackupRecord] { [] }

    func recordScheduledBackupAttempt(folderID: String, outcome: String, message: String?) async {
        recordedAttempts.append(RecordedAttempt(folderID: folderID, outcome: outcome, message: message))
    }

    func startBackup(folderID: String?) async throws -> String {
        try await startBackup(BackupRequest(folderID: folderID))
    }

    func startBackup(_ request: BackupRequest) async throws -> String {
        startBackupCalls += 1
        if let startBackupError { throw startBackupError }
        return "probe-op"
    }

    // The remaining protocol surface is unused by the scheduler paths under test.
    func listDestinations() async throws -> [DestinationStatus] { [] }
    func attachDestination(_ request: AttachDestinationRequest) async throws -> DestinationStatus { throw OKDiskError.unrecoverable("unused in scheduler probe") }
    func removeDestination(rootPath: String) async throws {}
    func listFolders() async throws -> [FolderConfig] { [] }
    func addFolder(_ request: AddFolderRequest) async throws -> FolderConfig { throw OKDiskError.unrecoverable("unused in scheduler probe") }
    func updateFolder(_ request: UpdateFolderRequest) async throws -> FolderConfig { throw OKDiskError.unrecoverable("unused in scheduler probe") }
    func removeFolder(folderID: String) async throws {}
    func startRestore(_ request: RestoreRequest) async throws -> String { throw OKDiskError.unrecoverable("unused in scheduler probe") }
    func startVerification(_ request: VerifyRequest) async throws -> String { throw OKDiskError.unrecoverable("unused in scheduler probe") }
    func startPruneDestination(_ request: PruneDestinationRequest) async throws -> String { throw OKDiskError.unrecoverable("unused in scheduler probe") }
    func startRebuild(_ request: RebuildRequest) async throws -> String { throw OKDiskError.unrecoverable("unused in scheduler probe") }
    func cancelOperation(_ operationID: String) async throws {}
    func getOperation(_ operationID: String) async -> OperationStatus? { nil }
    func getCurrentProgress() async -> OperationProgress? { nil }
}

/// A thread-safe collector of live-sync status updates, used to assert status transitions from the
/// watcher's background queue.
final class StatusCollector: @unchecked Sendable {
    private let lock = NSLock()
    private var collected: [VirtualFolderSyncStatus] = []

    func append(_ status: VirtualFolderSyncStatus) {
        lock.lock()
        collected.append(status)
        lock.unlock()
    }

    var statuses: [VirtualFolderSyncStatus] {
        lock.lock(); defer { lock.unlock() }
        return collected
    }
}
