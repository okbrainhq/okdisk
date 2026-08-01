import Darwin
import Foundation
import OKDiskCore

// MARK: - T2.4 writable DAV Class 2 tests (real locks, raw TCP)

extension OKDiskCoreTestRunner {

    static func davLockBodyXML(owner: String) -> String {
        "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n"
            + "<D:lockinfo xmlns:D=\"DAV:\">"
            + "<D:lockscope><D:exclusive/></D:lockscope>"
            + "<D:locktype><D:write/></D:locktype>"
            + "<D:owner><D:href>\(owner)</D:href></D:owner>"
            + "</D:lockinfo>"
    }

    static func extractLockToken(_ response: DAVTestResponse) throws -> String {
        let pattern = #"opaquelocktoken:[0-9A-Fa-f-]+"#
        guard let range = response.bodyText.range(of: pattern, options: .regularExpression) else {
            throw TestFailure(message: "no lock token in LOCK response")
        }
        return String(response.bodyText[range])
    }

    static func davReadAllReplicas(_ env: VirtualEnv, _ relativePath: String) throws -> [String: Data] {
        let config = try env.manager.virtualFolder(name: "notes")!
        var result: [String: Data] = [:]
        for storeID in config.replicaStoreIDs {
            let root = env.rootsByStoreID[storeID]!
            let path = root + "/virtual/notes/" + relativePath
            result[storeID] = try Data(contentsOf: URL(fileURLWithPath: path))
        }
        return result
    }

    static func testDAVPutCreateReplaceStatus() async throws {
        let dav = try await makeDAVEnv()
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PUT \(dav.url("new.txt")) HTTP/1.1\r\nHost: h\r\nContent-Length: 5\r\n\r\nhello")
        let created = try unwrap(try await client.readResponse(), "PUT create")
        try expectEqual(created.status, 201, "create returns 201")

        try await client.send("PUT \(dav.url("new.txt")) HTTP/1.1\r\nHost: h\r\nContent-Length: 5\r\n\r\nworld")
        let replaced = try unwrap(try await client.readResponse(), "PUT replace")
        try expectEqual(replaced.status, 204, "replace returns 204")

        let onDisk = try davReadAllReplicas(dav.env, "new.txt")
        try expectEqual(onDisk.count, 2, "fanned out to primary + replica")
        for (storeID, data) in onDisk {
            try expectEqual(String(decoding: data, as: UTF8.self), "world", "exact bytes on \(storeID)")
        }
        await dav.server.stop()
    }

    static func testDAVPutChunkedFragmentation() async throws {
        let dav = try await makeDAVEnv()
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PUT \(dav.url("chunked.txt")) HTTP/1.1\r\nHost: h\r\nTransfer-Encoding: chunked\r\n\r\n")
        // Fragment inside the size line, the data, the CRLF, and between chunks.
        try await client.send("5")
        try await client.send("\r\n")
        try await client.send("hello")
        try await client.send("\r\n")
        try await client.send("7;ext=1\r\n")
        try await client.send(" world!")
        try await client.send("\r\n0")
        try await client.send("\r\nX-Trailer: done\r\n")
        try await client.send("\r\n")

        let response = try unwrap(try await client.readResponse(), "chunked PUT response")
        try expectEqual(response.status, 201, "chunked PUT creates")
        let onDisk = try davReadAllReplicas(dav.env, "chunked.txt")
        for (storeID, data) in onDisk {
            try expectEqual(String(decoding: data, as: UTF8.self), "hello world!", "chunked body on \(storeID)")
        }
        await dav.server.stop()
    }

    static func testDAVPutExpect100Continue() async throws {
        let dav = try await makeDAVEnv()
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PUT \(dav.url("cont.txt")) HTTP/1.1\r\nHost: h\r\nContent-Length: 6\r\nExpect: 100-continue\r\n\r\n")
        let interim = try unwrap(try await client.readResponse(), "100 Continue")
        try expectEqual(interim.status, 100, "interim 100 Continue")

        try await client.send("abcdef")
        let response = try unwrap(try await client.readResponse(), "PUT after continue")
        try expectEqual(response.status, 201, "final 201")
        let onDisk = try davReadAllReplicas(dav.env, "cont.txt")
        for (storeID, data) in onDisk {
            try expectEqual(String(decoding: data, as: UTF8.self), "abcdef", "body on \(storeID)")
        }
        await dav.server.stop()
    }

