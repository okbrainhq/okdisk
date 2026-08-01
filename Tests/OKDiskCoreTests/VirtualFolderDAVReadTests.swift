import Darwin
import Foundation
import OKDiskCore

// MARK: - T2.2 read-only DAV server tests (raw TCP, spy backend)

extension OKDiskCoreTestRunner {

    struct DAVEnv {
        var env: VirtualEnv
        var backend: SpyBackend
        var locks: LocalVirtualFolderLockBackend
        var server: VirtualFolderDAVServer
        var endpoint: VirtualFolderDAVEndpoint
        var capability: String
        var root: String

        func url(_ path: String) -> String {
            "/dav/v1/\(capability)/" + path
        }
    }

    /// Polls an async condition every 50 ms until true or timeout (used by the DAV tests).
    static func waitForAsync(_ message: String, timeout: TimeInterval = 10,
                             _ condition: @escaping () async throws -> Bool) async throws {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if try await condition() { return }
            try await Task.sleep(nanoseconds: 50_000_000)
        }
        throw TestFailure(message: "Timed out waiting for: \(message)")
    }

    /// A running DAV server over a fresh 2-replica virtual folder, with an optional cache.
    static func makeDAVEnv(capability: String = "testcap", withCache: Bool = false,
                           cacheMaximumBytes: UInt64 = 0,
                           uploadLimits: VirtualUploadLimits = VirtualUploadLimits()) async throws -> DAVEnv {
        let env = try makeVirtualEnv(destinations: 2)
        _ = try env.manager.createVirtualFolder(name: "notes", replicaCount: 2)
        let uploadRoot = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-dav-upload-\(UUID().uuidString)", isDirectory: true)
        let real = LocalVirtualFolderAccessBackend(manager: env.manager,
                                                   uploadLimits: uploadLimits,
                                                   uploadRoot: uploadRoot)
        let spy = SpyBackend(inner: real)
        let locks = LocalVirtualFolderLockBackend()
        let cache: VirtualFolderReadCache?
        if withCache {
            let cacheRoot = FileManager.default.temporaryDirectory
                .appendingPathComponent("okdisk-dav-cache-\(UUID().uuidString)", isDirectory: true)
            let maxBytes = cacheMaximumBytes == 0 ? 64 * 1024 * 1024 : cacheMaximumBytes
            cache = VirtualFolderReadCache(configuration: VirtualFolderReadCache.Configuration(
                rootURL: cacheRoot, segmentBytes: 1024 * 1024, maximumBytes: maxBytes
            ))
        } else {
            cache = nil
        }
        let server = VirtualFolderDAVServer(
            folder: "notes", backend: spy,
            configuration: VirtualFolderDAVServerConfiguration(capability: capability),
            cache: cache, lockBackend: locks
        )
        let endpoint = try await server.start()
        return DAVEnv(env: env, backend: spy, locks: locks, server: server, endpoint: endpoint,
                      capability: capability, root: env.root)
    }

    static func testDAVOptionsAdvertisesClass2() async throws {
        let dav = try await makeDAVEnv()
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("OPTIONS \(dav.url("")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let response = try unwrap(try await client.readResponse(), "OPTIONS response")
        try expectEqual(response.status, 200, "OPTIONS status")
        try expectEqual(response.header("DAV"), "1, 2", "Class 2 advertised only now that real locks exist")
        let allow = try unwrap(response.header("Allow"), "Allow header")
        for method in ["OPTIONS", "PROPFIND", "HEAD", "GET", "PUT", "MKCOL", "DELETE", "MOVE", "COPY", "LOCK", "UNLOCK", "PROPPATCH"] {
            try expect(allow.contains(method), "Allow must include \(method)")
        }
        try expectEqual(response.header("MS-Author-Via"), "DAV", "MS-Author-Via")
        await dav.server.stop()
    }

    static func testDAVPropfindAllpropRootAndNested() async throws {
        let dav = try await makeDAVEnv()
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "docs")
        try dav.env.manager.writeFile(name: "notes", relativePath: "docs/report.txt",
                                      data: Data("hello world\n".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PROPFIND \(dav.url("")) HTTP/1.1\r\nHost: h\r\nDepth: 0\r\n\r\n")
        let rootResponse = try unwrap(try await client.readResponse(), "root PROPFIND")
        try expectEqual(rootResponse.status, 207, "multistatus")
        try expectEqual(rootResponse.header("DAV"), "1, 2", "DAV header on 207")
        try expect(rootResponse.bodyText.contains("<D:multistatus"), "multistatus root")
        try expect(rootResponse.bodyText.contains("<D:href>/dav/v1/testcap/</D:href>"), "root href with trailing slash")
        try expect(rootResponse.bodyText.contains("<D:resourcetype><D:collection/></D:resourcetype>"), "root is a collection")
        try expect(rootResponse.bodyText.contains("<D:displayname>notes</D:displayname>"), "root displayname")

        try await client.send("PROPFIND \(dav.url("docs/report.txt")) HTTP/1.1\r\nHost: h\r\nDepth: 0\r\n\r\n")
        let fileResponse = try unwrap(try await client.readResponse(), "file PROPFIND")
        try expect(fileResponse.bodyText.contains("<D:href>/dav/v1/testcap/docs/report.txt</D:href>"), "file href")
        try expect(fileResponse.bodyText.contains("<D:getcontentlength>12</D:getcontentlength>"), "exact content length")
        try expect(fileResponse.bodyText.contains("<D:getetag>\"okd1-"), "quoted etag")
        try expect(fileResponse.bodyText.contains("<D:getlastmodified>"), "last modified present")
        try expect(fileResponse.bodyText.contains("<D:supportedlock>"), "supportedlock present")
        try expect(fileResponse.bodyText.contains("<D:lockdiscovery>"), "lockdiscovery present")
        try expect(fileResponse.bodyText.contains("HTTP/1.1 200 OK"), "200 propstat")
        await dav.server.stop()
    }

    static func testDAVPropfindDepth1SingleListNoReads() async throws {
        let dav = try await makeDAVEnv()
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "docs")
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "docs/sub")
        try dav.env.manager.writeFile(name: "notes", relativePath: "docs/a.txt", data: Data("a".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "docs/sub/inner.txt", data: Data("i".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PROPFIND \(dav.url("docs")) HTTP/1.1\r\nHost: h\r\nDepth: 1\r\n\r\n")
        let response = try unwrap(try await client.readResponse(), "Depth 1 PROPFIND")
        try expectEqual(response.status, 207, "multistatus")
        let body = response.bodyText
        try expect(body.contains("<D:href>/dav/v1/testcap/docs/</D:href>"), "collection self href")
        try expect(body.contains("<D:href>/dav/v1/testcap/docs/a.txt</D:href>"), "child file href")
        try expect(body.contains("<D:href>/dav/v1/testcap/docs/sub/</D:href>"), "child collection trailing slash")
        try expect(!body.contains("inner.txt"), "grandchildren absent at Depth 1")

        let calls = await dav.backend.calls()
        let metadataCalls = calls.filter {
            if case .metadata = $0 { return true }
            return false
        }
        let listCalls = calls.filter {
            if case .listDirectory = $0 { return true }
            return false
        }
        let openReads = calls.filter {
            if case .openRead = $0 { return true }
            return false
        }
        let reads = calls.filter {
            if case .read = $0 { return true }
            return false
        }
        try expectEqual(metadataCalls.count, 1, "exactly one metadata call")
        try expectEqual(listCalls.count, 1, "exactly one immediate listing")
        try expectEqual(openReads.count, 0, "PROPFIND must not open files")
        try expectEqual(reads.count, 0, "PROPFIND must not read content")
        await dav.server.stop()
    }

    static func testDAVPropfindPropnameAndNamedUnknown() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "f.txt", data: Data("x".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        let propnameBody = "<?xml version=\"1.0\"?><D:propfind xmlns:D=\"DAV:\"><D:propname/></D:propfind>"
        try await client.send("""
        PROPFIND \(dav.url("f.txt")) HTTP/1.1\r
        Host: h\r
        Depth: 0\r
        Content-Type: application/xml\r
        Content-Length: \(propnameBody.utf8.count)\r
        \r
        \(propnameBody)
        """)
        let propname = try unwrap(try await client.readResponse(), "propname response")
        try expectEqual(propname.status, 207, "propname multistatus")
        try expect(propname.bodyText.contains("<D:displayname></D:displayname>"), "propname returns names with empty values")

        let namedBody = "<?xml version=\"1.0\"?><D:propfind xmlns:D=\"DAV:\" xmlns:X=\"urn:custom\"><D:prop><D:getetag/><D:custom-prop/><X:other/></D:prop></D:propfind>"
        try await client.send("""
        PROPFIND \(dav.url("f.txt")) HTTP/1.1\r
        Host: h\r
        Depth: 0\r
        Content-Type: application/xml\r
        Content-Length: \(namedBody.utf8.count)\r
        \r
        \(namedBody)
        """)
        let named = try unwrap(try await client.readResponse(), "named props response")
        try expect(named.bodyText.contains("<D:getetag>\"okd1-"), "known prop in 200 propstat")
        try expect(named.bodyText.contains("HTTP/1.1 200 OK"), "200 propstat present")
        try expect(named.bodyText.contains("<D:custom-prop></D:custom-prop>"), "unknown DAV prop echoed")
        try expect(named.bodyText.contains("<x:other"), "unknown-namespace prop echoed")
        try expect(named.bodyText.contains("HTTP/1.1 404 Not Found"), "404 propstat present")
        await dav.server.stop()
    }

    static func testDAVPropfindRejectsInfinity() async throws {
        let dav = try await makeDAVEnv()
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PROPFIND \(dav.url("")) HTTP/1.1\r\nHost: h\r\nDepth: infinity\r\n\r\n")
        let response = try unwrap(try await client.readResponse(), "infinity PROPFIND")
        try expectEqual(response.status, 403, "infinity rejected with 403")
        try expect(response.bodyText.contains("propfind-finite-depth"), "DAV:propfind-finite-depth precondition")
        await dav.server.stop()
    }

    static func testDAVPropfindUnicodeAndReservedPaths() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "caf\u{E9} r\u{E9}sum\u{E9}.txt", data: Data("u".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "100%.txt", data: Data("p".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "hash#name.txt", data: Data("h".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PROPFIND \(dav.url("")) HTTP/1.1\r\nHost: h\r\nDepth: 1\r\n\r\n")
        let response = try unwrap(try await client.readResponse(), "unicode PROPFIND")
        let body = response.bodyText
        try expect(body.contains("caf%C3%A9%20r%C3%A9sum%C3%A9.txt"), "unicode href percent-encoded")
        try expect(body.contains("100%25.txt"), "percent sign encoded in href")
        try expect(body.contains("hash%23name.txt"), "hash encoded in href")

        // The encoded path must be accepted when requested back.
        try await client.send("GET \(dav.url("caf%C3%A9%20r%C3%A9sum%C3%A9.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let get = try unwrap(try await client.readResponse(), "GET unicode file")
        try expectEqual(get.status, 200, "unicode file GET")
        try expectEqual(get.bodyText, "u", "unicode file body")
        await dav.server.stop()
    }

    static func testDAVHeadDoesNoRead() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "h.txt", data: Data("hello".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("HEAD \(dav.url("h.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let response = try unwrap(try await client.readResponse(), "HEAD response")
        try expectEqual(response.status, 200, "HEAD status")
        try expectEqual(response.header("Content-Length"), "5", "HEAD reports exact length")
        try expectEqual(response.body, Data(), "HEAD has no body")
        try expect(response.header("ETag") != nil, "HEAD carries ETag")

        let calls = await dav.backend.calls()
        let reads = calls.filter {
            if case .read = $0 { return true }
            return false
        }
        let openReads = calls.filter {
            if case .openRead = $0 { return true }
            return false
        }
        try expectEqual(reads.count, 0, "HEAD performs no read")
        try expectEqual(openReads.count, 0, "HEAD performs no openRead")
        await dav.server.stop()
    }

    static func testDAVGetOpensOnlyRequestedFileAndCloses() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "a.txt", data: Data("AAAA".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "b.txt", data: Data("BBBB".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("GET \(dav.url("a.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let response = try unwrap(try await client.readResponse(), "GET a.txt")
        try expectEqual(response.status, 200, "GET status")
        try expectEqual(response.bodyText, "AAAA", "exact body")

        let openReads = await dav.backend.calls(matching: {
            if case .openRead = $0 { return true }
            return false
        })
        try expectEqual(openReads.count, 1, "GET opens only the requested file")
        if case .openRead(let path)? = openReads.first {
            try expectEqual(path, "a.txt", "opened path")
        } else {
            throw TestFailure(message: "expected openRead call")
        }
        let closeReads = await dav.backend.count(matching: { $0 == .closeRead })
        try expectEqual(closeReads, 1, "handle closed after successful GET")
        let reads = await dav.backend.calls(matching: {
            if case .read = $0 { return true }
            return false
        })
        try expect(!reads.isEmpty, "GET read the file")
        await dav.server.stop()
    }

    static func testDAVGetFullAndRangeExact() async throws {
        let dav = try await makeDAVEnv()
        let payload = Data((0..<1000).map { UInt8($0 % 251) })
        try dav.env.manager.writeFile(name: "notes", relativePath: "r.bin", data: payload)
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("GET \(dav.url("r.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let full = try unwrap(try await client.readResponse(), "full GET")
        try expectEqual(full.status, 200, "full status")
        try expectEqual(full.header("Content-Length"), "1000", "full length")
        try expectEqual(full.header("Accept-Ranges"), "bytes", "Accept-Ranges")
        try expectEqual(full.body, payload, "full body")

        try await client.send("GET \(dav.url("r.bin")) HTTP/1.1\r\nHost: h\r\nRange: bytes=100-199\r\n\r\n")
        let mid = try unwrap(try await client.readResponse(), "range GET")
        try expectEqual(mid.status, 206, "range status")
        try expectEqual(mid.header("Content-Range"), "bytes 100-199/1000", "Content-Range")
        try expectEqual(mid.body, payload.subdata(in: 100..<200), "range body")

        try await client.send("GET \(dav.url("r.bin")) HTTP/1.1\r\nHost: h\r\nRange: bytes=900-\r\n\r\n")
        let open = try unwrap(try await client.readResponse(), "open-ended range")
        try expectEqual(open.status, 206, "open-ended status")
        try expectEqual(open.header("Content-Range"), "bytes 900-999/1000", "open-ended Content-Range")
        try expectEqual(open.body.count, 100, "open-ended body length")

        try await client.send("GET \(dav.url("r.bin")) HTTP/1.1\r\nHost: h\r\nRange: bytes=-50\r\n\r\n")
        let suffix = try unwrap(try await client.readResponse(), "suffix range")
        try expectEqual(suffix.status, 206, "suffix status")
        try expectEqual(suffix.header("Content-Range"), "bytes 950-999/1000", "suffix Content-Range")
        try expectEqual(suffix.body, payload.subdata(in: 950..<1000), "suffix body")

        try await client.send("GET \(dav.url("r.bin")) HTTP/1.1\r\nHost: h\r\nRange: bytes=0-0\r\n\r\n")
        let single = try unwrap(try await client.readResponse(), "0-0 range")
        try expectEqual(single.header("Content-Range"), "bytes 0-0/1000", "0-0 Content-Range")
        try expectEqual(single.body, payload.subdata(in: 0..<1), "0-0 body")

        await dav.server.stop()
    }

    static func testDAVGetZeroByteAndSparseOver4GiB() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "empty.txt", data: Data())
        // Sparse > 4 GiB file placed directly on the primary (no content transfer).
        let config = try dav.env.manager.virtualFolder(name: "notes")!
        let primaryRoot = dav.env.rootsByStoreID[config.primaryStoreID]!
        let bigPath = primaryRoot + "/virtual/notes/big.bin"
        let fd = open(bigPath, O_WRONLY | O_CREAT, 0o644)
        try expect(fd >= 0, "open big file")
        defer { close(fd) }
        let bigSize: Int64 = 5 * 1024 * 1024 * 1024
        try expect(ftruncate(fd, bigSize) == 0, "ftruncate sparse file")

        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("GET \(dav.url("empty.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let empty = try unwrap(try await client.readResponse(), "empty GET")
        try expectEqual(empty.status, 200, "empty status")
        try expectEqual(empty.header("Content-Length"), "0", "empty length")
        try expectEqual(empty.body, Data(), "empty body")

        try await client.send("GET \(dav.url("big.bin")) HTTP/1.1\r\nHost: h\r\nRange: bytes=0-0\r\n\r\n")
        let big = try unwrap(try await client.readResponse(), "big GET")
        try expectEqual(big.status, 206, "big range status")
        try expectEqual(big.header("Content-Range"), "bytes 0-0/5368709120", "big Content-Range")
        try expectEqual(big.body.count, 1, "one byte served")
        try expectEqual(big.body.first, 0, "sparse byte is NUL")
        await dav.server.stop()
    }

    static func testDAVGetUnsatisfiable416() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "r.bin", data: Data(repeating: 0x61, count: 100))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("GET \(dav.url("r.bin")) HTTP/1.1\r\nHost: h\r\nRange: bytes=500-600\r\n\r\n")
        let past = try unwrap(try await client.readResponse(), "past-EOF range")
        try expectEqual(past.status, 416, "416 for unsatisfiable")
        try expectEqual(past.header("Content-Range"), "bytes */100", "416 Content-Range")

        try await client.send("GET \(dav.url("r.bin")) HTTP/1.1\r\nHost: h\r\nRange: bytes=0-1,4-5\r\n\r\n")
        let multi = try unwrap(try await client.readResponse(), "multiple ranges")
        try expectEqual(multi.status, 416, "multiple ranges unsupported -> 416")
        try expectEqual(multi.header("Content-Range"), "bytes */100", "416 Content-Range for multiple")

        try await client.send("GET \(dav.url("r.bin")) HTTP/1.1\r\nHost: h\r\nRange: bytes=5-2\r\n\r\n")
        let inverted = try unwrap(try await client.readResponse(), "inverted range")
        try expectEqual(inverted.status, 416, "start > end -> 416")
        await dav.server.stop()
    }

    static func testDAVConditionalRequests() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "c.txt", data: Data("cond".utf8))
        let md = try dav.env.manager.metadata(name: "notes", relativePath: "c.txt")
        let quoted = "\"\(md.etag)\""
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("GET \(dav.url("c.txt")) HTTP/1.1\r\nHost: h\r\nIf-None-Match: \(quoted)\r\n\r\n")
        let notModified = try unwrap(try await client.readResponse(), "If-None-Match match")
        try expectEqual(notModified.status, 304, "304 on If-None-Match match")
        try expectEqual(notModified.header("ETag"), quoted, "304 carries ETag")

        try await client.send("GET \(dav.url("c.txt")) HTTP/1.1\r\nHost: h\r\nIf-None-Match: \"nope\"\r\n\r\n")
        let mismatch = try unwrap(try await client.readResponse(), "If-None-Match mismatch")
        try expectEqual(mismatch.status, 200, "200 when If-None-Match does not match")
        try expectEqual(mismatch.bodyText, "cond", "body served")

        try await client.send("GET \(dav.url("c.txt")) HTTP/1.1\r\nHost: h\r\nIf-Match: \(quoted)\r\n\r\n")
        let match = try unwrap(try await client.readResponse(), "If-Match match")
        try expectEqual(match.status, 200, "200 when If-Match matches")

        try await client.send("GET \(dav.url("c.txt")) HTTP/1.1\r\nHost: h\r\nIf-Match: \"stale\"\r\n\r\n")
        let stale = try unwrap(try await client.readResponse(), "If-Match stale")
        try expectEqual(stale.status, 412, "412 on If-Match mismatch")
        await dav.server.stop()
    }

    static func testDAVOfflinePrimary503() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "o.txt", data: Data("off".utf8))
        await dav.backend.setOffline(true)
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("GET \(dav.url("o.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let get = try unwrap(try await client.readResponse(), "offline GET")
        try expectEqual(get.status, 503, "offline GET -> 503")

        try await client.send("PROPFIND \(dav.url("")) HTTP/1.1\r\nHost: h\r\nDepth: 0\r\n\r\n")
        let propfind = try unwrap(try await client.readResponse(), "offline PROPFIND")
        try expectEqual(propfind.status, 503, "offline PROPFIND -> 503")

        try await client.send("HEAD \(dav.url("o.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let head = try unwrap(try await client.readResponse(), "offline HEAD")
        try expectEqual(head.status, 503, "offline HEAD -> 503")
        await dav.server.stop()
    }

    static func testDAVMissing404Symlink403InvalidPath400() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "real.txt", data: Data("r".utf8))
        let config = try dav.env.manager.virtualFolder(name: "notes")!
        let primaryRoot = dav.env.rootsByStoreID[config.primaryStoreID]!
        try FileManager.default.createSymbolicLink(
            atPath: primaryRoot + "/virtual/notes/link.txt",
            withDestinationPath: "/etc/hosts"
        )
        // The gateway closes a connection after a head-time path error (the body is never drained),
        // so each invalid-path probe uses a fresh connection.
        func probe(_ raw: String, expect status: Int, _ message: String) async throws {
            let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
            try await client.connect()
            defer { client.close() }
            try await client.send(raw)
            let response = try unwrap(try await client.readResponse(), message)
            try expectEqual(response.status, status, message)
        }

        try await probe("GET \(dav.url("missing.txt")) HTTP/1.1\r\nHost: h\r\n\r\n", expect: 404, "missing -> 404")
        try await probe("GET \(dav.url("link.txt")) HTTP/1.1\r\nHost: h\r\n\r\n", expect: 403, "symlink -> 403")
        try await probe("GET \(dav.url("a%2Fb")) HTTP/1.1\r\nHost: h\r\n\r\n", expect: 400, "encoded / -> 400")
        try await probe("GET \(dav.url("%2e%2e")) HTTP/1.1\r\nHost: h\r\n\r\n", expect: 400, "encoded .. -> 400")
        try await probe("GET \(dav.url("a%00b")) HTTP/1.1\r\nHost: h\r\n\r\n", expect: 400, "encoded NUL -> 400")
        try await probe("GET \(dav.url("a%5Cb")) HTTP/1.1\r\nHost: h\r\n\r\n", expect: 400, "encoded backslash -> 400")
        try await probe("GET \(dav.url("bad%ZZ")) HTTP/1.1\r\nHost: h\r\n\r\n", expect: 400, "malformed percent -> 400")
        try await probe("GET /dav/v1/wrongcap/real.txt HTTP/1.1\r\nHost: h\r\n\r\n", expect: 404, "wrong capability -> 404")
        try await probe("GET /other/real.txt HTTP/1.1\r\nHost: h\r\n\r\n", expect: 404, "wrong DAV root -> 404")
        await dav.server.stop()
    }

    static func testDAVKeepAliveAndPipelining() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "p1.txt", data: Data("one".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "p2.txt", data: Data("two".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        // Two pipelined requests in one send; responses arrive in order.
        let pipeline = "GET \(dav.url("p1.txt")) HTTP/1.1\r\nHost: h\r\n\r\n"
            + "GET \(dav.url("p2.txt")) HTTP/1.1\r\nHost: h\r\n\r\n"
        try await client.send(pipeline)
        let first = try unwrap(try await client.readResponse(), "first pipelined response")
        let second = try unwrap(try await client.readResponse(), "second pipelined response")
        try expectEqual(first.bodyText, "one", "first response body")
        try expectEqual(second.bodyText, "two", "second response body")
        try expect(client.isOpen, "connection stays open after pipelined requests")

        // A third request on the same connection.
        try await client.send("GET \(dav.url("p1.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let third = try unwrap(try await client.readResponse(), "third response")
        try expectEqual(third.bodyText, "one", "third response body")

        // Connection: close terminates the connection.
        try await client.send("GET \(dav.url("p2.txt")) HTTP/1.1\r\nHost: h\r\nConnection: close\r\n\r\n")
        let last = try unwrap(try await client.readResponse(), "close response")
        try expectEqual(last.bodyText, "two", "close response body")
        let closed = await client.waitForClose(timeout: 5)
        try expect(closed, "server closes after Connection: close")
        await dav.server.stop()
    }

    static func testDAVGetOnCollection405() async throws {
        let dav = try await makeDAVEnv()
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "dir")
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("GET \(dav.url("dir")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let dir = try unwrap(try await client.readResponse(), "GET on collection")
        try expectEqual(dir.status, 405, "GET on a collection -> 405")

        try await client.send("GET \(dav.url("")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let root = try unwrap(try await client.readResponse(), "GET on root")
        try expectEqual(root.status, 405, "GET on root -> 405")
        await dav.server.stop()
    }

    static func testDAVCloseHandleOnDisconnect() async throws {
        let dav = try await makeDAVEnv()
        let payload = Data(repeating: 0x42, count: 8 * 1024 * 1024)
        try dav.env.manager.writeFile(name: "notes", relativePath: "big.bin", data: payload)
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()

        try await client.send("GET \(dav.url("big.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        // Read just the head, then drop the connection mid-stream.
        _ = try await client.readResponse(timeout: 5)
        client.close()

        try await waitForAsync("server closes the read handle after disconnect") {
            let count = await dav.backend.count(matching: { $0 == .closeRead })
            return count >= 1
        }
        await dav.server.stop()
    }
}
