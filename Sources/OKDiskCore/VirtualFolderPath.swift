import Darwin
import Foundation

// MARK: - Path model (T1.1)

/// A validated, safe relative path inside a virtual folder.
///
/// The root is represented only as `relativePath == ""` (never `/`). Construction rejects NUL,
/// backslash, absolute paths, empty interior/trailing components, `.`/`..`, and percent-encoded
/// variants that would decode to an unsafe form (`%2e%2e`, `%2F`, `%5C`, `%00`, ...). Names are
/// never normalized (no composed/decomposed Unicode folding, no case folding). Legacy CLI APIs may
/// keep their own normalization for compatibility; this type is the strict core boundary.
struct VirtualFolderPath: Equatable, Sendable {
    /// The raw relative path, exactly as supplied (no normalization).
    let relativePath: String
    /// Path components split on `/` (no empty components; validated).
    let components: [String]

    static let root = VirtualFolderPath(validatedRelativePath: "", components: [])

    var isRoot: Bool { components.isEmpty }

    /// The parent's relative path, or nil when the parent is the root. E.g. `"a/b/c"` -> `"a/b"`,
    /// `"a"` -> nil.
    var parentRelativePath: String? {
        guard components.count > 1 else { return nil }
        return components.dropLast().joined(separator: "/")
    }

    /// Internal initializer used by `.root` and by the validating initializer after checks pass.
    private init(validatedRelativePath: String, components: [String]) {
        self.relativePath = validatedRelativePath
        self.components = components
    }

    init(relativePath raw: String, allowRoot: Bool) throws {
        if raw.isEmpty {
            if allowRoot {
                self.relativePath = ""
                self.components = []
                return
            }
            throw VirtualFolderAccessError.invalidPath("Relative path is empty")
        }
        if raw.contains("\0") {
            throw VirtualFolderAccessError.invalidPath("Relative path contains a NUL byte: \(raw)")
        }
        if raw.contains("\\") {
            throw VirtualFolderAccessError.invalidPath("Relative path contains a backslash: \(raw)")
        }
        if raw.hasPrefix("/") {
            throw VirtualFolderAccessError.invalidPath("Relative path must not be absolute: \(raw)")
        }
        let parts = raw.split(separator: "/", omittingEmptySubsequences: false).map(String.init)
        for part in parts {
            if part.isEmpty {
                throw VirtualFolderAccessError.invalidPath("Relative path has an empty component (consecutive or trailing '/'): \(raw)")
            }
            if part == "." || part == ".." {
                throw VirtualFolderAccessError.invalidPath("Relative path must not contain '.' or '..' components: \(raw)")
            }
            if part.contains("%") {
                // Encoded variants: reject components whose percent-decoded form is unsafe. A
                // malformed sequence (e.g. "100%") is treated as a literal filename.
                if let decoded = part.removingPercentEncoding {
                    if decoded.isEmpty
                        || decoded == "." || decoded == ".."
                        || decoded.contains("/") || decoded.contains("\\") || decoded.contains("\0") {
                        throw VirtualFolderAccessError.invalidPath("Relative path contains an encoded unsafe component: \(raw)")
                    }
                }
            }
        }
        self.relativePath = raw
        self.components = parts
    }
}

// MARK: - Stat signature

/// The kind classification used internally by the access layer. `.special` covers FIFOs, sockets,
/// and device nodes, which virtual folders do not support.
enum VirtualRawKind: Equatable, Sendable {
    case directory
    case regularFile
    case symlink
    case special
}

/// The stable attribute signature of a node, captured with `lstat`/`fstatat(AT_SYMLINK_NOFOLLOW)`.
/// Read handles compare this signature before/after every range read to detect stale reads.
struct VirtualNodeStat: Equatable, Sendable {
    var dev: Int32
    var ino: UInt64
    var size: Int64
    var mode: mode_t
    var mtimeNs: Int64
    var ctimeNs: Int64
    var birthNs: Int64?
    var kind: VirtualRawKind

    var identityKey: String { "\(dev):\(ino)" }
}

