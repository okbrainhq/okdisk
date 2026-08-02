import Darwin
import Foundation
import OKDiskCore

// MARK: - M5 T5.1/T5.3 broker protocol + lifecycle tests
//
// These tests run the broker IN-PROCESS over a temporary Unix-domain control socket with injected
// process runner + mount table fakes — they never invoke /sbin/mount_webdav or mount(2).

extension OKDiskCoreTestRunner {

    // MARK: - Broker fakes

    /// A scriptable mount table with `stat` support (the broker validates capability hashes via
    /// `stat`; the M3 fake only scripts isMounted/verifyWebDAV).
    final class BrokerTestMountTable: VirtualFolderMountTableVerifying, @unchecked Sendable {
        private let lock = NSLock()
        var verifyResult: Bool
        var mountedPaths: Set<String>
        var rows: [String: VirtualFolderMountTableRow]

        init(verifyResult: Bool = true, mountedPaths: Set<String> = [],
             rows: [String: VirtualFolderMountTableRow] = [:]) {
            self.verifyResult = verifyResult
            self.mountedPaths = mountedPaths
            self.rows = rows
        }

        func isMounted(path: String) -> Bool {
            lock.lock(); defer { lock.unlock() }
            return mountedPaths.contains(path)
        }

        func verifyWebDAV(mountPath: String, capability: String) -> Bool {
            lock.lock(); defer { lock.unlock() }
            return verifyResult
        }

        func stat(at path: String) -> VirtualFolderMountTableRow? {
            lock.lock(); defer { lock.unlock() }
            return rows[path]
        }

        func setMounted(_ path: String, _ mounted: Bool) {
            lock.lock()
            if mounted { mountedPaths.insert(path) } else { mountedPaths.remove(path) }
            lock.unlock()
        }

        func setRow(_ path: String, _ row: VirtualFolderMountTableRow) {
            lock.lock(); rows[path] = row; lock.unlock()
        }
    }

    /// Builds a broker-owned registry entry (schema v3) with broker ownership fields.
    static func brokerRegistryEntry(name: String, pid: Int32, startTime: Double,
                                    actualPath: String, socketPath: String?,
                                    mode: VirtualFolderMountRegistryMode = .onDemandLocal,
                                    state: String = "mounted",
                                    capabilityHash: String = "hash") -> VirtualFolderMountRegistryEntry {
        VirtualFolderMountRegistryEntry(
            schemaVersion: 3,
            sessionID: UUID().uuidString,
            name: name,
            mode: mode,
            requestedPath: "/mnt/\(name)",
            actualMountPath: actualPath,
            ownerPID: pid,
            ownerProcessStartTime: startTime,
            gatewayPort: 0,
            capabilityHash: capabilityHash,
            mountedAt: okdiskNowUTC(),
            state: state,
            failure: nil,
            brokerPID: pid,
            brokerProcessStartTime: startTime,
            socketPath: socketPath,
            backendKind: "local",
            backendIdentity: "local:test",
            skippedReplicas: []
        )
    }

    /// A SHORT socket path: `sockaddr_un.sun_path` is 104 bytes on Darwin, and the temp roots used by
    /// the tests are too long to host a socket file, so broker sockets live under a short /tmp name.
    static func makeBrokerSocketPath() -> String {
        "/tmp/okdisk-m5-\(UUID().uuidString.prefix(12)).sock"
    }

    // MARK: - Framing round trip

