import Darwin
import Foundation
import OKDiskCore

// MARK: - T1.4 DAV-ready mkdir/delete/rename/copy semantics

extension OKDiskCoreTestRunner {

    /// Regular-file copy fans out byte-identically to every online target; no whole-file Data load
    /// (multi-chunk payload) (T1.4).
    static func testVirtualFileCopyFansOutByteIdentical() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "fc", replicaCount: 2)
        let payload = Data(repeating: 0x3C, count: 6 * 1024 * 1024) // > 4 MiB chunk cap
        _ = try env.manager.writeFile(name: "fc", relativePath: "src.bin", data: payload)

        let result = try env.manager.copy(name: "fc", from: "src.bin", to: "dst.bin", overwrite: false, condition: .none)
        try expectEqual(result.writtenStoreIDs.count, 2, "copy lands on both replicas")
        try expect(result.skippedOfflineStoreIDs.isEmpty, "no offline replicas")

        for storeID in config.replicaStoreIDs {
            let root = env.rootsByStoreID[storeID]!
            let onDisk = try Data(contentsOf: URL(fileURLWithPath: root + "/virtual/fc/dst.bin"))
            try expectEqual(onDisk, payload, "copy byte-identical on \(storeID)")
            try expectEqual(try Data(contentsOf: URL(fileURLWithPath: root + "/virtual/fc/src.bin")), payload, "source intact on \(storeID)")
            try expect(findPathContaining(root + "/virtual/fc", ".okdisk-tmp-").isEmpty, "no temps on \(storeID)")
        }
        try expectEqual(try env.manager.metadata(name: "fc", relativePath: "dst.bin").size, Int64(payload.count), "copy metadata size")
    }

    /// Recursive directory copy builds a temp tree per target and publishes only after completion;
    /// symlinks in the source are rejected before anything is published (T1.4).
    static func testVirtualDirectoryCopyFansOutAndRejectsSymlinks() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "dc", replicaCount: 2)
        _ = try env.manager.mkdir(name: "dc", relativePath: "srcdir/sub")
        let big = Data(repeating: 0x77, count: 5 * 1024 * 1024)
        _ = try env.manager.writeFile(name: "dc", relativePath: "srcdir/a.txt", data: Data("A".utf8))
        _ = try env.manager.writeFile(name: "dc", relativePath: "srcdir/sub/b.txt", data: Data("B".utf8))
        _ = try env.manager.writeFile(name: "dc", relativePath: "srcdir/big.bin", data: big)

        let result = try env.manager.copy(name: "dc", from: "srcdir", to: "dstdir")
        try expectEqual(result.writtenStoreIDs.count, 2, "dir copy lands on both replicas")

        for storeID in config.replicaStoreIDs {
            let root = env.rootsByStoreID[storeID]! + "/virtual/dc"
            try expect(isDirectory(root + "/dstdir"), "dstdir on \(storeID)")
            try expectEqual(try String(contentsOfFile: root + "/dstdir/a.txt", encoding: .utf8), "A", "file on \(storeID)")
            try expectEqual(try String(contentsOfFile: root + "/dstdir/sub/b.txt", encoding: .utf8), "B", "nested file on \(storeID)")
            try expectEqual(try Data(contentsOf: URL(fileURLWithPath: root + "/dstdir/big.bin")), big, "large file on \(storeID)")
            try expect(findPathContaining(root, ".okdisk-copy-").isEmpty, "no temp tree left on \(storeID)")
        }

        // A symlink inside the source is rejected before any target is touched.
        let primaryContentRoot = env.rootsByStoreID[config.primaryStoreID]! + "/virtual/dc"
        try FileManager.default.createSymbolicLink(atPath: primaryContentRoot + "/srcdir/ln", withDestinationPath: "/tmp")
        do {
            _ = try env.manager.copy(name: "dc", from: "srcdir", to: "dstdir2")
            throw TestFailure(message: "copy with a symlink in the source must throw")
        } catch VirtualFolderAccessError.unsupportedNode {
        }
        for storeID in config.replicaStoreIDs {
            let root = env.rootsByStoreID[storeID]!
            try expect(!fileExists(root + "/virtual/dc/dstdir2"), "no partial destination published on \(storeID)")
        }
    }

    /// Rename preconditions: missing parent/source, overwrite true/false, file↔directory conflicts,
    /// non-empty destination directories, destination-inside-source, source==destination (T1.4).
    static func testVirtualRenameConflictsAndPreconditions() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "rn", replicaCount: 2)
        _ = try env.manager.writeFile(name: "rn", relativePath: "a.txt", data: Data("A".utf8))
        _ = try env.manager.writeFile(name: "rn", relativePath: "b.txt", data: Data("B".utf8))
        _ = try env.manager.writeFile(name: "rn", relativePath: "f.txt", data: Data("F".utf8))
        _ = try env.manager.mkdir(name: "rn", relativePath: "d")
        _ = try env.manager.mkdir(name: "rn", relativePath: "d2")
        _ = try env.manager.writeFile(name: "rn", relativePath: "d2/inner.txt", data: Data("i".utf8))
        _ = try env.manager.mkdir(name: "rn", relativePath: "d3")

        // Missing source / missing destination parent.
        do {
            _ = try env.manager.rename(name: "rn", from: "ghost.txt", to: "x.txt")
            throw TestFailure(message: "rename of a missing source must throw")
        } catch VirtualFolderAccessError.notFound {
        }
        do {
            _ = try env.manager.rename(name: "rn", from: "a.txt", to: "missing/parent/a.txt")
            throw TestFailure(message: "rename to a missing parent must throw")
        } catch VirtualFolderAccessError.notFound {
        }

        // overwrite == false conflicts; overwrite == true replaces.
        do {
            _ = try env.manager.rename(name: "rn", from: "a.txt", to: "b.txt", overwrite: false)
            throw TestFailure(message: "overwrite=false conflict must throw")
        } catch VirtualFolderAccessError.alreadyExists {
        }
        _ = try env.manager.rename(name: "rn", from: "a.txt", to: "b.txt", overwrite: true)
        for storeID in config.replicaStoreIDs {
            let root = env.rootsByStoreID[storeID]! + "/virtual/rn"
            try expectEqual(try String(contentsOfFile: root + "/b.txt", encoding: .utf8), "A", "overwritten target on \(storeID)")
            try expect(!fileExists(root + "/a.txt"), "source gone on \(storeID)")
        }

        // File ↔ directory conflicts.
        do {
            _ = try env.manager.rename(name: "rn", from: "f.txt", to: "d", overwrite: true)
            throw TestFailure(message: "rename file over directory must throw")
        } catch VirtualFolderAccessError.isDirectory {
        }
        do {
            _ = try env.manager.rename(name: "rn", from: "d", to: "f.txt", overwrite: true)
            throw TestFailure(message: "rename directory over file must throw")
        } catch VirtualFolderAccessError.notDirectory {
        }

        // Non-empty destination directory cannot be replaced.
        do {
            _ = try env.manager.rename(name: "rn", from: "d", to: "d2", overwrite: true)
            throw TestFailure(message: "rename over a non-empty directory must throw")
        } catch VirtualFolderAccessError.preconditionFailed {
        }
        // Empty destination directory is replaced.
        _ = try env.manager.rename(name: "rn", from: "d", to: "d3", overwrite: true)
        for storeID in config.replicaStoreIDs {
            let root = env.rootsByStoreID[storeID]! + "/virtual/rn"
            try expect(isDirectory(root + "/d3"), "empty dir replaced on \(storeID)")
            try expect(!fileExists(root + "/d"), "old dir gone on \(storeID)")
        }

        // Destination inside source (directory into itself).
        do {
            _ = try env.manager.rename(name: "rn", from: "d3", to: "d3/sub", overwrite: true)
            throw TestFailure(message: "moving a directory into itself must throw")
        } catch VirtualFolderAccessError.invalidPath {
        }

        // source == destination is a no-op success.
        _ = try env.manager.rename(name: "rn", from: "b.txt", to: "b.txt")
        try expectEqual(try String(contentsOfFile: env.rootsByStoreID[config.primaryStoreID]! + "/virtual/rn/b.txt", encoding: .utf8), "A", "no-op rename keeps content")

        // Symlink source is rejected.
        let contentRoot = env.rootsByStoreID[config.primaryStoreID]! + "/virtual/rn"
        try FileManager.default.createSymbolicLink(atPath: contentRoot + "/ln", withDestinationPath: contentRoot + "/b.txt")
        do {
            _ = try env.manager.rename(name: "rn", from: "ln", to: "ln2")
            throw TestFailure(message: "rename of a symlink must throw")
        } catch VirtualFolderAccessError.unsupportedNode {
        }
    }

    /// Copy preconditions: missing parent/source, overwrite true/false, file↔directory conflicts,
    /// non-empty destination, copy-into-descendant, source==destination (T1.4).
    static func testVirtualCopyConflictsAndPreconditions() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        _ = try env.manager.createVirtualFolder(name: "cp", replicaCount: 2)
        _ = try env.manager.writeFile(name: "cp", relativePath: "c1.txt", data: Data("1".utf8))
        _ = try env.manager.writeFile(name: "cp", relativePath: "c2.txt", data: Data("2".utf8))
        _ = try env.manager.mkdir(name: "cp", relativePath: "cdir")
        _ = try env.manager.mkdir(name: "cp", relativePath: "cdir2")
        _ = try env.manager.writeFile(name: "cp", relativePath: "cdir2/x.txt", data: Data("x".utf8))

        do {
            _ = try env.manager.copy(name: "cp", from: "ghost.txt", to: "g.txt")
            throw TestFailure(message: "copy of a missing source must throw")
        } catch VirtualFolderAccessError.notFound {
        }
        do {
            _ = try env.manager.copy(name: "cp", from: "c1.txt", to: "missing/dir/c1.txt")
            throw TestFailure(message: "copy to a missing parent must throw")
        } catch VirtualFolderAccessError.notFound {
        }
        do {
            _ = try env.manager.copy(name: "cp", from: "c1.txt", to: "c2.txt", overwrite: false)
            throw TestFailure(message: "overwrite=false copy conflict must throw")
        } catch VirtualFolderAccessError.alreadyExists {
        }
        _ = try env.manager.copy(name: "cp", from: "c1.txt", to: "c2.txt", overwrite: true)
        try expectEqual(try String(contentsOfFile: env.rootsByStoreID.values.first! + "/virtual/cp/c2.txt", encoding: .utf8), "1", "overwrite copy replaced")
        try expectEqual(try String(contentsOfFile: env.rootsByStoreID.values.first! + "/virtual/cp/c1.txt", encoding: .utf8), "1", "source intact")

        do {
            _ = try env.manager.copy(name: "cp", from: "c1.txt", to: "cdir", overwrite: true)
            throw TestFailure(message: "copy file over directory must throw")
        } catch VirtualFolderAccessError.isDirectory {
        }
        do {
            _ = try env.manager.copy(name: "cp", from: "cdir", to: "c1.txt", overwrite: true)
            throw TestFailure(message: "copy directory over file must throw")
        } catch VirtualFolderAccessError.notDirectory {
        }
        do {
            _ = try env.manager.copy(name: "cp", from: "cdir", to: "cdir2", overwrite: true)
            throw TestFailure(message: "copy over a non-empty directory must throw")
        } catch VirtualFolderAccessError.preconditionFailed {
        }
        do {
            _ = try env.manager.copy(name: "cp", from: "cdir", to: "cdir/sub")
            throw TestFailure(message: "copy into a descendant must throw")
        } catch VirtualFolderAccessError.invalidPath {
        }
        do {
            _ = try env.manager.copy(name: "cp", from: "c1.txt", to: "c1.txt")
            throw TestFailure(message: "copy onto itself must throw")
        } catch VirtualFolderAccessError.invalidPath {
        }
    }

    /// Case-only rename succeeds on a case-insensitive APFS volume (and is a plain rename on a
    /// case-sensitive one) (T1.4).
    static func testVirtualCaseOnlyRename() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "cs", replicaCount: 2)
        _ = try env.manager.writeFile(name: "cs", relativePath: "case.txt", data: Data("case-content".utf8))

        let result = try env.manager.rename(name: "cs", from: "case.txt", to: "CASE.txt", overwrite: false)
        try expect(!result.writtenStoreIDs.isEmpty, "case-only rename succeeds")

        // On either filesystem flavor the destination is readable with the new case.
        for storeID in config.replicaStoreIDs {
            let root = env.rootsByStoreID[storeID]! + "/virtual/cs"
            let content = (try? String(contentsOfFile: root + "/CASE.txt", encoding: .utf8)) ?? ""
            try expectEqual(content, "case-content", "renamed content reachable at new case on \(storeID)")
        }
    }

    /// Delete preconditions and requireExists behavior, including recursive directories (T1.4).
    static func testVirtualDeletePreconditionsAndRequireExists() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "dl", replicaCount: 2)
        _ = try env.manager.writeFile(name: "dl", relativePath: "d.txt", data: Data("D".utf8))
        _ = try env.manager.mkdir(name: "dl", relativePath: "rdir/sub")
        _ = try env.manager.writeFile(name: "dl", relativePath: "rdir/sub/f.txt", data: Data("f".utf8))

        // requireExists: missing path is notFound; default stays idempotent.
        do {
            _ = try env.manager.delete(name: "dl", relativePath: "gone.txt", requireExists: true)
            throw TestFailure(message: "requireExists delete of a missing path must throw")
        } catch VirtualFolderAccessError.notFound {
        }
        _ = try env.manager.delete(name: "dl", relativePath: "gone.txt")

        // Correct ifMatch deletes; a stale one fails and leaves the file.
        let etag = try env.manager.metadata(name: "dl", relativePath: "d.txt").etag
        do {
            _ = try env.manager.delete(name: "dl", relativePath: "d.txt", condition: .ifMatch(etag: "stale-etag"))
            throw TestFailure(message: "stale ifMatch delete must throw")
        } catch VirtualFolderAccessError.preconditionFailed {
        }
        try expect(fileExists(env.rootsByStoreID[config.primaryStoreID]! + "/virtual/dl/d.txt"), "file survives failed delete")
        _ = try env.manager.delete(name: "dl", relativePath: "d.txt", condition: .ifMatch(etag: etag))
        for storeID in config.replicaStoreIDs {
            try expect(!fileExists(env.rootsByStoreID[storeID]! + "/virtual/dl/d.txt"), "deleted on \(storeID)")
        }

        // mustNotExist on an existing path is a conflict.
        _ = try env.manager.writeFile(name: "dl", relativePath: "m.txt", data: Data("M".utf8))
        do {
            _ = try env.manager.delete(name: "dl", relativePath: "m.txt", condition: .mustNotExist)
            throw TestFailure(message: "mustNotExist delete of an existing path must throw")
        } catch VirtualFolderAccessError.alreadyExists {
        }

        // Recursive directory delete.
        _ = try env.manager.delete(name: "dl", relativePath: "rdir")
        for storeID in config.replicaStoreIDs {
            try expect(!fileExists(env.rootsByStoreID[storeID]! + "/virtual/dl/rdir"), "recursive dir deleted on \(storeID)")
        }

        // Symlink delete is rejected.
        let contentRoot = env.rootsByStoreID[config.primaryStoreID]! + "/virtual/dl"
        try FileManager.default.createSymbolicLink(atPath: contentRoot + "/dln", withDestinationPath: contentRoot + "/m.txt")
        do {
            _ = try env.manager.delete(name: "dl", relativePath: "dln")
            throw TestFailure(message: "delete of a symlink must throw")
        } catch VirtualFolderAccessError.unsupportedNode {
        }
    }

    /// MKCOL-style mkdir: direct parent must exist; existing final is a conflict; legacy
    /// createIntermediates still works (T1.4).
    static func testVirtualMkdirDirectParentSemantics() async throws {
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "mk", replicaCount: 2)
        _ = try env.manager.writeFile(name: "mk", relativePath: "pf.txt", data: Data("P".utf8))

        // Strict: direct parent must exist.
        do {
            _ = try env.manager.mkdir(name: "mk", relativePath: "x/y", createIntermediates: false)
            throw TestFailure(message: "MKCOL with a missing parent must throw")
        } catch VirtualFolderAccessError.notFound {
        }
        do {
            _ = try env.manager.mkdir(name: "mk", relativePath: "pf.txt/sub", createIntermediates: false)
            throw TestFailure(message: "MKCOL under a file must throw")
        } catch VirtualFolderAccessError.notDirectory {
        }

        // Strict success at the root level.
        _ = try env.manager.mkdir(name: "mk", relativePath: "m", createIntermediates: false)
        for storeID in config.replicaStoreIDs {
            try expect(isDirectory(env.rootsByStoreID[storeID]! + "/virtual/mk/m"), "strict mkdir on \(storeID)")
        }
        // Existing final is a conflict.
        do {
            _ = try env.manager.mkdir(name: "mk", relativePath: "m", createIntermediates: false)
            throw TestFailure(message: "MKCOL of an existing directory must throw")
        } catch VirtualFolderAccessError.alreadyExists {
        }

        // Legacy intermediates still create parents and are idempotent.
        _ = try env.manager.mkdir(name: "mk", relativePath: "deep/nested/dir")
        for storeID in config.replicaStoreIDs {
            try expect(isDirectory(env.rootsByStoreID[storeID]! + "/virtual/mk/deep/nested/dir"), "intermediates on \(storeID)")
        }
        _ = try env.manager.mkdir(name: "mk", relativePath: "deep/nested/dir") // idempotent no-op
    }

    /// Every successful mutation reports skipped offline replicas; online-target failures are
    /// explicit (preflight or partialCommit) (T1.4).
    static func testVirtualMutationsOfflineReplicasAndExplicitFailure() async throws {
        // Offline replica skipped + reported on rename and copy.
        let env = try makeVirtualEnv(destinations: 2)
        let config = try env.manager.createVirtualFolder(name: "mu", replicaCount: 2)
        let primary = config.primaryStoreID
        let replica = try unwrap(config.replicaStoreIDs.first { $0 != primary }, "non-primary replica")
        let replicaRoot = env.rootsByStoreID[replica]!
        _ = try env.manager.writeFile(name: "mu", relativePath: "r.txt", data: Data("R".utf8))
        try FileManager.default.moveItem(atPath: replicaRoot, toPath: replicaRoot + "-offline")

        let renameResult = try env.manager.rename(name: "mu", from: "r.txt", to: "r2.txt")
        try expect(renameResult.skippedOfflineStoreIDs.contains(replica), "rename reports offline replica")
        try expectEqual(renameResult.writtenStoreIDs, [primary], "rename written to primary")
        let copyResult = try env.manager.copy(name: "mu", from: "r2.txt", to: "c.txt")
        try expect(copyResult.skippedOfflineStoreIDs.contains(replica), "copy reports offline replica")
        try expectEqual(copyResult.writtenStoreIDs, [primary], "copy written to primary")

        // Online-target failure during rename is explicit with exact partial-commit details.
        let env3 = try makeVirtualEnv(destinations: 3)
        let config3 = try env3.manager.createVirtualFolder(name: "mu3", replicaCount: 3)
        let primary3 = config3.primaryStoreID
        let nonPrimary = config3.replicaStoreIDs.filter { $0 != primary3 }.sorted()
        let a = nonPrimary[0]
        let b = nonPrimary[1]
        _ = try env3.manager.writeFile(name: "mu3", relativePath: "f.txt", data: Data("v1".utf8))
        env3.manager.fault.handler = { stage, storeID in
            if stage == "rename" && storeID == b { throw TestFailure(message: "injected rename failure") }
        }
        defer { env3.manager.fault.handler = nil }
        do {
            _ = try env3.manager.rename(name: "mu3", from: "f.txt", to: "g.txt")
            throw TestFailure(message: "rename with a failing replica must throw")
        } catch VirtualFolderAccessError.partialCommit(let committed, let failed, let primaryCommitted) {
            try expectEqual(committed, [a], "replica A renamed before B failed")
            try expectEqual(failed, b, "failed store is B")
            try expectEqual(primaryCommitted, false, "primary not committed")
        }
        let aRoot = env3.rootsByStoreID[a]!
        let primaryRoot = env3.rootsByStoreID[primary3]!
        try expect(fileExists(aRoot + "/virtual/mu3/g.txt"), "A has the renamed file")
        try expect(!fileExists(aRoot + "/virtual/mu3/f.txt"), "A lost the source")
        try expect(fileExists(primaryRoot + "/virtual/mu3/f.txt"), "primary untouched")
        try expect(!fileExists(primaryRoot + "/virtual/mu3/g.txt"), "primary has no destination")

        // Copy preflight failure on a replica is explicit and mutates nothing.
        let env4 = try makeVirtualEnv(destinations: 3)
        let config4 = try env4.manager.createVirtualFolder(name: "mu4", replicaCount: 3)
        let primary4 = config4.primaryStoreID
        let replicaB = try unwrap(config4.replicaStoreIDs.filter { $0 != primary4 }.sorted().dropFirst().first, "second replica")
        _ = try env4.manager.writeFile(name: "mu4", relativePath: "src.txt", data: Data("S".utf8))
        _ = try env4.manager.writeFile(name: "mu4", relativePath: "dst.txt", data: Data("D".utf8))
        let bContentRoot = env4.rootsByStoreID[replicaB]! + "/virtual/mu4"
        try FileManager.default.removeItem(atPath: bContentRoot + "/dst.txt")
        try FileManager.default.createDirectory(atPath: bContentRoot + "/dst.txt", withIntermediateDirectories: true)
        try "stray".write(toFile: bContentRoot + "/dst.txt/stray.txt", atomically: true, encoding: .utf8)
        do {
            _ = try env4.manager.copy(name: "mu4", from: "src.txt", to: "dst.txt", overwrite: true)
            throw TestFailure(message: "copy preflight against a divergent replica must throw")
        } catch VirtualFolderAccessError.isDirectory {
        } catch {
            throw TestFailure(message: "divergent-replica copy preflight should be isDirectory, got \(error)")
        }
        let primary4Root = env4.rootsByStoreID[primary4]! + "/virtual/mu4"
        try expectEqual(try String(contentsOfFile: primary4Root + "/dst.txt", encoding: .utf8), "D", "primary destination untouched by failed preflight")
        try expectEqual(try String(contentsOfFile: primary4Root + "/src.txt", encoding: .utf8), "S", "primary source untouched")
    }
}
