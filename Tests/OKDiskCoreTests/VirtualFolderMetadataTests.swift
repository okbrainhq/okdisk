import Darwin
import Foundation
import OKDiskCore

// MARK: - T1.1 metadata, safe paths, validators, typed errors

extension OKDiskCoreTestRunner {

    /// Root, regular-file, directory, zero-byte, Unicode, and symlink metadata (T1.1).
    static func testVirtualMetadataRootAndNodeKinds() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        let config = try env.manager.createVirtualFolder(name: "meta", replicaCount: 1)
        let contentRoot = env.rootsByStoreID[config.primaryStoreID]! + "/virtual/meta"

        // Root: relativePath "" and never "/", kind directory, childCount = immediate children.
        _ = try env.manager.mkdir(name: "meta", relativePath: "dir")
        _ = try env.manager.writeFile(name: "meta", relativePath: "dir/a.txt", data: Data("a".utf8))
        _ = try env.manager.writeFile(name: "meta", relativePath: "zero.bin", data: Data())
        _ = try env.manager.writeFile(name: "meta", relativePath: "héllo wörld 🙌.txt", data: Data("unicode".utf8))

        let root = try env.manager.metadata(name: "meta")
        try expectEqual(root.relativePath, "", "root must be represented as \"\"")
        try expectEqual(root.kind, .directory, "root kind")
        try expectEqual(root.size, 0, "root size is 0")
        try expectEqual(root.childCount, 3, "root has 3 immediate children")
        try expect(!root.etag.isEmpty, "root has an etag")
        try expect(!root.fileID.isEmpty, "root has a fileID")

        // Directory metadata: size 0, childCount = immediate children.
        let dir = try env.manager.metadata(name: "meta", relativePath: "dir")
        try expectEqual(dir.kind, .directory, "dir kind")
        try expectEqual(dir.size, 0, "dir size is 0")
        try expectEqual(dir.childCount, 1, "dir has 1 immediate child")

        // Zero-byte regular file.
        let zero = try env.manager.metadata(name: "meta", relativePath: "zero.bin")
        try expectEqual(zero.kind, .regularFile, "zero-byte file kind")
        try expectEqual(zero.size, 0, "zero-byte size")
        try expect(zero.isReadable, "zero-byte file readable")
        try expect(!zero.etag.isEmpty, "zero-byte file etag")

        // Unicode name is preserved exactly (no normalization).
        let uni = try env.manager.metadata(name: "meta", relativePath: "héllo wörld 🙌.txt")
        try expectEqual(uni.relativePath, "héllo wörld 🙌.txt", "unicode relativePath must be preserved verbatim")
        try expectEqual(uni.size, 7, "unicode file size")

        // Decomposed Unicode is not folded into composed form.
        let decomposed = "cafe\u{301}.txt" // e + combining acute
        try "dec".write(toFile: contentRoot + "/" + decomposed, atomically: true, encoding: .utf8)
        let dec = try env.manager.metadata(name: "meta", relativePath: decomposed)
        try expectEqual(dec.relativePath, decomposed, "decomposed name must not be normalized")
        try expectEqual(dec.size, 3, "decomposed file size")

