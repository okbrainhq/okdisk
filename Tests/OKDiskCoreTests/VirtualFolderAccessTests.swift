import Darwin
import Foundation
import OKDiskCore

// MARK: - T1.2 immediate-child listing and read handles/ranges

extension OKDiskCoreTestRunner {

    /// A nested tree listing returns immediate children only and performs no file-content reads
    /// (T1.2).
    static func testVirtualListImmediateChildrenOnly() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "list", replicaCount: 1)
        _ = try env.manager.mkdir(name: "list", relativePath: "a/b")
        _ = try env.manager.writeFile(name: "list", relativePath: "a/x.txt", data: Data("x".utf8))
        _ = try env.manager.writeFile(name: "list", relativePath: "a/b/y.txt", data: Data("y".utf8))
        _ = try env.manager.writeFile(name: "list", relativePath: "top.txt", data: Data("t".utf8))

        // Immediate children only, sorted by raw relative path; never recurses.
        let rootEntries = try env.manager.listDirectory(name: "list")
        try expectEqual(rootEntries.map(\.relativePath), ["a", "top.txt"], "root listing must be immediate children only")

        let aEntries = try env.manager.listDirectory(name: "list", relativePath: "a")
        try expectEqual(aEntries.map(\.relativePath), ["a/b", "a/x.txt"], "listing 'a' must be immediate children only (full relative paths)")

        // No file-content reads: chmod all file contents unreadable and re-list — stat-only listing
        // must still succeed with exact sizes.
        let contentRoot = env.rootsByStoreID.values.first! + "/virtual/list"
        let files = ["a/x.txt", "a/b/y.txt", "top.txt"]
        for rel in files {
            try expect(chmod(contentRoot + "/" + rel, 0o000) == 0, "chmod 000 \(rel)")
        }
        defer {
            for rel in files { _ = chmod(contentRoot + "/" + rel, 0o644) }
        }
        let relisted = try env.manager.listDirectory(name: "list", relativePath: "a")
        try expectEqual(relisted.first { $0.relativePath == "a/x.txt" }?.size, 1, "listing works on unreadable contents")
        let topMD = try env.manager.metadata(name: "list", relativePath: "top.txt")
        try expectEqual(topMD.size, 1, "metadata works on unreadable contents")

        // Listing a file / missing path yields typed errors.
        do {
            _ = try env.manager.listDirectory(name: "list", relativePath: "a/x.txt")
            throw TestFailure(message: "listing a file must throw notDirectory")
        } catch VirtualFolderAccessError.notDirectory {
        }
        do {
            _ = try env.manager.listDirectory(name: "list", relativePath: "missing")
            throw TestFailure(message: "listing a missing path must throw notFound")
        } catch VirtualFolderAccessError.notFound {
        }
    }

    /// Exact first/middle/last/EOF ranges, 0-byte files, and requests larger than the remainder
    /// (T1.2).
    static func testVirtualReadExactRangesAndEOF() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "r", replicaCount: 1)
        let content = Data((0..<100).map { UInt8($0 % 251) })
        _ = try env.manager.writeFile(name: "r", relativePath: "r.bin", data: content)
        _ = try env.manager.writeFile(name: "r", relativePath: "z.bin", data: Data())

        let h = try env.manager.openRead(name: "r", relativePath: "r.bin")
        try expectEqual(h.metadata.size, 100, "handle metadata size")

        // First range.
        let first = try env.manager.read(h, offset: 0, length: 10)
        try expectEqual(first.data, content.subdata(in: 0..<10), "first range")
        try expectEqual(first.eof, false, "first range not EOF")
        try expectEqual(first.offset, 0, "chunk offset")

        // Middle range.
        let middle = try env.manager.read(h, offset: 40, length: 10)
        try expectEqual(middle.data, content.subdata(in: 40..<50), "middle range")

        // Last range: request extends past EOF.
        let last = try env.manager.read(h, offset: 90, length: 20)
        try expectEqual(last.data, content.subdata(in: 90..<100), "last range returns remaining bytes")
        try expectEqual(last.eof, true, "last range is EOF")

        // Request larger than remaining bytes.
        let overhang = try env.manager.read(h, offset: 95, length: 100)
        try expectEqual(overhang.data, content.subdata(in: 95..<100), "overhang range")
        try expectEqual(overhang.eof, true, "overhang range is EOF")

        // offset == EOF returns an empty EOF chunk.
        let atEOF = try env.manager.read(h, offset: 100, length: 5)
        try expectEqual(atEOF.data.count, 0, "offset==EOF returns empty data")
        try expectEqual(atEOF.eof, true, "offset==EOF chunk is EOF")

        // 0-byte file: any read is an empty EOF chunk.
        let hz = try env.manager.openRead(name: "r", relativePath: "z.bin")
        let zero = try env.manager.read(hz, offset: 0, length: 10)
        try expectEqual(zero.data.count, 0, "0-byte read empty")
        try expectEqual(zero.eof, true, "0-byte read EOF")
    }

    /// 4 MiB per-call cap and invalid handle/length errors (T1.2).
    static func testVirtualReadCapAndInvalidHandles() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "cap", replicaCount: 1)
        let size = 6 * 1024 * 1024
        _ = try env.manager.writeFile(name: "cap", relativePath: "big.bin", data: Data(repeating: 0xAB, count: size))

        let h = try env.manager.openRead(name: "cap", relativePath: "big.bin")
        let c1 = try env.manager.read(h, offset: 0, length: size)
        try expectEqual(c1.data.count, 4 * 1024 * 1024, "single read must be capped at 4 MiB")
        try expectEqual(c1.eof, false, "capped read is not EOF")
        let c2 = try env.manager.read(h, offset: UInt64(4 * 1024 * 1024), length: size)
        try expectEqual(c2.data.count, 2 * 1024 * 1024, "remainder read")
        try expectEqual(c2.eof, true, "remainder read is EOF")

        // Invalid length.
        do {
            _ = try env.manager.read(h, offset: 0, length: -1)
            throw TestFailure(message: "negative length must throw")
        } catch VirtualFolderAccessError.invalidHandle {
        }
        // Unknown handle.
        let fake = VirtualReadHandle(id: "does-not-exist", metadata: h.metadata)
        do {
            _ = try env.manager.read(fake, offset: 0, length: 10)
            throw TestFailure(message: "unknown handle must throw")
        } catch VirtualFolderAccessError.invalidHandle {
        }
    }

    /// A handle survives a path rename at the descriptor level but fails stale validation once
    /// attributes/version change; replacement never mixes versions (T1.2).
    static func testVirtualReadStaleAndHandleSurvival() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "st", replicaCount: 1)
        let v1 = Data("v1-content-here".utf8)
        _ = try env.manager.writeFile(name: "st", relativePath: "f.txt", data: v1)

        let h = try env.manager.openRead(name: "st", relativePath: "f.txt")

        // Rename: the descriptor itself survives (close stays valid), but rename(2) bumps the
        // inode's ctime, so the opening attribute signature no longer matches → staleRead.
        _ = try env.manager.rename(name: "st", from: "f.txt", to: "g.txt")
        do {
            _ = try env.manager.read(h, offset: 0, length: 100)
            throw TestFailure(message: "a renamed-away handle must fail stale validation (ctime changed)")
        } catch VirtualFolderAccessError.staleRead {
        }
        env.manager.closeRead(h) // the descriptor was still open and closes cleanly

        // Replacement (new inode at the path): a FRESH handle sees consistent all-new bytes —
        // never a mix of old and new.
        _ = try env.manager.writeFile(name: "st", relativePath: "g.txt", data: Data("v2-replaced".utf8))
        let h2 = try env.manager.openRead(name: "st", relativePath: "g.txt")
        try expectEqual(try env.manager.read(h2, offset: 0, length: 100).data, Data("v2-replaced".utf8), "fresh handle reads all-new bytes")

        // In-place modification of the OPENED inode: stale.
        let contentRoot = env.rootsByStoreID.values.first! + "/virtual/st"
        let fh = try FileHandle(forWritingTo: URL(fileURLWithPath: contentRoot + "/g.txt"))
        try fh.seek(toOffset: 0)
        fh.write(Data("MODIFIED-IN-PLACE".utf8))
        try fh.synchronize()
        try fh.close()
        do {
            _ = try env.manager.read(h2, offset: 0, length: 10)
            throw TestFailure(message: "in-place modification must yield staleRead")
        } catch VirtualFolderAccessError.staleRead {
        }
    }

    /// Two simultaneous handles are independent; close is idempotent; teardown closes everything
    /// (T1.2).
    static func testVirtualReadHandleLifecycleAndTeardown() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "lc", replicaCount: 1)
        _ = try env.manager.writeFile(name: "lc", relativePath: "a.txt", data: Data("AAA".utf8))
        _ = try env.manager.writeFile(name: "lc", relativePath: "b.txt", data: Data("BBB".utf8))

        let h1 = try env.manager.openRead(name: "lc", relativePath: "a.txt")
        let h2 = try env.manager.openRead(name: "lc", relativePath: "b.txt")
        try expectEqual(try env.manager.read(h1, offset: 0, length: 10).data, Data("AAA".utf8), "h1 content")
        try expectEqual(try env.manager.read(h2, offset: 0, length: 10).data, Data("BBB".utf8), "h2 content")

        // Closing h1 does not affect h2; reading a closed handle fails.
        env.manager.closeRead(h1)
        do {
            _ = try env.manager.read(h1, offset: 0, length: 10)
            throw TestFailure(message: "reading a closed handle must throw")
        } catch VirtualFolderAccessError.invalidHandle {
        }
        try expectEqual(try env.manager.read(h2, offset: 0, length: 10).data, Data("BBB".utf8), "h2 unaffected by h1 close")

        // Close is idempotent.
        env.manager.closeRead(h2)
        env.manager.closeRead(h2)

        // Teardown closes all descriptors.
        let h3 = try env.manager.openRead(name: "lc", relativePath: "a.txt")
        env.manager.closeAllReadHandles()
        do {
            _ = try env.manager.read(h3, offset: 0, length: 10)
            throw TestFailure(message: "reading after teardown must throw")
        } catch VirtualFolderAccessError.invalidHandle {
        }
    }

    /// A range read of one file neither stats recursively nor reads unrelated files (T1.2).
    static func testVirtualReadDoesNotTouchUnrelatedFiles() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "iso", replicaCount: 1)
        _ = try env.manager.writeFile(name: "iso", relativePath: "rel-a.bin", data: Data(repeating: 0x11, count: 4096))
        _ = try env.manager.writeFile(name: "iso", relativePath: "rel-b.bin", data: Data(repeating: 0x22, count: 4096))

        let contentRoot = env.rootsByStoreID.values.first! + "/virtual/iso"
        // Make the unrelated file's CONTENT unreadable; a range read of rel-a must still work
        // (proving rel-b was never opened or read).
        try expect(chmod(contentRoot + "/rel-b.bin", 0o000) == 0, "chmod rel-b")
        defer { _ = chmod(contentRoot + "/rel-b.bin", 0o644) }

        let h = try env.manager.openRead(name: "iso", relativePath: "rel-a.bin")
        let chunk = try env.manager.read(h, offset: 0, length: 100)
        try expectEqual(chunk.data, Data(repeating: 0x11, count: 100), "range read of rel-a unaffected by rel-b permissions")
    }
}
