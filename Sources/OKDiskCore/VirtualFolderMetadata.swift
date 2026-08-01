import CryptoKit
import Darwin
import Foundation

// MARK: - Public model (T1.1)

/// Metadata for one node of a virtual folder, read from the **primary** destination only.
///
/// - `relativePath` is `""` for the folder root; there is no internal `/` root representation.
/// - `size` is the exact `Int64` size (0 for directories); sparse files above 4 GiB report their
///   exact size without any content read.
/// - `etag` is an unquoted opaque validator (`okd1-<sha256>`) derived from stable primary
///   attributes — never from hashing file contents.
/// - `fileID` is a stable identity of `primaryStoreID` + device + inode.
public struct VirtualFileMetadata: Codable, Equatable, Sendable {
    /// The node's path relative to the virtual folder root. `""` is the folder root itself.
    public var relativePath: String
    public var kind: VirtualNodeKind
    /// Exact size in bytes; 0 for directories.
    public var size: Int64
    /// Nanoseconds since the epoch of the last content modification (from `st_mtimespec`).
    public var modifiedAtNanoseconds: Int64
    /// Nanoseconds since the epoch of creation (`st_birthtimespec`), when the filesystem reports it.
    public var createdAtNanoseconds: Int64?
    /// Unquoted opaque validator: `okd1-<sha256>`.
    public var etag: String
    /// Stable primary store + dev/inode identity.
    public var fileID: String
    public var isReadable: Bool
    public var isWritable: Bool
    public var isExecutable: Bool
    /// Number of immediate children, set only for directories whose contents were actually opened.
    public var childCount: Int?

    public init(
        relativePath: String,
        kind: VirtualNodeKind,
        size: Int64,
        modifiedAtNanoseconds: Int64,
        createdAtNanoseconds: Int64? = nil,
        etag: String,
        fileID: String,
        isReadable: Bool,
        isWritable: Bool,
        isExecutable: Bool,
        childCount: Int? = nil
    ) {
        self.relativePath = relativePath
        self.kind = kind
        self.size = size
        self.modifiedAtNanoseconds = modifiedAtNanoseconds
        self.createdAtNanoseconds = createdAtNanoseconds
        self.etag = etag
        self.fileID = fileID
        self.isReadable = isReadable
        self.isWritable = isWritable
        self.isExecutable = isExecutable
        self.childCount = childCount
    }
}

/// A precondition for a virtual-folder write. `.ifMatch` requires the current primary ETag of the
/// destination to equal `etag`; `.mustNotExist` requires the destination to be absent. Conditions
/// are validated **inside the destination lock scope** at commit time (T1.3), so a race between the
/// start of an upload and its commit is caught.
public enum VirtualWriteCondition: Codable, Equatable, Sendable {
    case none
    case ifMatch(etag: String)
    case mustNotExist
}

/// Typed errors for the on-demand virtual-folder access layer (T1.1–T1.4). The DAV/FSKit front ends
/// map these to HTTP status codes / NSError domains; they are never reduced to a generic string.
public enum VirtualFolderAccessError: Error, Equatable, Sendable, CustomStringConvertible {
    case invalidPath(String)
    case notFound(String)
    case alreadyExists(String)
    case notDirectory(String)
    case isDirectory(String)
    case unsupportedNode(String)
    case preconditionFailed(String)
    case staleRead(String)
    case invalidHandle(String)
    case locked(String)
    case primaryUnavailable(String)
    case quotaExceeded(String)
    /// A fan-out failed partway: `committedStoreIDs` are the stores already renamed into place,
    /// `failedStoreID` is the store whose step failed, and `primaryCommitted` reports whether the
    /// primary's rename had already happened. There is no cross-volume atomicity claim.
    case partialCommit(committedStoreIDs: [String], failedStoreID: String, primaryCommitted: Bool)

