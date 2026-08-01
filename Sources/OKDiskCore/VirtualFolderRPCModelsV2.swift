import Foundation

/// The negotiated v2 frame ceiling: 8 MiB plus a small JSON allowance. Public so tests can assert
/// chunk frames stay bounded. Normal binary chunks are at most 4 MiB before base64, so an encoded
/// chunk plus its JSON envelope always fits well under this.
public let okdiskRPCV2MaxFrameLength = 8 * 1024 * 1024 + 256 * 1024

// MARK: - M4 LAN RPC v2 models (T4.1)
//
// The v1 protocol (uint32_be length + JSON frames, listTree/readFile/writeFile, no auth) remains
// unchanged and wire-compatible. v2 adds a mandatory authenticated `hello`, typed errors, bounded
// metadata/range/upload/lock methods, and a negotiated frame-size ceiling. Both versions share the
// same framing; a connection negotiates its version with the first frame.

/// Version constants for the LAN RPC protocol.
public enum VirtualFolderRPCVersion: Int, Codable, Equatable, Sendable {
    /// The legacy protocol (no hello, no auth, whole-file bodies).
    case v1 = 1
    /// The M4 protocol: hello + auth + bounded range/upload/lock methods.
    case v2 = 2
}

extension VirtualFolderRPC {
    /// The negotiated v2 frame ceiling (8 MiB + small JSON allowance). Normal binary chunks are at
    /// most 4 MiB before base64, so an encoded chunk plus its JSON envelope always fits. Anything
    /// above this after negotiation is rejected and the connection is dropped — without allocating
    /// the declared payload.
    static let v2MaxFrameLength = okdiskRPCV2MaxFrameLength
    /// v2 method names. `validateLocks` is an internal extra (beyond the documented set) needed so a
    /// client gateway can enforce server-wide lock state that other clients created.
    enum MethodV2 {
        static let hello = "hello"
        static let listVirtualFolders = "listVirtualFolders"
        static let stat = "stat"
        static let listDirectory = "listDirectory"
        static let openRead = "openRead"
        static let readRange = "readRange"
        static let closeRead = "closeRead"
        static let beginUpload = "beginUpload"
        static let uploadChunk = "uploadChunk"
        static let commitUpload = "commitUpload"
        static let abortUpload = "abortUpload"
        static let mkdir = "mkdir"
        static let delete = "delete"
        static let rename = "rename"
        static let copy = "copy"
        static let acquireLock = "acquireLock"
        static let refreshLock = "refreshLock"
        static let releaseLock = "releaseLock"
        static let discoverLocks = "discoverLocks"
        static let validateLocks = "validateLocks"

        /// The capability names advertised in the hello reply (the documented v2 surface).
        static let advertisedCapabilities: [String] = [
            "hello", "listVirtualFolders", "stat", "listDirectory",
            "openRead", "readRange", "closeRead",
            "beginUpload", "uploadChunk", "commitUpload", "abortUpload",
            "mkdir", "delete", "rename", "copy",
            "acquireLock", "refreshLock", "releaseLock", "discoverLocks",
            "validateLocks",
        ]
    }
}

// MARK: - v2 envelope

/// A v2 request frame body. `v` must be 2; `id` correlates the response; `params` carries the
/// method-specific arguments. Unknown fields are ignored (they are not security-sensitive here);
/// unknown methods/versions are rejected cleanly with a typed error.
struct RPCV2Request: Codable {
    var v: Int
    var id: String
    var method: String
    var params: RPCV2Params

    init(id: String, method: String, params: RPCV2Params = RPCV2Params()) {
        self.v = VirtualFolderRPCVersion.v2.rawValue
        self.id = id
        self.method = method
        self.params = params
    }
}

/// A v2 response frame body. Exactly one of `result`/`error` is populated.
struct RPCV2Response: Codable {
    var v: Int
    var id: String
    var result: RPCV2Result?
    var error: RPCErrorPayload?

    init(id: String, result: RPCV2Result? = nil, error: RPCErrorPayload? = nil) {
        self.v = VirtualFolderRPCVersion.v2.rawValue
        self.id = id
        self.result = result
        self.error = error
    }
}

