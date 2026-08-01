import Darwin
import Foundation
import OKDiskCore

// MARK: - M4 in-process DAV → remote backend → RPC server → manager tests (T4.3)
//
// The full chain: a raw-TCP DAV client talks to a LOCAL loopback gateway
// (`VirtualFolderDAVServer`), whose backend is `RemoteVirtualFolderAccessBackend` speaking v2 RPC to
// a `VirtualFolderServer` that wraps a real `VirtualFolderManager` with on-disk destinations. These
// tests prove on-demand semantics over the wire: PROPFIND never reads content, GET fetches only what
// is requested, PUT/MOVE/COPY commit through the server's manager, locks are server-wide, and a
// cache hit still requires live server validation.

extension OKDiskCoreTestRunner {

    struct RemoteDAVEnv {
        var env: VirtualEnv            // server-side manager + destinations
        var server: VirtualFolderServer
        var client: VirtualFolderClient
        var backend: RemoteVirtualFolderAccessBackend
        var gateway: VirtualFolderDAVServer
        var endpoint: VirtualFolderDAVEndpoint
        var capability: String
        var root: String

        func url(_ path: String) -> String {
            "/dav/v1/\(capability)/" + path
        }
    }

    static func makeRemoteDAVEnv(withCache: Bool = false) async throws -> RemoteDAVEnv {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "notes", replicaCount: 2)
        _ = config
        let uploadRoot = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-remotedav-upload-\(UUID().uuidString)", isDirectory: true)
        let server = VirtualFolderServer(
            manager: env.manager,
            port: 0,
            tokenHash: okdiskSHA256Hex("remote-dav-token"),
            allowUnauthenticatedV1: false,
            uploadRoot: uploadRoot,
            uploadLimits: VirtualUploadLimits(),
            readIdleTimeout: 300,
            uploadIdleTimeout: 900,
            sweepInterval: 30
        )
        let port = try await server.start()

        let client = VirtualFolderClient(host: "127.0.0.1", port: port)
        let info = try await client.connectV2(token: "remote-dav-token")
        let backend = RemoteVirtualFolderAccessBackend(client: client, serverInfo: info)
        let backendID = await backend.backendID
        try expect(backendID.hasPrefix("rpc:"), "backend id is rpc:<serverID>")

        let cache: VirtualFolderReadCache?
        if withCache {
            let cacheRoot = FileManager.default.temporaryDirectory
                .appendingPathComponent("okdisk-remotedav-cache-\(UUID().uuidString)", isDirectory: true)
            cache = VirtualFolderReadCache(configuration: VirtualFolderReadCache.Configuration(
                rootURL: cacheRoot, segmentBytes: 4 * 1024 * 1024, maximumBytes: 128 * 1024 * 1024
            ))
        } else {
            cache = nil
        }

