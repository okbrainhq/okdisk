import Foundation
import Network
import os
import Security

// MARK: - T2.2/T2.4 Loopback WebDAV Class 2 gateway

/// The bound gateway endpoint: loopback port, session capability, and mountable root URL.
public struct VirtualFolderDAVEndpoint: Equatable, Sendable {
    public var port: UInt16
    public var capability: String
    public var rootURL: URL

    public init(port: UInt16, capability: String, rootURL: URL) {
        self.port = port
        self.capability = capability
        self.rootURL = rootURL
    }
}

/// Server configuration. The capability is a random 256-bit value by default; tests may pin it.
public struct VirtualFolderDAVServerConfiguration: Sendable {
    public var capability: String?
    public var maxRequestsPerConnection: Int
    public var idleTimeout: TimeInterval

    public init(capability: String? = nil, maxRequestsPerConnection: Int = 100,
                idleTimeout: TimeInterval = 30) {
        self.capability = capability
        self.maxRequestsPerConnection = maxRequestsPerConnection
        self.idleTimeout = idleTimeout
    }
}

/// A loopback-only WebDAV gateway in front of a `VirtualFolderAccessBackend`.
///
/// - Binds an `NWListener` to `127.0.0.1` only (never wildcard/LAN).
/// - The only exported root is `/dav/v1/<256-bit-capability>/`; no HTTP auth on loopback.
/// - Read methods (PROPFIND/HEAD/GET) plus the full Class 2 writable set with real lock
///   enforcement (T2.4). Every mutation ends in the backend (which ends in `VirtualFolderManager`).
public actor VirtualFolderDAVServer {
    public let folder: String
    private let backend: any VirtualFolderAccessBackend
    private let configuration: VirtualFolderDAVServerConfiguration
    private let cache: VirtualFolderReadCache?
    private let lockBackend: any VirtualFolderLockBackend
    private let listenerQueue = DispatchQueue(label: "okdisk.dav.listener")
    private var listener: NWListener?
    private var connections: [UUID: DAVConnection] = [:]
    private var backendID = ""
    private var capability = ""
    /// Observability hook invoked for every completed DAV request: `(method, relativePath)`.
    private let onRequest: (@Sendable (String, String) -> Void)?
    public private(set) var endpoint: VirtualFolderDAVEndpoint?

    public init(folder: String, backend: any VirtualFolderAccessBackend,
                configuration: VirtualFolderDAVServerConfiguration = .init(),
                cache: VirtualFolderReadCache? = nil,
                lockBackend: any VirtualFolderLockBackend,
                onRequest: (@Sendable (String, String) -> Void)? = nil) {
        self.folder = folder
        self.backend = backend
        self.configuration = configuration
        self.cache = cache
        self.lockBackend = lockBackend
        self.onRequest = onRequest
    }

    /// Starts listening on 127.0.0.1 and returns the bound endpoint. Throws if binding fails.
    public func start() async throws -> VirtualFolderDAVEndpoint {
        if let endpoint { return endpoint }
        backendID = await backend.backendID
        capability = configuration.capability ?? okdiskRandomCapability()

        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = NWEndpoint.hostPort(
            host: .ipv4(IPv4Address("127.0.0.1")!), port: .any
        )
        let listener = try NWListener(using: parameters, on: .any)
        self.listener = listener
        listener.newConnectionHandler = { [weak self] connection in
            Task { await self?.accept(connection) }
        }

        let port = try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<UInt16, Error>) in
            let resumed = OSAllocatedUnfairLock<Bool>(initialState: false)
            listener.stateUpdateHandler = { state in
                switch state {
                case .ready:
                    let bound = listener.port?.rawValue ?? 0
                    if resumed.withLock({ if $0 { return false } else { $0 = true; return true } }) {
                        continuation.resume(returning: bound)
                    }
                case let .failed(error):
                    if resumed.withLock({ if $0 { return false } else { $0 = true; return true } }) {
                        continuation.resume(throwing: error)
                    }
                default:
                    break
                }
            }
            listener.start(queue: listenerQueue)
        }

        let endpoint = VirtualFolderDAVEndpoint(
            port: port,
            capability: capability,
            rootURL: URL(string: "http://127.0.0.1:\(port)/dav/v1/\(capability)/")!
        )
        self.endpoint = endpoint
        return endpoint
    }

    /// Stops listening and cancels every connection. In-flight reads/uploads are aborted by the
    /// connections' cleanup paths.
    public func stop() async {
        listener?.cancel()
        listener = nil
        let active = connections.values
        connections = [:]
        for connection in active { connection.cancel() }
        endpoint = nil
    }

    private func accept(_ connection: NWConnection) {
        let id = UUID()
        let davConnection = DAVConnection(
            connection: connection,
            folder: folder,
            backend: backend,
            cache: cache,
            lockBackend: lockBackend,
            capability: capability,
            backendID: backendID,
            config: configuration,
            onRequest: onRequest,
            onClose: { [weak self] in
                Task { await self?.forget(id) }
            }
        )
        connections[id] = davConnection
        davConnection.start()
    }

    private func forget(_ id: UUID) {
        connections.removeValue(forKey: id)
    }
}

/// Generates a 256-bit URL-safe session capability.
func okdiskRandomCapability() -> String {
    var bytes = [UInt8](repeating: 0, count: 32)
    if SecRandomCopyBytes(kSecRandomDefault, bytes.count, &bytes) != errSecSuccess {
        for i in 0..<bytes.count { bytes[i] = UInt8.random(in: 0...255) }
    }
    return Data(bytes).base64EncodedString()
        .replacingOccurrences(of: "+", with: "-")
        .replacingOccurrences(of: "/", with: "_")
        .replacingOccurrences(of: "=", with: "")
}

// MARK: - Path decoding (each URL path segment is decoded exactly once)

enum DAVPathDecodeOutcome: Equatable {
    case matched(String)   // decoded relative path ("" = mount root)
    case notOurRoot        // different capability / not under /dav/v1/<cap>/
}