/// The union of all v2 method parameters. A given method populates only the fields it uses.
public struct RPCV2Params: Codable {
    public var folder: String?
    public var path: String?
    public var from: String?
    public var to: String?
    public var overwrite: Bool?
    /// ifMatch precondition etag (nil unless the condition is `.ifMatch`).
    public var conditionETag: String?
    /// mustNotExist precondition (true for `.mustNotExist`; both nil = `.none`).
    public var mustNotExist: Bool?
    public var handleID: String?
    public var uploadID: String?
    public var offset: UInt64?
    public var length: Int?
    public var dataBase64: String?
    public var expectedSize: UInt64?
    public var token: String?
    public var supportedVersions: [Int]?
    public var clientSessionID: String?
    public var ownerXML: String?
    public var depth: VirtualLockDepth?
    public var timeoutSeconds: TimeInterval?
    public var presentedTokens: [String]?
    public var lockToken: String?
    public var lockNull: Bool?
    /// Paths for `validateLocks` (a list of candidate paths to check against live locks).
    public var paths: [String]?

    public init(
        folder: String? = nil, path: String? = nil, from: String? = nil, to: String? = nil,
        overwrite: Bool? = nil, conditionETag: String? = nil, mustNotExist: Bool? = nil,
        handleID: String? = nil, uploadID: String? = nil, offset: UInt64? = nil,
        length: Int? = nil, dataBase64: String? = nil, expectedSize: UInt64? = nil,
        token: String? = nil, supportedVersions: [Int]? = nil, clientSessionID: String? = nil,
        ownerXML: String? = nil, depth: VirtualLockDepth? = nil,
        timeoutSeconds: TimeInterval? = nil, presentedTokens: [String]? = nil,
        lockToken: String? = nil, lockNull: Bool? = nil, paths: [String]? = nil
    ) {
        self.folder = folder
        self.path = path
        self.from = from
        self.to = to
        self.overwrite = overwrite
        self.conditionETag = conditionETag
        self.mustNotExist = mustNotExist
        self.handleID = handleID
        self.uploadID = uploadID
        self.offset = offset
        self.length = length
        self.dataBase64 = dataBase64
        self.expectedSize = expectedSize
        self.token = token
        self.supportedVersions = supportedVersions
        self.clientSessionID = clientSessionID
        self.ownerXML = ownerXML
        self.depth = depth
        self.timeoutSeconds = timeoutSeconds
        self.presentedTokens = presentedTokens
        self.lockToken = lockToken
        self.lockNull = lockNull
        self.paths = paths
    }

    /// Decodes the write condition carried by `conditionETag`/`mustNotExist` back to a
    /// `VirtualWriteCondition` (both nil = `.none`).
    var writeCondition: VirtualWriteCondition {
        if let etag = conditionETag { return .ifMatch(etag: etag) }
        if mustNotExist == true { return .mustNotExist }
        return .none
    }

    /// Encodes a `VirtualWriteCondition` into the explicit fields (deterministic, no enum synthesis).
    public mutating func setWriteCondition(_ condition: VirtualWriteCondition) {
        switch condition {
        case .none:
            conditionETag = nil
            mustNotExist = nil
        case .ifMatch(let etag):
            conditionETag = etag
            mustNotExist = nil
        case .mustNotExist:
            conditionETag = nil
            mustNotExist = true
        }
    }
}

/// The union of all v2 method results. A given method populates only the field it returns.
public struct RPCV2Result: Codable {
    public var hello: RPCV2HelloResult?
    public var folders: [VirtualFolderConfig]?
    public var metadata: VirtualFileMetadata?
    public var nodes: [VirtualFileMetadata]?
    public var openRead: RPCV2OpenReadResult?
    public var chunk: VirtualReadChunk?
    public var upload: RPCV2BeginUploadResult?
    public var commit: VirtualCommitResult?
    public var op: VirtualFolderOpResult?
    public var lease: VirtualLockLease?
    public var leases: [VirtualLockLease]?