        let gateway = VirtualFolderDAVServer(
            folder: "notes",
            backend: backend,
            cache: cache,
            lockBackend: backend
        )
        let endpoint = try await gateway.start()
        return RemoteDAVEnv(env: env, server: server, client: client, backend: backend,
                            gateway: gateway, endpoint: endpoint, capability: endpoint.capability,
                            root: env.root)
    }

    /// Reads a relative path from every replica on the SERVER side (the authoritative on-disk state).
    static func remoteDAVReadAllReplicas(_ env: RemoteDAVEnv, _ relativePath: String) -> [String: Data] {
        var result: [String: Data] = [:]
        for storeID in env.env.rootsByStoreID.keys {
            if let root = env.env.rootsByStoreID[storeID] {
                let path = root + "/virtual/notes/" + relativePath
                if let data = try? Data(contentsOf: URL(fileURLWithPath: path)) {
                    result[storeID] = data
                }
            }
        }
        return result
    }

    static func testRemoteDAVPropfindDepth1CausesNoReadRange() async throws {
        let dav = try await makeRemoteDAVEnv()
        defer { dav.server.stop() }
        // Seed a tree through the server-side manager.
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "docs")
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "docs/sub")
        try dav.env.manager.writeFile(name: "notes", relativePath: "docs/a.txt", data: Data("a".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "docs/sub/inner.txt", data: Data("i".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "top.txt", data: Data("t".utf8))

        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PROPFIND \(dav.url("")) HTTP/1.1\r\nHost: h\r\nDepth: 1\r\n\r\n")
        let response = try unwrap(try await client.readResponse(), "Depth 1 PROPFIND")
        try expectEqual(response.status, 207, "multistatus over the remote chain")
        let body = response.bodyText
        try expect(body.contains("<D:href>/dav/v1/\(dav.capability)/docs/</D:href>"), "docs collection href")
        try expect(body.contains("<D:href>/dav/v1/\(dav.capability)/top.txt</D:href>"), "top file href")
        try expect(!body.contains("inner.txt"), "grandchildren absent at Depth 1")

        // Zero content work over the wire: no openRead, no readRange.
        let counters = dav.server.v2Counters()
        try expectEqual(counters["openRead"] ?? 0, 0, "PROPFIND must not open files over RPC")
        try expectEqual(counters["readRange"] ?? 0, 0, "PROPFIND must not read content over RPC")
        try expect((counters["listDirectory"] ?? 0) >= 1, "PROPFIND Depth 1 lists exactly the immediate children")
        await dav.gateway.stop()
    }

    static func testRemoteDAVGetOnlyRequestedRanges() async throws {
        let dav = try await makeRemoteDAVEnv()
        defer { dav.server.stop() }
        let payload = Data((0..<200_000).map { UInt8($0 & 0xFF) })
        try dav.env.manager.writeFile(name: "notes", relativePath: "data.bin", data: payload)

        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        // A bounded range GET fetches only what was asked (one readRange for the small file).
        try await client.send("GET \(dav.url("data.bin")) HTTP/1.1\r\nHost: h\r\nRange: bytes=0-99\r\n\r\n")
        let rangeResponse = try unwrap(try await client.readResponse(), "range GET")
        try expectEqual(rangeResponse.status, 206, "partial content")
        try expectEqual(rangeResponse.body.count, 100, "exact requested range length")
        try expectEqual(rangeResponse.body, payload.subdata(in: 0..<100), "range bytes match")
        var counters = dav.server.v2Counters()
        try expectEqual(counters["openRead"] ?? 0, 1, "one openRead for the range GET")
        try expectEqual(counters["readRange"] ?? 0, 1, "exactly one readRange for the requested range")
        try expectEqual(counters["closeRead"] ?? 0, 1, "handle closed after the GET")

        // A full GET reads the file in bounded pieces and closes its handle.
        try await client.send("GET \(dav.url("data.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let fullResponse = try unwrap(try await client.readResponse(), "full GET")
        try expectEqual(fullResponse.status, 200, "full content")
        try expectEqual(fullResponse.body, payload, "full bytes match")
        counters = dav.server.v2Counters()
        try expectEqual(counters["openRead"] ?? 0, 2, "each GET opens its own handle")
        try expectEqual(counters["readRange"] ?? 0, 2, "second GET reads only its file's ranges")
        try expectEqual(counters["closeRead"] ?? 0, 2, "each handle is closed")
        await dav.gateway.stop()
    }

    static func testRemoteDAVChunkedPutSafeSaveMoveCopyAndSkippedReplica() async throws {
        let dav = try await makeRemoteDAVEnv()
        defer { dav.server.stop() }
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        // --- Chunked PUT over the remote chain (two chunks, fragmented) ---
        try await client.send("PUT \(dav.url("chunked.txt")) HTTP/1.1\r\nHost: h\r\nTransfer-Encoding: chunked\r\n\r\n")
        try await client.send("5\r\n")
        try await client.send("hello")
        try await client.send("\r\n7\r\n")
        try await client.send(" world!")
        try await client.send("\r\n0\r\n\r\n")
        let putResponse = try unwrap(try await client.readResponse(), "chunked PUT")
        try expectEqual(putResponse.status, 201, "chunked PUT creates")
        let onDisk = remoteDAVReadAllReplicas(dav, "chunked.txt")
        try expectEqual(onDisk.count, 2, "PUT fanned out to both replicas")
        for data in onDisk.values {
            try expectEqual(String(decoding: data, as: UTF8.self), "hello world!", "chunked body on disk")
        }
        try expectEqual(dav.server.v2Counters()["uploadChunk"] ?? 0, 2, "two bounded upload chunks over RPC")

        // --- Finder-style safe save: LOCK target, PUT temp, MOVE over it, UNLOCK ---
        // Seed the target so LOCK returns 200 (a lock on a missing resource is a lock-null 201).
        try dav.env.manager.writeFile(name: "notes", relativePath: "doc.txt", data: Data("old".utf8))
        try await client.send("LOCK \(dav.url("doc.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-300\r\nDepth: 0\r\n\r\n")
        let lockResponse = try unwrap(try await client.readResponse(), "LOCK")
        try expectEqual(lockResponse.status, 200, "LOCK over remote chain")
        let token = try extractLockToken(from: lockResponse.bodyText)

        let tempName = "doc.txt.tmp-\(UUID().uuidString)"
        try await client.send("PUT \(dav.url(tempName)) HTTP/1.1\r\nHost: h\r\nTransfer-Encoding: chunked\r\n\r\n")
        try await client.send("d\r\n")
        try await client.send("final-content")
        try await client.send("\r\n0\r\n\r\n")
        let tempPut = try unwrap(try await client.readResponse(), "temp PUT")
        try expectEqual(tempPut.status, 201, "temp file PUT")

        try await client.send("MOVE \(dav.url(tempName)) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("doc.txt"))\r\nOverwrite: T\r\nIf: (<\(token)>)\r\n\r\n")
        let moveResponse = try unwrap(try await client.readResponse(), "safe-save MOVE")
        try expectEqual(moveResponse.status, 204, "safe-save MOVE succeeds")

        try await client.send("UNLOCK \(dav.url("doc.txt")) HTTP/1.1\r\nHost: h\r\nLock-Token: <\(token)>\r\n\r\n")
        let unlockResponse = try unwrap(try await client.readResponse(), "UNLOCK")
        try expectEqual(unlockResponse.status, 204, "UNLOCK succeeds")

        let saved = remoteDAVReadAllReplicas(dav, "doc.txt")
        try expectEqual(saved.count, 2, "safe-saved file on both replicas")
        for data in saved.values {
            try expectEqual(String(decoding: data, as: UTF8.self), "final-content", "safe-saved content")
        }
        try expect(remoteDAVReadAllReplicas(dav, tempName).isEmpty, "temp file removed by the MOVE")

        // --- Recursive COPY of a directory over the remote chain ---
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "src")
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "src/sub")
        try dav.env.manager.writeFile(name: "notes", relativePath: "src/x.txt", data: Data("X".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "src/sub/y.txt", data: Data("Y".utf8))
        try await client.send("COPY \(dav.url("src")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("dst"))\r\nDepth: infinity\r\nOverwrite: F\r\n\r\n")
        let copyResponse = try unwrap(try await client.readResponse(), "recursive COPY")
        try expectEqual(copyResponse.status, 201, "recursive COPY creates")
        try expect(remoteDAVReadAllReplicas(dav, "dst/x.txt").count == 2, "copied file on replicas")
        try expect(remoteDAVReadAllReplicas(dav, "dst/sub/y.txt").count == 2, "copied nested file on replicas")

        // --- Skipped-replica reporting: take a non-primary replica offline server-side ---
        let config = try unwrap(dav.env.manager.virtualFolder(name: "notes"), "notes config")
        let primaryID = config.primaryStoreID
        let offlineID = try unwrap(config.replicaStoreIDs.first { $0 != primaryID }, "a non-primary replica")
        let offlineRoot = try unwrap(dav.env.rootsByStoreID[offlineID], "offline replica root")
        try FileManager.default.moveItem(atPath: offlineRoot, toPath: offlineRoot + "-offline")
        defer { try? FileManager.default.moveItem(atPath: offlineRoot + "-offline", toPath: offlineRoot) }

        // HTTP-level: the PUT still succeeds (skip + report never fails the client save).
        try await client.send("PUT \(dav.url("skipped.txt")) HTTP/1.1\r\nHost: h\r\nTransfer-Encoding: chunked\r\n\r\n")
        try await client.send("3\r\n")
        try await client.send("ski")
        try await client.send("\r\n0\r\n\r\n")
        let skippedPut = try unwrap(try await client.readResponse(), "PUT with an offline replica")
        try expectEqual(skippedPut.status, 201, "save succeeds despite an offline replica")
        let primaryRoot = try unwrap(dav.env.rootsByStoreID[primaryID], "primary root")
        try expect(fileExists(primaryRoot + "/virtual/notes/skipped.txt"), "primary has the save")

        // Backend-level: the commit result reports the skipped replica over the wire.
        let upload = try await dav.backend.beginUpload(folder: "notes", path: "reported.txt",
                                                       condition: .none, expectedSize: 8)
        try await dav.backend.appendUpload(upload, offset: 0, data: Data("reported".utf8))
        let commit = try await dav.backend.commitUpload(upload)
        try expect(commit.operation.skippedOfflineStoreIDs.contains(offlineID), "commit reports the offline replica as skipped")
        try expect(commit.operation.writtenStoreIDs.contains(primaryID), "commit reports the primary as written")
        await dav.gateway.stop()
    }

    static func testRemoteDAVSharedLocksAcrossGateways() async throws {
        // Two independent gateways, each with its own RPC client: locks must contend SERVER-wide.
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "notes", replicaCount: 1)
        let server = VirtualFolderServer(manager: env.manager, port: 0,
                                         tokenHash: okdiskSHA256Hex("lock-token"),
                                         allowUnauthenticatedV1: false)
        let port = try await server.start()
        defer { server.stop() }

        let clientA = VirtualFolderClient(host: "127.0.0.1", port: port)
        let infoA = try await clientA.connectV2(token: "lock-token")
        let backendA = RemoteVirtualFolderAccessBackend(client: clientA, serverInfo: infoA)
        let gatewayA = VirtualFolderDAVServer(folder: "notes", backend: backendA, lockBackend: backendA)
        let endpointA = try await gatewayA.start()

        let clientB = VirtualFolderClient(host: "127.0.0.1", port: port)
        let infoB = try await clientB.connectV2(token: "lock-token")
        let backendB = RemoteVirtualFolderAccessBackend(client: clientB, serverInfo: infoB)
        let gatewayB = VirtualFolderDAVServer(folder: "notes", backend: backendB, lockBackend: backendB)
        let endpointB = try await gatewayB.start()

        let lockBody = ""

        // Seed the file so LOCK returns 200 (a lock-null would be 201).
        try env.manager.writeFile(name: "notes", relativePath: "f.txt", data: Data("x".utf8))

        let client1 = VirtualFolderDAVTestClient(port: endpointA.port)
        try await client1.connect()
        defer { client1.close() }
        try await client1.send("LOCK /dav/v1/\(endpointA.capability)/f.txt HTTP/1.1\r\nHost: h\r\nTimeout: Second-300\r\nDepth: 0\r\n\r\n")
        let lockA = try unwrap(try await client1.readResponse(), "gateway A LOCK")
        try expectEqual(lockA.status, 200, "gateway A acquires the lock")

        let client2 = VirtualFolderDAVTestClient(port: endpointB.port)
        try await client2.connect()
        defer { client2.close() }
        try await client2.send("LOCK /dav/v1/\(endpointB.capability)/f.txt HTTP/1.1\r\nHost: h\r\nTimeout: Second-300\r\nDepth: 0\r\n\r\n")
        let lockB = try unwrap(try await client2.readResponse(), "gateway B LOCK")
        try expectEqual(lockB.status, 423, "gateway B is blocked by gateway A's server-wide lock")
        await gatewayA.stop()
        await gatewayB.stop()
    }

    static func testRemoteDAVCacheHitStillValidatesAndServerLossFails() async throws {
        let dav = try await makeRemoteDAVEnv(withCache: true)
        let payload = Data((0..<(5 * 1024 * 1024)).map { UInt8($0 & 0xFF) })
        try dav.env.manager.writeFile(name: "notes", relativePath: "big.bin", data: payload)

        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        // First GET: cache miss, fills segments from the server.
        try await client.send("GET \(dav.url("big.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let first = try unwrap(try await client.readResponse(), "first GET")
        try expectEqual(first.status, 200, "first GET")
        try expectEqual(first.body, payload, "first GET bytes")
        var counters = dav.server.v2Counters()
        let firstReadRanges = counters["readRange"] ?? 0
        try expect(firstReadRanges >= 2, "first GET fills segments via bounded readRange (got \(firstReadRanges))")

        // Second GET: cache hit — no new readRange, but the server is STILL asked to open/validate.
        try await client.send("GET \(dav.url("big.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let second = try unwrap(try await client.readResponse(), "second GET")
        try expectEqual(second.status, 200, "second GET")
        try expectEqual(second.body, payload, "second GET bytes from cache")
        counters = dav.server.v2Counters()
        try expectEqual(counters["readRange"] ?? 0, firstReadRanges, "cache hit avoids another readRange")
        try expectEqual(counters["openRead"] ?? 0, 2, "cache hit still opens/validates with the server")

        // Server loss: cached bytes are NEVER served as authority — the GET fails.
        dav.server.stop()
        try await client.send("GET \(dav.url("big.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let failed = try unwrap(try await client.readResponse(), "GET after server loss")
        try expect(failed.status >= 500, "server loss fails despite cached bytes (got \(failed.status))")
        try expect(failed.body != payload, "no cached bytes served after server loss")
    }
}

// MARK: - Helpers

extension OKDiskCoreTestRunner {
    /// Extracts the opaquelocktoken from a LOCK response body.
    static func extractLockToken(from body: String) throws -> String {
        guard let range = body.range(of: "<D:locktoken><D:href>"), let end = body.range(of: "</D:href>", range: range.upperBound..<body.endIndex) else {
            throw TestFailure(message: "LOCK response carried no lock token: \(body)")
        }
        let token = String(body[range.upperBound..<end.lowerBound])
        guard !token.isEmpty else { throw TestFailure(message: "empty lock token") }
        return token
    }
}
