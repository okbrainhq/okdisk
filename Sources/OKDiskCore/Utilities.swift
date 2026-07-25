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

public func okdiskNowUTC() -> String {
    let formatter = ISO8601DateFormatter()
    formatter.timeZone = TimeZone(secondsFromGMT: 0)
    formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    return formatter.string(from: Date())
}

func okdiskFileSafeTimestampUTC() -> String {
    let formatter = DateFormatter()
    formatter.locale = Locale(identifier: "en_US_POSIX")
    formatter.timeZone = TimeZone(secondsFromGMT: 0)
    formatter.dateFormat = "yyyyMMdd-HHmmss-SSS'Z'"
    return formatter.string(from: Date())
}

func okdiskSHA256Hex(_ string: String) -> String {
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

func okdiskAppendLine(_ data: Data, to path: String) throws {
    let parent = URL(fileURLWithPath: path).deletingLastPathComponent().path
    try okdiskEnsureDirectory(parent)
    if !FileManager.default.fileExists(atPath: path) {
        FileManager.default.createFile(atPath: path, contents: nil)
    }
    let handle = try FileHandle(forWritingTo: URL(fileURLWithPath: path))
    try handle.seekToEnd()
    try handle.write(contentsOf: data)
    try handle.synchronize()
    try handle.close()
    okdiskFsyncDirectory(parent)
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

func okdiskIsDirectory(_ path: String) -> Bool {
    var isDir: ObjCBool = false
    return FileManager.default.fileExists(atPath: path, isDirectory: &isDir) && isDir.boolValue
}

func okdiskRemoveItemIfExists(_ path: String) throws {
    if FileManager.default.fileExists(atPath: path) || (try? FileManager.default.destinationOfSymbolicLink(atPath: path)) != nil {
        try FileManager.default.removeItem(atPath: path)
    }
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