func okdiskDecodeDAVPath(_ rawTarget: String, capability: String) throws -> DAVPathDecodeOutcome {
    var target = rawTarget
    if let q = target.firstIndex(of: "?") { target = String(target[target.startIndex..<q]) }
    if let f = target.firstIndex(of: "#") { target = String(target[target.startIndex..<f]) }
    guard target.hasPrefix("/") else {
        throw DAVError.badRequest("request target must be an absolute path")
    }
    let segments = target.split(separator: "/", omittingEmptySubsequences: false).map(String.init)
    guard segments.first == "" else { throw DAVError.badRequest("malformed request target") }
    let rest = Array(segments.dropFirst())
    guard rest.count >= 2, rest[0] == "dav", rest[1] == "v1" else { return .notOurRoot }
    guard rest.count >= 3, rest[2] == capability else { return .notOurRoot }
    let pathSegments = rest.dropFirst(3)
    var decoded: [String] = []
    for (index, segment) in pathSegments.enumerated() {
        if segment.isEmpty {
            if index == pathSegments.count - 1 { continue } // trailing slash on a collection
            throw DAVError.badRequest("empty path segment")
        }
        decoded.append(try okdiskDecodeDAVSegment(segment))
    }
    return .matched(decoded.joined(separator: "/"))
}

func okdiskDecodeDAVSegment(_ raw: String) throws -> String {
    guard !raw.contains("\\"), !raw.contains("\u{0}") else {
        throw DAVError.badRequest("unsafe path segment")
    }
    guard let decoded = raw.removingPercentEncoding else {
        throw DAVError.badRequest("malformed percent encoding")
    }
    guard !decoded.isEmpty, decoded != ".", decoded != "..",
          !decoded.contains("/"), !decoded.contains("\\"), !decoded.contains("\u{0}") else {
        throw DAVError.badRequest("unsafe path segment")
    }
    return decoded
}

// MARK: - Server-level errors

enum DAVError: Error {
    case badRequest(String)
    case notFound(String)
    case conflict(String)
    case forbidden(String)
    case methodNotAllowed(String)
    case preconditionFailed(String)
    case locked(String)
    case unsupportedMediaType(String)
    case badGateway(String)
    case insufficientStorage(String)
    /// PROPFIND Depth: infinity (rejected with DAV:propfind-finite-depth).
    case depthInfinity
}

// MARK: - Per-connection handler

private struct DAVResponse {
    var status: Int
    var reason: String
    var headers: [HTTPHeaderField] = []
    var body: Data?
    var bodyChunks: AsyncStream<Data>?
    var closeAfter = false
}

private final class DAVRequestContext {
    let head: HTTPRequestHead
    var relativePath = ""
    var bodyData = Data()
    var uploadHandle: VirtualUploadHandle?
    var uploadOffset: UInt64 = 0
    var existedBefore = false
    var keepAlive = true

    var isRoot: Bool { relativePath.isEmpty }

    init(head: HTTPRequestHead) {
        self.head = head
    }

    func header(_ name: String) -> String? { head.header(name) }
}

private final class DAVConnection: @unchecked Sendable {
    private let connection: NWConnection
    private let queue: DispatchQueue
    private let folder: String
    private let backend: any VirtualFolderAccessBackend
    private let cache: VirtualFolderReadCache?
    private let lockBackend: any VirtualFolderLockBackend
    private let capability: String
    private let backendID: String
    private let config: VirtualFolderDAVServerConfiguration
    private let onRequest: (@Sendable (String, String) -> Void)?
    private let onClose: () -> Void

    private var parser = HTTPRequestParser()
    private var ctx: DAVRequestContext?
    private var requestCount = 0
    private var idleWorkItem: DispatchWorkItem?
    private var runTask: Task<Void, Never>?

    init(connection: NWConnection, folder: String, backend: any VirtualFolderAccessBackend,
         cache: VirtualFolderReadCache?, lockBackend: any VirtualFolderLockBackend,
         capability: String, backendID: String, config: VirtualFolderDAVServerConfiguration,
         onRequest: (@Sendable (String, String) -> Void)?, onClose: @escaping () -> Void) {
        self.connection = connection
        self.folder = folder
        self.backend = backend
        self.cache = cache
        self.lockBackend = lockBackend
        self.capability = capability
        self.backendID = backendID
        self.config = config
        self.onRequest = onRequest
        self.onClose = onClose
        self.queue = DispatchQueue(label: "okdisk.dav.conn-\(UUID().uuidString)")
    }

    func start() {
        connection.start(queue: queue)
        runTask = Task { await self.runLoop() }
    }

    func cancel() {
        connection.cancel()
    }

    private let allowList = "OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, LOCK, UNLOCK, PROPPATCH"

    // MARK: Receive loop

    private func runLoop() async {
        while true {
            armIdleTimer(seconds: parser.idleTimeout)
            let chunk = await receiveOnce()
            disarmIdleTimer()
            guard let chunk, !chunk.isEmpty else { break }
            do {
                let events = try parser.feed(chunk)
                var close = false
                for event in events {
                    if !(await handle(event)) {
                        close = true
                        break
                    }
                }
                if close { break }
            } catch let error as HTTPParseError {
                await sendParseErrorAndClose(error)
                break
            } catch {
                break
            }
        }
        await cleanupAndClose()
    }

    private func receiveOnce() async -> Data? {
        await withCheckedContinuation { continuation in
            connection.receive(minimumIncompleteLength: 1, maximumLength: 64 * 1024) { data, _, isComplete, error in
                if error != nil {
                    continuation.resume(returning: nil)
                } else if isComplete, data == nil || data!.isEmpty {
                    continuation.resume(returning: nil)
                } else {
                    continuation.resume(returning: data)
                }
            }
        }
    }

    private func armIdleTimer(seconds: TimeInterval) {
        let work = DispatchWorkItem { [weak self] in
            self?.connection.cancel()
        }
        idleWorkItem = work
        queue.asyncAfter(deadline: .now() + seconds, execute: work)
    }

    private func disarmIdleTimer() {
        idleWorkItem?.cancel()
        idleWorkItem = nil
    }

    private func cleanupAndClose() async {
        if let handle = ctx?.uploadHandle {
            await backend.abortUpload(handle)
            ctx?.uploadHandle = nil
        }
        connection.cancel()
        onClose()
    }

    // MARK: Event handling

