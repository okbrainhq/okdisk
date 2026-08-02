import Foundation
import OKDiskCore

// MARK: - M3 T3.1 mount-session tests (no real mount(2)/umount(2))
//
// The process runner and mount table are injected fakes, so these tests assert the EXACT command
// shape (uppercase -S, never lowercase -s), start-failure cleanup, and the unmount-before-gateway
// stop ordering without ever invoking /sbin/mount_webdav.

extension OKDiskCoreTestRunner {

    // MARK: - Fakes

    /// Records every invocation and returns scripted results (default: success).
    final class FakeProcessRunner: VirtualMountProcessRunning, @unchecked Sendable {
        struct Invocation: Equatable {
            var executableURL: URL
            var arguments: [String]
        }

        private let lock = NSLock()
        private var recorded: [Invocation] = []
        private let resultsByExecutable: [String: VirtualMountProcessResult]
        /// Called after recording an invocation (lets tests flip mount-table state on umount).
        var onInvoke: ((Invocation) -> Void)?

        init(results: [String: VirtualMountProcessResult] = [:]) {
            self.resultsByExecutable = results
        }

        func run(executableURL: URL, arguments: [String]) async throws -> VirtualMountProcessResult {
            let invocation = Invocation(executableURL: executableURL, arguments: arguments)
            lock.lock()
            recorded.append(invocation)
            let onInvoke = self.onInvoke
            lock.unlock()
            onInvoke?(invocation)
            return resultsByExecutable[executableURL.path] ?? VirtualMountProcessResult(terminationStatus: 0)
        }

        var invocations: [Invocation] {
            lock.lock(); defer { lock.unlock() }
            return recorded
        }

        var mountInvocation: Invocation? {
            invocations.first { $0.executableURL.path == "/sbin/mount_webdav" }
        }

        var umountInvocations: [Invocation] {
            invocations.filter { $0.executableURL.path == "/sbin/umount" }
        }
    }

    /// A scripted mount table.
    final class FakeMountTable: VirtualFolderMountTableVerifying, @unchecked Sendable {
        private let lock = NSLock()
        var verifyResult: Bool
        var mountedPaths: Set<String>

        init(verifyResult: Bool = true, mountedPaths: Set<String> = []) {
            self.verifyResult = verifyResult
            self.mountedPaths = mountedPaths
        }

        func isMounted(path: String) -> Bool {
            lock.lock(); defer { lock.unlock() }
            return mountedPaths.contains(path)
        }

        func verifyWebDAV(mountPath: String, capability: String) -> Bool {
            lock.lock(); defer { lock.unlock() }
            return verifyResult
        }

        func setMounted(_ path: String, _ mounted: Bool) {
            lock.lock()
            if mounted { mountedPaths.insert(path) } else { mountedPaths.remove(path) }
            lock.unlock()
        }
    }

    /// A tiny thread-safe event recorder for the session's `onEvent` hook.
    final class EventRecorder: @unchecked Sendable {
        private let lock = NSLock()
        private var stored: [String] = []

        func append(_ event: String) {
            lock.lock()
            stored.append(event)
            lock.unlock()
        }

        var events: [String] {
            lock.lock(); defer { lock.unlock() }
            return stored
        }

        func index(_ prefix: String) -> Int? {
            events.firstIndex { $0.hasPrefix(prefix) }
        }
    }

    // MARK: - Helpers