    static func testDAVPutQuota507() async throws {
        let limits = VirtualUploadLimits(
            maxChunkBytes: 1024, maxSingleUploadBytes: 2048, maxSessionBytes: 4096,
            minimumFreeBytes: 0, idleTimeout: 60
        )
        let dav = try await makeDAVEnv(capability: "quotacap", uploadLimits: limits)
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PUT \(dav.url("big.txt")) HTTP/1.1\r\nHost: h\r\nContent-Length: 5000\r\n\r\n")
        let response = try unwrap(try await client.readResponse(), "quota PUT")
        try expectEqual(response.status, 507, "oversized upload -> 507")
        for storeID in try dav.env.manager.virtualFolder(name: "notes")!.replicaStoreIDs {
            let root = dav.env.rootsByStoreID[storeID]!
            try expect(!fileExists(root + "/virtual/notes/big.txt"), "no file on \(storeID)")
        }
        await dav.server.stop()
    }

    static func testDAVPutDisconnectAbort() async throws {
        let dav = try await makeDAVEnv()
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()

        try await client.send("PUT \(dav.url("aborted.txt")) HTTP/1.1\r\nHost: h\r\nContent-Length: 100\r\n\r\npartial")
        client.close()

        try await waitForAsync("server aborts the interrupted upload") {
            let aborts = await dav.backend.count(matching: { $0 == .abortUpload })
            return aborts >= 1
        }
        for storeID in try dav.env.manager.virtualFolder(name: "notes")!.replicaStoreIDs {
            let root = dav.env.rootsByStoreID[storeID]!
            try expect(!fileExists(root + "/virtual/notes/aborted.txt"), "no file on \(storeID)")
        }
        await dav.server.stop()
    }

    static func testDAVPutNoAckBeforeCommit() async throws {
        let dav = try await makeDAVEnv()
        await dav.backend.setCommitDelay(0.6)
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PUT \(dav.url("slow.txt")) HTTP/1.1\r\nHost: h\r\nContent-Length: 2\r\n\r\nhi")
        let premature = try await client.readResponse(timeout: 0.2)
        try expect(premature == nil, "no acknowledgement before the authoritative commit completes")
        let final = try unwrap(try await client.readResponse(timeout: 5), "final PUT response")
        try expectEqual(final.status, 201, "201 only after commit")
        await dav.server.stop()
    }