    private func handle(_ event: HTTPParserEvent) async -> Bool {
        switch event {
        case .requestHead(let head, let framing):
            let context = DAVRequestContext(head: head)
            if head.isHTTP11 {
                context.keepAlive = !head.connectionTokens.contains("close")
            } else {
                context.keepAlive = head.connectionTokens.contains("keep-alive")
            }
            if head.method == "OPTIONS" && head.target == "*" {
                // Server-wide OPTIONS.
            } else {
                do {
                    let outcome = try okdiskDecodeDAVPath(head.target, capability: capability)
                    switch outcome {
                    case .matched(let path):
                        context.relativePath = path
                    case .notOurRoot:
                        let response = davErrorResponse(.notFound("resource not found"))
                        await sendResponse(response)
                        return false
                    }
                } catch {
                    let response = davErrorResponse(error as? DAVError ?? .badRequest("bad request"))
                    await sendResponse(response)
                    return false
                }
            }
            ctx = context

            if head.method == "PUT" {
                do {
                    if let md = try? await backend.metadata(folder: folder, path: context.isRoot ? nil : context.relativePath) {
                        context.existedBefore = true
                        _ = md
                    }
                    if let im = head.header("If-Match"),
                       im.trimmingCharacters(in: .whitespaces) == "*", !context.existedBefore {
                        throw VirtualFolderAccessError.preconditionFailed("If-Match: * on a missing resource")
                    }
                    let condition = putCondition(context)
                    let expectedSize: UInt64?
                    if case .contentLength(let n) = framing { expectedSize = n } else { expectedSize = nil }
                    let handle = try await backend.beginUpload(
                        folder: folder, path: context.relativePath,
                        condition: condition, expectedSize: expectedSize
                    )
                    context.uploadHandle = handle
                } catch {
                    let response = errorResponse(error)
                    await sendResponse(response)
                    return false
                }
            } else if head.method == "MKCOL", framing != .none {
                // RFC 4918 §9.3.1: a MKCOL request body is unsupported.
                let response = davErrorResponse(.unsupportedMediaType("MKCOL request bodies are not supported"))
                await sendResponse(response)
                return false
            }

            if head.expectContinue {
                let shouldContinue: Bool
                if head.method == "PUT" {
                    shouldContinue = ctx?.uploadHandle != nil
                } else {
                    shouldContinue = true
                }
                if shouldContinue { await send100Continue() }
            }
            return true

        case .body(let data):
            guard let context = ctx else { return true }
            if context.head.method == "PUT" {
                guard let handle = context.uploadHandle else { return true }
                do {
                    try await backend.appendUpload(handle, offset: context.uploadOffset, data: data)
                    context.uploadOffset += UInt64(data.count)
                } catch {
                    let response = errorResponse(error)
                    await sendResponse(response)
                    return false
                }
            } else if context.head.method == "PROPFIND" || context.head.method == "PROPPATCH"
                        || context.head.method == "LOCK" {
                context.bodyData.append(data)
                if context.bodyData.count > 1024 * 1024 {
                    let response = davErrorResponse(.badRequest("request body too large"))
                    await sendResponse(response)
                    return false
                }
            }
            return true

        case .endRequest:
            guard let context = ctx else { return true }
            let response = await dispatch(context)
            await sendResponse(response)
            requestCount += 1
            let closeAfter = response.closeAfter || !context.keepAlive
                || requestCount >= config.maxRequestsPerConnection
            ctx = nil
            return !closeAfter
        }
    }

    // MARK: Sending