    public var description: String {
        switch self {
        case .invalidPath(let message): return message
        case .notFound(let message): return message
        case .alreadyExists(let message): return message
        case .notDirectory(let message): return message
        case .isDirectory(let message): return message
        case .unsupportedNode(let message): return message
        case .preconditionFailed(let message): return message
        case .staleRead(let message): return message
        case .invalidHandle(let message): return message
        case .locked(let message): return message
        case .primaryUnavailable(let message): return message
        case .quotaExceeded(let message): return message
        case .partialCommit(let committed, let failed, let primaryCommitted):
            return "Partial commit failed on store \(failed) (primary committed: \(primaryCommitted)); committed: \(committed.joined(separator: ","))"
        }
    }
}

// MARK: - Validators (T1.1)

/// The domain separator + field string hashed into every virtual-folder ETag.
private let okdiskVirtualETagDomain = "okdisk.virtual.etag.v1"

/// Builds the unquoted ETag for a node: SHA-256 of the domain separator, the primary store ID,
/// `st_dev`, `st_ino`, exact `st_size`, nanosecond mtime, and nanosecond ctime, NUL-separated.
/// File contents are never hashed to answer metadata.
func okdiskVirtualETag(primaryStoreID: String, stat: VirtualNodeStat) -> String {
    let input = okdiskVirtualETagDomain + "\u{0}"
        + primaryStoreID + "\u{0}"
        + String(stat.dev) + "\u{0}"
        + String(stat.ino) + "\u{0}"
        + String(stat.size) + "\u{0}"
        + String(stat.mtimeNs) + "\u{0}"
        + String(stat.ctimeNs)
    let digest = SHA256.hash(data: Data(input.utf8))
    let hex = digest.map { String(format: "%02x", $0) }.joined()
    return "okd1-" + hex
}

/// A stable node identity: primary store + device + inode.
func okdiskVirtualFileID(primaryStoreID: String, stat: VirtualNodeStat) -> String {
    "\(primaryStoreID):\(stat.dev):\(stat.ino)"
}

// MARK: - Metadata builder

/// Builds `VirtualFileMetadata` for a path under a destination's content root, using directory
/// descriptors plus `openat`/`fstatat(AT_SYMLINK_NOFOLLOW)` so an existing symlink can never escape
/// the virtual root and an external rename cannot redirect a checked path.
enum VirtualMetadataBuilder {
    static func metadata(primaryStoreID: String, contentRoot: String, path: VirtualFolderPath) throws -> VirtualFileMetadata {
        try VirtualPathResolver.withResolvedPath(contentRoot: contentRoot, path: path) { resolved in
            let kind: VirtualNodeKind
            switch resolved.stat.kind {
            case .directory: kind = .directory
            case .regularFile: kind = .regularFile
            case .symlink: kind = .symlink
            case .special:
                throw VirtualFolderAccessError.unsupportedNode("Unsupported node type at \(path.relativePath)")
            }
            let childCount: Int?
            if kind == .directory {
                childCount = immediateChildCount(parentFD: resolved.parentFD, name: resolved.finalName)
            } else {
                childCount = nil
            }
            return VirtualFileMetadata(
                relativePath: path.relativePath,
                kind: kind,
                size: kind == .directory ? 0 : resolved.stat.size,
                modifiedAtNanoseconds: resolved.stat.mtimeNs,
                createdAtNanoseconds: resolved.stat.birthNs,
                etag: okdiskVirtualETag(primaryStoreID: primaryStoreID, stat: resolved.stat),
                fileID: okdiskVirtualFileID(primaryStoreID: primaryStoreID, stat: resolved.stat),
                isReadable: (resolved.stat.mode & S_IRUSR) != 0,
                isWritable: (resolved.stat.mode & S_IWUSR) != 0,
                isExecutable: (resolved.stat.mode & S_IXUSR) != 0,
                childCount: childCount
            )
        }
    }