    static func testBrokerProtocolFramingRoundTrip() async throws {
        let request = VirtualFolderBrokerRequest(id: "abc-123", method: VirtualFolderBrokerRequest.methodPing)
        let payload = try JSONEncoder().encode(request)
        let framed = try VirtualFolderBrokerFraming.encode(request)
        try expectEqual(framed.count, 4 + payload.count, "frame = 4-byte length + payload")

        // A socketpair feeds readFrame() byte-exact data.
        var fds = [Int32](repeating: 0, count: 2)
        try expectEqual(fds.withUnsafeMutableBufferPointer { socketpair(AF_UNIX, SOCK_STREAM, 0, $0.baseAddress!) }, 0, "socketpair")
        defer { close(fds[0]); close(fds[1]) }
        framed.withUnsafeBytes { _ = write(fds[1], $0.baseAddress, framed.count) }
        let readBack = try unwrap(try VirtualFolderBrokerFraming.readFrame(from: fds[0]), "frame payload")
        let decoded = try JSONDecoder().decode(VirtualFolderBrokerRequest.self, from: readBack)
        try expectEqual(decoded, request, "request round-trips through the framing")

        // An oversize length prefix is rejected without allocating the payload.
        var bad = Data()
        var oversized = UInt32(VirtualFolderBrokerFraming.maxFrameLength + 1).bigEndian
        withUnsafeBytes(of: &oversized) { bad.append(contentsOf: $0) }
        bad.withUnsafeBytes { _ = write(fds[1], $0.baseAddress, bad.count) }
        var threw = false
        do { _ = try VirtualFolderBrokerFraming.readFrame(from: fds[0]) } catch { threw = true }
        try expect(threw, "oversize frame prefix must be rejected")

        // A corrupt request body (valid length, invalid JSON) decodes as a protocol error, not a crash.
        var garbage = Data()
        var length = UInt32(8).bigEndian
        withUnsafeBytes(of: &length) { garbage.append(contentsOf: $0) }
        garbage.append(Data("not json".utf8))
        garbage.withUnsafeBytes { _ = write(fds[1], $0.baseAddress, garbage.count) }
        var decodeFailed = false
        do {
            let raw = try unwrap(try VirtualFolderBrokerFraming.readFrame(from: fds[0]), "frame")
            _ = try JSONDecoder().decode(VirtualFolderBrokerRequest.self, from: raw)
        } catch {
            decodeFailed = true
        }
        try expect(decodeFailed, "invalid JSON body must fail to decode")
    }

    // MARK: - In-process broker round trip (control socket)

    static func testBrokerControlRoundTripInProcess() async throws {
        let root = try makeTempRoot()
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "notes", replicaCount: 1)

        let socketPath = makeBrokerSocketPath()
        let registryPath = root + "/okdisk-vfolder-mounts.json"
        let runner = FakeProcessRunner()
        let table = BrokerTestMountTable()
        let logCollector = LogCollector()
        let config = VirtualFolderMountBroker.Configuration(
            configDirectory: root,
            registryPath: registryPath,
            socketPath: socketPath,
            processRunner: runner,
            mountTable: table,
            cacheRootOverride: root + "/cache",
            onLog: { message in logCollector.append(message) }
        )
        let broker = VirtualFolderMountBroker(engine: env.engine, configuration: config)
        try await broker.start()

