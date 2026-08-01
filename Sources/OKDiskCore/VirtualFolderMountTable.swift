import Darwin
import Foundation

// MARK: - T3.1 Mount-table verification
//
// The real WebDAV mount is verified against the kernel mount table (getmntinfo/statfs) before a
// session is published as `mounted`, and `stop` polls the same table until the row disappears. The
// table reads are behind a protocol so tests can inject a hermetic fake (tests never call
// mount(2)/umount(2)).

/// The mount-table verification contract used by `VirtualFolderMountSession` (and the CLI's
/// `mounts`/`unmount` validation). Injectable so the stop-order and verification tests are hermetic.
public protocol VirtualFolderMountTableVerifying: Sendable {
    /// Whether a filesystem row is currently mounted at `path` (canonical comparison).
    func isMounted(path: String) -> Bool
    /// Whether the row at `mountPath` is a WebDAV mount whose mountpoint canonicalizes to
    /// `mountPath` and whose mount source contains `capability`.
    func verifyWebDAV(mountPath: String, capability: String) -> Bool
    /// The mount row containing `path` (via statfs), or nil when `path` is not a mountpoint. Used by
    /// the broker to validate capability hashes. Default: nil (fakes that only script
    /// `isMounted`/`verifyWebDAV` keep working).
    func stat(at path: String) -> VirtualFolderMountTableRow?
}

extension VirtualFolderMountTableVerifying {
    public func stat(at path: String) -> VirtualFolderMountTableRow? { nil }
}

/// One row of the live mount table.
public struct VirtualFolderMountTableRow: Equatable, Sendable {
    /// The filesystem type name (e.g. `webdav`, `apfs`, `nfs`).
    public var filesystemType: String
    /// The mount point directory.
    public var mountPoint: String
    /// The mount source (for WebDAVFS this is the server URL, which embeds the session capability).
    public var source: String

    public init(filesystemType: String, mountPoint: String, source: String) {
        self.filesystemType = filesystemType
        self.mountPoint = mountPoint
        self.source = source
    }
}

/// Reads the real kernel mount table on macOS via `getmntinfo`/`statfs`.
public struct VirtualFolderMountTable: VirtualFolderMountTableVerifying, Sendable {
    public init() {}

    /// Every current mount row, in kernel order.
    public func rows() -> [VirtualFolderMountTableRow] {
        var buffer: UnsafeMutablePointer<statfs>?
        let count = getmntinfo(&buffer, MNT_NOWAIT)
        guard count > 0, let buffer else { return [] }
        var result: [VirtualFolderMountTableRow] = []
        result.reserveCapacity(Int(count))
        for index in 0..<Int(count) {
            let entry = buffer[index]
            result.append(VirtualFolderMountTableRow(
                filesystemType: Self.string(from: entry.f_fstypename),
                mountPoint: Self.string(from: entry.f_mntonname),
                source: Self.string(from: entry.f_mntfromname)
            ))
        }
        return result
    }

    /// The mount row for the filesystem containing `path` (via `statfs`), or `nil`.
    public func stat(at path: String) -> VirtualFolderMountTableRow? {
        var buffer = statfs()
        guard statfs(path, &buffer) == 0 else { return nil }
        return VirtualFolderMountTableRow(
            filesystemType: Self.string(from: buffer.f_fstypename),
            mountPoint: Self.string(from: buffer.f_mntonname),
            source: Self.string(from: buffer.f_mntfromname)
        )
    }

    public func isMounted(path: String) -> Bool {
        let canonical = Self.canonical(path)
        return rows().contains { Self.canonical($0.mountPoint) == canonical }
    }

    public func verifyWebDAV(mountPath: String, capability: String) -> Bool {
        guard let row = stat(at: mountPath) else { return false }
        guard row.filesystemType.lowercased().hasPrefix("webdav") else { return false }
        guard Self.canonical(row.mountPoint) == Self.canonical(mountPath) else { return false }
        // The mount source for WebDAVFS is the server URL, which embeds the 256-bit capability.
        guard row.source.contains(capability) else { return false }
        return true
    }

    // MARK: - Helpers

    /// Canonical comparison key: strips trailing slashes so `/Volumes/X/` == `/Volumes/X`.
    private static func canonical(_ path: String) -> String {
        var value = path
        while value.hasSuffix("/") { value.removeLast() }
        return value
    }

    /// Converts a fixed-size CChar tuple (statfs f_fstypename / f_mntonname / f_mntfromname) into a
    /// Swift string, stopping at the first NUL.
    private static func string<T>(from value: T) -> String {
        var chars: [CChar] = []
        withUnsafeBytes(of: value) { raw in
            chars = Array(raw.bindMemory(to: CChar.self))
        }
        return String(cString: chars)
    }
}