func okdiskNodeStat(from st: stat) -> VirtualNodeStat {
    let mode = st.st_mode
    let kind: VirtualRawKind
    switch mode & S_IFMT {
    case S_IFDIR: kind = .directory
    case S_IFLNK: kind = .symlink
    case S_IFREG: kind = .regularFile
    default: kind = .special
    }
    #if canImport(Darwin)
    let mtimeNs = Int64(st.st_mtimespec.tv_sec) * 1_000_000_000 + Int64(st.st_mtimespec.tv_nsec)
    let ctimeNs = Int64(st.st_ctimespec.tv_sec) * 1_000_000_000 + Int64(st.st_ctimespec.tv_nsec)
    let birthNs = Int64(st.st_birthtimespec.tv_sec) * 1_000_000_000 + Int64(st.st_birthtimespec.tv_nsec)
    #else
    let mtimeNs = Int64(st.st_mtim.tv_sec) * 1_000_000_000 + Int64(st.st_mtim.tv_nsec)
    let ctimeNs = Int64(st.st_ctim.tv_sec) * 1_000_000_000 + Int64(st.st_ctim.tv_nsec)
    let birthNs: Int64? = nil
    #endif
    return VirtualNodeStat(
        dev: st.st_dev,
        ino: st.st_ino,
        size: st.st_size,
        mode: mode,
        mtimeNs: mtimeNs,
        ctimeNs: ctimeNs,
        birthNs: birthNs,
        kind: kind
    )
}

/// Reads a `dirent`'s name as a Swift string.
func okdiskDirentName(_ entry: UnsafeMutablePointer<dirent>) -> String {
    withUnsafePointer(to: &entry.pointee.d_name) { raw in
        raw.withMemoryRebound(to: UInt8.self, capacity: Int(NAME_MAX) + 1) { String(cString: $0) }
    }
}

// MARK: - Descriptor-based resolution

/// Resolves paths under a content root with directory descriptors plus
/// `openat`/`fstatat(AT_SYMLINK_NOFOLLOW)`. An existing symlink can never escape the root, and an
/// external rename cannot redirect a path that was already checked (resolution re-walks per call).
enum VirtualPathResolver {
    struct Resolved {
        /// The (owned) directory descriptor of the final component's parent; for the root it is a
        /// dup of the content root descriptor. Callers close it.
        var parentFD: Int32
        /// The final path component, or nil for the root.
        var finalName: String?
        var stat: VirtualNodeStat
        var isRoot: Bool
    }

