import Darwin
import Foundation
import OKDiskCore

// MARK: - T2.3 persistent segment cache tests

extension OKDiskCoreTestRunner {

    /// Records loader calls (thread-safe) and serves a fixed payload.
    final class LoaderProbe: @unchecked Sendable {
        private let lock = NSLock()
        private var recordedCalls: [(offset: UInt64, length: Int)] = []
        let payload: Data
        var delay: TimeInterval = 0
        var failWith: Error?

        init(payload: Data) {
            self.payload = payload
        }

        func call(offset: UInt64, length: Int) async throws -> VirtualReadChunk {
            lock.lock()
            recordedCalls.append((offset, length))
            lock.unlock()
            if let failWith { throw failWith }
            if delay > 0 { try await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000)) }
            let start = Int(offset)
            guard start < payload.count else {
                return VirtualReadChunk(offset: offset, data: Data(), eof: true, etag: "probe")
            }
            let end = min(start + length, payload.count)
            return VirtualReadChunk(offset: offset, data: payload.subdata(in: start..<end),
                                    eof: end >= payload.count, etag: "probe")
        }

        func calls() -> [(offset: UInt64, length: Int)] {
            lock.lock()
            defer { lock.unlock() }
            return recordedCalls
        }
    }

    static func makeCacheHandle(path: String, size: Int64, etag: String) -> VirtualReadHandle {
        VirtualReadHandle(id: UUID().uuidString, metadata: VirtualFileMetadata(
            relativePath: path, kind: .regularFile, size: size,
            modifiedAtNanoseconds: 0, etag: etag, fileID: "fid",
            isReadable: true, isWritable: true, isExecutable: false
        ))
    }

    static func makeCache(config: VirtualFolderReadCache.Configuration) -> VirtualFolderReadCache {
        VirtualFolderReadCache(configuration: config)
    }

    static func testCacheFirstMissThenHitNoBackendRange() async throws {
        let payload = Data((0..<(3 * 1024 * 1024)).map { UInt8($0 % 251) })
        let probe = LoaderProbe(payload: payload)
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-cache-hit-\(UUID().uuidString)", isDirectory: true)
        let cache = makeCache(config: VirtualFolderReadCache.Configuration(
            rootURL: root, segmentBytes: 1024 * 1024, maximumBytes: 64 * 1024 * 1024
        ))
        let handle = makeCacheHandle(path: "f.bin", size: Int64(payload.count), etag: "etag-A")

        let first = try await cache.read(folder: "notes", backendID: "local:x", handle: handle,
                                         offset: 0, length: 1024 * 1024,
                                         loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(first, payload.subdata(in: 0..<(1024 * 1024)), "first read data")
        try expectEqual(probe.calls().count, 1, "first read is a miss")

        let second = try await cache.read(folder: "notes", backendID: "local:x", handle: handle,
                                          offset: 0, length: 1024 * 1024,
                                          loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(second, payload.subdata(in: 0..<(1024 * 1024)), "second read data")
        try expectEqual(probe.calls().count, 1, "second read is a hit (no backend range call)")

        // Overlapping read inside the same segment also hits.
        let overlap = try await cache.read(folder: "notes", backendID: "local:x", handle: handle,
                                           offset: 512 * 1024, length: 512 * 1024,
                                           loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(overlap, payload.subdata(in: (512 * 1024)..<(1024 * 1024)), "overlap data")
        try expectEqual(probe.calls().count, 1, "overlapping read within one segment hits")

        let stats = await cache.statistics()
        try expect(stats.hitCount >= 2, "hits counted")
        try expect(stats.bytesServedFromCache > 0, "bytes served from cache")
    }

    static func testCachePartialFinalSegmentAndZeroByte() async throws {
        let payload = Data(repeating: 0x77, count: 2_500_000) // 2.5 MiB -> segments 1MiB, 1MiB, ~0.4MiB
        let probe = LoaderProbe(payload: payload)
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-cache-partial-\(UUID().uuidString)", isDirectory: true)
        let cache = makeCache(config: VirtualFolderReadCache.Configuration(
            rootURL: root, segmentBytes: 1024 * 1024, maximumBytes: 64 * 1024 * 1024
        ))
        let handle = makeCacheHandle(path: "partial.bin", size: Int64(payload.count), etag: "e1")

        let all = try await cache.read(folder: "f", backendID: "b", handle: handle,
                                       offset: 0, length: payload.count,
                                       loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(all, payload, "full payload via cache")
        try expectEqual(probe.calls().count, 3, "three segment fills for 2.5 MiB")

        let tail = try await cache.read(folder: "f", backendID: "b", handle: handle,
                                        offset: 2_000_000, length: 500_000,
                                        loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(tail, payload.subdata(in: 2_000_000..<2_500_000), "partial final segment served")
        try expectEqual(probe.calls().count, 3, "final segment is a hit")

        // Zero-byte file: no segments, no loader calls.
        let emptyProbe = LoaderProbe(payload: Data())
        let emptyHandle = makeCacheHandle(path: "empty", size: 0, etag: "e0")
        let empty = try await cache.read(folder: "f", backendID: "b", handle: emptyHandle,
                                         offset: 0, length: 10,
                                         loader: { try await emptyProbe.call(offset: $0, length: $1) })
        try expectEqual(empty, Data(), "zero-byte read")
        try expectEqual(emptyProbe.calls().count, 0, "zero-byte file never calls loader")
    }

    static func testCacheConcurrentSameSegmentFills() async throws {
        let payload = Data(repeating: 0x11, count: 2 * 1024 * 1024)
        let probe = LoaderProbe(payload: payload)
        probe.delay = 0.4
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-cache-concurrent-\(UUID().uuidString)", isDirectory: true)
        let cache = makeCache(config: VirtualFolderReadCache.Configuration(
            rootURL: root, segmentBytes: 1024 * 1024, maximumBytes: 64 * 1024 * 1024
        ))
        let handle = makeCacheHandle(path: "c.bin", size: Int64(payload.count), etag: "e")

        async let a = cache.read(folder: "f", backendID: "b", handle: handle, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        async let b = cache.read(folder: "f", backendID: "b", handle: handle, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        async let c = cache.read(folder: "f", backendID: "b", handle: handle, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        let (ra, rb, rc) = try await (a, b, c)
        try expectEqual(ra, payload.subdata(in: 0..<(1024 * 1024)), "a data")
        try expectEqual(rb, ra, "b data")
        try expectEqual(rc, ra, "c data")
        try expectEqual(probe.calls().count, 1, "concurrent same-segment fills deduplicate")
    }

    static func testCacheChecksumCorruptionRefills() async throws {
        let payload = Data(repeating: 0x33, count: 1024 * 1024)
        let probe = LoaderProbe(payload: payload)
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-cache-corrupt-\(UUID().uuidString)", isDirectory: true)
        let cache = makeCache(config: VirtualFolderReadCache.Configuration(
            rootURL: root, segmentBytes: 1024 * 1024, maximumBytes: 64 * 1024 * 1024
        ))
        let handle = makeCacheHandle(path: "x.bin", size: Int64(payload.count), etag: "e")

        _ = try await cache.read(folder: "f", backendID: "b", handle: handle, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(probe.calls().count, 1, "populated")

        // Corrupt the stored object file in place.
        var corrupted = false
        if let enumerator = FileManager.default.enumerator(atPath: root.appendingPathComponent("objects").path) {
            for case let path as String in enumerator where path.hasSuffix(".seg") {
                let full = root.appendingPathComponent("objects").appendingPathComponent(path).path
                var data = try Data(contentsOf: URL(fileURLWithPath: full))
                data[0] ^= 0xFF
                try data.write(to: URL(fileURLWithPath: full))
                corrupted = true
            }
        }
        try expect(corrupted, "object file found and corrupted")

        let again = try await cache.read(folder: "f", backendID: "b", handle: handle, offset: 0,
                                         length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(again, payload, "corrupt segment refilled with authoritative bytes")
        try expectEqual(probe.calls().count, 2, "corrupt segment triggered a refill")
    }

    static func testCacheStartupReconciliation() async throws {
        let payload = Data(repeating: 0x44, count: 1024 * 1024)
        let probe = LoaderProbe(payload: payload)
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-cache-reconcile-\(UUID().uuidString)", isDirectory: true)
        let config = VirtualFolderReadCache.Configuration(
            rootURL: root, segmentBytes: 1024 * 1024, maximumBytes: 64 * 1024 * 1024
        )
        let cache = makeCache(config: config)
        let handle = makeCacheHandle(path: "r.bin", size: Int64(payload.count), etag: "e")
        _ = try await cache.read(folder: "f", backendID: "b", handle: handle, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })

        // Stale tmp + orphan object with no index row.
        let objects = root.appendingPathComponent("objects")
        let prefix = objects.appendingPathComponent(String(handle.metadata.etag.prefix(2)), isDirectory: true)
        try FileManager.default.createDirectory(at: prefix, withIntermediateDirectories: true)
        try Data("stale".utf8).write(to: prefix.appendingPathComponent("junk.seg.tmp-1234"))
        try Data("orphan".utf8).write(to: prefix.appendingPathComponent("deadbeef.seg"))

        // A new instance over the same root reconciles on first use.
        let cache2 = makeCache(config: config)
        _ = try await cache2.read(folder: "f", backendID: "b", handle: handle, offset: 0,
                                  length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(probe.calls().count, 1, "persisted segment still hits after reconciliation")
        let enumerator = FileManager.default.enumerator(atPath: objects.path)
        var names: [String] = []
        while let name = enumerator?.nextObject() as? String { names.append(name) }
        try expect(!names.contains(where: { $0.hasSuffix(".tmp-1234") }), "stale tmp removed")
        try expect(!names.contains("deadbeef.seg"), "orphan object removed")

        // A corrupt index is disposable: the cache rebuilds rather than failing.
        let corruptRoot = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-cache-corrupt-index-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: corruptRoot, withIntermediateDirectories: true)
        try Data(repeating: 0xFF, count: 4096).write(to: corruptRoot.appendingPathComponent("index.sqlite3"))
        let corruptCache = makeCache(config: VirtualFolderReadCache.Configuration(
            rootURL: corruptRoot, segmentBytes: 1024 * 1024, maximumBytes: 64 * 1024 * 1024
        ))
        let corruptHandle = makeCacheHandle(path: "ok.bin", size: Int64(payload.count), etag: "e2")
        let data = try await corruptCache.read(folder: "f", backendID: "b", handle: corruptHandle,
                                               offset: 0, length: 1024 * 1024,
                                               loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(data, payload, "corrupt index rebuilt; read still works")
    }

    static func testCacheETagChangeMisses() async throws {
        let payload = Data(repeating: 0x55, count: 1024 * 1024)
        let probe = LoaderProbe(payload: payload)
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-cache-etag-\(UUID().uuidString)", isDirectory: true)
        let cache = makeCache(config: VirtualFolderReadCache.Configuration(
            rootURL: root, segmentBytes: 1024 * 1024, maximumBytes: 64 * 1024 * 1024
        ))
        let handleA = makeCacheHandle(path: "f.bin", size: Int64(payload.count), etag: "etag-old")
        _ = try await cache.read(folder: "f", backendID: "b", handle: handleA, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(probe.calls().count, 1, "populated under old etag")

        let handleB = makeCacheHandle(path: "f.bin", size: Int64(payload.count), etag: "etag-new")
        _ = try await cache.read(folder: "f", backendID: "b", handle: handleB, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(probe.calls().count, 2, "etag change misses old bytes")
    }

    static func testCacheInvalidatePathAndRecursive() async throws {
        let payload = Data(repeating: 0x66, count: 2 * 1024 * 1024)
        let probe = LoaderProbe(payload: payload)
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-cache-invalidate-\(UUID().uuidString)", isDirectory: true)
        let cache = makeCache(config: VirtualFolderReadCache.Configuration(
            rootURL: root, segmentBytes: 1024 * 1024, maximumBytes: 64 * 1024 * 1024
        ))
        let hFile = makeCacheHandle(path: "dir/f1.bin", size: Int64(payload.count), etag: "e")
        let hSub = makeCacheHandle(path: "dir/sub/f2.bin", size: Int64(payload.count), etag: "e")
        _ = try await cache.read(folder: "f", backendID: "b", handle: hFile, offset: 0,
                                 length: payload.count, loader: { try await probe.call(offset: $0, length: $1) })
        _ = try await cache.read(folder: "f", backendID: "b", handle: hSub, offset: 0,
                                 length: payload.count, loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(probe.calls().count, 4, "both files populated (2 segments each)")

        await cache.invalidate(folder: "f", path: "dir/f1.bin", recursive: false)
        _ = try await cache.read(folder: "f", backendID: "b", handle: hFile, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(probe.calls().count, 5, "invalidated path misses")

        await cache.invalidate(folder: "f", path: "dir", recursive: true)
        _ = try await cache.read(folder: "f", backendID: "b", handle: hSub, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        try expectEqual(probe.calls().count, 6, "recursive invalidation clears the subtree")
    }

    static func testCacheLRUEvictionToLowWater() async throws {
        let payload = Data(repeating: 0x77, count: 1024 * 1024)
        let probe = LoaderProbe(payload: payload)
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-cache-lru-\(UUID().uuidString)", isDirectory: true)
        // Cap of 3 MiB; low water 80% -> evict down to <= 2.4 MiB (2 segments of 1 MiB).
        let cache = makeCache(config: VirtualFolderReadCache.Configuration(
            rootURL: root, segmentBytes: 1024 * 1024, maximumBytes: 3 * 1024 * 1024,
            lowWaterFraction: 0.8
        ))
        for i in 0..<6 {
            let handle = makeCacheHandle(path: "seg\(i).bin", size: Int64(payload.count), etag: "e")
            _ = try await cache.read(folder: "f", backendID: "b", handle: handle, offset: 0,
                                     length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        }
        let stats = await cache.statistics()
        // The 4th insert crossed the 3 MiB cap (evicting to <= 2.4 MiB = 2 segments); the 5th
        // re-filled up to the cap; the 6th crossed it again and evicted back to the low water.
        try expect(stats.storedSegments <= 2, "LRU evicted to <= 80% low water, got \(stats.storedSegments)")
        try expect(stats.storedBytes <= 2 * 1024 * 1024, "stored bytes within low water")
        try expect(stats.evictionCount > 0, "evictions happened")

        // An evicted segment misses and refills.
        let evictedHandle = makeCacheHandle(path: "seg0.bin", size: Int64(payload.count), etag: "e")
        _ = try await cache.read(folder: "f", backendID: "b", handle: evictedHandle, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })

        // A filling (in-flight) segment stays usable during eviction pressure.
        let delayed = LoaderProbe(payload: payload)
        delayed.delay = 0.5
        let inFlightHandle = makeCacheHandle(path: "active.bin", size: Int64(payload.count), etag: "e")
        async let slowRead = cache.read(folder: "f", backendID: "b", handle: inFlightHandle,
                                        offset: 0, length: 1024 * 1024,
                                        loader: { try await delayed.call(offset: $0, length: $1) })
        try await Task.sleep(nanoseconds: 100_000_000) // fill is in flight
        for i in 10..<14 {
            let handle = makeCacheHandle(path: "press\(i).bin", size: Int64(payload.count), etag: "e")
            _ = try await cache.read(folder: "f", backendID: "b", handle: handle, offset: 0,
                                     length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        }
        let slowData = try await slowRead
        try expectEqual(slowData, payload, "active/filling segment remains usable under eviction")
    }

    static func testCacheStagingNeverIndexedAndFailedCommitNotPromoted() async throws {
        let payload = Data(repeating: 0x88, count: 1024 * 1024)
        let probe = LoaderProbe(payload: payload)
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("okdisk-cache-staging-\(UUID().uuidString)", isDirectory: true)
        let cache = makeCache(config: VirtualFolderReadCache.Configuration(
            rootURL: root, segmentBytes: 1024 * 1024, maximumBytes: 64 * 1024 * 1024
        ))
        // A staging-like tree under the cache root must never become index entries.
        let staging = root.appendingPathComponent("staging", isDirectory: true)
            .appendingPathComponent("session", isDirectory: true)
        try FileManager.default.createDirectory(at: staging, withIntermediateDirectories: true)
        try Data("spool".utf8).write(to: staging.appendingPathComponent("spool.tmp"))

        let handle = makeCacheHandle(path: "s.bin", size: Int64(payload.count), etag: "e")
        _ = try await cache.read(folder: "f", backendID: "b", handle: handle, offset: 0,
                                 length: 1024 * 1024, loader: { try await probe.call(offset: $0, length: $1) })
        var stats = await cache.statistics()
        try expectEqual(stats.storedSegments, 1, "only the real segment is indexed")
        try expectEqual(stats.storedBytes, UInt64(payload.count), "stored bytes exclude staging")

        // A failed loader never promotes bytes into the index.
        let failing = LoaderProbe(payload: payload)
        failing.failWith = POSIXError(.EIO)
        let failingHandle = makeCacheHandle(path: "fail.bin", size: Int64(payload.count), etag: "e")
        do {
            _ = try await cache.read(folder: "f", backendID: "b", handle: failingHandle, offset: 0,
                                     length: 1024 * 1024, loader: { try await failing.call(offset: $0, length: $1) })
            throw TestFailure(message: "failing loader must propagate")
        } catch {
            // expected
        }
        stats = await cache.statistics()
        try expectEqual(stats.storedSegments, 1, "failed commit is never promoted")
        try expect(failing.calls().count == 1, "loader was attempted")

        await cache.clear()
        stats = await cache.statistics()
        try expectEqual(stats.storedSegments, 0, "clear drops segments")
        try expectEqual(stats.storedBytes, 0, "clear drops bytes")
    }

    // MARK: DAV integration

    static func testDAVCacheHitStillOpensAndValidatesETag() async throws {
        let dav = try await makeDAVEnv(capability: "cachecap", withCache: true)
        try dav.env.manager.writeFile(name: "notes", relativePath: "hit.bin",
                                      data: Data(repeating: 0xAB, count: 2_500_000))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("GET \(dav.url("hit.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let first = try unwrap(try await client.readResponse(), "first GET")
        try expectEqual(first.status, 200, "first GET status")
        let readsAfterFirst = await dav.backend.count(matching: {
            if case .read = $0 { return true }
            return false
        })
        try expect(readsAfterFirst >= 1, "first GET reads through the backend")

        try await client.send("GET \(dav.url("hit.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let second = try unwrap(try await client.readResponse(), "second GET")
        try expectEqual(second.status, 200, "second GET status")
        try expectEqual(second.body.count, 2_500_000, "second GET body length")
        let readsAfterSecond = await dav.backend.count(matching: {
            if case .read = $0 { return true }
            return false
        })
        try expectEqual(readsAfterSecond, readsAfterFirst, "cache hit avoids backend range calls")
        // ...but the handle is still opened and ETag-validated on every GET.
        let openReads = await dav.backend.count(matching: {
            if case .openRead = $0 { return true }
            return false
        })
        try expectEqual(openReads, 2, "every GET opens + validates the handle")
        await dav.server.stop()
    }

    static func testDAVCacheOfflineBackend503EvenWithCachedBytes() async throws {
        let dav = try await makeDAVEnv(capability: "offcap", withCache: true)
        try dav.env.manager.writeFile(name: "notes", relativePath: "off.bin",
                                      data: Data(repeating: 0xCD, count: 1024 * 1024))
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("GET \(dav.url("off.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let warm = try unwrap(try await client.readResponse(), "warming GET")
        try expectEqual(warm.status, 200, "warm GET populates the cache")

        await dav.backend.setOffline(true)
        try await client.send("GET \(dav.url("off.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let offline = try unwrap(try await client.readResponse(), "offline GET")
        try expectEqual(offline.status, 503, "offline backend -> 503 even with cached bytes")
        await dav.server.stop()
    }

    static func testDAVCacheMissesAfterMutation() async throws {
        let dav = try await makeDAVEnv(capability: "mutcap", withCache: true)
        let client = VirtualFolderDAVTestClient(port: dav.endpoint.port)
        try await client.connect()
        defer { client.close() }

        try await client.send("PUT \(dav.url("m.bin")) HTTP/1.1\r\nHost: h\r\nContent-Length: 4\r\n\r\nAAAA")
        let created = try unwrap(try await client.readResponse(), "PUT create")
        try expectEqual(created.status, 201, "PUT creates")

        try await client.send("GET \(dav.url("m.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let get1 = try unwrap(try await client.readResponse(), "GET after create")
        try expectEqual(get1.bodyText, "AAAA", "first content")

        try await client.send("PUT \(dav.url("m.bin")) HTTP/1.1\r\nHost: h\r\nContent-Length: 4\r\n\r\nBBBB")
        let replaced = try unwrap(try await client.readResponse(), "PUT replace")
        try expectEqual(replaced.status, 204, "PUT replaces")

        try await client.send("GET \(dav.url("m.bin")) HTTP/1.1\r\nHost: h\r\n\r\n")
        let get2 = try unwrap(try await client.readResponse(), "GET after replace")
        try expectEqual(get2.bodyText, "BBBB", "fresh content after mutation (cache invalidated by etag)")
        await dav.server.stop()
    }
}