    public init(
        hello: RPCV2HelloResult? = nil, folders: [VirtualFolderConfig]? = nil,
        metadata: VirtualFileMetadata? = nil, nodes: [VirtualFileMetadata]? = nil,
        openRead: RPCV2OpenReadResult? = nil, chunk: VirtualReadChunk? = nil,
        upload: RPCV2BeginUploadResult? = nil, commit: VirtualCommitResult? = nil,
        op: VirtualFolderOpResult? = nil, lease: VirtualLockLease? = nil,
        leases: [VirtualLockLease]? = nil
    ) {
        self.hello = hello
        self.folders = folders
        self.metadata = metadata
        self.nodes = nodes
        self.openRead = openRead
        self.chunk = chunk
        self.upload = upload
        self.commit = commit
        self.op = op
        self.lease = lease
        self.leases = leases
    }
}

/// The reply to the mandatory first `hello` request.
public struct RPCV2HelloResult: Codable, Equatable, Sendable {
    public var protocolVersion: Int
    public var serverID: String
    public var capabilities: [String]
    public var maxChunkBytes: Int
    public var readIdleTimeoutSeconds: TimeInterval
    public var uploadIdleTimeoutSeconds: TimeInterval
    public var authenticated: Bool

    public init(protocolVersion: Int, serverID: String, capabilities: [String],
                maxChunkBytes: Int, readIdleTimeoutSeconds: TimeInterval,
                uploadIdleTimeoutSeconds: TimeInterval, authenticated: Bool) {
        self.protocolVersion = protocolVersion
        self.serverID = serverID
        self.capabilities = capabilities
        self.maxChunkBytes = maxChunkBytes
        self.readIdleTimeoutSeconds = readIdleTimeoutSeconds
        self.uploadIdleTimeoutSeconds = uploadIdleTimeoutSeconds
        self.authenticated = authenticated
    }
}

/// The result of `openRead`: the server-side handle id plus the opening metadata.
public struct RPCV2OpenReadResult: Codable {
    public var handleID: String
    public var metadata: VirtualFileMetadata

    public init(handleID: String, metadata: VirtualFileMetadata) {
        self.handleID = handleID
        self.metadata = metadata
    }
}

/// The result of `beginUpload`: the server-side upload id, the negotiated chunk cap, and the expiry.
public struct RPCV2BeginUploadResult: Codable {
    public var uploadID: String
    public var maxChunkBytes: Int
    public var expiresAtUTC: String

    public init(uploadID: String, maxChunkBytes: Int, expiresAtUTC: String) {
        self.uploadID = uploadID
        self.maxChunkBytes = maxChunkBytes
        self.expiresAtUTC = expiresAtUTC
    }
}

// MARK: - Typed errors

/// Stable error codes on the v2 wire. Clients map these back to `VirtualFolderAccessError` /
/// `OKDiskError` so the DAV layer never has to string-sniff.
public enum RPCErrorCode: String, Codable, Equatable, Sendable {
    case invalidPath
    case notFound
    case alreadyExists
    case notDirectory
    case isDirectory
    case unsupportedNode
    case preconditionFailed
    case staleRead
    case invalidHandle
    case locked
    case primaryUnavailable
    case quotaExceeded
    case partialCommit
    case folderNotFound
    case destinationUnavailable
    case unauthorized
    case unsupportedVersion
    case protocolError
    case unknownMethod
    case invalidRequest
    case timeout
    case unrecoverable
}

/// The typed v2 error payload replacing v1's plain-string errors. `details` carries structured
/// extras (e.g. partial-commit store IDs) so callers keep full fidelity.
public struct RPCErrorPayload: Codable, Equatable, Sendable {
    public var code: String
    public var message: String
    public var retryable: Bool
    public var details: [String: String]?

    public init(code: String, message: String, retryable: Bool, details: [String: String]? = nil) {
        self.code = code
        self.message = message
        self.retryable = retryable
        self.details = details
    }
}