    static func openContentRoot(_ contentRoot: String) throws -> Int32 {
        let fd = open(contentRoot, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
        if fd < 0 {
            let err = errno
            if err == ENOENT {
                throw VirtualFolderAccessError.notFound("Content root does not exist: \(contentRoot)")
            }
            if err == ELOOP {
                throw VirtualFolderAccessError.unsupportedNode("Content root is a symlink: \(contentRoot)")
            }
            throw VirtualFolderAccessError.primaryUnavailable(
                "Cannot open content root \(contentRoot): \(String(cString: strerror(err)))"
            )
        }
        return fd
    }

    static func resolve(contentRoot: String, path: VirtualFolderPath) throws -> Resolved {
        let rootFD = try openContentRoot(contentRoot)
        defer { close(rootFD) }
        if path.isRoot {
            var st = stat()
            if fstat(rootFD, &st) != 0 {
                throw VirtualFolderAccessError.primaryUnavailable(
                    "Cannot stat content root: \(String(cString: strerror(errno)))"
                )
            }
            return Resolved(parentFD: dup(rootFD), finalName: nil, stat: okdiskNodeStat(from: st), isRoot: true)
        }
        var currentFD = rootFD
        var owned: [Int32] = []
        defer { owned.forEach { close($0) } }
        for (index, component) in path.components.enumerated() {
            let isLast = index == path.components.count - 1
            var st = stat()
            if fstatat(currentFD, component, &st, AT_SYMLINK_NOFOLLOW) != 0 {
                let err = errno
                if err == ENOENT {
                    throw VirtualFolderAccessError.notFound(path.relativePath)
                }
                throw VirtualFolderAccessError.primaryUnavailable(
                    "Cannot stat '\(component)' under content root: \(String(cString: strerror(err)))"
                )
            }
            let sig = okdiskNodeStat(from: st)
            if isLast {
                return Resolved(parentFD: dup(currentFD), finalName: component, stat: sig, isRoot: false)
            }
            // Intermediate components must be real directories; a symlink component is rejected so
            // it cannot redirect the remainder of the path outside the root.
            if sig.kind == .symlink {
                throw VirtualFolderAccessError.unsupportedNode("Path contains a symlink component: \(component)")
            }
            guard sig.kind == .directory else {
                throw VirtualFolderAccessError.notDirectory("Path component is not a directory: \(component)")
            }
            let next = openat(currentFD, component, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
            guard next >= 0 else {
                throw VirtualFolderAccessError.primaryUnavailable(
                    "Cannot open directory '\(component)': \(String(cString: strerror(errno)))"
                )
            }
            owned.append(next)
            currentFD = next
        }
        throw VirtualFolderAccessError.invalidPath(path.relativePath)
    }

    static func withResolvedPath<T>(contentRoot: String, path: VirtualFolderPath, _ body: (Resolved) throws -> T) throws -> T {
        let resolved = try resolve(contentRoot: contentRoot, path: path)
        defer { close(resolved.parentFD) }
        return try body(resolved)
    }
}

// MARK: - Directory creation (symlink-safe)

/// Ensures a directory path exists under a content root using `mkdirat` on directory descriptors
/// (never following symlinks, never creating DAV intermediates unless asked).
///
/// - With `createIntermediates == true` (legacy mkdir / commit parent parity): every missing
///   component is created and an already-existing final directory is a successful no-op.
/// - With `createIntermediates == false` (DAV `MKCOL`): only the final component may be created and
///   its direct parent must already exist and be a directory. An existing final component throws
///   `alreadyExists`; a missing parent throws `notFound`.
func okdiskEnsureDirectoryTree(contentRoot: String, path: VirtualFolderPath, createIntermediates: Bool) throws {
    if path.isRoot { return }
    let rootFD = try VirtualPathResolver.openContentRoot(contentRoot)
    defer { close(rootFD) }
    var currentFD = rootFD
    var owned: [Int32] = []
    defer { owned.forEach { close($0) } }

    for (index, component) in path.components.enumerated() {
        let isLast = index == path.components.count - 1
        var st = stat()
        if fstatat(currentFD, component, &st, AT_SYMLINK_NOFOLLOW) == 0 {
            let sig = okdiskNodeStat(from: st)
            if sig.kind == .symlink {
                throw VirtualFolderAccessError.unsupportedNode("Path contains a symlink component: \(component)")
            }
            guard sig.kind == .directory else {
                throw VirtualFolderAccessError.notDirectory("Path component is not a directory: \(component)")
            }
            if isLast && !createIntermediates {
                throw VirtualFolderAccessError.alreadyExists(path.relativePath)
            }
            if !isLast {
                let next = openat(currentFD, component, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
                guard next >= 0 else {
                    throw VirtualFolderAccessError.primaryUnavailable(
                        "Cannot open directory '\(component)': \(String(cString: strerror(errno)))"
                    )
                }
                owned.append(next)
                currentFD = next
            }
        } else if errno == ENOENT {
            guard createIntermediates || isLast else {
                throw VirtualFolderAccessError.notFound("Parent directory does not exist: \(path.relativePath)")
            }
            if mkdirat(currentFD, component, 0o755) != 0 {
                let err = errno
                if err == EEXIST {
                    // Raced: someone else created it. Treat as created and continue for the
                    // intermediates path; strict mode reports the conflict.
                    if createIntermediates, !isLast {
                        let next = openat(currentFD, component, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
                        guard next >= 0 else { throw VirtualFolderAccessError.primaryUnavailable("Cannot open raced directory '\(component)'") }
                        owned.append(next)
                        currentFD = next
                        continue
                    }
                    if !createIntermediates {
                        throw VirtualFolderAccessError.alreadyExists(path.relativePath)
                    }
                } else {
                    throw POSIXError(POSIXErrorCode(rawValue: err) ?? .EIO)
                }
            }
            _ = fsync(currentFD) // durability of the new directory entry (best effort)
            if !isLast {
                let next = openat(currentFD, component, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
                guard next >= 0 else {
                    throw VirtualFolderAccessError.primaryUnavailable(
                        "Cannot open created directory '\(component)': \(String(cString: strerror(errno)))"
                    )
                }
                owned.append(next)
                currentFD = next
            } else {
                return // final component created
            }
        } else {
            throw VirtualFolderAccessError.primaryUnavailable(
                "Cannot stat '\(component)': \(String(cString: strerror(errno)))"
            )
        }
    }
}

// MARK: - No-follow removal (delete support)

/// Recursively removes the node named `name` under `parentFD` without ever following symlinks
/// (`unlinkat`-based, so a symlinked component can never redirect the removal outside the root).
/// Directories are walked children-first with `fstatat(AT_SYMLINK_NOFOLLOW)` and removed with
/// `unlinkat(..., AT_REMOVEDIR)`.
func okdiskRemoveNodeNoFollow(parentFD: Int32, name: String, kind: VirtualRawKind) throws {
    switch kind {
    case .directory:
        let dirFD = openat(parentFD, name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
        guard dirFD >= 0 else {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
        var children: [(name: String, kind: VirtualRawKind)] = []
        if let dir = fdopendir(dup(dirFD)) {
            while let entry = readdir(dir) {
                let childName = okdiskDirentName(entry)
                if childName == "." || childName == ".." { continue }
                var st = stat()
                if fstatat(dirFD, childName, &st, AT_SYMLINK_NOFOLLOW) == 0 {
                    children.append((childName, okdiskNodeStat(from: st).kind))
                }
            }
            closedir(dir)
        }
        for child in children {
            try okdiskRemoveNodeNoFollow(parentFD: dirFD, name: child.name, kind: child.kind)
        }
        close(dirFD)
        if unlinkat(parentFD, name, AT_REMOVEDIR) != 0 {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
    case .regularFile, .symlink, .special:
        if unlinkat(parentFD, name, 0) != 0 {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
    }
}

// MARK: - Recursive tree collection (copy support)

/// A collected snapshot of a source subtree: directories (shallowest first) and regular files,
/// captured with `lstat`-style stats so symlinks are detected and rejected, never followed.
struct VirtualCollectedTree {
    var directories: [(relative: String, stat: VirtualNodeStat)] = []
    var files: [(relative: String, stat: VirtualNodeStat)] = []
}

/// Recursively collects a source directory tree (relative to the source root) without following
/// symlinks and without reading file contents. Symlinks and special nodes are rejected with
/// `unsupportedNode` so a recursive copy fails before publishing anything.
func okdiskCollectTree(contentRoot: String, path: VirtualFolderPath) throws -> VirtualCollectedTree {
    var tree = VirtualCollectedTree()
    try VirtualPathResolver.withResolvedPath(contentRoot: contentRoot, path: path) { resolved in
        guard resolved.stat.kind == .directory else {
            throw VirtualFolderAccessError.notDirectory(path.relativePath)
        }
        let rootFD: Int32
        if let name = resolved.finalName {
            rootFD = openat(resolved.parentFD, name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
        } else {
            rootFD = dup(resolved.parentFD)
        }
        guard rootFD >= 0 else {
            throw VirtualFolderAccessError.primaryUnavailable("Cannot open source directory \(path.relativePath)")
        }
        defer { close(rootFD) }

        func walk(fd: Int32, prefix: String) throws {
            guard let dir = fdopendir(dup(fd)) else {
                throw VirtualFolderAccessError.primaryUnavailable("Cannot enumerate source directory")
            }
            defer { closedir(dir) }
            while let entry = readdir(dir) {
                let name = okdiskDirentName(entry)
                if name == "." || name == ".." { continue }
                var st = stat()
                if fstatat(fd, name, &st, AT_SYMLINK_NOFOLLOW) != 0 { continue }
                let sig = okdiskNodeStat(from: st)
                let rel = prefix.isEmpty ? name : prefix + "/" + name
                switch sig.kind {
                case .directory:
                    tree.directories.append((rel, sig))
                    let childFD = openat(fd, name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
                    guard childFD >= 0 else { continue }
                    try walk(fd: childFD, prefix: rel)
                    close(childFD)
                case .regularFile:
                    tree.files.append((rel, sig))
                case .symlink:
                    throw VirtualFolderAccessError.unsupportedNode("Recursive copy rejects symlinks: \(path.relativePath)/\(rel)")
                case .special:
                    throw VirtualFolderAccessError.unsupportedNode("Recursive copy rejects special nodes: \(path.relativePath)/\(rel)")
                }
            }
        }
        try walk(fd: rootFD, prefix: "")
    }
    tree.directories.sort {
        let ld = $0.relative.split(separator: "/").count
        let rd = $1.relative.split(separator: "/").count
        if ld != rd { return ld < rd }
        return $0.relative < $1.relative
    }
    tree.files.sort { $0.relative < $1.relative }
    return tree
}