        // Symlink metadata: reported as .symlink, never followed.
        try FileManager.default.createSymbolicLink(atPath: contentRoot + "/ln.txt", withDestinationPath: contentRoot + "/zero.bin")
        let ln = try env.manager.metadata(name: "meta", relativePath: "ln.txt")
        try expectEqual(ln.kind, .symlink, "symlink kind")
        // Reads/mutations on a symlink fail with unsupportedNode.
        do {
            _ = try env.manager.openRead(name: "meta", relativePath: "ln.txt")
            throw TestFailure(message: "openRead on a symlink must throw")
        } catch VirtualFolderAccessError.unsupportedNode {
        }
        do {
            _ = try env.manager.delete(name: "meta", relativePath: "ln.txt")
            throw TestFailure(message: "delete of a symlink must throw")
        } catch VirtualFolderAccessError.unsupportedNode {
        }
    }

    /// Sparse `ftruncate` file above 4 GiB reports the exact size without allocating/reading it
    /// (T1.1).
    static func testVirtualMetadataSparseOver4GiB() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        let config = try env.manager.createVirtualFolder(name: "sparse", replicaCount: 1)
        let contentRoot = env.rootsByStoreID[config.primaryStoreID]! + "/virtual/sparse"

        let expectedSize = Int64(5 * 1024 * 1024 * 1024) + 123 // > 4 GiB, sparse
        let fd = open(contentRoot + "/big.bin", O_WRONLY | O_CREAT, 0o644)
        try expect(fd >= 0, "open big.bin")
        defer { close(fd) }
        try expect(ftruncate(fd, expectedSize) == 0, "ftruncate to \(expectedSize)")

        let md = try env.manager.metadata(name: "sparse", relativePath: "big.bin")
        try expectEqual(md.kind, .regularFile, "sparse file kind")
        try expectEqual(md.size, expectedSize, "sparse file must report its exact size without reading contents")

        // A listing also reports the exact size without reading.
        let listed = try env.manager.listDirectory(name: "sparse")
        try expectEqual(listed.first { $0.relativePath == "big.bin" }?.size, expectedSize, "listing reports exact sparse size")
    }

    /// ETag stability and change on replacement / mtime / ctime (T1.1).
    static func testVirtualMetadataETagAndFileIDStability() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "et", replicaCount: 1)
        _ = try env.manager.writeFile(name: "et", relativePath: "f.txt", data: Data("v1".utf8))

        let md1 = try env.manager.metadata(name: "et", relativePath: "f.txt")
        let md2 = try env.manager.metadata(name: "et", relativePath: "f.txt")
        try expectEqual(md1.etag, md2.etag, "etag must be stable without a stat change")
        try expectEqual(md1.fileID, md2.fileID, "fileID must be stable without a stat change")
        try expect(md1.etag.hasPrefix("okd1-"), "etag must be unquoted okd1-<sha256>")

        // Replacement (tmp + rename → new inode) changes both etag and fileID.
        _ = try env.manager.writeFile(name: "et", relativePath: "f.txt", data: Data("v2".utf8))
        let md3 = try env.manager.metadata(name: "et", relativePath: "f.txt")
        try expect(md3.etag != md1.etag, "etag must change after content replacement")
        try expect(md3.fileID != md1.fileID, "fileID must change after inode replacement")

        // mtime change (touch) changes the etag.
        let contentRoot = env.rootsByStoreID.values.first! + "/virtual/et"
        let path = contentRoot + "/f.txt"
        var times = [timespec(tv_sec: 0, tv_nsec: Int(UTIME_OMIT)), timespec(tv_sec: 1_700_000_000, tv_nsec: 123_456_789)]
        try expect(utimensat(AT_FDCWD, path, &times, 0) == 0, "utimensat touch")
        let md4 = try env.manager.metadata(name: "et", relativePath: "f.txt")
        try expect(md4.etag != md3.etag, "etag must change after mtime change")
    }

    /// Divergent replica metadata is ignored; offline primary returns primaryUnavailable (T1.1).
    static func testVirtualMetadataPrimaryOnlyAndOfflinePrimary() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "ha", replicaCount: 2)
        let primary = config.primaryStoreID
        let replica = try unwrap(config.replicaStoreIDs.first { $0 != primary }, "a non-primary replica")
        _ = try env.manager.writeFile(name: "ha", relativePath: "f.txt", data: Data("primary-content".utf8))

        // Tamper with the replica's copy: metadata must still reflect the primary.
        let replicaRoot = env.rootsByStoreID[replica]!
        try Data("DIFFERENT-REPLICA-CONTENT-THAT-IS-LONGER".utf8).write(to: URL(fileURLWithPath: replicaRoot + "/virtual/ha/f.txt"))
        let md = try env.manager.metadata(name: "ha", relativePath: "f.txt")
        try expectEqual(md.size, Int64("primary-content".utf8.count), "metadata must come from the primary, never a replica")

        // Offline primary → primaryUnavailable for metadata and listing.
        let primaryRoot = env.rootsByStoreID[primary]!
        try FileManager.default.moveItem(atPath: primaryRoot, toPath: primaryRoot + "-offline")
        do {
            _ = try env.manager.metadata(name: "ha", relativePath: "f.txt")
            throw TestFailure(message: "metadata with an offline primary must throw")
        } catch VirtualFolderAccessError.primaryUnavailable {
        }
        do {
            _ = try env.manager.listDirectory(name: "ha")
            throw TestFailure(message: "listDirectory with an offline primary must throw")
        } catch VirtualFolderAccessError.primaryUnavailable {
        }
        do {
            _ = try env.manager.openRead(name: "ha", relativePath: "f.txt")
            throw TestFailure(message: "openRead with an offline primary must throw")
        } catch VirtualFolderAccessError.primaryUnavailable {
        }
    }

    /// Reject raw/encoded-equivalent unsafe path forms; a symlinked parent cannot escape the
    /// virtual root (T1.1).
    static func testVirtualPathSafetyAndSymlinkEscape() async throws {
        let env = try makeVirtualEnv(destinations: 1)
        _ = try env.manager.createVirtualFolder(name: "safe", replicaCount: 1)
        _ = try env.manager.mkdir(name: "safe", relativePath: "a")
        _ = try env.manager.writeFile(name: "safe", relativePath: "ok.txt", data: Data("ok".utf8))

        let unsafeForms = [
            "../x", "a/../../x", "/abs", "a\\b", "a//b", "a/./b", "a/../b",
            "a/%2e%2e/b", "a/%2E%2E/b", "a/%2Fb", "a/%00b", "a/%5Cb", "a/",
            "a/\0nul", "ok.txt/", "ok.txt//x"
        ]
        for bad in unsafeForms {
            do {
                _ = try env.manager.metadata(name: "safe", relativePath: bad)
                throw TestFailure(message: "unsafe path '\(bad)' must be rejected")
            } catch VirtualFolderAccessError.invalidPath {
            }
        }

        // Symlinked parent cannot escape the virtual root.
        let contentRoot = env.rootsByStoreID.values.first! + "/virtual/safe"
        let outside = env.root + "/outside"
        try FileManager.default.createDirectory(atPath: outside, withIntermediateDirectories: true)
        try "secret".write(toFile: outside + "/secret.txt", atomically: true, encoding: .utf8)
        try FileManager.default.createSymbolicLink(atPath: contentRoot + "/a/link", withDestinationPath: outside)

        // A FINAL-component symlink is reported as metadata (.symlink) but never followed.
        let linkMD = try env.manager.metadata(name: "safe", relativePath: "a/link")
        try expectEqual(linkMD.kind, .symlink, "a final symlink reports .symlink metadata")

        // Paths THROUGH a symlinked parent are rejected — the symlink cannot redirect the walk.
        for bad in ["a/link/secret.txt", "a/link/../x"] {
            do {
                _ = try env.manager.metadata(name: "safe", relativePath: bad)
                throw TestFailure(message: "path through a symlinked parent '\(bad)' must throw")
            } catch VirtualFolderAccessError.unsupportedNode {
            } catch VirtualFolderAccessError.invalidPath {
            }
        }
        do {
            _ = try env.manager.listDirectory(name: "safe", relativePath: "a/link")
            throw TestFailure(message: "listing a symlinked parent must throw")
        } catch VirtualFolderAccessError.unsupportedNode {
        }
        do {
            _ = try env.manager.delete(name: "safe", relativePath: "a/link/secret.txt")
            throw TestFailure(message: "delete through a symlinked parent must throw")
        } catch VirtualFolderAccessError.unsupportedNode {
        }
        // The escape target is untouched.
        try expectEqual(try String(contentsOfFile: outside + "/secret.txt", encoding: .utf8), "secret", "escape target must remain untouched")
    }
}