/// Maps a thrown error to its typed v2 payload. Every `VirtualFolderAccessError` case and the
/// relevant `OKDiskError` cases get a stable code; anything else becomes `.unrecoverable`.
func okdiskRPCErrorPayload(for error: Error) -> RPCErrorPayload {
    switch error {
    case let e as VirtualFolderAccessError:
        switch e {
        case .invalidPath(let message):
            return RPCErrorPayload(code: RPCErrorCode.invalidPath.rawValue, message: message, retryable: false)
        case .notFound(let message):
            return RPCErrorPayload(code: RPCErrorCode.notFound.rawValue, message: message, retryable: false)
        case .alreadyExists(let message):
            return RPCErrorPayload(code: RPCErrorCode.alreadyExists.rawValue, message: message, retryable: false)
        case .notDirectory(let message):
            return RPCErrorPayload(code: RPCErrorCode.notDirectory.rawValue, message: message, retryable: false)
        case .isDirectory(let message):
            return RPCErrorPayload(code: RPCErrorCode.isDirectory.rawValue, message: message, retryable: false)
        case .unsupportedNode(let message):
            return RPCErrorPayload(code: RPCErrorCode.unsupportedNode.rawValue, message: message, retryable: false)
        case .preconditionFailed(let message):
            return RPCErrorPayload(code: RPCErrorCode.preconditionFailed.rawValue, message: message, retryable: false)
        case .staleRead(let message):
            return RPCErrorPayload(code: RPCErrorCode.staleRead.rawValue, message: message, retryable: false)
        case .invalidHandle(let message):
            return RPCErrorPayload(code: RPCErrorCode.invalidHandle.rawValue, message: message, retryable: false)
        case .locked(let message):
            return RPCErrorPayload(code: RPCErrorCode.locked.rawValue, message: message, retryable: false)
        case .primaryUnavailable(let message):
            return RPCErrorPayload(code: RPCErrorCode.primaryUnavailable.rawValue, message: message, retryable: true)
        case .quotaExceeded(let message):
            return RPCErrorPayload(code: RPCErrorCode.quotaExceeded.rawValue, message: message, retryable: false)
        case .partialCommit(let committed, let failed, let primaryCommitted):
            return RPCErrorPayload(
                code: RPCErrorCode.partialCommit.rawValue,
                message: "Partial commit: failed on store \(failed)",
                retryable: false,
                details: [
                    "committedStoreIDs": committed.joined(separator: ","),
                    "failedStoreID": failed,
                    "primaryCommitted": primaryCommitted ? "true" : "false",
                ]
            )
        }
    case let e as RPCProtocolError:
        switch e {
        case .unknownMethod(let method):
            return RPCErrorPayload(code: RPCErrorCode.unknownMethod.rawValue, message: "Unknown RPC method: \(method)", retryable: false)
        }
    case let e as OKDiskError:
        switch e {
        case .folderNotFound(let message):
            return RPCErrorPayload(code: RPCErrorCode.folderNotFound.rawValue, message: message, retryable: false)
        case .destinationUnavailable(let message):
            return RPCErrorPayload(code: RPCErrorCode.destinationUnavailable.rawValue, message: message, retryable: true)
        default:
            return RPCErrorPayload(code: RPCErrorCode.unrecoverable.rawValue, message: e.description, retryable: false)
        }
    default:
        return RPCErrorPayload(code: RPCErrorCode.unrecoverable.rawValue, message: String(describing: error), retryable: false)
    }
}

