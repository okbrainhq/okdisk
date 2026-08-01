import Darwin
import Foundation
import Network
import OKDiskCore

// MARK: - M4 LAN RPC v2 tests (T4.1 + T4.2)

extension OKDiskCoreTestRunner {

    /// A raw-TCP client for the RPC wire protocol: tests control fragmentation, coalescing, and
    /// oversize frames that the high-level client never produces.
    final class RPCWireClient {
        private let host: String
        private let port: UInt16
        private let queue = DispatchQueue(label: "okdisk.rpc-wire-test")
        private var connection: NWConnection?
        private let stateLock = NSLock()
        private var buffer = Data()
        private var eof = false

        init(host: String = "127.0.0.1", port: UInt16) {
            self.host = host
            self.port = port
        }

        func connect() async throws {
            let connection = NWConnection(
                host: NWEndpoint.Host(host),
                port: NWEndpoint.Port(rawValue: port)!,
                using: .tcp
            )
            self.connection = connection
            connection.start(queue: queue)
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                var resumed = false
                connection.stateUpdateHandler = { state in
                    switch state {
                    case .ready:
                        if !resumed {
                            resumed = true
                            continuation.resume()
                        }
                    case .failed(let error):
                        if !resumed {
                            resumed = true
                            continuation.resume(throwing: error)
                        }
                    default:
                        break
                    }
                }
            }
            startReceiveLoop()
        }

        func close() {
            connection?.cancel()
            connection = nil
        }

