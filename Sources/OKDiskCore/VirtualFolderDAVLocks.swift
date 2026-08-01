import Foundation

// MARK: - T2.4 DAV Class 2 locks and If-header evaluation

/// Lock depth for a DAV lock.
public enum VirtualLockDepth: String, Codable, Equatable, Sendable {
    case zero
    case infinity
}

/// One DAV lock lease. `expiresAtUTC` is an ISO-8601 UTC timestamp (OKDisk format).
public struct VirtualLockLease: Codable, Equatable, Sendable {
    public var token: String            // opaquelocktoken:<UUID>
    public var folder: String
    public var path: String             // relative path ("" = folder root)
    public var ownerXML: String?
    public var depth: VirtualLockDepth
    public var expiresAtUTC: String
    /// True when the lock was created on a non-existent (lock-null) resource.
    public var lockNull: Bool

    public init(token: String, folder: String, path: String, ownerXML: String?,
                depth: VirtualLockDepth, expiresAtUTC: String, lockNull: Bool) {
        self.token = token
        self.folder = folder
        self.path = path
        self.ownerXML = ownerXML
        self.depth = depth
        self.expiresAtUTC = expiresAtUTC
        self.lockNull = lockNull
    }

    public var isLive: Bool {
        guard let expiry = okdiskParseUTC(expiresAtUTC) else { return false }
        return expiry.timeIntervalSinceNow > 0
    }
}

/// Lock backend contract. Implementations must be thread-safe (the gateway calls them from many
/// connections) and must enforce expiry.
public protocol VirtualFolderLockBackend: Sendable {
    func acquire(folder: String, path: String, ownerXML: String?, depth: VirtualLockDepth,
                 timeout: TimeInterval, presentedTokens: Set<String>) async throws -> VirtualLockLease
    func refresh(token: String, timeout: TimeInterval) async throws -> VirtualLockLease
    func release(token: String) async throws
    func discover(folder: String, path: String) async -> [VirtualLockLease]
    /// Throws `.locked` when any of `paths` is covered by a live lock whose token is not in
    /// `presentedTokens`.
    func validate(folder: String, paths: [String], presentedTokens: Set<String>) async throws
    /// Acquires a lock on a non-existent resource (lock-null). Defaults to a regular acquire.
    func acquireLockNull(folder: String, path: String, ownerXML: String?,
                         depth: VirtualLockDepth, timeout: TimeInterval,
                         presentedTokens: Set<String>) async throws -> VirtualLockLease
    /// Looks up a lease by token (nil when unknown/expired). Defaults to nil.
    func lease(for token: String) async -> VirtualLockLease?
    /// Whether `token` is a live lock that covers `path` (exact or ancestor depth-infinity).
    /// Defaults to false.
    func covers(folder: String, token: String, path: String) async -> Bool
}

extension VirtualFolderLockBackend {
    public func acquireLockNull(folder: String, path: String, ownerXML: String?,
                                depth: VirtualLockDepth, timeout: TimeInterval,
                                presentedTokens: Set<String>) async throws -> VirtualLockLease {
        try await acquire(folder: folder, path: path, ownerXML: ownerXML, depth: depth,
                          timeout: timeout, presentedTokens: presentedTokens)
    }

    public func lease(for token: String) async -> VirtualLockLease? {
        nil
    }

    public func covers(folder: String, token: String, path: String) async -> Bool {
        false
    }
}