/// Rebuilds the client-side error for a typed v2 payload. `.partialCommit` reconstructs the full
/// associated-value error from `details`; everything else maps to a `VirtualFolderAccessError` (or
/// `OKDiskError` where the code has no access-error analogue).
func okdiskVirtualFolderError(from payload: RPCErrorPayload) -> Error {
    guard let code = RPCErrorCode(rawValue: payload.code) else {
        return OKDiskError.unrecoverable(payload.message)
    }
    switch code {
    case .invalidPath: return VirtualFolderAccessError.invalidPath(payload.message)
    case .notFound, .folderNotFound: return VirtualFolderAccessError.notFound(payload.message)
    case .alreadyExists: return VirtualFolderAccessError.alreadyExists(payload.message)
    case .notDirectory: return VirtualFolderAccessError.notDirectory(payload.message)
    case .isDirectory: return VirtualFolderAccessError.isDirectory(payload.message)
    case .unsupportedNode: return VirtualFolderAccessError.unsupportedNode(payload.message)
    case .preconditionFailed: return VirtualFolderAccessError.preconditionFailed(payload.message)
    case .staleRead: return VirtualFolderAccessError.staleRead(payload.message)
    case .invalidHandle: return VirtualFolderAccessError.invalidHandle(payload.message)
    case .locked: return VirtualFolderAccessError.locked(payload.message)
    case .primaryUnavailable, .destinationUnavailable: return VirtualFolderAccessError.primaryUnavailable(payload.message)
    case .quotaExceeded: return VirtualFolderAccessError.quotaExceeded(payload.message)
    case .partialCommit:
        let committed = (payload.details?["committedStoreIDs"] ?? "")
            .split(separator: ",").filter { !$0.isEmpty }.map(String.init)
        let failed = payload.details?["failedStoreID"] ?? ""
        let primaryCommitted = payload.details?["primaryCommitted"] == "true"
        return VirtualFolderAccessError.partialCommit(
            committedStoreIDs: committed,
            failedStoreID: failed,
            primaryCommitted: primaryCommitted
        )
    case .unauthorized:
        return OKDiskError.unrecoverable(payload.message)
    case .unsupportedVersion, .protocolError, .unknownMethod, .invalidRequest:
        return OKDiskError.unrecoverable(payload.message)
    case .timeout, .unrecoverable:
        return OKDiskError.unrecoverable(payload.message)
    }
}

// MARK: - Server identity + auth

/// The server's stable identity document, persisted beside the config database in
/// `okdisk-vfolder-server.json` (mode 0600). Contains the server ID and the SHA-256 hash of the
/// bearer token — never the plaintext token.
public struct VirtualFolderServerIdentity: Codable, Equatable, Sendable {
    public var serverID: String
    public var tokenHash: String

    public init(serverID: String, tokenHash: String) {
        self.serverID = serverID
        self.tokenHash = tokenHash
    }

    /// The identity file path beside a config DB directory.
    public static func path(inDirectory directory: String) -> String {
        directory + "/okdisk-vfolder-server.json"
    }

    /// Loads the persisted identity, or nil when absent/unreadable.
    public static func load(inDirectory directory: String) -> VirtualFolderServerIdentity? {
        let path = path(inDirectory: directory)
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else { return nil }
        return try? JSONDecoder().decode(VirtualFolderServerIdentity.self, from: data)
    }

    /// Loads or creates the identity. The server ID is stable across restarts. The bearer token is
    /// taken from `tokenFile` when provided and non-empty; otherwise a fresh 256-bit token is
    /// generated and written to `tokenFile` (or `<directory>/okdisk-vfolder-server.token` when no
    /// token file was requested) with mode 0600 so an operator can distribute it to clients. Only
    /// the token's SHA-256 hash is persisted in the identity document.
    public static func loadOrCreate(inDirectory directory: String, tokenFile: String?) throws -> (identity: VirtualFolderServerIdentity, token: String) {
        let fm = FileManager.default
        try fm.createDirectory(atPath: directory, withIntermediateDirectories: true)
        if let existing = load(inDirectory: directory) {
            // Reuse the persisted identity; if a token file is given and readable, honor it
            // (rotating the hash) so an operator can rotate tokens without deleting the file.
            if let tokenFile, let token = readTokenFile(tokenFile) {
                let hash = okdiskSHA256Hex(token)
                if hash != existing.tokenHash {
                    let updated = VirtualFolderServerIdentity(serverID: existing.serverID, tokenHash: hash)
                    try save(updated, inDirectory: directory)
                    return (updated, token)
                }
                return (existing, token)
            }
            // No plaintext available (only the hash): return the hash identity with an empty token.
            // The server cannot authenticate v2 clients without the token, so it will reject hello
            // with `unauthorized`; the operator must supply --token-file.
            return (existing, "")
        }
        let serverID = okdiskRandomCapability()
        let token: String
        if let tokenFile, let existing = readTokenFile(tokenFile) {
            token = existing
        } else {
            token = okdiskRandomCapability()
        }
        let identity = VirtualFolderServerIdentity(serverID: serverID, tokenHash: okdiskSHA256Hex(token))
        try save(identity, inDirectory: directory)
        // Persist the plaintext token ONLY in the operator-chosen token file (or the default token
        // file), mode 0600 — never in the identity document and never in logs.
        let targetFile = tokenFile ?? (directory + "/okdisk-vfolder-server.token")
        try writeTokenFile(token, to: targetFile)
        return (identity, token)
    }