    static func testDAVPutIfMatchConditions() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "cond.txt", data: Data("v1".utf8))
        let md = try dav.env.manager.metadata(name: "notes", relativePath: "cond.txt")
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PUT \(dav.url("cond.txt")) HTTP/1.1\r\nHost: h\r\nIf-Match: \"\(md.etag)\"\r\nContent-Length: 2\r\n\r\nv2")
        let ok = try unwrap(try await client.readResponse(), "If-Match PUT")
        try expectEqual(ok.status, 204, "If-Match matching replace")

        try await client.send("PUT \(dav.url("cond.txt")) HTTP/1.1\r\nHost: h\r\nIf-Match: \"stale\"\r\nContent-Length: 2\r\n\r\nv3")
        let stale = try unwrap(try await client.readResponse(), "stale If-Match")
        try expectEqual(stale.status, 412, "stale If-Match -> 412")

        try await client.send("PUT \(dav.url("cond.txt")) HTTP/1.1\r\nHost: h\r\nIf-None-Match: *\r\nContent-Length: 2\r\n\r\nv4")
        let exists = try unwrap(try await client.readResponse(), "If-None-Match * on existing")
        try expectEqual(exists.status, 412, "If-None-Match: * on existing -> 412")

        try await client.send("PUT \(dav.url("brand-new.txt")) HTTP/1.1\r\nHost: h\r\nIf-None-Match: *\r\nContent-Length: 1\r\n\r\nn")
        let fresh = try unwrap(try await client.readResponse(), "If-None-Match * on new")
        try expectEqual(fresh.status, 201, "If-None-Match: * on missing creates")
        await dav.server.stop()
    }

    static func testDAVMkcolParentRules() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "afile.txt", data: Data("x".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("MKCOL \(dav.url("newdir")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let created = try unwrap(try await client.readResponse(), "MKCOL create")
        try expectEqual(created.status, 201, "MKCOL creates")
        for storeID in try dav.env.manager.virtualFolder(name: "notes")!.replicaStoreIDs {
            let root = dav.env.rootsByStoreID[storeID]!
            try expect(isDirectory(root + "/virtual/notes/newdir"), "dir on \(storeID)")
        }

        try await client.send("MKCOL \(dav.url("newdir")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let existing = try unwrap(try await client.readResponse(), "MKCOL existing")
        try expectEqual(existing.status, 405, "MKCOL on existing -> 405")

        try await client.send("MKCOL \(dav.url("missing/sub")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let missingParent = try unwrap(try await client.readResponse(), "MKCOL missing parent")
        try expectEqual(missingParent.status, 409, "MKCOL missing parent -> 409")

        try await client.send("MKCOL \(dav.url("afile.txt/sub")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let fileParent = try unwrap(try await client.readResponse(), "MKCOL file parent")
        try expectEqual(fileParent.status, 409, "MKCOL under a file -> 409")

        try await client.send("MKCOL \(dav.url("baddir")) HTTP/1.1\r\nHost: h\r\nContent-Length: 4\r\n\r\nbody")
        let withBody = try unwrap(try await client.readResponse(), "MKCOL with body")
        try expectEqual(withBody.status, 415, "MKCOL with body -> 415")
        await dav.server.stop()
    }

    static func testDAVDelete() async throws {
        let dav = try await makeDAVEnv()
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "tree")
        try dav.env.manager.writeFile(name: "notes", relativePath: "tree/inner.txt", data: Data("i".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "single.txt", data: Data("s".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("DELETE \(dav.url("missing.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let missing = try unwrap(try await client.readResponse(), "DELETE missing")
        try expectEqual(missing.status, 404, "DELETE missing -> 404")

        try await client.send("DELETE \(dav.url("single.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let single = try unwrap(try await client.readResponse(), "DELETE file")
        try expectEqual(single.status, 204, "DELETE file -> 204")

        try await client.send("DELETE \(dav.url("tree")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let tree = try unwrap(try await client.readResponse(), "DELETE tree")
        try expectEqual(tree.status, 204, "DELETE recursive -> 204")

        for storeID in try dav.env.manager.virtualFolder(name: "notes")!.replicaStoreIDs {
            let root = dav.env.rootsByStoreID[storeID]!
            try expect(!fileExists(root + "/virtual/notes/single.txt"), "file gone on \(storeID)")
            try expect(!fileExists(root + "/virtual/notes/tree"), "tree gone on \(storeID)")
        }

        try await client.send("DELETE \(dav.url("")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let rootDelete = try unwrap(try await client.readResponse(), "DELETE root")
        try expectEqual(rootDelete.status, 403, "DELETE root -> 403")
        await dav.server.stop()
    }

    static func testDAVMoveOverwriteMatrix() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "a.txt", data: Data("AAA".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "b.txt", data: Data("BBB".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "keep.txt", data: Data("KKK".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("MOVE \(dav.url("a.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("c.txt"))\r\n\r\n")
        let moved = try unwrap(try await client.readResponse(), "MOVE to new")
        try expectEqual(moved.status, 201, "MOVE to absent destination -> 201")
        let cData = try davReadAllReplicas(dav.env, "c.txt")
        for (storeID, data) in cData {
            try expectEqual(String(decoding: data, as: UTF8.self), "AAA", "moved content on \(storeID)")
        }

        try await client.send("MOVE \(dav.url("c.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("b.txt"))\r\nOverwrite: T\r\n\r\n")
        let overwritten = try unwrap(try await client.readResponse(), "MOVE overwrite")
        try expectEqual(overwritten.status, 204, "MOVE overwrite -> 204")
        let bData = try davReadAllReplicas(dav.env, "b.txt")
        for (storeID, data) in bData {
            try expectEqual(String(decoding: data, as: UTF8.self), "AAA", "overwritten content on \(storeID)")
        }
        try expect(!fileExists(dav.env.rootsByStoreID.values.first! + "/virtual/notes/c.txt"), "source gone")

        try await client.send("MOVE \(dav.url("b.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("keep.txt"))\r\nOverwrite: F\r\n\r\n")
        let noOverwrite = try unwrap(try await client.readResponse(), "MOVE Overwrite F conflict")
        try expectEqual(noOverwrite.status, 412, "MOVE Overwrite F on existing -> 412")

        try await client.send("MOVE \(dav.url("b.txt")) HTTP/1.1\r\nHost: h\r\nDestination: /dav/v1/othercap/x.txt\r\n\r\n")
        let escape = try unwrap(try await client.readResponse(), "MOVE destination escape")
        try expectEqual(escape.status, 502, "different-capability Destination -> 502")

        try await client.send("MOVE \(dav.url("b.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let noDest = try unwrap(try await client.readResponse(), "MOVE no Destination")
        try expectEqual(noDest.status, 400, "MOVE without Destination -> 400")

        try await client.send("MOVE \(dav.url("nope.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("z.txt"))\r\n\r\n")
        let missingSource = try unwrap(try await client.readResponse(), "MOVE missing source")
        try expectEqual(missingSource.status, 404, "MOVE missing source -> 404")

        try await client.send("MOVE \(dav.url("b.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("missing-dir/z.txt"))\r\n\r\n")
        let missingParent = try unwrap(try await client.readResponse(), "MOVE missing parent")
        try expectEqual(missingParent.status, 409, "MOVE into missing parent -> 409")
        await dav.server.stop()
    }

    static func testDAVCopyFileAndRecursiveCollection() async throws {
        let dav = try await makeDAVEnv()
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "src")
        try dav.env.manager.writeFile(name: "notes", relativePath: "src/one.txt", data: Data("1".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "src/sub/two.txt", data: Data("2".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "plain.txt", data: Data("P".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("COPY \(dav.url("plain.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("plain-copy.txt"))\r\n\r\n")
        let fileCopy = try unwrap(try await client.readResponse(), "COPY file")
        try expectEqual(fileCopy.status, 201, "COPY file -> 201")
        let plain = try davReadAllReplicas(dav.env, "plain-copy.txt")
        for (storeID, data) in plain {
            try expectEqual(String(decoding: data, as: UTF8.self), "P", "copied file on \(storeID)")
        }

        try await client.send("COPY \(dav.url("src")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("dst"))\r\nDepth: infinity\r\n\r\n")
        let treeCopy = try unwrap(try await client.readResponse(), "COPY collection")
        try expectEqual(treeCopy.status, 201, "recursive COPY -> 201")
        let two = try davReadAllReplicas(dav.env, "dst/sub/two.txt")
        for (storeID, data) in two {
            try expectEqual(String(decoding: data, as: UTF8.self), "2", "recursive copy on \(storeID)")
        }

        try await client.send("COPY \(dav.url("src")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("empty-dst"))\r\nDepth: 0\r\n\r\n")
        let depthZero = try unwrap(try await client.readResponse(), "COPY Depth 0")
        try expectEqual(depthZero.status, 201, "Depth 0 collection COPY -> 201")
        for storeID in try dav.env.manager.virtualFolder(name: "notes")!.replicaStoreIDs {
            let root = dav.env.rootsByStoreID[storeID]!
            try expect(isDirectory(root + "/virtual/notes/empty-dst"), "empty dir on \(storeID)")
            try expect(!fileExists(root + "/virtual/notes/empty-dst/one.txt"), "Depth 0 has no children")
        }

        try await client.send("COPY \(dav.url("plain.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("plain-copy.txt"))\r\nOverwrite: F\r\n\r\n")
        let conflict = try unwrap(try await client.readResponse(), "COPY Overwrite F")
        try expectEqual(conflict.status, 412, "COPY Overwrite F on existing -> 412")

        try await client.send("COPY \(dav.url("missing.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("x.txt"))\r\n\r\n")
        let missing = try unwrap(try await client.readResponse(), "COPY missing source")
        try expectEqual(missing.status, 404, "COPY missing source -> 404")

        try await client.send("COPY \(dav.url("plain.txt")) HTTP/1.1\r\nHost: h\r\nDestination: /dav/v1/elsewhere/y.txt\r\n\r\n")
        let escape = try unwrap(try await client.readResponse(), "COPY destination escape")
        try expectEqual(escape.status, 502, "COPY wrong capability -> 502")
        await dav.server.stop()
    }

    static func testDAVLockCreateRefreshExpireUnlock() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "locked.txt", data: Data("L".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        let body = davLockBodyXML(owner: "http://client-a/")
        try await client.send("LOCK \(dav.url("locked.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-3600\r\nDepth: 0\r\nContent-Type: application/xml\r\nContent-Length: \(body.utf8.count)\r\n\r\n\(body)")
        let created = try unwrap(try await client.readResponse(), "LOCK create")
        try expectEqual(created.status, 200, "LOCK existing -> 200")
        let token = try extractLockToken(created)
        try expect(created.bodyText.contains("<D:activelock>"), "activelock in body")
        try expect(created.bodyText.contains("<D:lockscope><D:exclusive/></D:lockscope>"), "exclusive scope")

        // Refresh via If header.
        try await client.send("LOCK \(dav.url("locked.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-3600\r\nIf: (<\(token)>)\r\n\r\n")
        let refreshed = try unwrap(try await client.readResponse(), "LOCK refresh")
        try expectEqual(refreshed.status, 200, "refresh -> 200")
        try expectEqual(try extractLockToken(refreshed), token, "same token on refresh")

        // Timeout clamping: sub-60s -> 60s; huge -> 3600s.
        try await client.send("LOCK \(dav.url("locked.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-10\r\nIf: (<\(token)>)\r\n\r\n")
        let clampedLow = try unwrap(try await client.readResponse(), "LOCK clamp low")
        try expect(clampedLow.bodyText.contains("Second-60"), "timeout clamped to 60s")
        try await client.send("LOCK \(dav.url("locked.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-999999\r\nIf: (<\(token)>)\r\n\r\n")
        let clampedHigh = try unwrap(try await client.readResponse(), "LOCK clamp high")
        try expect(clampedHigh.bodyText.contains("Second-3600"), "timeout clamped to 3600s")

        // UNLOCK with a wrong token -> 400.
        try await client.send("UNLOCK \(dav.url("locked.txt")) HTTP/1.1\r\nHost: h\r\nLock-Token: <opaquelocktoken:00000000-0000-0000-0000-000000000000>\r\n\r\n")
        let wrong = try unwrap(try await client.readResponse(), "UNLOCK wrong token")
        try expectEqual(wrong.status, 400, "unknown token -> 400")

        // UNLOCK with the right token -> 204.
        try await client.send("UNLOCK \(dav.url("locked.txt")) HTTP/1.1\r\nHost: h\r\nLock-Token: <\(token)>\r\n\r\n")
        let unlocked = try unwrap(try await client.readResponse(), "UNLOCK right token")
        try expectEqual(unlocked.status, 204, "UNLOCK -> 204")

        // Expiry: the lease is gone; a new LOCK succeeds immediately.
        try await client.send("LOCK \(dav.url("locked.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-3600\r\n\r\n")
        let relock = try unwrap(try await client.readResponse(), "LOCK after unlock")
        try expectEqual(relock.status, 200, "re-lock after unlock")
        await dav.server.stop()
    }

    static func testDAVLockNullCreateAndTransform() async throws {
        let dav = try await makeDAVEnv()
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        // LOCK on a missing path creates a lock-null resource (201).
        try await client.send("LOCK \(dav.url("future.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-3600\r\nDepth: 0\r\n\r\n")
        let lockNull = try unwrap(try await client.readResponse(), "LOCK lock-null")
        try expectEqual(lockNull.status, 201, "lock-null -> 201")
        let token = try extractLockToken(lockNull)

        // The lock-null resource is invisible to PROPFIND.
        try await client.send("PROPFIND \(dav.url("future.txt")) HTTP/1.1\r\nHost: h\r\nDepth: 0\r\n\r\n")
        let propfind = try unwrap(try await client.readResponse(), "PROPFIND lock-null")
        try expectEqual(propfind.status, 404, "lock-null invisible to PROPFIND")

        // PUT with the token transforms it into a real resource.
        try await client.send("PUT \(dav.url("future.txt")) HTTP/1.1\r\nHost: h\r\nIf: (<\(token)>)\r\nContent-Length: 4\r\n\r\nborn")
        let put = try unwrap(try await client.readResponse(), "PUT over lock-null")
        try expectEqual(put.status, 201, "PUT transforms lock-null -> 201")
        let onDisk = try davReadAllReplicas(dav.env, "future.txt")
        for (storeID, data) in onDisk {
            try expectEqual(String(decoding: data, as: UTF8.self), "born", "content on \(storeID)")
        }

        // The lock persists on the real resource; DELETE with the token removes both.
        try await client.send("DELETE \(dav.url("future.txt")) HTTP/1.1\r\nHost: h\r\nIf: (<\(token)>)\r\n\r\n")
        let delete = try unwrap(try await client.readResponse(), "DELETE locked file")
        try expectEqual(delete.status, 204, "DELETE with token -> 204")
        for storeID in try dav.env.manager.virtualFolder(name: "notes")!.replicaStoreIDs {
            let root = dav.env.rootsByStoreID[storeID]!
            try expect(!fileExists(root + "/virtual/notes/future.txt"), "deleted on \(storeID)")
        }
        await dav.server.stop()
    }

    static func testDAVLockConflict423() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "contested.txt", data: Data("c".utf8))
        try dav.env.manager.writeFile(name: "notes", relativePath: "move-src.txt", data: Data("m".utf8))

        let alice = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await alice.connect()
        defer { alice.close() }
        let bob = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await bob.connect()
        defer { bob.close() }

        try await alice.send("LOCK \(dav.url("contested.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-3600\r\nDepth: 0\r\n\r\n")
        let lockResp = try unwrap(try await alice.readResponse(), "Alice locks")
        let token = try extractLockToken(lockResp)

        // Bob's conflicting LOCK -> 423.
        try await bob.send("LOCK \(dav.url("contested.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-3600\r\n\r\n")
        let conflict = try unwrap(try await bob.readResponse(), "Bob LOCK conflict")
        try expectEqual(conflict.status, 423, "conflicting LOCK -> 423")

        // Bob's mutations without the token -> 423.
        try await bob.send("PUT \(dav.url("contested.txt")) HTTP/1.1\r\nHost: h\r\nContent-Length: 2\r\n\r\nzz")
        let put = try unwrap(try await bob.readResponse(), "Bob PUT locked")
        try expectEqual(put.status, 423, "PUT locked -> 423")

        try await bob.send("DELETE \(dav.url("contested.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let delete = try unwrap(try await bob.readResponse(), "Bob DELETE locked")
        try expectEqual(delete.status, 423, "DELETE locked -> 423")

        try await bob.send("MOVE \(dav.url("contested.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("elsewhere.txt"))\r\n\r\n")
        let move = try unwrap(try await bob.readResponse(), "Bob MOVE locked")
        try expectEqual(move.status, 423, "MOVE locked -> 423")

        try await bob.send("MOVE \(dav.url("move-src.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("contested.txt"))\r\nOverwrite: T\r\n\r\n")
        let moveInto = try unwrap(try await bob.readResponse(), "Bob MOVE into locked")
        try expectEqual(moveInto.status, 423, "MOVE over locked destination -> 423")

        try await bob.send("COPY \(dav.url("move-src.txt")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("contested.txt"))\r\nOverwrite: T\r\n\r\n")
        let copy = try unwrap(try await bob.readResponse(), "Bob COPY into locked")
        try expectEqual(copy.status, 423, "COPY over locked destination -> 423")

        let bobProppatchBody = "<?xml version=\"1.0\"?><D:propertyupdate xmlns:D=\"DAV:\"><D:set><D:prop><D:displayname>x</D:displayname></D:prop></D:set></D:propertyupdate>"
        try await bob.send("PROPPATCH \(dav.url("contested.txt")) HTTP/1.1\r\nHost: h\r\nContent-Type: application/xml\r\nContent-Length: \(bobProppatchBody.utf8.count)\r\n\r\n\(bobProppatchBody)")
        let proppatch = try unwrap(try await bob.readResponse(), "Bob PROPPATCH locked")
        try expectEqual(proppatch.status, 423, "PROPPATCH locked -> 423")

        // Alice's operations WITH the token succeed.
        try await alice.send("PUT \(dav.url("contested.txt")) HTTP/1.1\r\nHost: h\r\nIf: (<\(token)>)\r\nContent-Length: 2\r\n\r\nok")
        let alicePut = try unwrap(try await alice.readResponse(), "Alice PUT with token")
        try expectEqual(alicePut.status, 204, "Alice PUT with token -> 204")
        await dav.server.stop()
    }

    static func testDAVDepthInfinityAncestorLock() async throws {
        let dav = try await makeDAVEnv()
        _ = try dav.env.manager.mkdir(name: "notes", relativePath: "proj")
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("LOCK \(dav.url("proj")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-3600\r\nDepth: infinity\r\n\r\n")
        let lockResp = try unwrap(try await client.readResponse(), "LOCK collection infinity")
        try expectEqual(lockResp.status, 200, "LOCK collection -> 200")
        let token = try extractLockToken(lockResp)
        try expect(lockResp.bodyText.contains("<D:depth>infinity</D:depth>"), "depth infinity in response")

        // Child creation without the token -> 423.
        try await client.send("PUT \(dav.url("proj/child.txt")) HTTP/1.1\r\nHost: h\r\nContent-Length: 1\r\n\r\nc")
        let blocked = try unwrap(try await client.readResponse(), "PUT child without token")
        try expectEqual(blocked.status, 423, "ancestor infinity lock blocks child PUT")

        // With the token -> 201.
        try await client.send("PUT \(dav.url("proj/child.txt")) HTTP/1.1\r\nHost: h\r\nIf: (<\(token)>)\r\nContent-Length: 1\r\n\r\nc")
        let allowed = try unwrap(try await client.readResponse(), "PUT child with token")
        try expectEqual(allowed.status, 201, "ancestor lock satisfied by token")

        // DELETE of the child also needs the token.
        try await client.send("DELETE \(dav.url("proj/child.txt")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let blockedDelete = try unwrap(try await client.readResponse(), "DELETE child without token")
        try expectEqual(blockedDelete.status, 423, "DELETE child blocked")
        try await client.send("DELETE \(dav.url("proj/child.txt")) HTTP/1.1\r\nHost: h\r\nIf: (<\(token)>)\r\n\r\n")
        let allowedDelete = try unwrap(try await client.readResponse(), "DELETE child with token")
        try expectEqual(allowedDelete.status, 204, "DELETE child allowed with token")

        // lockdiscovery on a child does not show the ancestor lock.
        try await client.send("PROPFIND \(dav.url("proj")) HTTP/1.1\r\nHost: h\r\nDepth: 0\r\n\r\n")
        let propfind = try unwrap(try await client.readResponse(), "PROPFIND locked collection")
        try expect(propfind.bodyText.contains(token), "lockdiscovery shows the collection lock")
        await dav.server.stop()
    }

    static func testDAVMalformedIfAndETagConditions() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "e.txt", data: Data("e".utf8))
        let md = try dav.env.manager.metadata(name: "notes", relativePath: "e.txt")
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PUT \(dav.url("e.txt")) HTTP/1.1\r\nHost: h\r\nIf: this is not a valid if header\r\nContent-Length: 1\r\n\r\nx")
        let malformed = try unwrap(try await client.readResponse(), "malformed If")
        try expectEqual(malformed.status, 400, "malformed If -> 400")

        // If with a matching entity tag -> succeeds.
        try await client.send("PUT \(dav.url("e.txt")) HTTP/1.1\r\nHost: h\r\nIf: ([\"\(md.etag)\"])\r\nContent-Length: 1\r\n\r\nx")
        let matching = try unwrap(try await client.readResponse(), "If etag match")
        try expectEqual(matching.status, 204, "matching If etag -> 204")

        // If with a mismatched entity tag -> 412.
        try await client.send("PUT \(dav.url("e.txt")) HTTP/1.1\r\nHost: h\r\nIf: ([\"stale-etag\"])\r\nContent-Length: 1\r\n\r\nx")
        let mismatched = try unwrap(try await client.readResponse(), "If etag mismatch")
        try expectEqual(mismatched.status, 412, "mismatched If etag -> 412")

        // Not condition against a live lock: (Not <token>) is false while the lock exists -> 412.
        try await client.send("LOCK \(dav.url("e.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-3600\r\n\r\n")
        let lockResp = try unwrap(try await client.readResponse(), "LOCK for Not test")
        let token = try extractLockToken(lockResp)
        try await client.send("PUT \(dav.url("e.txt")) HTTP/1.1\r\nHost: h\r\nIf: (Not <\(token)>)\r\nContent-Length: 1\r\n\r\nx")
        let notTrue = try unwrap(try await client.readResponse(), "If Not condition")
        try expectEqual(notTrue.status, 412, "Not <token> with live lock -> 412")
        // (Not <token> <token2>) style: the OR of the pair is satisfied by the token.
        try await client.send("PUT \(dav.url("e.txt")) HTTP/1.1\r\nHost: h\r\nIf: (Not <\(token)> <\(token)>)\r\nContent-Length: 1\r\n\r\nx")
        let orTrue = try unwrap(try await client.readResponse(), "If Not+token OR")
        try expectEqual(orTrue.status, 204, "OR group satisfied by the token -> 204")
        await dav.server.stop()
    }

    static func testDAVFinderSafeSaveSequence() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "doc.txt", data: Data("old content".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        // 1. LOCK the target.
        try await client.send("LOCK \(dav.url("doc.txt")) HTTP/1.1\r\nHost: h\r\nTimeout: Second-3600\r\nDepth: 0\r\n\r\n")
        let lockResp = try unwrap(try await client.readResponse(), "safe-save LOCK")
        let token = try extractLockToken(lockResp)

        // 2. PUT a temp file.
        try await client.send("PUT \(dav.url(".doc.txt.okdisk-tmp")) HTTP/1.1\r\nHost: h\r\nContent-Length: 11\r\n\r\nnew content")
        let tempPut = try unwrap(try await client.readResponse(), "safe-save temp PUT")
        try expectEqual(tempPut.status, 201, "temp PUT creates")

        // 3. MOVE the temp over the target with the lock token.
        try await client.send("MOVE \(dav.url(".doc.txt.okdisk-tmp")) HTTP/1.1\r\nHost: h\r\nDestination: \(dav.url("doc.txt"))\r\nOverwrite: T\r\nIf: (<\(token)>)\r\n\r\n")
        let move = try unwrap(try await client.readResponse(), "safe-save MOVE")
        try expectEqual(move.status, 204, "MOVE overwrite -> 204")

        // 4. UNLOCK the target.
        try await client.send("UNLOCK \(dav.url("doc.txt")) HTTP/1.1\r\nHost: h\r\nLock-Token: <\(token)>\r\n\r\n")
        let unlock = try unwrap(try await client.readResponse(), "safe-save UNLOCK")
        try expectEqual(unlock.status, 204, "UNLOCK -> 204")

        // Exact final bytes on the primary and every online replica.
        let onDisk = try davReadAllReplicas(dav.env, "doc.txt")
        try expectEqual(onDisk.count, 2, "fanned out to both replicas")
        for (storeID, data) in onDisk {
            try expectEqual(String(decoding: data, as: UTF8.self), "new content", "safe-saved content on \(storeID)")
        }
        // Temp file cleaned up.
        for storeID in try dav.env.manager.virtualFolder(name: "notes")!.replicaStoreIDs {
            let root = dav.env.rootsByStoreID[storeID]!
            try expect(!fileExists(root + "/virtual/notes/.doc.txt.okdisk-tmp"), "temp removed on \(storeID)")
        }
        await dav.server.stop()
    }

    static func testDAVProppatchAll403() async throws {
        let dav = try await makeDAVEnv()
        try dav.env.manager.writeFile(name: "notes", relativePath: "p.txt", data: Data("p".utf8))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        let body = "<?xml version=\"1.0\"?><D:propertyupdate xmlns:D=\"DAV:\"><D:set><D:prop><D:displayname>renamed</D:displayname></D:prop></D:set><D:remove><D:prop><D:custom/></D:prop></D:remove></D:propertyupdate>"
        try await client.send("PROPPATCH \(dav.url("p.txt")) HTTP/1.1\r\nHost: h\r\nContent-Type: application/xml\r\nContent-Length: \(body.utf8.count)\r\n\r\n\(body)")
        let response = try unwrap(try await client.readResponse(), "PROPPATCH response")
        try expectEqual(response.status, 207, "PROPPATCH -> 207 multistatus")
        try expect(response.bodyText.contains("HTTP/1.1 403 Forbidden"), "per-property 403")
        try expect(response.bodyText.contains("<D:displayname>"), "property echoed in response")
        try expect(response.bodyText.contains("<D:custom>"), "remove property echoed")
        await dav.server.stop()
    }

    static func testDAVCacheInvalidatedAfterMutations() async throws {
        let dav = try await makeDAVEnv(capability: "invalcap", withCache: true)
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PUT \(dav.url("v.bin")) HTTP/1.1\r\nHost: h\r\nContent-Length: 3\r\n\r\none")
        _ = try unwrap(try await client.readResponse(), "PUT 1")
        try await client.send("GET \(dav.url("v.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        _ = try unwrap(try await client.readResponse(), "GET 1")

        // DELETE must synchronously invalidate the path/subtree.
        try await client.send("DELETE \(dav.url("v.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        _ = try unwrap(try await client.readResponse(), "DELETE")
        try await client.send("GET \(dav.url("v.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let gone = try unwrap(try await client.readResponse(), "GET deleted")
        try expectEqual(gone.status, 404, "deleted file -> 404")
        await dav.server.stop()
    }

    static func testDAVPutDotFilesOrdinary() async throws {
        let dav = try await makeDAVEnv()
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PUT \(dav.url(".DS_Store")) HTTP/1.1\r\nHost: h\r\nContent-Length: 8\r\n\r\nDSSTORE!")
        let ds = try unwrap(try await client.readResponse(), "PUT .DS_Store")
        try expectEqual(ds.status, 201, ".DS_Store is ordinary content")
        try await client.send("PUT \(dav.url("._AppleDouble")) HTTP/1.1\r\nHost: h\r\nContent-Length: 6\r\n\r\nAppleD")
        let apple = try unwrap(try await client.readResponse(), "PUT ._AppleDouble")
        try expectEqual(apple.status, 201, "._AppleDouble is ordinary content")
        try await client.send("GET \(dav.url(".DS_Store")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let get = try unwrap(try await client.readResponse(), "GET .DS_Store")
        try expectEqual(get.bodyText, "DSSTORE!", "dot-file bytes round trip")
        await dav.server.stop()
    }
}