        func send(_ data: Data) async {
            guard let connection else { return }
            // Best-effort: a send may fail because the server closed the connection (e.g. after an
            // oversize frame) — the tests assert the resulting close behavior, not the send itself.
            try? await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                connection.send(content: data, completion: .contentProcessed { error in
                    if let error { continuation.resume(throwing: error) } else { continuation.resume() }
                })
            }
        }

        /// Reads one complete frame payload, or nil on EOF/timeout (e.g. the server closed after an
        /// oversize length prefix).
        func readFrame(timeout: TimeInterval = 5) async throws -> Data? {
            let deadline = Date().addingTimeInterval(timeout)
            while true {
                stateLock.lock()
                if buffer.count >= 4 {
                    let length = buffer.withUnsafeBytes { $0.loadUnaligned(fromByteOffset: 0, as: UInt32.self).bigEndian }
                    let total = 4 + Int(length)
                    if buffer.count >= total {
                        let start = buffer.startIndex
                        let payload = buffer.subdata(in: (start + 4)..<(start + total))
                        buffer.removeFirst(total)
                        stateLock.unlock()
                        return payload
                    }
                }
                let hitEOF = eof
                stateLock.unlock()
                if hitEOF { return nil }
                if Date() >= deadline { return nil }
                try? await Task.sleep(nanoseconds: 5_000_000)
            }
        }

        private func startReceiveLoop() {
            connection?.receive(minimumIncompleteLength: 1, maximumLength: 1024 * 1024) { [weak self] data, _, isComplete, error in
                guard let self else { return }
                if let data, !data.isEmpty {
                    self.stateLock.lock()
                    self.buffer.append(data)
                    self.stateLock.unlock()
                }
                if error != nil || isComplete {
                    self.stateLock.lock()
                    self.eof = true
                    self.stateLock.unlock()
                    return
                }
                self.startReceiveLoop()
            }
        }
    }

    /// Builds a v2 hello frame payload as JSON (the wire-level shape).
    static func rpcV2HelloFrame(id: String, token: String?, sessionID: String = "test-session") throws -> Data {
        var params: [String: Any] = [
            "supportedVersions": [2],
            "clientSessionID": sessionID,
        ]
        if let token { params["token"] = token }
        let body: [String: Any] = [
            "v": 2,
            "id": id,
            "method": "hello",
            "params": params,
        ]
        return try JSONSerialization.data(withJSONObject: body)
    }

    static func rpcV2Frame(_ payload: Data) -> Data {
        var frame = Data()
        var length = UInt32(payload.count).bigEndian
        withUnsafeBytes(of: &length) { frame.append(contentsOf: $0) }
        frame.append(payload)
        return frame
    }

    /// A v2 test environment: a 2-destination virtual folder "docs" + an authenticated RPC server.
    struct V2Env {
        var env: VirtualEnv
        var server: VirtualFolderServer
        var port: UInt16
        var uploadRoot: String
    }

    static func makeV2Env(
        destinations: Int = 2,
        token: String = "test-token",
        tokenHash: String? = nil,
        allowV1: Bool = false,
        uploadLimits: VirtualUploadLimits = VirtualUploadLimits(),
        readIdleTimeout: TimeInterval = 300,
        uploadIdleTimeout: TimeInterval = 900,
        sweepInterval: TimeInterval = 0.2
    ) async throws -> V2Env {
        let env = try makeVirtualEnv(destinations: destinations)
        _ = try env.manager.createVirtualFolder(name: "docs", replicaCount: destinations)
        let uploadRoot = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-rpcv2-upload-\(UUID().uuidString)", isDirectory: true)
        let server = VirtualFolderServer(
            manager: env.manager,
            port: 0,
            tokenHash: tokenHash ?? okdiskSHA256Hex(token),
            allowUnauthenticatedV1: allowV1,
            uploadRoot: uploadRoot,
            uploadLimits: uploadLimits,
            readIdleTimeout: readIdleTimeout,
            uploadIdleTimeout: uploadIdleTimeout,
            sweepInterval: sweepInterval
        )
        let port = try await server.start()
        return V2Env(env: env, server: server, port: port, uploadRoot: uploadRoot.path)
    }

    static func makeV2Client(_ env: V2Env, token: String? = "test-token") -> VirtualFolderClient {
        VirtualFolderClient(host: "127.0.0.1", port: env.port)
    }

    // MARK: T4.1 — negotiation, auth, identity, frames, typed errors

    static func testRPCV2NegotiationAndCapabilities() async throws {
        let env = try await makeV2Env()
        defer { env.server.stop() }
        let client = makeV2Client(env)
        let info = try await client.connectV2(token: "test-token")
        try expectEqual(info.protocolVersion, 2, "negotiated protocol version")
        try expect(!info.serverID.isEmpty, "server id present")
        try expect(info.authenticated, "authenticated hello")
        try expectEqual(info.maxChunkBytes, 4 * 1024 * 1024, "4 MiB chunk cap advertised")
        for method in ["hello", "stat", "listDirectory", "openRead", "readRange", "beginUpload", "uploadChunk", "commitUpload", "acquireLock", "refreshLock", "releaseLock", "discoverLocks"] {
            try expect(info.capabilities.contains(method), "capability list must include \(method)")
        }
        // The negotiated info is available on the client.
        let stored = try unwrap(client.negotiatedServerInfo, "negotiated server info")
        try expectEqual(stored.serverID, info.serverID, "stored server info matches hello")
        // listVirtualFolders works over v2.
        let folders = try await client.v2ListVirtualFolders()
        try expectEqual(folders.map { $0.name }, ["docs"], "v2 listVirtualFolders")
        client.close()
    }

    static func testRPCV2MissingAndWrongTokenRejected() async throws {
        let env = try await makeV2Env()
        defer { env.server.stop() }

        // Missing token.
        let missing = makeV2Client(env, token: nil)
        try await expectThrows("hello without a token must be rejected") {
            _ = try await missing.connectV2(token: nil)
        }
        missing.close()

        // Wrong token.
        let wrong = makeV2Client(env, token: "wrong-token")
        try await expectThrows("hello with a wrong token must be rejected") {
            _ = try await wrong.connectV2(token: "wrong-token")
        }
        wrong.close()

        // Correct token works.
        let good = makeV2Client(env, token: "test-token")
        let info = try await good.connectV2(token: "test-token")
        try expect(info.authenticated, "correct token authenticates")
        good.close()

        // A legacy v1 client is rejected when the server does not allow the dev flag.
        let v1 = VirtualFolderClient(host: "127.0.0.1", port: env.port)
        try await v1.connect()
        try await expectThrows("v1 must be rejected without the development flag") {
            _ = try await v1.listVirtualFolders()
        }
        v1.close()
    }

    static func testRPCV2DevFlagAllowsLegacyV1() async throws {
        let env = try await makeV2Env(allowV1: true)
        defer { env.server.stop() }
        let v1 = VirtualFolderClient(host: "127.0.0.1", port: env.port)
        try await v1.connect()
        let folders = try await v1.listVirtualFolders()
        try expectEqual(folders.map { $0.name }, ["docs"], "v1 listVirtualFolders works under --dev-v1")
        v1.close()
    }

    static func testRPCV2IdentityPersistenceAndTokenSecrecy() async throws {
        let root = try makeTempRoot()
        let dbDir = root + "/config"
        let tokenFile = root + "/token.txt"
        try FileManager.default.createDirectory(atPath: dbDir, withIntermediateDirectories: true)

        // First loadOrCreate: generates serverID + token, persists hash + token file (0600).
        let first = try VirtualFolderServerIdentity.loadOrCreate(inDirectory: dbDir, tokenFile: tokenFile)
        try expect(!first.identity.serverID.isEmpty, "server id generated")
        try expect(!first.token.isEmpty, "token generated")

        // The identity document contains the hash, never the plaintext token.
        let identityPath = VirtualFolderServerIdentity.path(inDirectory: dbDir)
        let identityData = try Data(contentsOf: URL(fileURLWithPath: identityPath))
        let identityText = String(decoding: identityData, as: UTF8.self)
        try expect(identityText.contains(first.identity.tokenHash), "identity document carries the token hash")
        try expect(!identityText.contains(first.token), "identity document must never contain the plaintext token")
        let attributes = try FileManager.default.attributesOfItem(atPath: identityPath)
        try expectEqual((attributes[.posixPermissions] as? NSNumber)?.intValue ?? -1, 0o600, "identity file mode 0600")

        // The token file holds the plaintext with 0600.
        let tokenAttributes = try FileManager.default.attributesOfItem(atPath: tokenFile)
        try expectEqual((tokenAttributes[.posixPermissions] as? NSNumber)?.intValue ?? -1, 0o600, "token file mode 0600")

        // A second load with the same directory returns the SAME serverID and token.
        let second = try VirtualFolderServerIdentity.loadOrCreate(inDirectory: dbDir, tokenFile: tokenFile)
        try expectEqual(second.identity.serverID, first.identity.serverID, "server id is stable across restart")
        try expectEqual(second.token, first.token, "token is stable across restart")

        // Constant-time verification accepts the right token and rejects others.
        try expect(first.identity.verify(token: first.token), "verify accepts the correct token")
        try expect(!first.identity.verify(token: "nope"), "verify rejects a wrong token")
        try expect(!first.identity.verify(token: ""), "verify rejects an empty token")

        // A server built from the identity answers hello with the persisted serverID.
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "docs", replicaCount: 1)
        let server = VirtualFolderServer(manager: env.manager, port: 0, tokenHash: first.identity.tokenHash,
                                         allowUnauthenticatedV1: false, serverID: first.identity.serverID)
        let port = try await server.start()
        defer { server.stop() }
        let client = VirtualFolderClient(host: "127.0.0.1", port: port)
        let info = try await client.connectV2(token: first.token)
        try expectEqual(info.serverID, first.identity.serverID, "hello reports the persisted server id")
        client.close()

        // The mount registry never contains the token.
        let registry = VirtualFolderMountRegistry(path: root + "/registry.json")
        try registry.addEntry(VirtualFolderMountRegistryEntry(
            schemaVersion: 2, sessionID: "s", name: "m", mode: .onDemandRemote,
            requestedPath: "/tmp/m", actualMountPath: "/tmp/m", ownerPID: 0, ownerProcessStartTime: 0,
            gatewayPort: 0, capabilityHash: "", mountedAt: okdiskNowUTC(), state: "mounted", failure: nil,
            remoteHost: "127.0.0.1", remotePort: 9555
        ))
        let registryText = try String(contentsOfFile: registry.path, encoding: .utf8)
        try expect(!registryText.contains(first.token), "mount registry must never contain the token")
        try expect(!registryText.contains(first.identity.tokenHash), "registry must not even contain the token hash")
    }

    static func testRPCV2FrameSplitCoalescedAndOversize() async throws {
        let env = try await makeV2Env()
        defer { env.server.stop() }
        let hello = try rpcV2HelloFrame(id: "req-split", token: "test-token")
        let framedHello = rpcV2Frame(hello)

        // Byte-by-byte fragmentation on one connection (the whole frame: prefix + payload).
        let split = RPCWireClient(port: env.port)
        try await split.connect()
        for byte in framedHello {
            await split.send(Data([byte]))
        }
        let splitReply = try unwrap(try await split.readFrame(), "reply for byte-by-byte hello")
        let splitJSON = try unwrap(try JSONSerialization.jsonObject(with: splitReply) as? [String: Any], "split reply JSON")
        try expectEqual(splitJSON["v"] as? Int, 2, "reply is v2")
        split.close()

        // Prefix boundary: 4-byte length prefix, then payload in 7-byte chunks.
        let prefix = RPCWireClient(port: env.port)
        try await prefix.connect()
        let framed = rpcV2Frame(hello)
        await prefix.send(framed.prefix(4))
        var index = framed.startIndex + 4
        while index < framed.endIndex {
            let end = min(index + 7, framed.endIndex)
            await prefix.send(framed.subdata(in: index..<end))
            index = end
        }
        let prefixReply = try unwrap(try await prefix.readFrame(), "reply for prefix-split hello")
        let prefixJSON = try unwrap(try JSONSerialization.jsonObject(with: prefixReply) as? [String: Any], "prefix reply JSON")
        try expect((prefixJSON["result"] as? [String: Any])?["hello"] != nil, "prefix reply carries hello result")
        prefix.close()

        // Coalesced: two complete hellos in one send produce two replies (distinct ids).
        let coalesced = RPCWireClient(port: env.port)
        try await coalesced.connect()
        let helloA = try rpcV2HelloFrame(id: "req-a", token: "test-token")
        let helloB = try rpcV2HelloFrame(id: "req-b", token: "test-token")
        await coalesced.send(rpcV2Frame(helloA) + rpcV2Frame(helloB))
        let replyA = try unwrap(try await coalesced.readFrame(), "first coalesced reply")
        let replyB = try unwrap(try await coalesced.readFrame(), "second coalesced reply")
        let jsonA = try unwrap(try JSONSerialization.jsonObject(with: replyA) as? [String: Any], "reply A JSON")
        let jsonB = try unwrap(try JSONSerialization.jsonObject(with: replyB) as? [String: Any], "reply B JSON")
        try expectEqual(jsonA["id"] as? String, "req-a", "first reply id")
        try expectEqual(jsonB["id"] as? String, "req-b", "second reply id")
        coalesced.close()

        // Oversize AFTER negotiation: the hello succeeded above, so the connection's ceiling is the
        // v2 limit. Declaring a 10 MiB frame closes the connection without a payload.
        let oversize = RPCWireClient(port: env.port)
        try await oversize.connect()
        try await oversize.send(rpcV2Frame(hello))
        _ = try unwrap(try await oversize.readFrame(), "oversize hello reply (negotiation)")
        var huge = Data()
        var length10MiB = UInt32(10 * 1024 * 1024).bigEndian
        withUnsafeBytes(of: &length10MiB) { huge.append(contentsOf: $0) }
        // The server may reset the connection the moment it reads the oversized prefix, so the send
        // itself is best-effort; the assertion is that no payload is ever delivered.
        await oversize.send(huge)
        let oversizeResult = try await oversize.readFrame(timeout: 3)
        try expect(oversizeResult == nil, "oversize v2 frame closes the connection")
        oversize.close()

        // Oversize BEFORE negotiation: the hard 256 MiB ceiling applies.
        let fresh = RPCWireClient(port: env.port)
        try await fresh.connect()
        var length300MiB = UInt32(300 * 1024 * 1024).bigEndian
        var hugePrefix = Data()
        withUnsafeBytes(of: &length300MiB) { hugePrefix.append(contentsOf: $0) }
        await fresh.send(hugePrefix)
        let freshResult = try await fresh.readFrame(timeout: 3)
        try expect(freshResult == nil, "oversize pre-negotiation frame closes the connection")
        fresh.close()
    }

    static func testRPCV2TypedErrorsRoundTrip() async throws {
        let env = try await makeV2Env()
        defer { env.server.stop() }
        let client = makeV2Client(env)
        _ = try await client.connectV2(token: "test-token")
        defer { client.close() }

        // Seed content.
        _ = try await client.v2Mkdir(folder: "docs", path: "dir")

        // notFound (stat missing).
        try await expectThrows("stat of a missing path must throw notFound") {
            _ = try await client.v2Stat(folder: "docs", path: "nope.txt")
        }
        do {
            _ = try await client.v2Stat(folder: "docs", path: "nope.txt")
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .notFound = error {} else { throw TestFailure(message: "expected notFound, got \(error)") }
        }

        // notFound (openRead missing).
        try await expectThrows("openRead of a missing path must throw") {
            _ = try await client.v2OpenRead(folder: "docs", path: "nope.txt")
        }

        // isDirectory (openRead on a directory).
        try await expectThrows("openRead of a directory must throw isDirectory") {
            _ = try await client.v2OpenRead(folder: "docs", path: "dir")
        }

        // alreadyExists (mkdir existing).
        try await expectThrows("mkdir of an existing path must throw alreadyExists") {
            _ = try await client.v2Mkdir(folder: "docs", path: "dir")
        }

        // invalidHandle (readRange with an unknown handle).
        do {
            _ = try await client.v2ReadRange(handleID: "ghost", offset: 0, length: 1)
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .invalidHandle = error {} else { throw TestFailure(message: "expected invalidHandle, got \(error)") }
        }

        // quotaExceeded (chunk over the cap).
        let upload = try await client.v2BeginUpload(folder: "docs", path: "big.bin", condition: .none, expectedSize: nil)
        do {
            try await client.v2UploadChunk(uploadID: upload.uploadID, offset: 0, data: Data(repeating: 0xAB, count: upload.maxChunkBytes + 1))
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .quotaExceeded = error {} else { throw TestFailure(message: "expected quotaExceeded, got \(error)") }
        }
        try await client.v2AbortUpload(uploadID: upload.uploadID)

        // preconditionFailed (commit with a wrong If-Match etag).
        _ = try await client.v2BeginUpload(folder: "docs", path: "cond.txt", condition: .ifMatch(etag: "okd1-wrong"), expectedSize: 3)
        let condUpload = try await client.v2BeginUpload(folder: "docs", path: "cond.txt", condition: .ifMatch(etag: "okd1-wrong"), expectedSize: 3)
        try await client.v2UploadChunk(uploadID: condUpload.uploadID, offset: 0, data: Data("abc".utf8))
        do {
            _ = try await client.v2CommitUpload(uploadID: condUpload.uploadID)
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .preconditionFailed = error {} else { throw TestFailure(message: "expected preconditionFailed, got \(error)") }
        }

        // locked (two clients contend).
        let other = makeV2Client(env)
        _ = try await other.connectV2(token: "test-token")
        let leaseA = try await client.v2AcquireLock(folder: "docs", path: "lock.txt", ownerXML: nil,
                                                    depth: .zero, timeout: 300, presentedTokens: [])
        do {
            _ = try await other.v2AcquireLock(folder: "docs", path: "lock.txt", ownerXML: nil,
                                              depth: .zero, timeout: 300, presentedTokens: [])
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .locked = error {} else { throw TestFailure(message: "expected locked, got \(error)") }
        }
        try await client.v2ReleaseLock(token: leaseA.token)
        other.close()

        // unknownMethod.
        do {
            _ = try await client.callV2(method: "definitelyNotAMethod")
            throw TestFailure(message: "unreachable")
        } catch let error as OKDiskError {
            if case .unrecoverable(let message) = error, message.contains("Unknown RPC method") {} else {
                throw TestFailure(message: "expected unknownMethod error, got \(error)")
            }
        }
    }

    static func testRPCV2PartialCommitDetailsRoundTrip() async throws {
        let env = try await makeV2Env(destinations: 2)
        defer { env.server.stop() }
        let config = try env.env.manager.virtualFolder(name: "docs")
        let primaryID = try unwrap(config?.primaryStoreID, "primary store id")
        let replicaID = try unwrap(config?.replicaStoreIDs.first { $0 != primaryID }, "a replica store id")

        // Inject a failure on the PRIMARY's rename (commit fan-out renames replicas first, primary last).
        env.env.manager.fault.handler = { stage, storeID in
            if stage == "rename" && storeID == primaryID {
                throw POSIXError(.EIO)
            }
        }
        defer { env.env.manager.fault.handler = nil }

        let client = makeV2Client(env)
        _ = try await client.connectV2(token: "test-token")
        defer { client.close() }

        let upload = try await client.v2BeginUpload(folder: "docs", path: "partial.bin", condition: .none, expectedSize: 5)
        try await client.v2UploadChunk(uploadID: upload.uploadID, offset: 0, data: Data("hello".utf8))
        do {
            _ = try await client.v2CommitUpload(uploadID: upload.uploadID)
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            guard case .partialCommit(let committed, let failedStoreID, let primaryCommitted) = error else {
                throw TestFailure(message: "expected partialCommit, got \(error)")
            }
            try expectEqual(committed, [replicaID], "committed store ids preserved over the wire")
            try expectEqual(failedStoreID, primaryID, "failed store id preserved over the wire")
            try expectEqual(primaryCommitted, false, "primaryCommitted flag preserved over the wire")
        }
        // The failed upload session was cleaned up server-side.
        try await waitFor("failed commit cleans the spool") {
            let contents = (try? FileManager.default.contentsOfDirectory(atPath: env.uploadRoot)) ?? []
            return contents.isEmpty
        }
    }

    // MARK: T4.2 — sessions: handles, uploads, locks

    static func testRPCV2MultiChunkFileNoWholeFrame() async throws {
        let env = try await makeV2Env()
        defer { env.server.stop() }
        let client = makeV2Client(env)
        _ = try await client.connectV2(token: "test-token")

        // A 12 MiB file uploaded in 4 MiB chunks.
        let payload = Data((0..<(12 * 1024 * 1024)).map { UInt8($0 & 0xFF) })
        let upload = try await client.v2BeginUpload(folder: "docs", path: "large.bin", condition: .none, expectedSize: UInt64(payload.count))
        try expectEqual(upload.maxChunkBytes, 4 * 1024 * 1024, "server chunk cap")
        var offset: UInt64 = 0
        while offset < UInt64(payload.count) {
            let end = min(offset + UInt64(upload.maxChunkBytes), UInt64(payload.count))
            try await client.v2UploadChunk(uploadID: upload.uploadID, offset: offset,
                                           data: payload.subdata(in: Int(offset)..<Int(end)))
            offset = end
        }
        let commit = try await client.v2CommitUpload(uploadID: upload.uploadID)
        try expect(!commit.operation.writtenStoreIDs.isEmpty, "commit reports written stores")
        try expectEqual(commit.metadata.size, Int64(payload.count), "committed metadata size")

        // Every request frame stays inside the negotiated v2 ceiling (no whole-file frame).
        let stats = client.debugFrameStatistics()
        try expect(stats.maxSentBytes <= okdiskRPCV2MaxFrameLength, "no frame exceeds the negotiated v2 limit (max \(stats.maxSentBytes))")
        try expect(stats.maxSentBytes < 6 * 1024 * 1024, "chunk frames stay near the 4 MiB base64-expanded size (max \(stats.maxSentBytes))")

        // Read back in bounded ranges and verify byte identity.
        let opened = try await client.v2OpenRead(folder: "docs", path: "large.bin")
        try expectEqual(opened.metadata.size, Int64(payload.count), "open metadata size")
        var readBack = Data()
        var position: UInt64 = 0
        while position < UInt64(payload.count) {
            let chunk = try await client.v2ReadRange(handleID: opened.handleID, offset: position, length: 4 * 1024 * 1024)
            readBack.append(chunk.data)
            position += UInt64(chunk.data.count)
            if chunk.eof { break }
        }
        try expectEqual(readBack, payload, "multi-chunk read matches the uploaded bytes")
        try await client.v2CloseRead(handleID: opened.handleID)

        // Server saw bounded reads, never a whole-file readFile.
        let counters = env.server.v2Counters()
        try expectEqual(counters["uploadChunk"] ?? 0, 3, "exactly 3 upload chunks")
        try expectEqual(counters["commitUpload"] ?? 0, 1, "one commit")
        try expectEqual(counters["readRange"] ?? 0, 3, "bounded read ranges (no whole-file read)")
        client.close()
    }

    static func testRPCV2ReadHandleCloseAndExpiry() async throws {
        let env = try await makeV2Env(readIdleTimeout: 0.3, sweepInterval: 0.1)
        defer { env.server.stop() }
        let client = makeV2Client(env)
        _ = try await client.connectV2(token: "test-token")
        defer { client.close() }
        _ = try await client.v2BeginUpload(folder: "docs", path: "a.txt", condition: .none, expectedSize: 5)
        let upload = try await client.v2BeginUpload(folder: "docs", path: "a.txt", condition: .none, expectedSize: 5)
        try await client.v2UploadChunk(uploadID: upload.uploadID, offset: 0, data: Data("hello".utf8))
        _ = try await client.v2CommitUpload(uploadID: upload.uploadID)

        // Explicit close: subsequent reads fail with invalidHandle.
        let handle = try await client.v2OpenRead(folder: "docs", path: "a.txt")
        try await client.v2CloseRead(handleID: handle.handleID)
        do {
            _ = try await client.v2ReadRange(handleID: handle.handleID, offset: 0, length: 1)
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .invalidHandle = error {} else { throw TestFailure(message: "expected invalidHandle after close, got \(error)") }
        }

        // Idle expiry: open a handle, wait past the 0.3 s read timeout, then read -> invalidHandle.
        let idle = try await client.v2OpenRead(folder: "docs", path: "a.txt")
        try await Task.sleep(nanoseconds: 600_000_000)
        do {
            _ = try await client.v2ReadRange(handleID: idle.handleID, offset: 0, length: 1)
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .invalidHandle = error {} else { throw TestFailure(message: "expected invalidHandle after idle expiry, got \(error)") }
        }
    }

    static func testRPCV2UploadAbortExpiryRestartCleanup() async throws {
        let env = try await makeV2Env(uploadIdleTimeout: 0.3, sweepInterval: 0.1)
        defer { env.server.stop() }
        let client = makeV2Client(env)
        _ = try await client.connectV2(token: "test-token")
        defer { client.close() }

        // Explicit abort cleans the spool.
        let aborted = try await client.v2BeginUpload(folder: "docs", path: "abort.bin", condition: .none, expectedSize: 10)
        try await client.v2UploadChunk(uploadID: aborted.uploadID, offset: 0, data: Data(repeating: 0, count: 10))
        try await client.v2AbortUpload(uploadID: aborted.uploadID)
        try await waitFor("abort removes the spool") {
            let contents = (try? FileManager.default.contentsOfDirectory(atPath: env.uploadRoot)) ?? []
            return contents.isEmpty
        }

        // Idle expiry: begin + chunk, wait past the 0.3 s upload timeout, then another chunk fails.
        let idle = try await client.v2BeginUpload(folder: "docs", path: "idle.bin", condition: .none, expectedSize: 20)
        try await client.v2UploadChunk(uploadID: idle.uploadID, offset: 0, data: Data(repeating: 1, count: 10))
        try await Task.sleep(nanoseconds: 600_000_000)
        do {
            try await client.v2UploadChunk(uploadID: idle.uploadID, offset: 10, data: Data(repeating: 2, count: 10))
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .invalidHandle = error {} else { throw TestFailure(message: "expected invalidHandle after upload expiry, got \(error)") }
        }
        try await waitFor("expired spool is removed") {
            let contents = (try? FileManager.default.contentsOfDirectory(atPath: env.uploadRoot)) ?? []
            return contents.isEmpty
        }

        // Restart cleanup: a stale spool left by a "crashed" server is removed by the next server.
        let staleDir = env.uploadRoot + "/stale-session"
        try FileManager.default.createDirectory(atPath: staleDir, withIntermediateDirectories: true)
        try Data("leftover".utf8).write(to: URL(fileURLWithPath: staleDir + "/spool.tmp"))
        let env2 = try await makeV2Env(uploadIdleTimeout: 900)
        defer { env2.server.stop() }
        try await waitFor("restart cleanup removes abandoned spools") {
            let contents = (try? FileManager.default.contentsOfDirectory(atPath: env2.uploadRoot)) ?? []
            return contents.isEmpty
        }
    }

    static func testRPCV2Quotas() async throws {
        let limits = VirtualUploadLimits(maxChunkBytes: 1024 * 1024, maxSingleUploadBytes: 2 * 1024 * 1024,
                                         maxSessionBytes: 8 * 1024 * 1024, minimumFreeBytes: 0, idleTimeout: 900)
        let env = try await makeV2Env(uploadLimits: limits)
        defer { env.server.stop() }
        let client = makeV2Client(env)
        _ = try await client.connectV2(token: "test-token")
        defer { client.close() }

        // beginUpload with an expected size above the single-upload cap.
        do {
            _ = try await client.v2BeginUpload(folder: "docs", path: "too-big.bin", condition: .none, expectedSize: 3 * 1024 * 1024)
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .quotaExceeded = error {} else { throw TestFailure(message: "expected quotaExceeded, got \(error)") }
        }

        // A chunk above the negotiated cap.
        let upload = try await client.v2BeginUpload(folder: "docs", path: "big.bin", condition: .none, expectedSize: nil)
        try expectEqual(upload.maxChunkBytes, 1024 * 1024, "advertised cap matches the configured limit")
        do {
            try await client.v2UploadChunk(uploadID: upload.uploadID, offset: 0, data: Data(repeating: 0, count: 1024 * 1024 + 1))
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .quotaExceeded = error {} else { throw TestFailure(message: "expected quotaExceeded, got \(error)") }
        }
        try await client.v2AbortUpload(uploadID: upload.uploadID)
    }

    static func testRPCV2ConnectionLossReleasesLocksAndSessions() async throws {
        let env = try await makeV2Env()
        defer { env.server.stop() }

        // Client A acquires a lock, stages an upload, and opens a read handle, then drops the
        // connection without releasing anything.
        let clientA = makeV2Client(env)
        _ = try await clientA.connectV2(token: "test-token")
        let lease = try await clientA.v2AcquireLock(folder: "docs", path: "contend.txt", ownerXML: nil,
                                                    depth: .zero, timeout: 300, presentedTokens: [])
        // Commit a real file first so the read handle has something to open.
        let seed = try await clientA.v2BeginUpload(folder: "docs", path: "orphan.bin", condition: .none, expectedSize: 5)
        try await clientA.v2UploadChunk(uploadID: seed.uploadID, offset: 0, data: Data("hello".utf8))
        _ = try await clientA.v2CommitUpload(uploadID: seed.uploadID)
        // Stage an UNCOMMITTED upload (must be aborted on connection loss) and open a read handle.
        let orphan = try await clientA.v2BeginUpload(folder: "docs", path: "staged.bin", condition: .none, expectedSize: 6)
        try await clientA.v2UploadChunk(uploadID: orphan.uploadID, offset: 0, data: Data("staged".utf8))
        _ = try await clientA.v2OpenRead(folder: "docs", path: "orphan.bin") // closed on drop
        clientA.close() // abrupt disconnect (no releaseLock / abortUpload / closeRead)

        // Client B can acquire the same lock only after the server processes A's close.
        let clientB = makeV2Client(env)
        _ = try await clientB.connectV2(token: "test-token")
        defer { clientB.close() }
        try await waitForAsync("connection loss releases the lock") {
            do {
                _ = try await clientB.v2AcquireLock(folder: "docs", path: "contend.txt", ownerXML: nil,
                                                    depth: .zero, timeout: 300, presentedTokens: [])
                return true
            } catch {
                return false
            }
        }
        try expectEqual(lease.token.hasPrefix("opaquelocktoken:"), true, "lease token shape")

        // The orphaned upload spool is cleaned up too.
        try await waitFor("connection loss aborts orphaned uploads") {
            let contents = (try? FileManager.default.contentsOfDirectory(atPath: env.uploadRoot)) ?? []
            return contents.isEmpty
        }
    }

    static func testRPCV2TwoClientsContendFileAndDepthInfinity() async throws {
        let env = try await makeV2Env()
        defer { env.server.stop() }
        let clientA = makeV2Client(env)
        let clientB = makeV2Client(env)
        _ = try await clientA.connectV2(token: "test-token")
        _ = try await clientB.connectV2(token: "test-token")
        defer {
            clientA.close()
            clientB.close()
        }

        // Same file contention.
        let leaseA = try await clientA.v2AcquireLock(folder: "docs", path: "f.txt", ownerXML: nil,
                                                     depth: .zero, timeout: 300, presentedTokens: [])
        do {
            _ = try await clientB.v2AcquireLock(folder: "docs", path: "f.txt", ownerXML: nil,
                                                depth: .zero, timeout: 300, presentedTokens: [])
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .locked = error {} else { throw TestFailure(message: "expected locked, got \(error)") }
        }
        // A's refresh keeps the lease live.
        let refreshed = try await clientA.v2RefreshLock(token: leaseA.token, timeout: 300)
        try expectEqual(refreshed.token, leaseA.token, "refresh returns the same token")
        // Discover sees it.
        let discovered = try await clientA.v2DiscoverLocks(folder: "docs", path: "f.txt")
        try expect(discovered.contains { $0.token == leaseA.token }, "discoverLocks reports the live lease")
        // A releases; B can then acquire.
        try await clientA.v2ReleaseLock(token: leaseA.token)
        let leaseB = try await clientB.v2AcquireLock(folder: "docs", path: "f.txt", ownerXML: nil,
                                                     depth: .zero, timeout: 300, presentedTokens: [])
        try await clientB.v2ReleaseLock(token: leaseB.token)

        // Depth-infinity collection contention: A locks the root; B cannot lock a nested path.
        let rootLease = try await clientA.v2AcquireLock(folder: "docs", path: "", ownerXML: nil,
                                                        depth: .infinity, timeout: 300, presentedTokens: [])
        do {
            _ = try await clientB.v2AcquireLock(folder: "docs", path: "deep/nested.txt", ownerXML: nil,
                                                depth: .zero, timeout: 300, presentedTokens: [])
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .locked = error {} else { throw TestFailure(message: "expected locked for depth-infinity, got \(error)") }
        }
        // Cross-client validate: B's mutations must be blocked by A's root lock.
        do {
            try await clientB.v2ValidateLocks(folder: "docs", paths: ["deep/nested.txt"], presentedTokens: [])
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .locked = error {} else { throw TestFailure(message: "expected locked from validateLocks, got \(error)") }
        }
        try await clientA.v2ReleaseLock(token: rootLease.token)
        // After release, B's validate passes and B can lock the nested path.
        try await clientB.v2ValidateLocks(folder: "docs", paths: ["deep/nested.txt"], presentedTokens: [])
        let nested = try await clientB.v2AcquireLock(folder: "docs", path: "deep/nested.txt", ownerXML: nil,
                                                     depth: .zero, timeout: 300, presentedTokens: [])
        try await clientB.v2ReleaseLock(token: nested.token)
    }

    static func testRPCV2PrimaryDisconnectFailsRangeAndCommit() async throws {
        let env = try await makeV2Env(destinations: 1)
        defer { env.server.stop() }
        let client = makeV2Client(env)
        _ = try await client.connectV2(token: "test-token")
        defer { client.close() }

        // Seed a file while online, and stage an upload that will be committed AFTER the outage.
        let seed = try await client.v2BeginUpload(folder: "docs", path: "live.bin", condition: .none, expectedSize: 5)
        try await client.v2UploadChunk(uploadID: seed.uploadID, offset: 0, data: Data("hello".utf8))
        _ = try await client.v2CommitUpload(uploadID: seed.uploadID)
        let staged = try await client.v2BeginUpload(folder: "docs", path: "never.bin", condition: .none, expectedSize: 3)
        try await client.v2UploadChunk(uploadID: staged.uploadID, offset: 0, data: Data("xyz".utf8))

        // Take the primary offline.
        let primaryRoot = try unwrap(env.env.rootsByStoreID.values.first, "primary root")
        try FileManager.default.moveItem(atPath: primaryRoot, toPath: primaryRoot + "-offline")
        defer { try? FileManager.default.moveItem(atPath: primaryRoot + "-offline", toPath: primaryRoot) }

        // NEW authoritative operations fail with a typed primaryUnavailable (never stale authority).
        do {
            _ = try await client.v2OpenRead(folder: "docs", path: "live.bin")
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .primaryUnavailable = error {} else { throw TestFailure(message: "expected primaryUnavailable on openRead, got \(error)") }
        }
        do {
            _ = try await client.v2Stat(folder: "docs", path: "live.bin")
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .primaryUnavailable = error {} else { throw TestFailure(message: "expected primaryUnavailable on stat, got \(error)") }
        }

        // The staged upload cannot commit while the primary is offline; the spool is cleaned up.
        do {
            _ = try await client.v2CommitUpload(uploadID: staged.uploadID)
            throw TestFailure(message: "unreachable")
        } catch let error as VirtualFolderAccessError {
            if case .primaryUnavailable = error {} else { throw TestFailure(message: "expected primaryUnavailable on commit, got \(error)") }
        }
        try await waitFor("offline-commit spool is cleaned") {
            let contents = (try? FileManager.default.contentsOfDirectory(atPath: env.uploadRoot)) ?? []
            return contents.isEmpty
        }
    }
}