        let client = VirtualFolderBrokerControlClient(socketPath: socketPath)
        defer { _ = try? client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodShutdown)) }

        // ping
        let pong = try unwrap(client.ping(), "broker should answer ping")
        try expectEqual(pong.brokerPID, getpid(), "in-process broker PID")
        try expectEqual(pong.socketPath, socketPath, "pong carries the socket path")
        try expectEqual(pong.schemaVersion, VirtualFolderMountBroker.registrySchemaVersion, "pong schema version")

        // mountLocal over the control socket.
        let mountPath = root + "/mnt/notes"
        try FileManager.default.createDirectory(atPath: mountPath, withIntermediateDirectories: true)
        let canonicalMountPath = okdiskCanonicalExistingPath(mountPath)
        let mountResponse = try client.send(VirtualFolderBrokerRequest(
            id: UUID().uuidString,
            method: VirtualFolderBrokerRequest.methodMountLocal,
            mount: VirtualFolderBrokerMountRequest(name: "notes", requestedPath: mountPath, pathMode: .direct)
        ))
        let mounted = try unwrap(mountResponse.mount, "mount record")
        try expectEqual(mounted.name, "notes", "record name")
        try expectEqual(mounted.actualMountPath, canonicalMountPath, "direct mount path is canonical")
        try expectEqual(mounted.state, "mounted", "state")
        try expectEqual(mounted.backendKind, "local", "backend kind")
        try expect(mounted.gatewayPort > 0, "gateway port bound")
        try expectEqual(mounted.requestedPath, mountPath, "requested path preserves the user's input")

        // The registry entry carries broker ownership fields (schema v3).
        let entry = try unwrap(VirtualFolderMountRegistry(path: registryPath).entry(name: "notes", mode: .onDemandLocal), "registry entry")
        try expectEqual(entry.schemaVersion, 3, "broker entries are schema v3")
        try expectEqual(entry.brokerPID, getpid(), "broker PID recorded")
        try expectEqual(entry.socketPath, socketPath, "socket path recorded")
        try expectEqual(entry.backendIdentity, "local:" + okdiskSHA256Hex(root), "backend identity")

        // Duplicate mount is rejected through the broker (the client surfaces it as brokerRejected).
        do {
            _ = try client.send(VirtualFolderBrokerRequest(
                id: UUID().uuidString,
                method: VirtualFolderBrokerRequest.methodMountLocal,
                mount: VirtualFolderBrokerMountRequest(name: "notes", requestedPath: root + "/mnt/notes2", pathMode: .direct)
            ))
            throw TestFailure(message: "duplicate mount must be rejected")
        } catch let error as VirtualFolderBrokerError {
            if case .brokerRejected(let code, _) = error {
                try expectEqual(code, "mountFailed", "duplicate mount error code")
            } else {
                throw TestFailure(message: "expected brokerRejected for the duplicate mount, got \(error)")
            }
        }

        // list
        let listed = try client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodList)).mounts ?? []
        try expect(listed.contains { $0.name == "notes" }, "list includes the mount")

        // doctor on the mount dir
        let doctorResponse = try client.send(VirtualFolderBrokerRequest(
            id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodDoctor, doctorPath: mountPath
        ))
        let report = try unwrap(doctorResponse.doctor, "doctor report")
        try expect(report.brokerAlive, "broker alive in doctor")
        try expectEqual(report.brokerPID, getpid(), "doctor broker PID")
        try expectEqual(report.socketPath, socketPath, "doctor socket path")
        let pathDoctor = try unwrap(report.path, "path doctor")
        try expect(pathDoctor.exists, "mount dir exists")
        try expect(pathDoctor.isDirectory, "mount dir is a directory")
        try expect(pathDoctor.isUserOwned, "mount dir is user-owned")
        try expect(pathDoctor.isEmpty, "mount dir is empty")
        try expectEqual(pathDoctor.directPathCaveat, okdiskMacOS26_4OrLater(), "direct-path caveat matches the OS check")
        try expect(report.mounts.contains { $0.name == "notes" }, "doctor lists the mount")
        try expect(report.staleMounts.isEmpty, "no stale mounts in doctor")

        // unmount over the control socket (fake table clears on umount)
        table.setMounted(canonicalMountPath, true)
        runner.onInvoke = { invocation in
            if invocation.executableURL.path == "/sbin/umount" { table.setMounted(canonicalMountPath, false) }
        }
        let unmounted = try client.send(VirtualFolderBrokerRequest(
            id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodUnmount, name: "notes", force: false
        )).mount
        try expectEqual(unmounted?.name, "notes", "unmount record name")
        try expect(VirtualFolderMountRegistry(path: registryPath).entry(name: "notes", mode: .onDemandLocal) == nil,
                   "registry entry removed after unmount")
        let afterList = try client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodList)).mounts ?? []
        try expect(!afterList.contains { $0.name == "notes" }, "list no longer includes the unmounted folder")

        // shutdown: socket removed, ping fails.
        _ = try client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodShutdown))
        try await Task.sleep(nanoseconds: 200_000_000)
        try expect(!FileManager.default.fileExists(atPath: socketPath), "socket file removed after shutdown")
        try expect(client.ping() == nil, "ping fails after shutdown")
        try expect(logCollector.messages.contains { $0.contains("mounted notes") }, "broker logged the mount: \(logCollector.messages)")
    }

    // MARK: - Registry validation / recovery

    static func testBrokerReconcileValidatesRegistry() async throws {
        let root = try makeTempRoot()
        let env = try makeVirtualEnv(destinations: 1)
        let socketPath = root + "/broker.sock"
        let registryPath = root + "/okdisk-vfolder-mounts.json"
        let table = BrokerTestMountTable()
        let deadPath = root + "/mnt/dead"
        let livePath = root + "/mnt/live"
        try FileManager.default.createDirectory(atPath: deadPath, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(atPath: livePath, withIntermediateDirectories: true)
        table.setMounted(livePath, true)

        let now = okdiskProcessStartTime(pid: getpid()) ?? 0
        let registry = VirtualFolderMountRegistry(path: registryPath)
        // 1) Dead owner, mount absent -> pruned.
        try registry.addEntry(brokerRegistryEntry(name: "dead", pid: 999_999, startTime: 123, actualPath: deadPath, socketPath: socketPath))
        // 2) Dead owner, mount STILL LIVE -> kept and marked stale (force-unmount can clean it).
        try registry.addEntry(brokerRegistryEntry(name: "stale-mount", pid: 999_999, startTime: 123, actualPath: livePath, socketPath: socketPath))
        // 3) Live owner (this process) -> kept.
        try registry.addEntry(brokerRegistryEntry(name: "mine", pid: getpid(), startTime: now, actualPath: livePath, socketPath: socketPath))
        // 4) Reused PID: same PID as this process but a DIFFERENT start time -> identity fails; mount
        //    absent -> pruned (a reused PID is never trusted).
        try registry.addEntry(brokerRegistryEntry(name: "reused", pid: getpid(), startTime: now + 1.0, actualPath: deadPath, socketPath: socketPath))

        let config = VirtualFolderMountBroker.Configuration(
            configDirectory: root, registryPath: registryPath, socketPath: socketPath,
            processRunner: FakeProcessRunner(), mountTable: table
        )
        let broker = VirtualFolderMountBroker(engine: env.engine, configuration: config)
        await broker.reconcile()

        let after = VirtualFolderMountRegistry(path: registryPath).load()
        let names = Set(after.entries.map { $0.name })
        try expect(!names.contains("dead"), "dead owner + absent mount must be pruned")
        try expect(names.contains("stale-mount"), "dead owner + live mount kept for force-unmount")
        try expectEqual(after.entries.first { $0.name == "stale-mount" }?.state, "stale", "live-mount entry marked stale")
        try expect(names.contains("mine"), "live-owner entry kept")
        try expect(!names.contains("reused"), "reused PID (wrong start time) must be pruned")
    }

    static func testBrokerReconcileCorruptRegistryNonFatal() async throws {
        let root = try makeTempRoot()
        let env = try makeVirtualEnv(destinations: 1)
        let registryPath = root + "/okdisk-vfolder-mounts.json"
        try "{ this is not json at all".write(toFile: registryPath, atomically: true, encoding: .utf8)
        let config = VirtualFolderMountBroker.Configuration(
            configDirectory: root, registryPath: registryPath, socketPath: root + "/broker.sock",
            processRunner: FakeProcessRunner(), mountTable: BrokerTestMountTable()
        )
        let broker = VirtualFolderMountBroker(engine: env.engine, configuration: config)
        await broker.reconcile()   // must not crash
        // The corrupt file is preserved for diagnostics and the registry remains writable.
        let files = try FileManager.default.contentsOfDirectory(atPath: root)
        try expect(files.contains { $0.hasPrefix("okdisk-vfolder-mounts.json.corrupt-") },
                   "corrupt registry preserved for diagnostics, got: \(files)")
        let registry = VirtualFolderMountRegistry(path: registryPath)
        try registry.addEntry(brokerRegistryEntry(name: "fresh", pid: getpid(), startTime: 0, actualPath: root + "/mnt/x", socketPath: nil))
        try expect(registry.entry(name: "fresh", mode: .onDemandLocal) != nil, "registry writable after corrupt load")
    }

    // MARK: - Doctor on synthetic states

    static func testBrokerDoctorSyntheticStates() async throws {
        let root = try makeTempRoot()
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "docs", replicaCount: 1)
        let socketPath = makeBrokerSocketPath()
        let registryPath = root + "/okdisk-vfolder-mounts.json"
        let runner = FakeProcessRunner()
        let table = BrokerTestMountTable()
        let config = VirtualFolderMountBroker.Configuration(
            configDirectory: root, registryPath: registryPath, socketPath: socketPath,
            processRunner: runner, mountTable: table, cacheRootOverride: root + "/cache"
        )
        let broker = VirtualFolderMountBroker(engine: env.engine, configuration: config)
        try await broker.start()
        let client = VirtualFolderBrokerControlClient(socketPath: socketPath)
        defer { _ = try? client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodShutdown)) }

        // A live session + a dead-owner entry whose filesystem is still mounted (stale).
        let mountPath = root + "/mnt/docs"
        try FileManager.default.createDirectory(atPath: mountPath, withIntermediateDirectories: true)
        _ = try client.send(VirtualFolderBrokerRequest(
            id: UUID().uuidString,
            method: VirtualFolderBrokerRequest.methodMountLocal,
            mount: VirtualFolderBrokerMountRequest(name: "docs", requestedPath: mountPath, pathMode: .direct)
        ))

        let stalePath = root + "/mnt/stale"
        try FileManager.default.createDirectory(atPath: stalePath, withIntermediateDirectories: true)
        let staleRow = VirtualFolderMountTableRow(filesystemType: "webdav", mountPoint: stalePath, source: "http://127.0.0.1:9999/dav/v1/cap-stale/")
        table.setMounted(stalePath, true)
        table.setRow(stalePath, staleRow)
        // The entry's capability hash must match the LIVE mount source hash for it to count as a
        // stale OKDisk mount (dead owner, still-mounted filesystem).
        try VirtualFolderMountRegistry(path: registryPath).addEntry(
            brokerRegistryEntry(name: "stale-other", pid: 999_999, startTime: 123, actualPath: stalePath,
                                socketPath: socketPath, capabilityHash: okdiskSHA256Hex(staleRow.source))
        )

        let response = try client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodDoctor))
        let report = try unwrap(response.doctor, "doctor report")
        try expect(report.brokerAlive, "broker alive")
        // The stale entry's mount row is a live WebDAV mount whose capability hash matches the entry.
        try expect(report.staleMounts.contains { $0.name == "stale-other" }, "doctor reports the stale mounted filesystem: \(report.staleMounts)")
        try expect(report.mounts.contains { $0.name == "docs" }, "doctor lists the live session")
        // helperPresent is environment-dependent (the test host may or may not have mount_webdav) —
        // assert only that it is a stable Bool and that the socket/identity fields are populated.
        try expect(report.helperPresent == FileManager.default.isExecutableFile(atPath: "/sbin/mount_webdav"),
                   "helperPresent matches the live helper check")
        try expect(!report.osVersion.isEmpty, "OS version reported")
        try expect(report.guiSessionActive == okdiskConsoleSessionActive(), "GUI-session heuristic matches the live check")
    }

    // MARK: - Shutdown invariant (unmount before gateway stop; entry kept on failure)

    /// Broker `shutdown` with a live session: umount must be invoked and the registry entry only
    /// removed after the mount-table row disappears. When the umount FAILS the entry is KEPT
    /// (state `unmounting` + failure) so `unmount --force` can clean up — the gateway is never
    /// considered stopped under a live mount, and a failed stop never orphans the filesystem.
    static func testBrokerShutdownUnmountsFirstAndKeepsEntryOnFailure() async throws {
        let root = try makeTempRoot()
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "notes", replicaCount: 1)
        let socketPath = makeBrokerSocketPath()
        let registryPath = root + "/okdisk-vfolder-mounts.json"
        let runner = FakeProcessRunner()
        let table = BrokerTestMountTable()
        let config = VirtualFolderMountBroker.Configuration(
            configDirectory: root, registryPath: registryPath, socketPath: socketPath,
            processRunner: runner, mountTable: table, cacheRootOverride: root + "/cache"
        )
        let broker = VirtualFolderMountBroker(engine: env.engine, configuration: config)
        try await broker.start()
        let client = VirtualFolderBrokerControlClient(socketPath: socketPath)

        // Mount a live session.
        let mountPath = root + "/mnt/notes"
        try FileManager.default.createDirectory(atPath: mountPath, withIntermediateDirectories: true)
        let canonical = okdiskCanonicalExistingPath(mountPath)
        _ = try client.send(VirtualFolderBrokerRequest(
            id: UUID().uuidString,
            method: VirtualFolderBrokerRequest.methodMountLocal,
            mount: VirtualFolderBrokerMountRequest(name: "notes", requestedPath: mountPath, pathMode: .direct)
        ))
        try expect(VirtualFolderMountRegistry(path: registryPath).entry(name: "notes", mode: .onDemandLocal) != nil,
                   "entry present while mounted")

        // Shutdown with a CLEAN unmount: umount invoked, row clears, entry removed.
        table.setMounted(canonical, true)
        runner.onInvoke = { invocation in
            if invocation.executableURL.path == "/sbin/umount" { table.setMounted(canonical, false) }
        }
        _ = try client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodShutdown))
        try expect(runner.umountInvocations.count >= 1, "shutdown must run /sbin/umount before anything else")
        try expect(VirtualFolderMountRegistry(path: registryPath).entry(name: "notes", mode: .onDemandLocal) == nil,
                   "entry removed only after the mount table cleared")
        try expect(!FileManager.default.fileExists(atPath: socketPath), "socket removed after shutdown")

        // Second broker, FAILED unmount: entry kept with state `unmounting` + failure.
        let socket2 = makeBrokerSocketPath()
        let registry2 = root + "/reg2.json"
        let failingRunner = FakeProcessRunner(results: [
            "/sbin/umount": VirtualMountProcessResult(terminationStatus: 1, standardError: "Operation not permitted")
        ])
        let table2 = BrokerTestMountTable()
        let config2 = VirtualFolderMountBroker.Configuration(
            configDirectory: root, registryPath: registry2, socketPath: socket2,
            processRunner: failingRunner, mountTable: table2, cacheRootOverride: root + "/cache"
        )
        let broker2 = VirtualFolderMountBroker(engine: env.engine, configuration: config2)
        try await broker2.start()
        let client2 = VirtualFolderBrokerControlClient(socketPath: socket2)
        _ = try client2.send(VirtualFolderBrokerRequest(
            id: UUID().uuidString,
            method: VirtualFolderBrokerRequest.methodMountLocal,
            mount: VirtualFolderBrokerMountRequest(name: "notes", requestedPath: mountPath, pathMode: .direct)
        ))
        // The mount-table row NEVER clears (umount fails).
        table2.setMounted(canonical, true)
        _ = try client2.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodShutdown))
        let kept = VirtualFolderMountRegistry(path: registry2).entry(name: "notes", mode: .onDemandLocal)
        try expect(kept != nil, "a failed unmount must KEEP the registry entry (force-unmount can clean up)")
        try expectEqual(kept?.state, "unmounting", "failed-stop entry marked unmounting")
        try expect(!(kept?.failure ?? "").isEmpty, "failed-stop entry carries the failure")
    }

    // MARK: - Control client error mapping

    static func testBrokerControlClientErrors() async throws {
        let root = try makeTempRoot()
        // No broker behind this socket: connect fails, and ping returns nil.
        let missing = VirtualFolderBrokerControlClient(socketPath: root + "/nope.sock", timeout: 0.5)
        try expect(missing.ping() == nil, "ping on a missing broker returns nil")
        var threw = false
        do {
            _ = try missing.send(VirtualFolderBrokerRequest(id: "x", method: VirtualFolderBrokerRequest.methodList))
        } catch {
            threw = true
        }
        try expect(threw, "send on a missing broker throws")

        // A broker that rejects a request surfaces brokerRejected with the code.
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "notes", replicaCount: 1)
        let socketPath = makeBrokerSocketPath()
        let config = VirtualFolderMountBroker.Configuration(
            configDirectory: root, registryPath: root + "/reg.json", socketPath: socketPath,
            processRunner: FakeProcessRunner(), mountTable: BrokerTestMountTable(),
            cacheRootOverride: root + "/cache"
        )
        let broker = VirtualFolderMountBroker(engine: env.engine, configuration: config)
        try await broker.start()
        let client = VirtualFolderBrokerControlClient(socketPath: socketPath)
        defer { _ = try? client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodShutdown)) }
        do {
            _ = try client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodUnmount, name: "ghost", force: false))
            throw TestFailure(message: "unmount of an unknown name must throw")
        } catch let error as VirtualFolderBrokerError {
            if case .brokerRejected(let code, _) = error {
                try expectEqual(code, "unmountFailed", "rejection code")
            } else {
                throw TestFailure(message: "expected brokerRejected, got \(error)")
            }
        }
    }

    // MARK: - Gateway-only broker mode (env-gated non-interactive e2e)

    /// A gateway-only broker keeps sessions solely in memory: mountLocal/list/doctor/unmount/shutdown
    /// traverse the real framed Unix socket, NO registry entry is ever written, and neither
    /// /sbin/mount_webdav nor /sbin/umount is ever invoked. The capability URL appears ONLY in the
    /// live mount response, never in the registry file.
    static func testBrokerGatewayOnlyControlLifecycle() async throws {
        let root = try makeTempRoot()
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "notes", replicaCount: 1)
        let socketPath = makeBrokerSocketPath()
        let registryPath = root + "/okdisk-vfolder-mounts.json"
        let runner = FakeProcessRunner()
        let table = BrokerTestMountTable()
        let config = VirtualFolderMountBroker.Configuration(
            configDirectory: root,
            registryPath: registryPath,
            socketPath: socketPath,
            executionMode: .gatewayOnly,
            processRunner: runner,
            mountTable: table,
            cacheRootOverride: root + "/cache"
        )
        let broker = VirtualFolderMountBroker(engine: env.engine, configuration: config)
        try await broker.start()
        let client = VirtualFolderBrokerControlClient(socketPath: socketPath)
        defer { _ = try? client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodShutdown)) }

        // mountLocal in gateway-only mode: a live in-memory session, NO registry entry, NO helper.
        let mountPath = root + "/mnt/notes"
        try FileManager.default.createDirectory(atPath: mountPath, withIntermediateDirectories: true)
        let mountResponse = try client.send(VirtualFolderBrokerRequest(
            id: UUID().uuidString,
            method: VirtualFolderBrokerRequest.methodMountLocal,
            mount: VirtualFolderBrokerMountRequest(name: "notes", requestedPath: mountPath, pathMode: .direct)
        ))
        let mounted = try unwrap(mountResponse.mount, "mount record")
        try expectEqual(mounted.name, "notes", "record name")
        try expectEqual(mounted.state, "mounted", "state")
        try expectEqual(mounted.filesystemMounted, false, "gateway-only marker must be false")
        let rootURL = try unwrap(mounted.gatewayRootURL, "gateway-only record must expose the capability URL")
        try expect(rootURL.hasPrefix("http://127.0.0.1:\(mounted.gatewayPort)/dav/v1/"), "root URL shape, got \(rootURL)")
        try expectEqual(runner.invocations.count, 0, "gateway-only broker must never invoke the mount helper")

        // The registry models kernel mounts: no entry and no capability URL may ever be persisted.
        let registry = VirtualFolderMountRegistry(path: registryPath)
        try expect(registry.entry(name: "notes", mode: .onDemandLocal) == nil,
                   "gateway-only broker must not write a registry entry")
        let registryText = (try? String(contentsOfFile: registryPath, encoding: .utf8)) ?? ""
        try expect(!registryText.contains("gatewayRootURL"), "the registry file must never contain the capability URL")

        // list + doctor report the live in-memory session.
        let listed = try client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodList)).mounts ?? []
        try expect(listed.contains { $0.name == "notes" }, "list includes the live session")
        let doctor = try unwrap(try client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodDoctor)).doctor,
                                "doctor report")
        try expect(doctor.mounts.contains { $0.name == "notes" }, "doctor lists the live session")
        try expect(doctor.staleMounts.isEmpty, "no stale mounts in gateway-only mode")

        // unmount of the live session calls session.stop (DAV teardown) with no mount-table checks.
        let unmounted = try client.send(VirtualFolderBrokerRequest(
            id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodUnmount, name: "notes", force: false
        )).mount
        try expectEqual(unmounted?.name, "notes", "unmount record name")
        try expectEqual(runner.umountInvocations.count, 0, "gateway-only unmount must never invoke umount")
        let afterList = try client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodList)).mounts ?? []
        try expect(afterList.isEmpty, "mounts must be empty after unmount")

        // shutdown cleans the socket.
        _ = try client.send(VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodShutdown))
        try await Task.sleep(nanoseconds: 200_000_000)
        try expect(!FileManager.default.fileExists(atPath: socketPath), "socket removed after shutdown")
    }
}

/// A thread-safe sink for broker onLog messages (avoids mutating a captured array from a
/// @Sendable closure).
final class LogCollector: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: [String] = []

    func append(_ message: String) {
        lock.lock()
        stored.append(message)
        lock.unlock()
    }

    var messages: [String] {
        lock.lock(); defer { lock.unlock() }
        return stored
    }
}