    private func send(_ data: Data) async {
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
            connection.send(content: data, completion: .contentProcessed { _ in
                continuation.resume()
            })
        }
    }

    private func send100Continue() async {
        await send(okdiskSerializeResponseHead(HTTPResponseHead(status: 100, reason: "Continue")))
    }

    private func sendParseErrorAndClose(_ error: HTTPParseError) async {
        let status: Int
        switch error {
        case .requestLineTooLong: status = 414
        case .headersTooLarge, .tooManyHeaders: status = 431
        default: status = 400
        }
        await sendResponse(DAVResponse(status: status, reason: okdiskStatusReason(status), closeAfter: true))
    }

    private func sendResponse(_ response: DAVResponse) async {
        var headers = response.headers
        if response.bodyChunks == nil && response.body == nil
            && response.status >= 200 && response.status != 204 && response.status != 304,
           !headers.contains(where: { $0.name.lowercased() == "content-length" }) {
            headers.append(HTTPHeaderField(name: "Content-Length", value: "0"))
        }
        if response.closeAfter {
            headers.append(HTTPHeaderField(name: "Connection", value: "close"))
        }
        let headData = okdiskSerializeResponseHead(
            HTTPResponseHead(status: response.status, reason: response.reason, headers: headers)
        )
        if let chunks = response.bodyChunks {
            await send(headData)
            // `bodyChunks` is a non-throwing `AsyncStream`, so a `try`/catch around this loop would
            // be dead code: stream iteration cannot throw and the catch could never fire.
            for await chunk in chunks {
                if !chunk.isEmpty { await send(chunk) }
            }
        } else {
            var data = headData
            if let body = response.body { data.append(body) }
            await send(data)
        }
        if response.closeAfter { connection.cancel() }
    }

    // MARK: Dispatch

    private func dispatch(_ context: DAVRequestContext) async -> DAVResponse {
        onRequest?(context.head.method, context.relativePath)
        do {
            // A present-but-malformed DAV If header is a hard 400 (never silently treated as no
            // tokens, which would bypass lock enforcement).
            if ["PUT", "MKCOL", "DELETE", "MOVE", "COPY", "LOCK", "UNLOCK", "PROPPATCH"]
                .contains(context.head.method),
               let ifValue = context.header("If"),
               okdiskParseDAVIf(ifValue) == nil {
                throw DAVError.badRequest("malformed If header")
            }
            switch context.head.method {
            case "OPTIONS":
                return DAVResponse(status: 200, reason: okdiskStatusReason(200), headers: [
                    HTTPHeaderField(name: "DAV", value: "1, 2"),
                    HTTPHeaderField(name: "MS-Author-Via", value: "DAV"),
                    HTTPHeaderField(name: "Allow", value: allowList),
                ])
            case "PROPFIND": return try await propfind(context)
            case "HEAD": return try await headOrGet(context, isHead: true)
            case "GET": return try await headOrGet(context, isHead: false)
            case "PUT": return try await put(context)
            case "MKCOL": return try await mkcol(context)
            case "DELETE": return try await delete(context)
            case "MOVE": return try await move(context)
            case "COPY": return try await copy(context)
            case "LOCK": return try await lock(context)
            case "UNLOCK": return try await unlock(context)
            case "PROPPATCH": return try await proppatch(context)
            default:
                return DAVResponse(status: 501, reason: okdiskStatusReason(501),
                                   headers: [HTTPHeaderField(name: "Allow", value: allowList)])
            }
        } catch let error as VirtualFolderAccessError {
            return errorResponse(error)
        } catch let error as DAVError {
            return davErrorResponse(error)
        } catch {
            return DAVResponse(status: 500, reason: okdiskStatusReason(500))
        }
    }

    // MARK: Error mapping

    private func errorResponse(_ error: Error) -> DAVResponse {
        if let dav = error as? DAVError { return davErrorResponse(dav) }
        if let access = error as? VirtualFolderAccessError {
            let status: Int
            switch access {
            case .invalidPath: status = 400
            case .notFound: status = 404
            case .alreadyExists: status = 412
            case .notDirectory: status = 409
            case .isDirectory: status = 405
            case .unsupportedNode: status = 403
            case .preconditionFailed: status = 412
            case .staleRead: status = 500
            case .invalidHandle: status = 500
            case .locked: status = 423
            case .primaryUnavailable: status = 503
            case .quotaExceeded: status = 507
            case .partialCommit: status = 500
            }
            return DAVResponse(status: status, reason: okdiskStatusReason(status))
        }
        return DAVResponse(status: 500, reason: okdiskStatusReason(500))
    }

    private func davErrorResponse(_ error: DAVError) -> DAVResponse {
        switch error {
        case .badRequest:
            return DAVResponse(status: 400, reason: okdiskStatusReason(400))
        case .notFound:
            return DAVResponse(status: 404, reason: okdiskStatusReason(404))
        case .conflict:
            return DAVResponse(status: 409, reason: okdiskStatusReason(409))
        case .forbidden:
            return DAVResponse(status: 403, reason: okdiskStatusReason(403))
        case .methodNotAllowed:
            return DAVResponse(status: 405, reason: okdiskStatusReason(405),
                               headers: [HTTPHeaderField(name: "Allow", value: allowList)])
        case .preconditionFailed:
            return DAVResponse(status: 412, reason: okdiskStatusReason(412))
        case .locked:
            return DAVResponse(status: 423, reason: okdiskStatusReason(423))
        case .unsupportedMediaType:
            return DAVResponse(status: 415, reason: okdiskStatusReason(415))
        case .badGateway:
            return DAVResponse(status: 502, reason: okdiskStatusReason(502))
        case .insufficientStorage:
            return DAVResponse(status: 507, reason: okdiskStatusReason(507))
        case .depthInfinity:
            let body = okdiskBuildDAVErrorXML("propfind-finite-depth")
            return DAVResponse(status: 403, reason: okdiskStatusReason(403), headers: [
                HTTPHeaderField(name: "Content-Type", value: "application/xml; charset=utf-8"),
                HTTPHeaderField(name: "Content-Length", value: String(body.count)),
            ], body: body)
        }
    }

    // MARK: Shared helpers

    private func parentPath(of path: String) -> String? {
        guard let index = path.lastIndex(of: "/") else {
            return path.isEmpty ? nil : ""
        }
        return String(path[path.startIndex..<index])
    }

    private func invalidate(path: String, recursive: Bool) async {
        await cache?.invalidate(folder: folder, path: path, recursive: recursive)
        if let parent = parentPath(of: path) {
            await cache?.invalidateParentListing(folder: folder, path: parent)
        }
    }

    private func currentETag(_ path: String) async throws -> String? {
        let md = try await backend.metadata(folder: folder, path: path)
        return md.etag
    }

    private func presentedTokens(from context: DAVRequestContext) -> Set<String> {
        guard let value = context.header("If") else { return [] }
        return okdiskParseDAVIf(value)?.allTokens ?? []
    }

    /// Evaluates DAV `If` header ETag/`Not` conditions (lock tokens are enforced separately via
    /// `validate`). Throws 412 when an applicable list fails.
    private func evaluateDAVIf(_ context: DAVRequestContext, paths: [String],
                               resourceExists: Bool, resourceETag: String?) async throws {
        guard let value = context.header("If") else { return }
        guard let parsed = okdiskParseDAVIf(value) else {
            throw DAVError.badRequest("malformed If header")
        }
        // A token condition is true when the token is a live lock covering the request/destination
        // resource (exact or ancestor depth-infinity).
        var tokenCoverage: [String: Bool] = [:]
        for list in parsed.lists {
            for group in list.groups {
                for condition in group {
                    let token: String
                    switch condition {
                    case .lockToken(let t), .notLockToken(let t): token = t
                    case .etag, .notETag: continue
                    }
                    if tokenCoverage[token] == nil {
                        var covered = false
                        for path in paths where await lockBackend.covers(folder: folder, token: token, path: path) {
                            covered = true
                            break
                        }
                        tokenCoverage[token] = covered
                    }
                }
            }
        }
        for list in parsed.lists {
            if let tag = list.resourceTag {
                guard tag == context.relativePath || paths.contains(tag) else { continue }
            }
            var listTrue = true
            for group in list.groups {
                var groupTrue = false
                for condition in group {
                    let base: Bool
                    switch condition {
                    case .lockToken(let token):
                        base = tokenCoverage[token] ?? false
                    case .notLockToken(let token):
                        base = !(tokenCoverage[token] ?? false)
                    case .etag(let tag):
                        base = resourceExists && okdiskWeakETagEquals(tag, resourceETag)
                    case .notETag(let tag):
                        base = !(resourceExists && okdiskWeakETagEquals(tag, resourceETag))
                    }
                    groupTrue = groupTrue || base
                }
                listTrue = listTrue && groupTrue
            }
            if !listTrue {
                throw VirtualFolderAccessError.preconditionFailed("DAV If condition failed")
            }
        }
    }

    private func putCondition(_ context: DAVRequestContext) -> VirtualWriteCondition {
        if let inm = context.header("If-None-Match"),
           inm.trimmingCharacters(in: .whitespaces) == "*" {
            return .mustNotExist
        }
        if let im = context.header("If-Match"),
           let tags = okdiskParseETagList(im),
           let first = tags.first(where: { !$0.isWeak && $0.value != "*" }) {
            return .ifMatch(etag: first.value)
        }
        return .none
    }

    private func parseDestination(_ context: DAVRequestContext) throws -> String {
        guard let value = context.header("Destination") else {
            throw DAVError.badRequest("Destination header is required")
        }
        var pathText: String
        if value.hasPrefix("http://") || value.hasPrefix("https://") {
            guard let url = URL(string: value) else {
                throw DAVError.badRequest("malformed Destination header")
            }
            pathText = url.path
        } else if value.hasPrefix("/") {
            pathText = value
        } else {
            throw DAVError.badRequest("malformed Destination header")
        }
        let outcome = try okdiskDecodeDAVPath(pathText, capability: capability)
        switch outcome {
        case .matched(let path): return path
        case .notOurRoot: throw DAVError.badGateway("Destination is not on this server")
        }
    }

    private func parseOverwrite(_ context: DAVRequestContext) throws -> Bool {
        guard let value = context.header("Overwrite") else { return true }
        switch value.trimmingCharacters(in: .whitespaces).lowercased() {
        case "t": return true
        case "f": return false
        default: throw DAVError.badRequest("invalid Overwrite header")
        }
    }

    /// Depth for PROPFIND: nil = infinity.
    private func parsePropfindDepth(_ context: DAVRequestContext) throws -> Int? {
        guard let value = context.header("Depth") else { return nil }
        switch value.trimmingCharacters(in: .whitespaces).lowercased() {
        case "0": return 0
        case "1": return 1
        case "infinity": return nil
        default: throw DAVError.badRequest("invalid Depth header")
        }
    }

    // MARK: OPTIONS

    // handled inline in dispatch

    // MARK: PROPFIND

    private func propfind(_ context: DAVRequestContext) async throws -> DAVResponse {
        let depth = try parsePropfindDepth(context)
        guard depth != nil else { throw DAVError.depthInfinity }
        let mode = try okdiskParsePropfindBody(context.bodyData)
        let path = context.isRoot ? nil : context.relativePath
        let md = try await backend.metadata(folder: folder, path: path)
        var responses: [DAVPropfindResponse] = []
        let isCollection = md.kind == .directory
        responses.append(try await buildPropfindResponse(
            md: md, mode: mode, isCollection: isCollection,
            href: okdiskDAVHref(capability: capability, relativePath: context.relativePath, isCollection: isCollection),
            isRoot: context.isRoot
        ))
        if isCollection && depth == 1 {
            let children = try await backend.listDirectory(folder: folder, path: path)
            for child in children {
                let childIsCollection = child.kind == .directory
                responses.append(try await buildPropfindResponse(
                    md: child, mode: mode, isCollection: childIsCollection,
                    href: okdiskDAVHref(capability: capability, relativePath: child.relativePath, isCollection: childIsCollection),
                    isRoot: false
                ))
            }
        }
        let body = okdiskBuildMultistatus(responses)
        return DAVResponse(status: 207, reason: okdiskStatusReason(207), headers: [
            HTTPHeaderField(name: "DAV", value: "1, 2"),
            HTTPHeaderField(name: "Content-Type", value: "application/xml; charset=utf-8"),
            HTTPHeaderField(name: "Content-Length", value: String(body.count)),
        ], body: body)
    }

    private func buildPropfindResponse(md: VirtualFileMetadata, mode: VirtualFolderPropfindMode,
                                       isCollection: Bool, href: String,
                                       isRoot: Bool) async throws -> DAVPropfindResponse {
        let displayName = isRoot ? folder
            : (md.relativePath.split(separator: "/").last.map(String.init) ?? md.relativePath)
        let lastModified = okdiskHTTPDate(Date(timeIntervalSince1970: Double(md.modifiedAtNanoseconds) / 1_000_000_000))
        let etag = "\"" + md.etag + "\""
        let leases = await lockBackend.discover(folder: folder, path: md.relativePath)
        let lockDiscovery = okdiskLockDiscoveryXML(leases: leases, href: href)

        func value(for name: String) -> String? {
            switch name {
            case "displayname": return displayName
            case "resourcetype": return isCollection ? "<D:collection/>" : ""
            case "getcontentlength": return isCollection ? nil : String(md.size)
            case "getcontenttype": return isCollection ? "httpd/unix-directory" : "application/octet-stream"
            case "getlastmodified": return lastModified
            case "creationdate":
                guard let created = md.createdAtNanoseconds else { return nil }
                let date = Date(timeIntervalSince1970: Double(created) / 1_000_000_000)
                let formatter = DateFormatter()
                formatter.locale = Locale(identifier: "en_US_POSIX")
                formatter.timeZone = TimeZone(secondsFromGMT: 0)
                formatter.dateFormat = "yyyy-MM-dd'T'HH:mm:ss'Z'"
                return formatter.string(from: date)
            case "getetag": return etag
            case "supportedlock": return okdiskSupportedLockXML()
            case "lockdiscovery": return lockDiscovery
            default: return nil
            }
        }

        switch mode {
        case .propname:
            let names = ["displayname", "resourcetype", "getcontentlength", "getcontenttype",
                         "getlastmodified", "creationdate", "getetag", "supportedlock", "lockdiscovery"]
            let props = names.map { DAVPropfindProperty(namespace: DAVPropertyName.dav, name: $0, valueXML: "") }
            return DAVPropfindResponse(href: href, propstats: [DAVPropfindPropstat(status: 200, properties: props)])
        case .allprop:
            let names = ["displayname", "resourcetype", "getcontentlength", "getcontenttype",
                         "getlastmodified", "creationdate", "getetag", "supportedlock", "lockdiscovery"]
            let props = names.compactMap { name -> DAVPropfindProperty? in
                guard let v = value(for: name) else { return nil }
                return DAVPropfindProperty(namespace: DAVPropertyName.dav, name: name, valueXML: v)
            }
            return DAVPropfindResponse(href: href, propstats: [DAVPropfindPropstat(status: 200, properties: props)])
        case .named(let names):
            var found: [DAVPropfindProperty] = []
            var missing: [DAVPropfindProperty] = []
            for name in names {
                if name.namespace == DAVPropertyName.dav, let v = value(for: name.name) {
                    found.append(DAVPropfindProperty(namespace: name.namespace, name: name.name, valueXML: v))
                } else {
                    missing.append(DAVPropfindProperty(namespace: name.namespace, name: name.name, valueXML: ""))
                }
            }
            var propstats: [DAVPropfindPropstat] = []
            if !found.isEmpty { propstats.append(DAVPropfindPropstat(status: 200, properties: found)) }
            if !missing.isEmpty { propstats.append(DAVPropfindPropstat(status: 404, properties: missing)) }
            return DAVPropfindResponse(href: href, propstats: propstats)
        }
    }

    // MARK: HEAD / GET

    private func headOrGet(_ context: DAVRequestContext, isHead: Bool) async throws -> DAVResponse {
        guard !context.isRoot else {
            return DAVResponse(status: 405, reason: okdiskStatusReason(405),
                               headers: [HTTPHeaderField(name: "Allow", value: allowList)])
        }
        let md = try await backend.metadata(folder: folder, path: context.relativePath)
        switch md.kind {
        case .directory:
            return DAVResponse(status: 405, reason: okdiskStatusReason(405),
                               headers: [HTTPHeaderField(name: "Allow", value: allowList)])
        case .symlink:
            throw VirtualFolderAccessError.unsupportedNode("Symlink reads are unsupported")
        case .regularFile:
            break
        }

        if let inm = context.header("If-None-Match") {
            guard let tags = okdiskParseETagList(inm) else {
                throw DAVError.badRequest("malformed If-None-Match header")
            }
            if okdiskETagMatches(tags, resourceExists: true, resourceETag: md.etag, strong: false) {
                return DAVResponse(status: 304, reason: okdiskStatusReason(304), headers: [
                    HTTPHeaderField(name: "ETag", value: "\"\(md.etag)\""),
                    HTTPHeaderField(name: "Last-Modified", value: okdiskHTTPDate(Date(timeIntervalSince1970: Double(md.modifiedAtNanoseconds) / 1_000_000_000))),
                ])
            }
        }
        if let im = context.header("If-Match") {
            guard let tags = okdiskParseETagList(im) else {
                throw DAVError.badRequest("malformed If-Match header")
            }
            if !okdiskETagMatches(tags, resourceExists: true, resourceETag: md.etag, strong: true) {
                throw VirtualFolderAccessError.preconditionFailed("If-Match precondition failed")
            }
        }

        let size = UInt64(max(0, md.size))
        var start: UInt64 = 0
        var length: UInt64 = size
        var status = 200
        var extraHeaders: [HTTPHeaderField] = []
        switch okdiskParseRange(context.header("Range"), fileSize: size) {
        case .none:
            break
        case .single(let range):
            status = 206
            start = range.start
            length = range.length
            extraHeaders.append(HTTPHeaderField(name: "Content-Range", value: "bytes \(range.start)-\(range.end)/\(size)"))
        case .unsatisfiable, .unsupported:
            return DAVResponse(status: 416, reason: okdiskStatusReason(416), headers: [
                HTTPHeaderField(name: "Content-Range", value: "bytes */\(size)"),
            ])
        }

        var headers: [HTTPHeaderField] = [
            HTTPHeaderField(name: "ETag", value: "\"\(md.etag)\""),
            HTTPHeaderField(name: "Last-Modified", value: okdiskHTTPDate(Date(timeIntervalSince1970: Double(md.modifiedAtNanoseconds) / 1_000_000_000))),
            HTTPHeaderField(name: "Accept-Ranges", value: "bytes"),
            HTTPHeaderField(name: "Content-Length", value: String(length)),
        ]
        headers.append(contentsOf: extraHeaders)
        if isHead {
            return DAVResponse(status: status, reason: okdiskStatusReason(status), headers: headers)
        }
        let handle = try await backend.openRead(folder: folder, path: context.relativePath)
        let chunks = makeReadChunks(handle: handle, offset: start, length: length)
        return DAVResponse(status: status, reason: okdiskStatusReason(status), headers: headers, bodyChunks: chunks)
    }

    private func makeReadChunks(handle: VirtualReadHandle, offset: UInt64, length: UInt64) -> AsyncStream<Data> {
        let readBackend = backend
        return AsyncStream { continuation in
            let task = Task {
                var position = offset
                var remaining = length
                do {
                    while remaining > 0 {
                        let piece = Int(min(1_048_576, remaining))
                        let data: Data
                        if let cache {
                            do {
                                data = try await cache.read(
                                    folder: folder, backendID: backendID, handle: handle,
                                    offset: position, length: piece
                                ) { readOffset, readLength in
                                    try await readBackend.read(handle, offset: readOffset, length: readLength)
                                }
                            } catch {
                                // Cache maintenance failure degrades to a direct read.
                                data = try await readBackend.read(handle, offset: position, length: piece).data
                            }
                        } else {
                            data = try await readBackend.read(handle, offset: position, length: piece).data
                        }
                        if data.isEmpty { break }
                        continuation.yield(data)
                        position += UInt64(data.count)
                        remaining -= UInt64(data.count)
                    }
                    await backend.closeRead(handle)
                    continuation.finish()
                } catch {
                    await backend.closeRead(handle)
                    continuation.finish()
                }
            }
            continuation.onTermination = { _ in task.cancel() }
        }
    }

    // MARK: PUT

    private func put(_ context: DAVRequestContext) async throws -> DAVResponse {
        guard let handle = context.uploadHandle else {
            throw DAVError.badRequest("PUT without an upload session")
        }
        let presented = presentedTokens(from: context)
        try await lockBackend.validate(folder: folder, paths: [context.relativePath], presentedTokens: presented)
        let etag = context.existedBefore ? (try? await currentETag(context.relativePath)) : nil
        try await evaluateDAVIf(context, paths: [context.relativePath],
                                resourceExists: context.existedBefore, resourceETag: etag)
        do {
            let commit = try await backend.commitUpload(handle)
            context.uploadHandle = nil
            await invalidate(path: context.relativePath, recursive: false)
            let status = context.existedBefore ? 204 : 201
            return DAVResponse(status: status, reason: okdiskStatusReason(status), headers: [
                HTTPHeaderField(name: "ETag", value: "\"\(commit.metadata.etag)\""),
            ])
        } catch {
            await backend.abortUpload(handle)
            context.uploadHandle = nil
            throw error
        }
    }

    // MARK: MKCOL

    private func mkcol(_ context: DAVRequestContext) async throws -> DAVResponse {
        guard context.bodyData.isEmpty else {
            throw DAVError.unsupportedMediaType("MKCOL request bodies are not supported")
        }
        let presented = presentedTokens(from: context)
        try await lockBackend.validate(folder: folder, paths: [context.relativePath], presentedTokens: presented)
        try await evaluateDAVIf(context, paths: [context.relativePath], resourceExists: false, resourceETag: nil)
        do {
            try await backend.mkdir(folder: folder, path: context.relativePath)
            await invalidate(path: context.relativePath, recursive: false)
            return DAVResponse(status: 201, reason: okdiskStatusReason(201))
        } catch VirtualFolderAccessError.alreadyExists {
            throw DAVError.methodNotAllowed("MKCOL on an existing resource")
        } catch VirtualFolderAccessError.notFound {
            throw DAVError.conflict("MKCOL parent does not exist")
        } catch VirtualFolderAccessError.notDirectory {
            throw DAVError.conflict("MKCOL parent is not a directory")
        }
    }

    // MARK: DELETE

    private func delete(_ context: DAVRequestContext) async throws -> DAVResponse {
        guard !context.isRoot else { throw DAVError.forbidden("cannot DELETE the mount root") }
        let presented = presentedTokens(from: context)
        try await lockBackend.validate(folder: folder, paths: [context.relativePath], presentedTokens: presented)
        let etag = try? await currentETag(context.relativePath)
        try await evaluateDAVIf(context, paths: [context.relativePath],
                                resourceExists: etag != nil, resourceETag: etag)
        let leases = await lockBackend.discover(folder: folder, path: context.relativePath)
        // A lock-null resource has no on-disk node: DELETE removes the lock and returns 204. Once a
        // PUT/MKCOL has transformed the lock-null resource into a real node, the normal delete path
        // runs (and the lock is released afterwards).
        let exists: Bool
        do {
            _ = try await backend.metadata(folder: folder, path: context.relativePath)
            exists = true
        } catch VirtualFolderAccessError.notFound {
            exists = false
        }
        if !exists {
            let lockNullLeases = leases.filter { $0.lockNull }
            guard !lockNullLeases.isEmpty else {
                throw VirtualFolderAccessError.notFound(context.relativePath)
            }
            for lease in lockNullLeases {
                _ = try? await lockBackend.release(token: lease.token)
            }
            await invalidate(path: context.relativePath, recursive: true)
            return DAVResponse(status: 204, reason: okdiskStatusReason(204))
        }
        // Pre-stat for DAV 404 semantics.
        try await backend.delete(folder: folder, path: context.relativePath, condition: .none)
        for lease in leases { _ = try? await lockBackend.release(token: lease.token) }
        await invalidate(path: context.relativePath, recursive: true)
        return DAVResponse(status: 204, reason: okdiskStatusReason(204))
    }

    // MARK: MOVE

    private func move(_ context: DAVRequestContext) async throws -> DAVResponse {
        guard !context.isRoot else { throw DAVError.forbidden("cannot MOVE the mount root") }
        // Pre-stat the source: a missing source is a DAV 404 (a notFound later is the destination).
        _ = try await backend.metadata(folder: folder, path: context.relativePath)
        let destination = try parseDestination(context)
        let overwrite = try parseOverwrite(context)
        let presented = presentedTokens(from: context)
        try await lockBackend.validate(folder: folder, paths: [context.relativePath, destination], presentedTokens: presented)
        let srcETag = try? await currentETag(context.relativePath)
        try await evaluateDAVIf(context, paths: [context.relativePath, destination],
                                resourceExists: srcETag != nil, resourceETag: srcETag)
        if let im = context.header("If-Match") {
            guard let tags = okdiskParseETagList(im) else {
                throw DAVError.badRequest("malformed If-Match header")
            }
            if !okdiskETagMatches(tags, resourceExists: srcETag != nil, resourceETag: srcETag, strong: true) {
                throw VirtualFolderAccessError.preconditionFailed("If-Match precondition failed")
            }
        }
        let destExisted = (try? await backend.metadata(folder: folder, path: destination)) != nil
        do {
            try await backend.rename(folder: folder, from: context.relativePath, to: destination,
                                     overwrite: overwrite, condition: .none)
        } catch VirtualFolderAccessError.notFound {
            throw DAVError.conflict("MOVE destination parent does not exist")
        }
        // Locks on the moved-away source whose tokens were presented are consumed by the move (the
        // source no longer exists). The destination's locks are preserved so the client's
        // post-safe-save UNLOCK (Finder/editor flow) still resolves its token.
        for lease in await lockBackend.discover(folder: folder, path: context.relativePath)
        where presented.contains(lease.token) {
            _ = try? await lockBackend.release(token: lease.token)
        }
        await cache?.invalidate(folder: folder, path: context.relativePath, recursive: true)
        await cache?.invalidate(folder: folder, path: destination, recursive: true)
        await cache?.invalidateParentListing(folder: folder, path: context.relativePath)
        await cache?.invalidateParentListing(folder: folder, path: destination)
        let status = destExisted ? 204 : 201
        return DAVResponse(status: status, reason: okdiskStatusReason(status))
    }

    // MARK: COPY

    private func copy(_ context: DAVRequestContext) async throws -> DAVResponse {
        guard !context.isRoot else { throw DAVError.forbidden("cannot COPY the mount root") }
        let destination = try parseDestination(context)
        let overwrite = try parseOverwrite(context)
        var depthInfinity = true
        if let depth = context.header("Depth") {
            switch depth.trimmingCharacters(in: .whitespaces).lowercased() {
            case "0": depthInfinity = false
            case "infinity": depthInfinity = true
            default: throw DAVError.badRequest("invalid Depth header")
            }
        }
        let presented = presentedTokens(from: context)
        try await lockBackend.validate(folder: folder, paths: [destination], presentedTokens: presented)
        let srcMD = try await backend.metadata(folder: folder, path: context.relativePath)
        let srcETag = srcMD.kind == .regularFile ? srcMD.etag : nil
        try await evaluateDAVIf(context, paths: [context.relativePath, destination],
                                resourceExists: true, resourceETag: srcETag)
        let destExisted = (try? await backend.metadata(folder: folder, path: destination)) != nil
        do {
            if srcMD.kind == .directory && !depthInfinity {
                // Depth 0 on a collection: copy the empty collection (overwrite replaces it).
                if destExisted {
                    guard overwrite else {
                        throw VirtualFolderAccessError.alreadyExists("copy destination exists")
                    }
                    _ = try? await backend.delete(folder: folder, path: destination, condition: .none)
                }
                try await backend.mkdir(folder: folder, path: destination)
            } else {
                try await backend.copy(folder: folder, from: context.relativePath, to: destination,
                                       overwrite: overwrite, condition: .none)
            }
        } catch VirtualFolderAccessError.notFound {
            throw DAVError.conflict("COPY destination parent does not exist")
        }
        await cache?.invalidate(folder: folder, path: destination, recursive: true)
        await cache?.invalidateParentListing(folder: folder, path: destination)
        let status = destExisted ? 204 : 201
        return DAVResponse(status: status, reason: okdiskStatusReason(status))
    }

    // MARK: LOCK / UNLOCK

    private func lock(_ context: DAVRequestContext) async throws -> DAVResponse {
        let info = try okdiskParseLockBody(context.bodyData)
        if let info, info.shared {
            throw DAVError.forbidden("shared locks are not supported")
        }
        let depth: VirtualLockDepth
        if let value = context.header("Depth") {
            switch value.trimmingCharacters(in: .whitespaces).lowercased() {
            case "0": depth = .zero
            case "infinity": depth = .infinity
            default: throw DAVError.badRequest("invalid Depth header")
            }
        } else {
            depth = .zero
        }
        let timeout = try parseTimeout(context)
        let presented = presentedTokens(from: context)
        let href = okdiskDAVHref(capability: capability, relativePath: context.relativePath, isCollection: false)

        // LOCK with a presented token for a live lock on this resource refreshes it.
        let leasesAtPath = await lockBackend.discover(folder: folder, path: context.relativePath)
        if let existing = leasesAtPath.first(where: { presented.contains($0.token) }) {
            let refreshed = try await lockBackend.refresh(token: existing.token, timeout: timeout)
            return lockResponse(lease: refreshed, href: href, status: 200)
        }

        let ownerXML = info?.ownerXML
        let resourceExists: Bool
        do {
            _ = try await backend.metadata(folder: folder, path: context.isRoot ? nil : context.relativePath)
            resourceExists = true
        } catch VirtualFolderAccessError.notFound {
            resourceExists = false
        }
        if resourceExists {
            let lease = try await lockBackend.acquire(
                folder: folder, path: context.relativePath, ownerXML: ownerXML,
                depth: depth, timeout: timeout, presentedTokens: presented
            )
            return lockResponse(lease: lease, href: href, status: 200)
        } else {
            let lease = try await lockBackend.acquireLockNull(
                folder: folder, path: context.relativePath, ownerXML: ownerXML,
                depth: depth, timeout: timeout, presentedTokens: presented
            )
            return lockResponse(lease: lease, href: href, status: 201)
        }
    }

    private func lockResponse(lease: VirtualLockLease, href: String, status: Int) -> DAVResponse {
        let xml = "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n"
            + "<D:prop xmlns:D=\"DAV:\"><D:lockdiscovery>"
            + okdiskLockDiscoveryXML(leases: [lease], href: href)
            + "</D:lockdiscovery></D:prop>"
        let body = Data(xml.utf8)
        return DAVResponse(status: status, reason: okdiskStatusReason(status), headers: [
            HTTPHeaderField(name: "Content-Type", value: "application/xml; charset=utf-8"),
            HTTPHeaderField(name: "Content-Length", value: String(body.count)),
        ], body: body)
    }

    private func parseTimeout(_ context: DAVRequestContext) throws -> TimeInterval {
        guard let value = context.header("Timeout") else { return 3600 }
        for part in value.split(separator: ",") {
            let trimmed = part.trimmingCharacters(in: .whitespaces)
            if trimmed.lowercased() == "infinite" { return 3600 }
            if trimmed.lowercased().hasPrefix("second-") {
                let number = trimmed.dropFirst(7)
                if let seconds = Int(number), seconds > 0 { return TimeInterval(seconds) }
            }
        }
        throw DAVError.badRequest("invalid Timeout header")
    }

    private func unlock(_ context: DAVRequestContext) async throws -> DAVResponse {
        guard let tokenHeader = context.header("Lock-Token") else {
            throw DAVError.badRequest("Lock-Token header is required")
        }
        var token = tokenHeader.trimmingCharacters(in: .whitespaces)
        if token.hasPrefix("<"), token.hasSuffix(">") {
            token = String(token.dropFirst().dropLast())
        }
        guard let lease = await lockBackend.lease(for: token) else {
            throw DAVError.badRequest("unknown lock token")
        }
        guard lease.folder == folder, lease.path == context.relativePath else {
            throw DAVError.conflict("lock token belongs to a different resource")
        }
        try await lockBackend.release(token: token)
        return DAVResponse(status: 204, reason: okdiskStatusReason(204))
    }

    // MARK: PROPPATCH

    private func proppatch(_ context: DAVRequestContext) async throws -> DAVResponse {
        let changes = try okdiskParseProppatchBody(context.bodyData)
        guard !changes.isEmpty else { throw DAVError.badRequest("empty PROPPATCH body") }
        let presented = presentedTokens(from: context)
        try await lockBackend.validate(folder: folder, paths: [context.relativePath], presentedTokens: presented)
        let md = try await backend.metadata(folder: folder, path: context.isRoot ? nil : context.relativePath)
        // No dead-property store: every property is unsupported → per-property 403.
        let href = okdiskDAVHref(capability: capability, relativePath: context.relativePath,
                                 isCollection: md.kind == .directory)
        let props = changes.map {
            DAVPropfindProperty(namespace: $0.property.namespace, name: $0.property.name, valueXML: "")
        }
        let body = okdiskBuildMultistatus([
            DAVPropfindResponse(href: href, propstats: [DAVPropfindPropstat(status: 403, properties: props)])
        ])
        return DAVResponse(status: 207, reason: okdiskStatusReason(207), headers: [
            HTTPHeaderField(name: "DAV", value: "1, 2"),
            HTTPHeaderField(name: "Content-Type", value: "application/xml; charset=utf-8"),
            HTTPHeaderField(name: "Content-Length", value: String(body.count)),
        ], body: body)
    }
}

/// Weak entity-tag comparison for DAV `If` conditions: strips `W/` and quotes, then compares.
private func okdiskWeakETagEquals(_ tagged: String, _ resource: String?) -> Bool {
    guard let resource else { return false }
    var t = tagged.trimmingCharacters(in: .whitespaces)
    if t.hasPrefix("W/") { t = String(t.dropFirst(2)) }
    if t.hasPrefix("\""), t.hasSuffix("\""), t.count >= 2 {
        t = String(t.dropFirst().dropLast())
    }
    return t == resource
}