/// A lock table keyed by opaque token, with lazy expiry sweeping. Leases are bounded to
/// 60–3600 seconds; `Timeout: Infinite` maps to the default (3600 s).
public actor LocalVirtualFolderLockBackend: VirtualFolderLockBackend {
    private struct Entry {
        var lease: VirtualLockLease
        var expiresAt: Date
    }

    private var entries: [String: Entry] = [:]
    private let defaultTimeout: TimeInterval = 3600
    private let minTimeout: TimeInterval = 60
    private let maxTimeout: TimeInterval = 3600

    public init() {}

    private func clamp(_ timeout: TimeInterval) -> TimeInterval {
        min(max(timeout, minTimeout), maxTimeout)
    }

    private func sweepExpired() {
        let now = Date()
        let expired = entries.filter { $0.value.expiresAt <= now }.map { $0.key }
        for token in expired { entries.removeValue(forKey: token) }
    }

    private func makeLease(folder: String, path: String, ownerXML: String?,
                           depth: VirtualLockDepth, timeout: TimeInterval, lockNull: Bool) -> VirtualLockLease {
        VirtualLockLease(
            token: "opaquelocktoken:" + UUID().uuidString,
            folder: folder,
            path: path,
            ownerXML: ownerXML,
            depth: depth,
            expiresAtUTC: okdiskUTCString(from: Date().addingTimeInterval(timeout)),
            lockNull: lockNull
        )
    }

    /// A lease covers `path` when it locks the resource itself, or (depth infinity) an ancestor
    /// collection of it. A depth-infinity lock on the folder root covers everything.
    private func covers(_ lease: VirtualLockLease, _ path: String) -> Bool {
        if lease.path == path { return true }
        guard lease.depth == .infinity else { return false }
        if lease.path.isEmpty { return true }
        return path.hasPrefix(lease.path + "/")
    }

    public func acquire(folder: String, path: String, ownerXML: String?, depth: VirtualLockDepth,
                        timeout: TimeInterval, presentedTokens: Set<String>) async throws -> VirtualLockLease {
        try await acquireInternal(folder: folder, path: path, ownerXML: ownerXML, depth: depth,
                                  timeout: timeout, presentedTokens: presentedTokens, lockNull: false)
    }

    public func acquireLockNull(folder: String, path: String, ownerXML: String?,
                                depth: VirtualLockDepth, timeout: TimeInterval,
                                presentedTokens: Set<String>) async throws -> VirtualLockLease {
        try await acquireInternal(folder: folder, path: path, ownerXML: ownerXML, depth: depth,
                                  timeout: timeout, presentedTokens: presentedTokens, lockNull: true)
    }

    private func acquireInternal(folder: String, path: String, ownerXML: String?,
                                 depth: VirtualLockDepth, timeout: TimeInterval,
                                 presentedTokens: Set<String>, lockNull: Bool) async throws -> VirtualLockLease {
        sweepExpired()
        let clamped = clamp(timeout)
        // A live lock covering the path from another client blocks a new lock.
        for entry in entries.values
        where entry.lease.folder == folder && covers(entry.lease, path)
            && !presentedTokens.contains(entry.lease.token) {
            throw VirtualFolderAccessError.locked(
                "Path \(path) is already locked by \(entry.lease.token)"
            )
        }
        // Re-acquire with the covering token presented: treat as a refresh of that lock.
        if let existing = entries.values.first(where: {
            $0.lease.folder == folder && covers($0.lease, path) && presentedTokens.contains($0.lease.token)
        }) {
            return try await refresh(token: existing.lease.token, timeout: clamped)
        }
        let lease = makeLease(folder: folder, path: path, ownerXML: ownerXML,
                              depth: depth, timeout: clamped, lockNull: lockNull)
        entries[lease.token] = Entry(lease: lease, expiresAt: Date().addingTimeInterval(clamped))
        return lease
    }

    public func refresh(token: String, timeout: TimeInterval) async throws -> VirtualLockLease {
        sweepExpired()
        let clamped = clamp(timeout)
        guard var entry = entries[token] else {
            throw VirtualFolderAccessError.invalidHandle("Unknown lock token: \(token)")
        }
        entry.lease.expiresAtUTC = okdiskUTCString(from: Date().addingTimeInterval(clamped))
        entry.expiresAt = Date().addingTimeInterval(clamped)
        entries[token] = entry
        return entry.lease
    }

    public func release(token: String) async throws {
        sweepExpired()
        guard entries.removeValue(forKey: token) != nil else {
            throw VirtualFolderAccessError.invalidHandle("Unknown lock token: \(token)")
        }
    }

    public func discover(folder: String, path: String) async -> [VirtualLockLease] {
        sweepExpired()
        return entries.values
            .filter { $0.lease.folder == folder && $0.lease.path == path }
            .map { $0.lease }
            .sorted { $0.token < $1.token }
    }

    public func validate(folder: String, paths: [String], presentedTokens: Set<String>) async throws {
        sweepExpired()
        for path in paths {
            for entry in entries.values
            where entry.lease.folder == folder && covers(entry.lease, path)
                && !presentedTokens.contains(entry.lease.token) {
                throw VirtualFolderAccessError.locked(
                    "Lock \(entry.lease.token) on \(entry.lease.path) blocks \(path)"
                )
            }
        }
    }

    public func lease(for token: String) async -> VirtualLockLease? {
        sweepExpired()
        return entries[token]?.lease
    }

    public func covers(folder: String, token: String, path: String) async -> Bool {
        sweepExpired()
        guard let entry = entries[token] else { return false }
        return entry.lease.folder == folder && covers(entry.lease, path)
    }
}

// MARK: - DAV If header

/// One condition inside a DAV `If` list.
public enum DAVIfCondition: Equatable, Sendable {
    case lockToken(String)
    case etag(String)
    case notLockToken(String)
    case notETag(String)
}

/// A parsed `If` header: one or more lists, each optionally tagged with a resource and holding one
/// or more parenthesized condition groups.
public struct DAVIfHeader: Equatable, Sendable {
    public struct List: Equatable, Sendable {
        /// Decoded relative resource path for a tagged list; nil = untagged (applies to the
        /// request resource).
        public var resourceTag: String?
        public var groups: [[DAVIfCondition]]
    }

    public var lists: [List]

    /// Every state token mentioned anywhere in the header (the presented lock tokens).
    public var allTokens: Set<String> {
        var tokens = Set<String>()
        for list in lists {
            for group in list.groups {
                for condition in group {
                    switch condition {
                    case .lockToken(let t), .notLockToken(let t): tokens.insert(t)
                    case .etag, .notETag: break
                    }
                }
            }
        }
        return tokens
    }
}