    /// Builds a session with injected fakes. The loopback DAV gateway really binds (127.0.0.1 only),
    /// which is what the M2 tests already do.
    static func makeMountSession(name: String = "notes", requestedPath: String,
                                 pathMode: VirtualMountPathMode = .direct,
                                 executionMode: VirtualFolderMountExecutionMode = .filesystem,
                                 runner: FakeProcessRunner,
                                 table: FakeMountTable,
                                 recorder: EventRecorder) throws -> VirtualFolderMountSession {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: name, replicaCount: 1)
        return VirtualFolderMountSession(
            name: name,
            requestedPath: requestedPath,
            backend: LocalVirtualFolderAccessBackend(manager: env.manager),
            lockBackend: LocalVirtualFolderLockBackend(),
            cache: VirtualFolderReadCache(configuration: .init(
                rootURL: URL(fileURLWithPath: env.root + "/cache", isDirectory: true))),
            pathMode: pathMode,
            executionMode: executionMode,
            processRunner: runner,
            mountTable: table,
            onEvent: { recorder.append($0) }
        )
    }

    /// Creates an empty, user-owned mountpoint dir and returns its canonical path.
    static func makeEmptyMountpoint(_ root: String, _ name: String) throws -> String {
        let path = root + "/mnt/" + name
        try FileManager.default.createDirectory(atPath: path, withIntermediateDirectories: true)
        return okdiskCanonicalExistingPath(path)
    }

    static func captureSessionError(_ operation: () async throws -> Void) async -> Error? {
        do {
            try await operation()
            return nil
        } catch {
            return error
        }
    }

    // MARK: - Exact command shape (-S, never -s)

    static func testMountSessionExactArgumentsUppercaseS() async throws {
        let root = try makeTempRoot()
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "notes", replicaCount: 1)
        let mountPath = try makeEmptyMountpoint(root, "notes")
        let runner = FakeProcessRunner()
        let table = FakeMountTable()
        let recorder = EventRecorder()
        let session = try makeMountSession(requestedPath: mountPath, runner: runner, table: table, recorder: recorder)

        let info = try await session.start()
        try expectEqual(info.state, .mounted, "session should publish mounted")
        try expectEqual(info.actualMountPath, mountPath, "actual mount path should be canonical")
        try expect(info.gatewayPort > 0, "gateway port should be bound")

        // EXACT argument shape: -S -v "OKDisk <name>" -o nodev,nosuid,noexec <rootURL> <mountPath>
        let args = try unwrap(runner.mountInvocation, "mount_webdav should be invoked").arguments
        try expectEqual(args.count, 7, "mount arguments should have exactly 7 elements, got \(args)")
        try expectEqual(args[0], "-S", "first argument must be UPPERCASE -S, got \(args[0])")
        try expectEqual(args[1], "-v", "second argument must be -v")
        try expectEqual(args[2], "OKDisk notes", "volume name must be 'OKDisk <name>'")
        try expectEqual(args[3], "-o", "fourth argument must be -o")
        try expectEqual(args[4], "nodev,nosuid,noexec", "options must be nodev,nosuid,noexec")
        try expect(args[5].hasPrefix("http://127.0.0.1:"), "root URL must be the loopback gateway, got \(args[5])")
        try expect(args[6].hasSuffix(mountPath), "mount path must be the canonical requested path, got \(args[6])")
        // Lowercase -s regression (T3.1 risk #1): never anywhere in the invocation.
        try expect(!args.contains("-s"), "lowercase -s must never appear in mount arguments")
        try expect(!args.joined(separator: " ").contains(" -s"), "no standalone lowercase -s")
        try expect(recorder.events.contains("start:verified:\(mountPath)"), "verification event should fire")
        // A true mount never starts a watcher and copies no payload under the mountpoint.
        let contents = try FileManager.default.contentsOfDirectory(atPath: mountPath)
        try expectEqual(contents.count, 0, "underlying mountpoint must stay empty during the session")

        runner.onInvoke = { invocation in
            if invocation.executableURL.path == "/sbin/umount" { table.setMounted(mountPath, false) }
        }
        try await session.stop()
        try expectEqual(await session.info().state, .stopped, "state should be stopped after stop")
    }

    // MARK: - Stop order (unmount BEFORE gateway stop)

    static func testMountSessionStopOrderUnmountBeforeGateway() async throws {
        let root = try makeTempRoot()
        let mountPath = try makeEmptyMountpoint(root, "notes")
        let runner = FakeProcessRunner()
        let table = FakeMountTable()
        let recorder = EventRecorder()
        let session = try makeMountSession(requestedPath: mountPath, runner: runner, table: table, recorder: recorder)

        let info = try await session.start()
        try expectEqual(info.state, .mounted, "session should mount")
        // The fake table keeps reporting "mounted" until the umount invocation is recorded.
        table.setMounted(mountPath, true)
        runner.onInvoke = { invocation in
            if invocation.executableURL.path == "/sbin/umount" { table.setMounted(mountPath, false) }
        }

        try await session.stop()

        let umountIndex = recorder.index("stop:umount:")
        let unmountedIndex = recorder.events.firstIndex(of: "stop:unmounted")
        let gatewayIndex = recorder.events.firstIndex(of: "stop:gateway")
        let stoppedIndex = recorder.events.firstIndex(of: "state:stopped")
        try expect(umountIndex != nil, "umount should be attempted")
        try expect(unmountedIndex != nil && gatewayIndex != nil && stoppedIndex != nil, "full stop sequence should be recorded: \(recorder.events)")
        try expect(umountIndex! < unmountedIndex!, "umount must complete before the mount table clears")
        try expect(unmountedIndex! < gatewayIndex!, "mount table must clear BEFORE the gateway stops (never stop the gateway first)")
        try expect(gatewayIndex! < stoppedIndex!, "gateway stop must precede the stopped state")
        // Non-forced umount is plain: /sbin/umount <path>.
        let umountArgs = try unwrap(runner.umountInvocations.first, "umount invocation").arguments
        try expectEqual(umountArgs, [mountPath], "non-forced umount args should be [<path>], got \(umountArgs)")
    }

    static func testMountSessionForcedStopUsesForceFlagAndKeepsOrder() async throws {
        let root = try makeTempRoot()
        let mountPath = try makeEmptyMountpoint(root, "notes")
        let runner = FakeProcessRunner()
        let table = FakeMountTable()
        let recorder = EventRecorder()
        let session = try makeMountSession(requestedPath: mountPath, runner: runner, table: table, recorder: recorder)

        _ = try await session.start()
        table.setMounted(mountPath, true)
        runner.onInvoke = { invocation in
            if invocation.executableURL.path == "/sbin/umount" { table.setMounted(mountPath, false) }
        }

        try await session.stop(force: true)

        let umountArgs = try unwrap(runner.umountInvocations.first, "umount invocation").arguments
        try expectEqual(umountArgs, ["-f", mountPath], "forced umount args should be [-f, <path>], got \(umountArgs)")
        let unmountedIndex = recorder.events.firstIndex(of: "stop:unmounted")
        let gatewayIndex = recorder.events.firstIndex(of: "stop:gateway")
        try expect(unmountedIndex != nil && gatewayIndex != nil && unmountedIndex! < gatewayIndex!,
                   "forced stop must still clear the mount table before the gateway stops: \(recorder.events)")
    }

    // MARK: - Start failures

    static func testMountSessionHelperFailureStopsGatewayAndFails() async throws {
        let root = try makeTempRoot()
        let mountPath = try makeEmptyMountpoint(root, "notes")
        let runner = FakeProcessRunner(results: [
            "/sbin/mount_webdav": VirtualMountProcessResult(terminationStatus: 42, standardError: "bad helper")
        ])
        let table = FakeMountTable()
        let recorder = EventRecorder()
        let session = try makeMountSession(requestedPath: mountPath, runner: runner, table: table, recorder: recorder)

        let error = await captureSessionError { _ = try await session.start() }
        try expect(error != nil, "helper failure should throw")
        if let sessionError = error as? VirtualFolderMountSessionError {
            try expectEqual(sessionError, .helperFailed(status: 42, stderr: "bad helper"), "helper failure error details")
        } else {
            throw TestFailure(message: "expected VirtualFolderMountSessionError, got \(String(describing: error))")
        }
        try expectEqual(await session.info().state, .failed, "state should be failed")
        try expect(recorder.events.contains("stop:gateway"), "gateway must be stopped on failure")
        // The helper may have partially mounted before exiting non-zero: a best-effort umount is
        // attempted (harmless when nothing is mounted — the fake table reports it as gone).
        try expectEqual(runner.umountInvocations.count, 1, "best-effort umount must be attempted after a helper failure")
        // The mountpoint stays empty (no payload was ever copied).
        try expectEqual(try FileManager.default.contentsOfDirectory(atPath: mountPath).count, 0, "mountpoint stays empty")
    }

    static func testMountSessionVerificationFailureUnmountsBestEffort() async throws {
        let root = try makeTempRoot()
        let mountPath = try makeEmptyMountpoint(root, "notes")
        let runner = FakeProcessRunner() // helper succeeds...
        let table = FakeMountTable(verifyResult: false) // ...but statfs verification fails
        let recorder = EventRecorder()
        let session = try makeMountSession(requestedPath: mountPath, runner: runner, table: table, recorder: recorder)

        let error = await captureSessionError { _ = try await session.start() }
        try expect(error != nil, "verification failure should throw")
        if let sessionError = error as? VirtualFolderMountSessionError {
            try expectEqual(sessionError, .mountVerificationFailed(mountPath), "verification failure error")
        } else {
            throw TestFailure(message: "expected VirtualFolderMountSessionError, got \(String(describing: error))")
        }
        try expectEqual(await session.info().state, .failed, "state should be failed")
        // The helper may have mounted: best-effort umount + gateway stop, and never mounted.
        try expectEqual(runner.umountInvocations.count, 1, "best-effort umount must be attempted after a helper success + verify mismatch")
        try expect(recorder.events.contains("stop:gateway"), "gateway must be stopped")
        try expect(!recorder.events.contains("state:mounted"), "a failed verification must never publish mounted")
    }

    static func testMountSessionRejectsNonEmptyAndAlreadyMountedPaths() async throws {
        let root = try makeTempRoot()
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "notes", replicaCount: 1)

        // Non-empty directory → rejected before the helper runs.
        let nonEmpty = env.root + "/mnt/nonempty"
        try FileManager.default.createDirectory(atPath: nonEmpty, withIntermediateDirectories: true)
        try "stray".write(toFile: nonEmpty + "/stray.txt", atomically: true, encoding: .utf8)
        let runner = FakeProcessRunner()
        let recorder = EventRecorder()
        let session = try makeMountSession(requestedPath: nonEmpty, runner: runner, table: FakeMountTable(), recorder: recorder)
        let error = await captureSessionError { _ = try await session.start() }
        try expect(error != nil, "non-empty path should be rejected")
        try expectEqual(runner.invocations.count, 0, "the helper must not run for a non-empty path")
        try expectEqual(await session.info().state, .failed, "state should be failed")

        // Already-mounted path → rejected before the helper runs.
        let mountedPath = try makeEmptyMountpoint(root, "taken")
        let table = FakeMountTable()
        table.setMounted(mountedPath, true)
        let runner2 = FakeProcessRunner()
        let recorder2 = EventRecorder()
        let session2 = try makeMountSession(requestedPath: mountedPath, runner: runner2, table: table, recorder: recorder2)
        let error2 = await captureSessionError { _ = try await session2.start() }
        try expect(error2 != nil, "already-mounted path should be rejected")
        if let sessionError = error2 as? VirtualFolderMountSessionError {
            try expectEqual(sessionError, .pathAlreadyMounted(mountedPath), "already-mounted error")
        } else {
            throw TestFailure(message: "expected pathAlreadyMounted, got \(String(describing: error2))")
        }
        try expectEqual(runner2.invocations.count, 0, "the helper must not run for an already-mounted path")
    }

    static func testMountSessionVolumesModeMountsAndSymlinks() async throws {
        // M5: .volumes mounts under /Volumes/OKDisk <name>[-N] and exposes the requested path as a
        // symlink; unmount removes the symlink only after the volume is unmounted.
        let root = try makeTempRoot()
        let uniqueName = "notes-\(UUID().uuidString.prefix(8))"
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: uniqueName, replicaCount: 1)
        let requestedPath = try makeEmptyMountpoint(root, "notes")
        let runner = FakeProcessRunner()
        let table = FakeMountTable()
        let recorder = EventRecorder()
        let session = try makeMountSession(name: uniqueName, requestedPath: requestedPath,
                                           pathMode: .volumes, runner: runner, table: table, recorder: recorder)

        let info = try await session.start()
        let expectedVolume = "/Volumes/OKDisk \(uniqueName)"
        try expectEqual(info.state, .mounted, "volumes session should publish mounted")
        try expectEqual(info.actualMountPath, expectedVolume, "actual mount path should be the /Volumes path")
        try expectEqual(info.requestedPath, requestedPath, "requested path preserved")

        // The helper was invoked against the /Volumes path, not the requested path.
        let args = try unwrap(runner.mountInvocation, "mount_webdav invocation").arguments
        try expectEqual(args[6], expectedVolume, "helper mount path must be the /Volumes path, got \(args[6])")
        try expect(!args.contains("-s"), "lowercase -s must never appear")

        // A symlink at the requested path points at the /Volumes mount.
        let destination = try unwrap(try? FileManager.default.destinationOfSymbolicLink(atPath: requestedPath),
                                     "requested path should be a symlink")
        try expectEqual(destination, expectedVolume, "symlink must point at the /Volumes mount")
        try expect(recorder.events.contains("start:symlink:\(requestedPath) -> \(expectedVolume)"), "symlink event recorded")

        // Unmount: umount the volume first (poll clears), THEN remove the symlink.
        table.setMounted(expectedVolume, true)
        runner.onInvoke = { invocation in
            if invocation.executableURL.path == "/sbin/umount" { table.setMounted(expectedVolume, false) }
        }
        try await session.stop()
        try expectEqual(await session.info().state, .stopped, "state should be stopped")
        try expect(!FileManager.default.fileExists(atPath: requestedPath), "symlink removed after unmount")
        let umountIndex = recorder.index("stop:umount:")
        let unmountedIndex = recorder.events.firstIndex(of: "stop:unmounted")
        let gatewayIndex = recorder.events.firstIndex(of: "stop:gateway")
        try expect(umountIndex != nil && unmountedIndex != nil && gatewayIndex != nil,
                   "full stop sequence recorded: \(recorder.events)")
        try expect(umountIndex! < unmountedIndex! && unmountedIndex! < gatewayIndex!,
                   "unmount must complete before the symlink removal and gateway stop: \(recorder.events)")
    }

    static func testMountSessionVolumesPathPicksFreeSuffix() async throws {
        // pickVolumesPath is hermetic: tests cannot create /Volumes entries (root-owned), so the
        // plain path is chosen when free, and a live-mountpoint base (via the fake table) suffixes.
        let uniqueName = "notes-\(UUID().uuidString.prefix(8))"
        let base = "/Volumes/OKDisk \(uniqueName)"
        let table = FakeMountTable()
        let picked = try VirtualFolderMountSession.pickVolumesPath(name: uniqueName, mountTable: table)
        try expectEqual(picked, base, "free /Volumes path should be used as-is, got \(picked)")
        let table2 = FakeMountTable()
        table2.setMounted(base, true)
        let picked2 = try VirtualFolderMountSession.pickVolumesPath(name: uniqueName, mountTable: table2)
        try expectEqual(picked2, base + "-1", "taken base should suffix to -1, got \(picked2)")
    }

    // MARK: - State transitions

    static func testMountSessionStateTransitions() async throws {
        let root = try makeTempRoot()
        let mountPath = try makeEmptyMountpoint(root, "notes")
        let runner = FakeProcessRunner()
        let table = FakeMountTable()
        let recorder = EventRecorder()
        let session = try makeMountSession(requestedPath: mountPath, runner: runner, table: table, recorder: recorder)

        try expectEqual(await session.info().state, .starting, "initial state should be starting")
        let info = try await session.start()
        try expectEqual(info.state, .mounted, "start publishes mounted")
        try expectEqual(await session.info().state, .mounted, "info reflects mounted")
        try expect(recorder.events.contains("state:mounted"), "mounted event recorded")

        table.setMounted(mountPath, true)
        runner.onInvoke = { invocation in
            if invocation.executableURL.path == "/sbin/umount" { table.setMounted(mountPath, false) }
        }
        try await session.stop()
        try expect(recorder.events.contains("stop:begin"), "unmounting begins with stop:begin")
        try expect(recorder.events.contains("state:stopped"), "stopped event recorded")
        try expectEqual(await session.info().state, .stopped, "final state should be stopped")
        // stop is idempotent.
        try await session.stop()
        try expectEqual(await session.info().state, .stopped, "second stop keeps stopped")
    }

    // MARK: - Gateway-only mode (env-gated non-interactive e2e; NO mount(2)/umount(2))

    /// The gateway-only execution mode starts the loopback DAV gateway and NOTHING else: no helper,
    /// no mount-table read, no symlink. The live response exposes the capability URL and marks
    /// `filesystemMounted == false`; stop cancels the DAV server with zero helper invocations.
    static func testMountSessionGatewayOnlyServesDAVWithoutMount() async throws {
        let root = try makeTempRoot()
        let mountPath = try makeEmptyMountpoint(root, "notes")
        let runner = FakeProcessRunner()
        let table = FakeMountTable()
        let recorder = EventRecorder()
        let session = try makeMountSession(requestedPath: mountPath, executionMode: .gatewayOnly,
                                           runner: runner, table: table, recorder: recorder)

        let info = try await session.start()
        try expectEqual(info.state, .mounted, "gateway-only publishes mounted")
        try expectEqual(info.filesystemMounted, false, "gateway-only marker must be false")
        try expect(info.gatewayPort > 0, "gateway port must be bound")
        let rootURL = try unwrap(info.gatewayRootURL, "gateway-only response must expose the capability URL")
        try expect(rootURL.hasPrefix("http://127.0.0.1:\(info.gatewayPort)/dav/v1/"), "root URL shape, got \(rootURL)")
        try expect(rootURL.hasSuffix("/"), "root URL must end with a slash")
        // The capability is a random 256-bit base64url value (43 chars) embedded in the path.
        let trimmed = rootURL.hasSuffix("/") ? String(rootURL.dropLast()) : rootURL
        let capability = trimmed.split(separator: "/").last.map(String.init) ?? ""
        try expectEqual(capability.count, 43, "capability must be 43 base64url chars, got '\(capability)'")

        // The live loopback gateway really serves the DAV protocol (raw TCP, no URLSession).
        let client = VirtualFolderDAVTestClient(port: info.gatewayPort)
        try await client.connect()
        defer { client.close() }
        try await client.send("OPTIONS /dav/v1/\(capability)/ HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")
        let response = try unwrap(try await client.readResponse(), "OPTIONS response")
        try expectEqual(response.status, 200, "OPTIONS should be 200")
        try expectEqual(response.header("DAV"), "1, 2", "OPTIONS DAV class")

        // Stop cancels the gateway without reading or changing the mount table.
        try await session.stop()
        try expectEqual(await session.info().state, .stopped, "state should be stopped")
        try expectEqual(runner.invocations.count, 0, "gateway-only must never invoke mount_webdav or umount")
        try expectEqual(runner.mountInvocation, nil, "no mount helper invocation")
        try expectEqual(runner.umountInvocations.count, 0, "no umount invocation")
        try expect(!recorder.events.contains { $0.hasPrefix("stop:umount") }, "no umount events in gateway-only stop")
        try expectEqual(try FileManager.default.contentsOfDirectory(atPath: mountPath).count, 0,
                        "the label directory must stay empty (nothing is mounted there)")
    }

    /// The capability URL must appear ONLY on a live gateway-only (env-gated) response: a
    /// registry-reconstructed production record encodes without it, and the marker flips false only
    /// in gateway-only mode.
    static func testGatewayOnlyInfoJSONExposesURLOnlyInTestMode() async throws {
        let root = try makeTempRoot()
        let mountPath = try makeEmptyMountpoint(root, "notes")
        let encoder = JSONEncoder()

        // Filesystem mode (production): the marker is true, and a registry-reconstructed broker
        // record (the `list`/`doctor` path with no live session) never carries the capability URL.
        let fsRunner = FakeProcessRunner()
        let fsTable = FakeMountTable()
        let fsSession = try makeMountSession(requestedPath: mountPath, runner: fsRunner, table: fsTable,
                                             recorder: EventRecorder())
        let fsInfo = try await fsSession.start()
        try expectEqual(fsInfo.filesystemMounted, true, "filesystem info marks filesystemMounted true")
        let fsJSON = String(decoding: try encoder.encode(fsInfo), as: UTF8.self)
        try expect(fsJSON.contains("\"filesystemMounted\":true"), "filesystem info encodes filesystemMounted true")
        let entry = VirtualFolderMountRegistryEntry(
            schemaVersion: 2, sessionID: fsInfo.sessionID, name: fsInfo.name,
            mode: .onDemandLocal, requestedPath: fsInfo.requestedPath,
            actualMountPath: fsInfo.actualMountPath, ownerPID: 0, ownerProcessStartTime: 0,
            gatewayPort: fsInfo.gatewayPort, capabilityHash: "hash", mountedAt: fsInfo.mountedAt,
            state: "mounted", failure: nil
        )
        let recordJSON = String(decoding: try encoder.encode(VirtualFolderBrokerMountRecord(entry: entry)), as: UTF8.self)
        try expect(!recordJSON.contains("gatewayRootURL"), "a registry-reconstructed record must never encode the capability URL")
        try expect(recordJSON.contains("\"filesystemMounted\":true"), "reconstructed records report filesystemMounted true")
        fsTable.setMounted(mountPath, true)
        fsRunner.onInvoke = { invocation in
            if invocation.executableURL.path == "/sbin/umount" { fsTable.setMounted(mountPath, false) }
        }
        try await fsSession.stop()

        // Gateway-only mode (env-gated test): the URL IS present, filesystemMounted false.
        let gwRunner = FakeProcessRunner()
        let gwTable = FakeMountTable()
        let gwSession = try makeMountSession(requestedPath: mountPath, executionMode: .gatewayOnly,
                                             runner: gwRunner, table: gwTable, recorder: EventRecorder())
        let gwInfo = try await gwSession.start()
        let gwJSON = String(decoding: try encoder.encode(gwInfo), as: UTF8.self)
        try expect(gwJSON.contains("gatewayRootURL"), "gateway-only info must expose the capability URL")
        try expect(gwJSON.contains("\"filesystemMounted\":false"), "gateway-only info marks filesystemMounted false")
        try await gwSession.stop()
        try expectEqual(gwRunner.invocations.count, 0, "gateway-only session must never invoke helpers")
    }
}
