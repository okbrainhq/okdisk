import CryptoKit
import Darwin
import Foundation
import SQLite3

// MARK: - T2.3 Persistent segment cache
//
// A clean range cache only. Every GET must first obtain current primary metadata / a read handle
// with the same ETag; cached bytes are keyed by that ETag and are never served as authority or as
// an offline promise. Cache maintenance failure degrades to direct reads.

/// Cache statistics, surfaced for the default-cap decision and tests.
public struct VirtualFolderCacheStatistics: Codable, Equatable, Sendable {
    public var hitCount: UInt64
    public var missCount: UInt64
    public var bytesServedFromCache: UInt64
    public var storedSegments: Int
    public var storedBytes: UInt64
    public var evictionCount: UInt64

    public init(hitCount: UInt64 = 0, missCount: UInt64 = 0, bytesServedFromCache: UInt64 = 0,
                storedSegments: Int = 0, storedBytes: UInt64 = 0, evictionCount: UInt64 = 0) {
        self.hitCount = hitCount
        self.missCount = missCount
        self.bytesServedFromCache = bytesServedFromCache
        self.storedSegments = storedSegments
        self.storedBytes = storedBytes
        self.evictionCount = evictionCount
    }
}

/// Persistent on-disk segment cache with an SQLite index (WAL), LRU eviction, and startup
/// reconciliation. Segments are 4 MiB except the final one.
public actor VirtualFolderReadCache {
    public struct Configuration: Equatable, Sendable {
        public var rootURL: URL
        public var segmentBytes: Int
        /// 0 disables the cache (reads go straight to the loader).
        public var maximumBytes: UInt64
        public var lowWaterFraction: Double

        public init(rootURL: URL, segmentBytes: Int = 4 * 1024 * 1024,
                    maximumBytes: UInt64 = 2 * 1024 * 1024 * 1024, lowWaterFraction: Double = 0.80) {
            self.rootURL = rootURL
            self.segmentBytes = segmentBytes
            self.maximumBytes = maximumBytes
            self.lowWaterFraction = lowWaterFraction
        }
    }

    private static let sqlTransient = unsafeBitCast(-1, to: sqlite3_destructor_type.self)

    private let configuration: Configuration
    private var db: OpaquePointer?
    private var ready = false
    private var hitCount: UInt64 = 0
    private var missCount: UInt64 = 0
    private var servedBytes: UInt64 = 0
    private var evictionCount: UInt64 = 0
    private var storedBytes: UInt64 = 0
    private var storedSegments: Int = 0
    private var inFlight: [String: Task<Data, Error>] = [:]

    public init(configuration: Configuration) {
        self.configuration = configuration
    }

    // MARK: - Public API

    /// Serves `length` bytes at `offset` for the file described by `handle`.
    ///
    /// The caller MUST have opened the handle through the authoritative backend first (the gateway
    /// does this on every GET); this cache only fills/serves segments whose key embeds the handle's
    /// ETag, so a changed or offline primary can never be masked by cached bytes.
    public func read(folder: String, backendID: String, handle: VirtualReadHandle,
                     offset: UInt64, length: Int,
                     loader: @Sendable @escaping (UInt64, Int) async throws -> VirtualReadChunk) async throws -> Data {
        guard length > 0, configuration.maximumBytes > 0 else { return Data() }
        await ensureReady()
        let path = handle.metadata.relativePath
        let etag = handle.metadata.etag
        let fileSize = UInt64(max(0, handle.metadata.size))
        guard offset < fileSize else { return Data() }

        let requestedEnd = min(offset + UInt64(length), fileSize)
        var result = Data()
        result.reserveCapacity(Int(requestedEnd - offset))
        var position = offset

        while position < requestedEnd {
            let segmentIndex = Int(position / UInt64(configuration.segmentBytes))
            let segmentStart = UInt64(segmentIndex) * UInt64(configuration.segmentBytes)
            let segmentLength = min(UInt64(configuration.segmentBytes), fileSize - segmentStart)
            guard segmentLength > 0 else { break }
            let key = segmentKey(backendID: backendID, folder: folder, path: path,
                                 etag: etag, segmentIndex: segmentIndex)

            let data: Data
            if let cached = try? await readCachedSegment(key: key, byteCount: Int(segmentLength)) {
                hitCount += 1
                servedBytes += UInt64(cached.count)
                data = cached
            } else {
                missCount += 1
                data = try await fillSegment(key: key, segmentIndex: segmentIndex,
                                             segmentStart: segmentStart, segmentLength: segmentLength,
                                             backendID: backendID, folder: folder, path: path, etag: etag,
                                             loader: loader)
            }
            let sliceStart = Int(position - segmentStart)
            let sliceLength = min(Int(requestedEnd - position), data.count - sliceStart)
            guard sliceLength > 0 else { break }
            result.append(data.subdata(in: sliceStart..<(sliceStart + sliceLength)))
            position += UInt64(sliceLength)
        }
        return result
    }

    /// Drops cached segments for `path` (or, with `recursive`, the whole subtree).
    public func invalidate(folder: String, path: String, recursive: Bool) async {
        await ensureReady()
        guard let db else { return }
        var rows: [(key: String, file: String)] = []
        let sql: String
        if recursive && !path.isEmpty {
            sql = "SELECT key, relative_file FROM segments WHERE folder = ? AND (relative_path = ? OR relative_path LIKE ?)"
        } else if path.isEmpty {
            sql = "SELECT key, relative_file FROM segments WHERE folder = ? AND relative_path = ?"
        } else {
            sql = "SELECT key, relative_file FROM segments WHERE folder = ? AND relative_path = ?"
        }
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK, let stmt else { return }
        defer { sqlite3_finalize(stmt) }
        sqlite3_bind_text(stmt, 1, folder, -1, Self.sqlTransient)
        if recursive && !path.isEmpty {
            sqlite3_bind_text(stmt, 2, path, -1, Self.sqlTransient)
            sqlite3_bind_text(stmt, 3, path + "/%", -1, Self.sqlTransient)
        } else {
            sqlite3_bind_text(stmt, 2, path, -1, Self.sqlTransient)
        }
        while sqlite3_step(stmt) == SQLITE_ROW {
            if let k = sqlite3_column_text(stmt, 0), let f = sqlite3_column_text(stmt, 1) {
                rows.append((String(cString: k), String(cString: f)))
            }
        }
        for row in rows {
            deleteSegment(key: row.key, relativeFile: row.file)
        }
    }

    /// No-op: listings are never cached, but the gateway calls it after every successful mutation
    /// per the T2.4 contract.
    public func invalidateParentListing(folder: String, path: String) async {
        // Listings are never cached; nothing to do.
    }

    public func statistics() -> VirtualFolderCacheStatistics {
        VirtualFolderCacheStatistics(
            hitCount: hitCount,
            missCount: missCount,
            bytesServedFromCache: servedBytes,
            storedSegments: storedSegments,
            storedBytes: storedBytes,
            evictionCount: evictionCount
        )
    }

    /// Drops every cached segment and resets counters.
    public func clear() async {
        await ensureReady()
        guard let db else { return }
        var stmt: OpaquePointer?
        if sqlite3_prepare_v2(db, "SELECT key, relative_file FROM segments", -1, &stmt, nil) == SQLITE_OK, let stmt {
            defer { sqlite3_finalize(stmt) }
            while sqlite3_step(stmt) == SQLITE_ROW {
                if let k = sqlite3_column_text(stmt, 0), let f = sqlite3_column_text(stmt, 1) {
                    deleteSegment(key: String(cString: k), relativeFile: String(cString: f))
                }
            }
        }
        hitCount = 0
        missCount = 0
        servedBytes = 0
        evictionCount = 0
    }

    // MARK: - Index

    private func ensureReady() async {
        if ready { return }
        do {
            try openIndex()
            ready = true
        } catch {
            // Corrupt/unreadable index is disposable: remove the cache tree and rebuild.
            try? FileManager.default.removeItem(at: configuration.rootURL)
            try? FileManager.default.createDirectory(at: configuration.rootURL, withIntermediateDirectories: true)
            try? FileManager.default.createDirectory(at: objectsURL(), withIntermediateDirectories: true)
            do {
                try openIndex()
                ready = true
            } catch {
                ready = false // cache disabled; reads fall through to the loader
            }
        }
        if ready {
            await reconcile()
            storedBytes = queryStoredBytes()
            storedSegments = queryStoredSegments()
        }
    }

    private func objectsURL() -> URL {
        configuration.rootURL.appendingPathComponent("objects", isDirectory: true)
    }

    private func indexURL() -> URL {
        configuration.rootURL.appendingPathComponent("index.sqlite3")
    }

    private func openIndex() throws {
        try FileManager.default.createDirectory(at: configuration.rootURL, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: objectsURL(), withIntermediateDirectories: true)
        var handle: OpaquePointer?
        let flags = SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_FULLMUTEX
        guard sqlite3_open_v2(indexURL().path, &handle, flags, nil) == SQLITE_OK, let opened = handle else {
            if let handle { sqlite3_close(handle) }
            throw VirtualFolderCacheError.indexUnavailable
        }
        db = opened
        sqlite3_exec(db, "PRAGMA journal_mode=WAL", nil, nil, nil)
        let schema = """
        CREATE TABLE IF NOT EXISTS segments (
            key TEXT PRIMARY KEY,
            backend_id TEXT NOT NULL,
            folder TEXT NOT NULL,
            relative_path TEXT NOT NULL,
            etag TEXT NOT NULL,
            segment_index INTEGER NOT NULL,
            byte_count INTEGER NOT NULL,
            sha256 TEXT NOT NULL,
            relative_file TEXT NOT NULL,
            last_access_ns INTEGER NOT NULL
        );
        CREATE INDEX IF NOT EXISTS segments_lru ON segments(last_access_ns);
        """
        var message: UnsafeMutablePointer<CChar>?
        guard sqlite3_exec(db, schema, nil, nil, &message) == SQLITE_OK else {
            sqlite3_free(message)
            closeIndex()
            throw VirtualFolderCacheError.indexUnavailable
        }
    }

    private func closeIndex() {
        if let db {
            sqlite3_close(db)
            self.db = nil
        }
    }

    private enum VirtualFolderCacheError: Error {
        case indexUnavailable
    }

    // MARK: - Reconciliation

    /// Startup reconciliation: remove stale `*.tmp` files, missing-index rows, orphan object files.
    /// Checksums are verified lazily on read (a corrupt object is refilled, never served).
    private func reconcile() async {
        guard let db else { return }
        // 1. Remove stale tmp files under objects/.
        if let enumerator = FileManager.default.enumerator(atPath: objectsURL().path) {
            for case let path as String in enumerator where path.hasSuffix(".tmp") || path.contains(".tmp-") {
                try? FileManager.default.removeItem(atPath: objectsURL().path + "/" + path)
            }
        }
        // 2. Drop rows whose object file is missing.
        var stmt: OpaquePointer?
        if sqlite3_prepare_v2(db, "SELECT key, relative_file FROM segments", -1, &stmt, nil) == SQLITE_OK, let stmt {
            defer { sqlite3_finalize(stmt) }
            var missing: [String] = []
            while sqlite3_step(stmt) == SQLITE_ROW {
                let key = String(cString: sqlite3_column_text(stmt, 0))
                let file = String(cString: sqlite3_column_text(stmt, 1))
                let objectPath = objectsURL().appendingPathComponent(file).path
                if !FileManager.default.fileExists(atPath: objectPath) {
                    missing.append(key)
                }
            }
            for key in missing {
                deleteSegment(key: key, relativeFile: nil)
            }
        }
        // 3. Remove object files with no index row.
        var known = Set<String>()
        if sqlite3_prepare_v2(db, "SELECT relative_file FROM segments", -1, &stmt, nil) == SQLITE_OK, let stmt {
            defer { sqlite3_finalize(stmt) }
            while sqlite3_step(stmt) == SQLITE_ROW {
                known.insert(String(cString: sqlite3_column_text(stmt, 0)))
            }
        }
        if let enumerator = FileManager.default.enumerator(atPath: objectsURL().path) {
            for case let path as String in enumerator where path.hasSuffix(".seg") {
                if !known.contains(path) {
                    try? FileManager.default.removeItem(atPath: objectsURL().path + "/" + path)
                }
            }
        }
    }

    private func queryStoredBytes() -> UInt64 {
        guard let db else { return 0 }
        var stmt: OpaquePointer?
        defer { if let stmt { sqlite3_finalize(stmt) } }
        guard sqlite3_prepare_v2(db, "SELECT COALESCE(SUM(byte_count), 0) FROM segments", -1, &stmt, nil) == SQLITE_OK,
              let stmt, sqlite3_step(stmt) == SQLITE_ROW else { return 0 }
        return UInt64(sqlite3_column_int64(stmt, 0))
    }

    private func queryStoredSegments() -> Int {
        guard let db else { return 0 }
        var stmt: OpaquePointer?
        defer { if let stmt { sqlite3_finalize(stmt) } }
        guard sqlite3_prepare_v2(db, "SELECT COUNT(*) FROM segments", -1, &stmt, nil) == SQLITE_OK,
              let stmt, sqlite3_step(stmt) == SQLITE_ROW else { return 0 }
        return Int(sqlite3_column_int64(stmt, 0))
    }

    // MARK: - Segment store

    private func segmentKey(backendID: String, folder: String, path: String,
                            etag: String, segmentIndex: Int) -> String {
        okdiskSHA256Hex(backendID + "\u{0}" + folder + "\u{0}" + path + "\u{0}" + etag
            + "\u{0}" + String(segmentIndex))
    }

    private func objectPath(forKey key: String) -> URL {
        let prefix = String(key.prefix(2))
        let dir = objectsURL().appendingPathComponent(prefix, isDirectory: true)
        return dir.appendingPathComponent(key + ".seg")
    }

    private func readCachedSegment(key: String, byteCount: Int) async throws -> Data? {
        guard let db else { return nil }
        var stmt: OpaquePointer?
        defer { if let stmt { sqlite3_finalize(stmt) } }
        guard sqlite3_prepare_v2(db, "SELECT relative_file, sha256 FROM segments WHERE key = ?", -1, &stmt, nil) == SQLITE_OK,
              let stmt else { return nil }
        sqlite3_bind_text(stmt, 1, key, -1, Self.sqlTransient)
        guard sqlite3_step(stmt) == SQLITE_ROW else { return nil }
        let relativeFile = String(cString: sqlite3_column_text(stmt, 0))
        let expectedSHA = String(cString: sqlite3_column_text(stmt, 1))
        let path = objectsURL().appendingPathComponent(relativeFile).path
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else {
            // Object vanished: drop the row and treat as a miss.
            deleteSegment(key: key, relativeFile: relativeFile)
            return nil
        }
        let digest = SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
        guard digest == expectedSHA else {
            // Checksum-invalid segment: drop it; the caller refills.
            deleteSegment(key: key, relativeFile: relativeFile)
            return nil
        }
        touchSegment(key: key)
        return data
    }

    private func touchSegment(key: String) {
        guard let db else { return }
        var stmt: OpaquePointer?
        defer { if let stmt { sqlite3_finalize(stmt) } }
        if sqlite3_prepare_v2(db, "UPDATE segments SET last_access_ns = ? WHERE key = ?", -1, &stmt, nil) == SQLITE_OK, let stmt {
            sqlite3_bind_int64(stmt, 1, Int64(Date().timeIntervalSince1970 * 1_000_000_000))
            sqlite3_bind_text(stmt, 2, key, -1, Self.sqlTransient)
            sqlite3_step(stmt)
        }
    }

    /// Fills one segment through the loader, deduplicating concurrent fills for the same key.
    /// A fill is written to `*.tmp`, fsynced, SHA-256 verified, atomically renamed, and inserted in
    /// a transaction. Fill/insert failure degrades to returning the bytes without caching — it never
    /// fails a valid authoritative read.
    private func fillSegment(key: String, segmentIndex: Int, segmentStart: UInt64,
                             segmentLength: UInt64, backendID: String, folder: String, path: String,
                             etag: String,
                             loader: @Sendable @escaping (UInt64, Int) async throws -> VirtualReadChunk) async throws -> Data {
        if let existing = inFlight[key] {
            return try await existing.value
        }
        let task = Task<Data, Error> {
            let chunk = try await loader(segmentStart, Int(segmentLength))
            let data = chunk.data
            guard !data.isEmpty else { return data }
            do {
                try storeSegment(key: key, segmentIndex: segmentIndex, byteCount: data.count,
                                 data: data, backendID: backendID, folder: folder, path: path, etag: etag)
                if configuration.maximumBytes > 0 {
                    await evictIfNeeded()
                }
            } catch {
                // Cache maintenance failure degrades to a direct read.
            }
            return data
        }
        inFlight[key] = task
        defer { inFlight.removeValue(forKey: key) }
        return try await task.value
    }

    private func storeSegment(key: String, segmentIndex: Int, byteCount: Int, data: Data,
                              backendID: String, folder: String, path: String, etag: String) throws {
        guard let db else { throw VirtualFolderCacheError.indexUnavailable }
        let finalURL = objectPath(forKey: key)
        try FileManager.default.createDirectory(at: finalURL.deletingLastPathComponent(), withIntermediateDirectories: true)
        let tmpURL = finalURL.deletingLastPathComponent()
            .appendingPathComponent(key + ".seg.tmp-" + UUID().uuidString)
        let fd = open(tmpURL.path, O_WRONLY | O_CREAT | O_EXCL, 0o600)
        guard fd >= 0 else { throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO) }
        do {
            try data.withUnsafeBytes { raw in
                var written = 0
                while written < raw.count {
                    let n = write(fd, raw.baseAddress!.advanced(by: written), raw.count - written)
                    if n < 0 {
                        if errno == EINTR { continue }
                        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                    }
                    written += n
                }
            }
            if fsync(fd) != 0 { throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO) }
            close(fd)
        } catch {
            close(fd)
            try? FileManager.default.removeItem(at: tmpURL)
            throw error
        }
        let digest = SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
        try okdiskRename(tmpURL.path, to: finalURL.path)
        // Store the path relative to objects/ (including the <first-two-chars>/ subdirectory) so
        // reads can locate the file: `relative_file` == "<first2>/<key>.seg".
        let objectsPrefix = objectsURL().path + "/"
        let relativeFile = finalURL.path.hasPrefix(objectsPrefix)
            ? String(finalURL.path.dropFirst(objectsPrefix.count))
            : finalURL.lastPathComponent
        try insertSegmentRow(key: key, backendID: backendID, folder: folder, path: path,
                             etag: etag, segmentIndex: segmentIndex, byteCount: byteCount,
                             sha256: digest, relativeFile: relativeFile)
        storedBytes += UInt64(byteCount)
        storedSegments += 1
    }

    private func insertSegmentRow(key: String, backendID: String, folder: String, path: String,
                                  etag: String, segmentIndex: Int, byteCount: Int,
                                  sha256: String, relativeFile: String) throws {
        guard let db else { throw VirtualFolderCacheError.indexUnavailable }
        var stmt: OpaquePointer?
        defer { if let stmt { sqlite3_finalize(stmt) } }
        guard sqlite3_prepare_v2(db, """
            INSERT INTO segments (key, backend_id, folder, relative_path, etag, segment_index,
                                  byte_count, sha256, relative_file, last_access_ns)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT(key) DO UPDATE SET byte_count = excluded.byte_count,
                sha256 = excluded.sha256, relative_file = excluded.relative_file,
                last_access_ns = excluded.last_access_ns
            """, -1, &stmt, nil) == SQLITE_OK, let stmt else {
            throw VirtualFolderCacheError.indexUnavailable
        }
        let now = Int64(Date().timeIntervalSince1970 * 1_000_000_000)
        sqlite3_bind_text(stmt, 1, key, -1, Self.sqlTransient)
        sqlite3_bind_text(stmt, 2, backendID, -1, Self.sqlTransient)
        sqlite3_bind_text(stmt, 3, folder, -1, Self.sqlTransient)
        sqlite3_bind_text(stmt, 4, path, -1, Self.sqlTransient)
        sqlite3_bind_text(stmt, 5, etag, -1, Self.sqlTransient)
        sqlite3_bind_int64(stmt, 6, Int64(segmentIndex))
        sqlite3_bind_int64(stmt, 7, Int64(byteCount))
        sqlite3_bind_text(stmt, 8, sha256, -1, Self.sqlTransient)
        sqlite3_bind_text(stmt, 9, relativeFile, -1, Self.sqlTransient)
        sqlite3_bind_int64(stmt, 10, now)
        guard sqlite3_step(stmt) == SQLITE_DONE else {
            throw VirtualFolderCacheError.indexUnavailable
        }
    }

    private func deleteSegment(key: String, relativeFile: String?) {
        guard let db else { return }
        var file = relativeFile
        if file == nil {
            var stmt: OpaquePointer?
            if sqlite3_prepare_v2(db, "SELECT relative_file FROM segments WHERE key = ?", -1, &stmt, nil) == SQLITE_OK, let stmt {
                sqlite3_bind_text(stmt, 1, key, -1, Self.sqlTransient)
                if sqlite3_step(stmt) == SQLITE_ROW {
                    file = String(cString: sqlite3_column_text(stmt, 0))
                }
                sqlite3_finalize(stmt)
            }
        }
        var stmt: OpaquePointer?
        defer { if let stmt { sqlite3_finalize(stmt) } }
        if sqlite3_prepare_v2(db, "DELETE FROM segments WHERE key = ?", -1, &stmt, nil) == SQLITE_OK, let stmt {
            sqlite3_bind_text(stmt, 1, key, -1, Self.sqlTransient)
            sqlite3_step(stmt)
        }
        if let file {
            let path = objectsURL().appendingPathComponent(file).path
            var isDir: ObjCBool = false
            if FileManager.default.fileExists(atPath: path, isDirectory: &isDir) {
                try? FileManager.default.removeItem(atPath: path)
            }
        }
        storedBytes = queryStoredBytes()
        storedSegments = queryStoredSegments()
    }

    /// Evicts true LRU when stored bytes exceed 100% of the cap, down to the low-water mark.
    /// In-flight fills have no index row yet, so they are never evicted; already-served data is in
    /// the caller's hands.
    private func evictIfNeeded() async {
        guard let db, configuration.maximumBytes > 0 else { return }
        guard storedBytes > configuration.maximumBytes else { return }
        let target = UInt64(Double(configuration.maximumBytes) * configuration.lowWaterFraction)
        var stmt: OpaquePointer?
        defer { if let stmt { sqlite3_finalize(stmt) } }
        guard sqlite3_prepare_v2(db, """
            SELECT key, relative_file, byte_count FROM segments
            ORDER BY last_access_ns ASC
            """, -1, &stmt, nil) == SQLITE_OK, let stmt else { return }
        var rows: [(key: String, file: String, bytes: UInt64)] = []
        while sqlite3_step(stmt) == SQLITE_ROW {
            let key = String(cString: sqlite3_column_text(stmt, 0))
            let file = String(cString: sqlite3_column_text(stmt, 1))
            let bytes = UInt64(sqlite3_column_int64(stmt, 2))
            rows.append((key, file, bytes))
        }
        for row in rows where storedBytes > target {
            if inFlight[row.key] != nil { continue } // never evict active/filling segments
            storedBytes -= row.bytes
            storedSegments -= 1
            evictionCount += 1
            deleteSegment(key: row.key, relativeFile: row.file)
        }
    }
}