/// Parses a DAV `If` header per RFC 4918 §10.4 grammar. Returns nil on malformed input.
public func okdiskParseDAVIf(_ value: String) -> DAVIfHeader? {
    var lists: [DAVIfHeader.List] = []
    var index = value.startIndex

    func skipWhitespace() {
        while index < value.endIndex {
            let c = value[index]
            if c == " " || c == "\t" { index = value.index(after: index) } else { break }
        }
    }

    /// Parses `<Coded-URL>`; returns the decoded path (for resource tags) or the raw URL content.
    func parseCodedURL() -> String? {
        skipWhitespace()
        guard index < value.endIndex, value[index] == "<" else { return nil }
        index = value.index(after: index)
        var content = ""
        while index < value.endIndex, value[index] != ">" {
            content.append(value[index])
            index = value.index(after: index)
        }
        guard index < value.endIndex, value[index] == ">" else { return nil }
        index = value.index(after: index)
        return content.isEmpty ? nil : content
    }

    func parseEntityTag() -> String? {
        skipWhitespace()
        guard index < value.endIndex, value[index] == "[" else { return nil }
        index = value.index(after: index)
        var content = ""
        while index < value.endIndex, value[index] != "]" {
            content.append(value[index])
            index = value.index(after: index)
        }
        guard index < value.endIndex, value[index] == "]" else { return nil }
        index = value.index(after: index)
        return content.isEmpty ? nil : content
    }

    // Determine whether the first token is a tag or a group.
    func lookaheadIsTag() -> Bool {
        var probe = index
        while probe < value.endIndex {
            let c = value[probe]
            if c == " " || c == "\t" { probe = value.index(after: probe); continue }
            return c == "<"
        }
        return false
    }

    while index < value.endIndex {
        skipWhitespace()
        if index >= value.endIndex { break }
        if value[index] == "(" {
            // Untagged list.
            guard let group = parseGroup() else { return nil }
            // RFC allows multiple parenthesized groups in a list; treat each as its own list.
            var groups: [[DAVIfCondition]] = [group]
            skipWhitespace()
            while index < value.endIndex, value[index] == "(" {
                guard let next = parseGroup() else { return nil }
                groups.append(next)
                skipWhitespace()
            }
            lists.append(DAVIfHeader.List(resourceTag: nil, groups: groups))
        } else if lookaheadIsTag() {
            // Tagged list: <resource-tag> followed by one or more groups.
            guard let rawTag = parseCodedURL() else { return nil }
            let tag = decodeIfResourceTag(rawTag)
            var groups: [[DAVIfCondition]] = []
            skipWhitespace()
            while index < value.endIndex, value[index] == "(" {
                guard let group = parseGroup() else { return nil }
                groups.append(group)
                skipWhitespace()
            }
            guard !groups.isEmpty else { return nil }
            lists.append(DAVIfHeader.List(resourceTag: tag, groups: groups))
        } else {
            return nil
        }
    }
    return lists.isEmpty ? nil : DAVIfHeader(lists: lists)

    func parseGroup() -> [DAVIfCondition]? {
        skipWhitespace()
        guard index < value.endIndex, value[index] == "(" else { return nil }
        index = value.index(after: index)
        var conditions: [DAVIfCondition] = []
        while true {
            skipWhitespace()
            guard index < value.endIndex else { return nil }
            if value[index] == ")" {
                index = value.index(after: index)
                break
            }
            var negated = false
            if value[index] == "N" || value[index] == "n" {
                let candidate = String(value[index...].prefix(3)).lowercased()
                if candidate == "not" {
                    negated = true
                    index = value.index(index, offsetBy: 3)
                    skipWhitespace()
                }
            }
            if index < value.endIndex, value[index] == "<" {
                guard let token = parseCodedURL() else { return nil }
                conditions.append(negated ? .notLockToken(token) : .lockToken(token))
            } else if index < value.endIndex, value[index] == "[" {
                guard let tag = parseEntityTag() else { return nil }
                conditions.append(negated ? .notETag(tag) : .etag(tag))
            } else {
                return nil
            }
        }
        return conditions.isEmpty ? nil : conditions
    }
}

/// Decodes a Coded-URL resource tag into a relative path (strips scheme/authority and the DAV root
/// prefix when present; falls back to the raw content for opaque tokens).
private func decodeIfResourceTag(_ raw: String) -> String {
    var s = raw
    if let schemeRange = s.range(of: "://") {
        let afterScheme = s[schemeRange.upperBound...]
        if let slash = afterScheme.firstIndex(of: "/") {
            s = String(afterScheme[slash...])
        } else {
            s = "/"
        }
    }
    if let q = s.firstIndex(of: "?") { s = String(s[s.startIndex..<q]) }
    if let f = s.firstIndex(of: "#") { s = String(s[s.startIndex..<f]) }
    if s.hasPrefix("/") { s = String(s.dropFirst()) }
    return s
}
