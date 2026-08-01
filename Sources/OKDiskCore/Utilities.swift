import CryptoKit
import Darwin
import Foundation

public func okdiskCanonicalExistingPath(_ path: String) -> String {
    var buffer = [CChar](repeating: 0, count: Int(PATH_MAX))
    if realpath(path, &buffer) != nil {
        return String(cString: buffer)
    }
    return URL(fileURLWithPath: path).standardizedFileURL.path
}

func okdiskStandardPath(_ path: String) -> String {
    URL(fileURLWithPath: path).standardizedFileURL.path
}

public func okdiskCurrentHostname() -> String {
    var name = [CChar](repeating: 0, count: 256)
    if gethostname(&name, name.count) == 0 {
        let value = String(cString: name).trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        if !value.isEmpty { return value }
    }
    return Host.current().localizedName?.lowercased() ?? "localhost"
}

/// Formats a given `Date` as an ISO-8601 UTC timestamp with fractional seconds (the format OKDisk
/// persists everywhere).
public func okdiskUTCString(from date: Date) -> String {
    let formatter = ISO8601DateFormatter()
    formatter.timeZone = TimeZone(secondsFromGMT: 0)
    formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    return formatter.string(from: date)
}

public func okdiskNowUTC() -> String {
    okdiskUTCString(from: Date())
}

/// Parses an ISO-8601 UTC timestamp (the format OKDisk persists, with a fractional-seconds field)
/// back into a `Date`. Falls back to a whole-second format for robustness. Returns `nil` when the
/// string cannot be parsed.
public func okdiskParseUTC(_ string: String) -> Date? {
    let withFractional = ISO8601DateFormatter()
    withFractional.timeZone = TimeZone(secondsFromGMT: 0)
    withFractional.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    if let date = withFractional.date(from: string) { return date }
    let wholeSeconds = ISO8601DateFormatter()
    wholeSeconds.timeZone = TimeZone(secondsFromGMT: 0)
    wholeSeconds.formatOptions = [.withInternetDateTime]
    return wholeSeconds.date(from: string)
}

func okdiskFileSafeTimestampUTC() -> String {
    let formatter = DateFormatter()
    formatter.locale = Locale(identifier: "en_US_POSIX")
    formatter.timeZone = TimeZone(secondsFromGMT: 0)
    formatter.dateFormat = "yyyyMMdd-HHmmss-SSS'Z'"
    return formatter.string(from: Date())
}

/// SHA-256 hex digest of a string. Public so the CLI can hash mount sources / capabilities for
/// registry identity checks without ever persisting the capability itself.
public func okdiskSHA256Hex(_ string: String) -> String {
    let digest = SHA256.hash(data: Data(string.utf8))
    return digest.map { String(format: "%02x", $0) }.joined()
}

func okdiskSHA256Hex(fileAt path: String) throws -> String {
    let data = try Data(contentsOf: URL(fileURLWithPath: path), options: [.mappedIfSafe])
    let digest = SHA256.hash(data: data)
    return digest.map { String(format: "%02x", $0) }.joined()
}

public func okdiskFolderID(hostname: String, sourcePath: String) -> String {
    let key = hostname.lowercased().trimmingCharacters(in: .whitespacesAndNewlines) + "\u{0}" + okdiskCanonicalExistingPath(sourcePath)
    return okdiskSHA256Hex("okdisk.folder.v1" + "\u{0}" + key)
}

func okdiskEnsureDirectory(_ path: String) throws {
    try FileManager.default.createDirectory(atPath: path, withIntermediateDirectories: true)
}

func okdiskAtomicWrite(_ data: Data, to path: String) throws {
    let fm = FileManager.default
    let parent = URL(fileURLWithPath: path).deletingLastPathComponent().path
    try okdiskEnsureDirectory(parent)
    let tmp = parent + "/.\(URL(fileURLWithPath: path).lastPathComponent).tmp-\(UUID().uuidString)"
    fm.createFile(atPath: tmp, contents: data)
    if let handle = FileHandle(forWritingAtPath: tmp) {
        try handle.synchronize()
        try handle.close()
    }
    if rename(tmp, path) != 0 {
        let err = errno
        try? fm.removeItem(atPath: tmp)
        throw POSIXError(POSIXErrorCode(rawValue: err) ?? .EIO)
    }
    okdiskFsyncDirectory(parent)
}