    public static func save(_ identity: VirtualFolderServerIdentity, inDirectory directory: String) throws {
        let url = URL(fileURLWithPath: path(inDirectory: directory))
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        let data = try encoder.encode(identity)
        let tmp = url.appendingPathExtension("tmp-\(UUID().uuidString)")
        try data.write(to: tmp, options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: tmp.path)
        _ = try FileManager.default.replaceItemAt(url, withItemAt: tmp)
    }

    /// Constant-time comparison of a presented token against the stored SHA-256 hash. Both sides are
    /// hashed first so timing leaks nothing about the token or the stored digest.
    public func verify(token: String) -> Bool {
        okdiskConstantTimeEquals(okdiskSHA256Hex(token), tokenHash)
    }

    private static func readTokenFile(_ path: String) -> String? {
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else { return nil }
        let trimmed = String(decoding: data, as: UTF8.self)
            .trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : trimmed
    }

    private static func writeTokenFile(_ token: String, to path: String) throws {
        let url = URL(fileURLWithPath: path)
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let tmp = url.appendingPathExtension("tmp-\(UUID().uuidString)")
        try Data(token.utf8).write(to: tmp, options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: tmp.path)
        _ = try FileManager.default.replaceItemAt(url, withItemAt: tmp)
    }
}

/// Constant-time equality of two ASCII strings (used for token-hash comparison).
public func okdiskConstantTimeEquals(_ lhs: String, _ rhs: String) -> Bool {
    let a = Array(lhs.utf8)
    let b = Array(rhs.utf8)
    guard a.count == b.count else { return false }
    var diff: UInt8 = 0
    for i in 0..<a.count {
        diff |= a[i] ^ b[i]
    }
    return diff == 0
}

// MARK: - Server info (client-facing)

/// The negotiated server capabilities returned by `hello`, kept by the client and used to build the
/// remote backend (`rpc:<serverID>` cache identity comes from here — never from hostname/IP).
public struct VirtualFolderServerInfo: Codable, Equatable, Sendable {
    public var protocolVersion: Int
    public var serverID: String
    public var capabilities: [String]
    public var maxChunkBytes: Int
    public var readIdleTimeout: TimeInterval
    public var uploadIdleTimeout: TimeInterval
    public var authenticated: Bool

    public init(protocolVersion: Int, serverID: String, capabilities: [String],
                maxChunkBytes: Int, readIdleTimeout: TimeInterval,
                uploadIdleTimeout: TimeInterval, authenticated: Bool) {
        self.protocolVersion = protocolVersion
        self.serverID = serverID
        self.capabilities = capabilities
        self.maxChunkBytes = maxChunkBytes
        self.readIdleTimeout = readIdleTimeout
        self.uploadIdleTimeout = uploadIdleTimeout
        self.authenticated = authenticated
    }

    init(hello: RPCV2HelloResult) {
        self.protocolVersion = hello.protocolVersion
        self.serverID = hello.serverID
        self.capabilities = hello.capabilities
        self.maxChunkBytes = hello.maxChunkBytes
        self.readIdleTimeout = hello.readIdleTimeoutSeconds
        self.uploadIdleTimeout = hello.uploadIdleTimeoutSeconds
        self.authenticated = hello.authenticated
    }
}