    /// Counts the immediate children of the directory identified by `parentFD` + optional `name`
    /// (nil = the directory behind `parentFD` itself). Opens exactly one directory.
    static func immediateChildCount(parentFD: Int32, name: String?) -> Int {
        let dirFD: Int32
        if let name {
            dirFD = openat(parentFD, name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
        } else {
            dirFD = dup(parentFD)
        }
        guard dirFD >= 0 else { return 0 }
        defer { close(dirFD) }
        guard let dir = fdopendir(dup(dirFD)) else { return 0 }
        defer { closedir(dir) }
        var count = 0
        while let entry = readdir(dir) {
            let name = okdiskDirentName(entry)
            if name == "." || name == ".." { continue }
            count += 1
        }
        return count
    }

    /// Lists the immediate children of a directory, sorted by raw relative path. Opens exactly one
    /// directory — it never recurses and never reads file contents. `childCount` is left nil on the
    /// returned children (their contents are not opened).
    static func listDirectory(primaryStoreID: String, contentRoot: String, path: VirtualFolderPath) throws -> [VirtualFileMetadata] {
        try VirtualPathResolver.withResolvedPath(contentRoot: contentRoot, path: path) { resolved in
            switch resolved.stat.kind {
            case .symlink:
                throw VirtualFolderAccessError.unsupportedNode("Cannot list a symlink: \(path.relativePath)")
            case .special:
                throw VirtualFolderAccessError.unsupportedNode("Unsupported node type at \(path.relativePath)")
            case .directory:
                break
            case .regularFile:
                throw VirtualFolderAccessError.notDirectory(path.relativePath)
            }
            let dirFD: Int32
            if let name = resolved.finalName {
                dirFD = openat(resolved.parentFD, name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
            } else {
                dirFD = dup(resolved.parentFD)
            }
            guard dirFD >= 0 else {
                throw VirtualFolderAccessError.primaryUnavailable("Cannot open directory \(path.relativePath) for listing")
            }
            defer { close(dirFD) }
            guard let dir = fdopendir(dup(dirFD)) else {
                throw VirtualFolderAccessError.primaryUnavailable("Cannot enumerate directory \(path.relativePath)")
            }
            defer { closedir(dir) }
            var entries: [VirtualFileMetadata] = []
            while let entry = readdir(dir) {
                let name = okdiskDirentName(entry)
                if name == "." || name == ".." { continue }
                var st = stat()
                if fstatat(dirFD, name, &st, AT_SYMLINK_NOFOLLOW) != 0 { continue } // raced away
                let sig = okdiskNodeStat(from: st)
                // FIFOs/sockets/devices are not virtual-folder kinds; they are skipped rather than
                // poisoning the listing (metadata() of such a node fails with unsupportedNode).
                if sig.kind != .directory && sig.kind != .regularFile && sig.kind != .symlink { continue }
                let childPath = path.relativePath.isEmpty ? name : path.relativePath + "/" + name
                let childKind: VirtualNodeKind
                switch sig.kind {
                case .directory: childKind = .directory
                case .regularFile: childKind = .regularFile
                case .symlink: childKind = .symlink
                case .special: continue
                }
                entries.append(VirtualFileMetadata(
                    relativePath: childPath,
                    kind: childKind,
                    size: childKind == .directory ? 0 : sig.size,
                    modifiedAtNanoseconds: sig.mtimeNs,
                    createdAtNanoseconds: sig.birthNs,
                    etag: okdiskVirtualETag(primaryStoreID: primaryStoreID, stat: sig),
                    fileID: okdiskVirtualFileID(primaryStoreID: primaryStoreID, stat: sig),
                    isReadable: (sig.mode & S_IRUSR) != 0,
                    isWritable: (sig.mode & S_IWUSR) != 0,
                    isExecutable: (sig.mode & S_IXUSR) != 0,
                    childCount: nil
                ))
            }
            return entries.sorted { $0.relativePath < $1.relativePath }
        }
    }
}