/// Appends a single metadata line to the append-only log using an atomic `O_APPEND` write.
///
/// `O_APPEND` makes the kernel position the write at the current end-of-file atomically, so two
/// writers can never overwrite each other's bytes or interleave a torn line (the whole line is
/// written in one `write(2)` syscall). Combined with the per-destination `.okdisk.lock` (see
/// `DestinationLockScope`) this makes concurrent metadata appends — e.g. the menu-bar app and
/// `okdiskctl` running at the same time — safe. The previous `seekToEnd()` + write approach had a
/// read-modify-write race on the file offset and could corrupt the log under concurrency.
func okdiskAppendLine(_ data: Data, to path: String) throws {
    let parent = URL(fileURLWithPath: path).deletingLastPathComponent().path
    try okdiskEnsureDirectory(parent)
    let fd = open(path, O_WRONLY | O_APPEND | O_CREAT, 0o644)
    guard fd >= 0 else {
        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
    }
    defer { close(fd) }
    try data.withUnsafeBytes { (buffer: UnsafeRawBufferPointer) in
        var written = 0
        let base = buffer.bindMemory(to: UInt8.self).baseAddress!
        while written < data.count {
            let result = write(fd, base + written, data.count - written)
            if result < 0 {
                if errno == EINTR { continue }
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
            written += result
        }
    }
    if fsync(fd) != 0 {
        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
    }
    okdiskFsyncDirectory(parent)
}

/// An exclusive advisory lock backed by `flock(2)` on a lock file. Used to serialize metadata and
/// payload mutations on a destination root (design §7/§199: `.okdisk.lock`). The lock is released
/// on `unlock()` or when the process closes the descriptor (crash-safe: a crashed holder's lock is
/// dropped automatically by the kernel).
public final class FileLock {
    public let path: String
    private var fd: Int32 = -1

    public init(path: String) {
        self.path = path
    }

    /// Acquires the lock, blocking until it is available.
    public func lock() throws {
        _ = try lock(flags: 0)
    }

    /// Attempts to acquire the lock without blocking. Returns `false` if it is already held.
    public func tryLock() throws -> Bool {
        try lock(flags: LOCK_NB)
    }

    private func lock(flags: Int32) throws -> Bool {
        guard fd < 0 else { return true }
        let parent = URL(fileURLWithPath: path).deletingLastPathComponent().path
        try okdiskEnsureDirectory(parent)
        let descriptor = open(path, O_RDWR | O_CREAT, 0o644)
        guard descriptor >= 0 else {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
        if flock(descriptor, LOCK_EX | flags) != 0 {
            let err = errno
            close(descriptor)
            if err == EWOULDBLOCK { return false }
            throw POSIXError(POSIXErrorCode(rawValue: err) ?? .EIO)
        }
        fd = descriptor
        return true
    }

    public func unlock() {
        guard fd >= 0 else { return }
        flock(fd, LOCK_UN)
        close(fd)
        fd = -1
    }

    deinit {
        unlock()
    }
}

/// Holds exclusive `.okdisk.lock` locks across a set of destination roots for the duration of a
/// mutating operation. Locks are always acquired in a deterministic (sorted) order to avoid
/// deadlocks when two operations target overlapping destination sets in different orders.
final class DestinationLockScope {
    private var locks: [FileLock] = []

    /// Acquires exclusive locks for the given lock file paths (deduplicated and sorted).
    init(lockPaths: [String]) throws {
        let ordered = Array(Set(lockPaths)).sorted()
        for path in ordered {
            let fileLock = FileLock(path: path)
            do {
                try fileLock.lock()
                locks.append(fileLock)
            } catch {
                // Release anything already acquired before propagating.
                locks.forEach { $0.unlock() }
                locks = []
                throw error
            }
        }
    }

    func unlock() {
        locks.forEach { $0.unlock() }
        locks = []
    }

    deinit {
        unlock()
    }
}

func okdiskFsyncDirectory(_ path: String) {
    let fd = open(path, O_RDONLY)
    if fd >= 0 {
        _ = fsync(fd)
        _ = close(fd)
    }
}

func okdiskFsyncFile(_ path: String) {
    let fd = open(path, O_RDONLY)
    if fd >= 0 {
        _ = fsync(fd)
        _ = close(fd)
    }
}

/// Writes `data` fully to `fd` (retrying on EINTR/partial writes).
func okdiskWriteAll(_ fd: Int32, _ data: Data) throws {
    try data.withUnsafeBytes { (raw: UnsafeRawBufferPointer) in
        guard let base = raw.baseAddress, raw.count > 0 else { return }
        var written = 0
        while written < raw.count {
            let n = write(fd, base + written, raw.count - written)
            if n < 0 {
                if errno == EINTR { continue }
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
            written += n
        }
    }
}

/// Streams `sourceFD` into every fd in `destFDs` in `chunkSize`-bounded chunks. Never accumulates
/// the whole payload in memory: at most one chunk is buffered at a time and written to each target.
func okdiskStreamFile(from sourceFD: Int32, to destFDs: [Int32], chunkSize: Int) throws {
    guard chunkSize > 0 else { return }
    let buffer = UnsafeMutableRawPointer.allocate(byteCount: chunkSize, alignment: 16)
    defer { buffer.deallocate() }
    while true {
        let n = read(sourceFD, buffer, chunkSize)
        if n < 0 {
            if errno == EINTR { continue }
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
        if n == 0 { break }
        for fd in destFDs {
            var written = 0
            while written < n {
                let w = write(fd, buffer + written, n - written)
                if w < 0 {
                    if errno == EINTR { continue }
                    throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                }
                written += w
            }
        }
    }
}

func okdiskValidateRelativePath(_ raw: String, allowEmpty: Bool = false) throws -> String {
    let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    if trimmed.isEmpty {
        if allowEmpty { return "" }
        throw OKDiskError.invalidPath("Relative path is empty")
    }
    if trimmed.hasPrefix("/") {
        throw OKDiskError.invalidPath("Relative path must not be absolute: \(raw)")
    }
    let normalizedSeparators = trimmed.replacingOccurrences(of: "\\", with: "/")
    var components: [String] = []
    for component in normalizedSeparators.split(separator: "/", omittingEmptySubsequences: true) {
        if component == "." { continue }
        if component == ".." {
            throw OKDiskError.invalidPath("Relative path must not traverse outside restore root: \(raw)")
        }
        components.append(String(component))
    }
    if components.isEmpty {
        if allowEmpty { return "" }
        throw OKDiskError.invalidPath("Relative path is empty")
    }
    return components.joined(separator: "/")
}

func okdiskRelativePath(path: String, base: String) throws -> String {
    let canonicalBase = okdiskCanonicalExistingPath(base)
    let canonicalPath = okdiskCanonicalExistingPath(path)
    if canonicalPath == canonicalBase { return "" }
    let prefix = canonicalBase.hasSuffix("/") ? canonicalBase : canonicalBase + "/"
    guard canonicalPath.hasPrefix(prefix) else {
        throw OKDiskError.invalidPath("Path \(canonicalPath) is not under base \(canonicalBase)")
    }
    let rel = String(canonicalPath.dropFirst(prefix.count))
    return try okdiskValidateRelativePath(rel)
}

/// Determines whether a source-relative path must be excluded from a backup snapshot.
///
/// IMPORTANT: Only OKDisk's own internal artifact names are skipped here. Generic directory
/// names like `data` and `tmp` are deliberately NOT skipped: source content is mirrored into
/// the namespaced `data/hosts/<hostname>/<folderID>/tree/` subtree of a destination, so a
/// user's top-level `data/` or `tmp/` folder can never collide with the destination layout.
/// Skipping them here previously dropped legitimate user data silently (a data-loss bug).
///
/// Recursion protection (backing up a destination into a destination) is enforced structurally
/// by `OKDiskEngine.addFolder`/`attachDestination`, which reject any source folder that overlaps
/// a destination root — not by guessing reserved directory names here.
///
/// Residual note: a user source whose TOP-LEVEL entry is literally named `.okdisk`,
/// `okdisk.store.json`, or `okdisk.metadata.jsonl` is still skipped. These names are reserved
/// for OKDisk's live internal state; backing them up would capture inconsistent state, and real
/// user data essentially never uses these exact top-level names.
func okdiskShouldSkipRelativePath(_ rel: String, excludedPatterns: [String]) -> Bool {
    if rel == ".okdisk" || rel.hasPrefix(".okdisk/") { return true }
    if rel == "okdisk.store.json" || rel == "okdisk.metadata.jsonl" { return true }

    let last = URL(fileURLWithPath: rel).lastPathComponent
    for pattern in excludedPatterns {
        if pattern == rel || pattern == last { return true }
        if pattern.hasSuffix("/**") {
            let prefix = String(pattern.dropLast(3))
            if rel == prefix || rel.hasPrefix(prefix + "/") { return true }
        }
    }
    return false
}

/// True when two absolute paths are equal or one contains the other. The comparison uses
/// path-component boundaries (a trailing "/") so `/a/b` does NOT overlap `/a/bc`.
func okdiskPathsOverlap(_ a: String, _ b: String) -> Bool {
    if a == b { return true }
    let aPrefix = a.hasSuffix("/") ? a : a + "/"
    let bPrefix = b.hasSuffix("/") ? b : b + "/"
    return b.hasPrefix(aPrefix) || a.hasPrefix(bPrefix)
}

/// Canonicalizes a path that may not exist yet by resolving the deepest existing ancestor with
/// `realpath` and re-appending the remaining (standardized) components. This keeps a
/// not-yet-created path consistent with realpath-canonicalized existing paths — importantly it
/// still resolves symlinked path components (e.g. `/var` -> `/private/var`) in the existing
/// prefix, so overlap checks between a new destination root and existing source folders stay
/// accurate on macOS.
func okdiskCanonicalPathAllowingMissing(_ path: String) -> String {
    let standardized = URL(fileURLWithPath: path).standardizedFileURL.path
    var current = standardized
    var tail: [String] = []
    while !current.isEmpty, current != "/" {
        var buffer = [CChar](repeating: 0, count: Int(PATH_MAX))
        if realpath(current, &buffer) != nil {
            let resolved = String(cString: buffer)
            return tail.isEmpty ? resolved : ([resolved] + tail.reversed()).joined(separator: "/")
        }
        tail.append(URL(fileURLWithPath: current).lastPathComponent)
        current = URL(fileURLWithPath: current).deletingLastPathComponent().path
    }
    return standardized
}

func okdiskPathExists(_ path: String) -> Bool {
    FileManager.default.fileExists(atPath: path)
}

/// Returns the size in bytes of the file at `path`, or 0 if it does not exist / cannot be read.
func okdiskFileSize(_ path: String) -> Int64 {
    let attributes = try? FileManager.default.attributesOfItem(atPath: path)
    return (attributes?[.size] as? NSNumber)?.int64Value ?? 0
}

func okdiskIsDirectory(_ path: String) -> Bool {
    var isDir: ObjCBool = false
    return FileManager.default.fileExists(atPath: path, isDirectory: &isDir) && isDir.boolValue
}

func okdiskRemoveItemIfExists(_ path: String) throws {
    if FileManager.default.fileExists(atPath: path) || (try? FileManager.default.destinationOfSymbolicLink(atPath: path)) != nil {
        try FileManager.default.removeItem(atPath: path)
    }
}

/// Removes every entry inside the mount directory (files, subdirectories, symlinks) but keeps the
/// directory itself. Used by virtual-folder unmount so no mounted content remains visible at the
/// mount path afterwards. A missing (or non-directory) path is a no-op.
public func okdiskEmptyMountDirectory(_ path: String) throws {
    guard okdiskIsDirectory(path) else { return }
    let fm = FileManager.default
    for entry in (try? fm.contentsOfDirectory(atPath: path)) ?? [] {
        try fm.removeItem(atPath: path + "/" + entry)
    }
    okdiskFsyncDirectory(path)
}

func okdiskJSONEncoder(pretty: Bool = false) -> JSONEncoder {
    let encoder = JSONEncoder()
    if pretty {
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
    } else {
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
    }
    return encoder
}

func okdiskJSONDecoder() -> JSONDecoder {
    JSONDecoder()
}

extension Array where Element == String {
    func okdiskSortedUnique() -> [String] {
        Array(Set(self)).sorted()
    }
}
