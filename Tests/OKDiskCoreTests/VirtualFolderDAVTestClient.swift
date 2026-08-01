import Foundation
import Network
import OKDiskCore

// MARK: - T2.2 raw-TCP DAV test client (NOT URLSession, no mount(2))
//
// Sends literal HTTP bytes over a localhost NWConnection so tests control fragmentation,
// pipelining, chunked encoding, malformed headers, disconnects, and response framing.

struct DAVTestResponse: Equatable {
    var status: Int
    var reason: String
    var headers: [HTTPHeaderField]
    var body: Data

    var isContinue: Bool { status == 100 }
    var bodyText: String { String(decoding: body, as: UTF8.self) }
    var statusText: String { "\(status) \(reason)" }

    func header(_ name: String) -> String? {
        headers.first { $0.name.lowercased() == name.lowercased() }?.value
    }
}

final class VirtualFolderDAVTestClient {
    private let host: String
    private let port: UInt16
    private var connection: NWConnection?
    private let queue = DispatchQueue(label: "okdisk.dav-test-client")
    private let stateLock = NSLock()
    private var buffer = Data()
    private var eof = false
    private var closed = false
    private var pendingMethods: [String] = []

    init(host: String = "127.0.0.1", port: UInt16) {
        self.host = host
        self.port = port
    }

    func connect() async throws {
        let connection = NWConnection(
            host: NWEndpoint.Host(host),
            port: NWEndpoint.Port(rawValue: port)!,
            using: .tcp
        )
        self.connection = connection
        connection.start(queue: queue)
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            // One-shot guard: the server may reset a connection right after .ready (e.g. when a
            // previous connection's teardown is still in flight), so .failed must not double-resume.
            var resumed = false
            connection.stateUpdateHandler = { state in
                switch state {
                case .ready:
                    if !resumed {
                        resumed = true
                        continuation.resume()
                    }
                case .failed(let error):
                    if !resumed {
                        resumed = true
                        continuation.resume(throwing: error)
                    }
                default:
                    break
                }
            }
        }
        startReceiveLoop()
    }

    func close() {
        stateLock.lock()
        closed = true
        stateLock.unlock()
        connection?.cancel()
        connection = nil
    }

    func send(_ string: String) async throws {
        // Track the request methods so HEAD responses (which carry Content-Length of the would-be
        // GET body but no actual body) can be parsed without waiting for bytes that never come.
        stateLock.lock()
        if let method = string.split(separator: " ", maxSplits: 1).first.map(String.init) {
            pendingMethods.append(method)
        }
        stateLock.unlock()
        try await send(Data(string.utf8))
    }

    func send(_ data: Data) async throws {
        guard let connection else { throw TestFailure(message: "DAV client not connected") }
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            connection.send(content: data, completion: .contentProcessed { error in
                if let error {
                    continuation.resume(throwing: error)
                } else {
                    continuation.resume()
                }
            })
        }
    }

    /// Reads the next complete response, or nil on timeout / EOF. 1xx responses are returned as-is
    /// (callers loop past `isContinue`).
    func readResponse(timeout: TimeInterval = 10) async throws -> DAVTestResponse? {
        let deadline = Date().addingTimeInterval(timeout)
        while true {
            stateLock.lock()
            if let response = parseResponseLocked() {
                stateLock.unlock()
                return response
            }
            if eof {
                stateLock.unlock()
                return nil
            }
            stateLock.unlock()
            if Date() >= deadline { return nil }
            try? await Task.sleep(nanoseconds: 10_000_000)
        }
    }

    /// True when the server closes the connection within `timeout`.
    func waitForClose(timeout: TimeInterval = 5) async -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            stateLock.lock()
            let isClosed = eof
            stateLock.unlock()
            if isClosed { return true }
            try? await Task.sleep(nanoseconds: 10_000_000)
        }
        return false
    }

    /// True when the connection is still open.
    var isOpen: Bool {
        stateLock.lock()
        defer { stateLock.unlock() }
        return !eof && !closed
    }

    // MARK: Receive loop (exactly one receive armed at a time)

    private func startReceiveLoop() {
        guard let connection else { return }
        connection.receive(minimumIncompleteLength: 1, maximumLength: 64 * 1024) { [weak self] data, _, isComplete, error in
            guard let self else { return }
            self.stateLock.lock()
            if let data, !data.isEmpty { self.buffer.append(data) }
            if isComplete || error != nil { self.eof = true }
            let closedFlag = self.closed
            self.stateLock.unlock()
            if !closedFlag && !(isComplete || error != nil) {
                self.startReceiveLoop()
            }
        }
    }

    // MARK: Response parsing (call with stateLock held)

    private func parseResponseLocked() -> DAVTestResponse? {
        let marker = Data("\r\n\r\n".utf8)
        guard let headEnd = buffer.range(of: marker) else { return nil }
        let headData = buffer.subdata(in: 0..<headEnd.lowerBound)
        let headText = String(decoding: headData, as: UTF8.self)
        var lines = headText.components(separatedBy: "\r\n")
        guard !lines.isEmpty else { return nil }
        let statusLine = lines.removeFirst()
        let parts = statusLine.split(separator: " ", maxSplits: 2, omittingEmptySubsequences: true).map(String.init)
        guard parts.count >= 2, parts[0].hasPrefix("HTTP/1.1"), let status = Int(parts[1]) else {
            return nil
        }
        let reason = parts.count > 2 ? parts[2] : ""
        var headers: [HTTPHeaderField] = []
        var contentLength: Int?
        for line in lines {
            guard let colon = line.firstIndex(of: ":") else { continue }
            let name = String(line[line.startIndex..<colon])
            let value = String(line[line.index(after: colon)...]).trimmingCharacters(in: .whitespaces)
            headers.append(HTTPHeaderField(name: name, value: value))
            if name.lowercased() == "content-length" { contentLength = Int(value) }
        }
        let bodyStart = headEnd.upperBound
        let requestMethod = pendingMethods.isEmpty ? "GET" : pendingMethods.removeFirst()
        if status == 100 || status == 204 || status == 304 || requestMethod == "HEAD" {
            buffer.removeSubrange(0..<bodyStart)
            return DAVTestResponse(status: status, reason: reason, headers: headers, body: Data())
        }
        if let contentLength {
            guard buffer.count - bodyStart >= contentLength else { return nil }
            let body = buffer.subdata(in: bodyStart..<(bodyStart + contentLength))
            buffer.removeSubrange(0..<(bodyStart + contentLength))
            return DAVTestResponse(status: status, reason: reason, headers: headers, body: body)
        }
        // No Content-Length (our gateway always sends one for body-bearing responses): treat the
        // remaining bytes as the body.
        let body = buffer.subdata(in: bodyStart..<buffer.count)
        buffer.removeAll()
        return DAVTestResponse(status: status, reason: reason, headers: headers, body: body)
    }
}

// MARK: - Spy backend

/// A recording wrapper around the real local backend. Tests assert exact call patterns (e.g.
/// PROPFIND performs metadata+listing with zero open/read; a cache hit avoids backend range calls)
/// and can simulate an offline primary.
actor SpyBackend: VirtualFolderAccessBackend {
    enum Call: Equatable, CustomStringConvertible {
        case metadata(String?)
        case listDirectory(String?)
        case openRead(String)
        case read(UInt64, Int)
        case closeRead
        case beginUpload(String)
        case appendUpload(UInt64, Int)
        case commitUpload
        case abortUpload
        case mkdir(String)
        case delete(String)
        case rename(String, String)
        case copy(String, String)

        var description: String {
            switch self {
            case .metadata(let p): return "metadata(\(p ?? "<root>"))"
            case .listDirectory(let p): return "listDirectory(\(p ?? "<root>"))"
            case .openRead(let p): return "openRead(\(p))"
            case .read(let o, let l): return "read(\(o), \(l))"
            case .closeRead: return "closeRead"
            case .beginUpload(let p): return "beginUpload(\(p))"
            case .appendUpload(let o, let l): return "appendUpload(\(o), \(l))"
            case .commitUpload: return "commitUpload"
            case .abortUpload: return "abortUpload"
            case .mkdir(let p): return "mkdir(\(p))"
            case .delete(let p): return "delete(\(p))"
            case .rename(let f, let t): return "rename(\(f), \(t))"
            case .copy(let f, let t): return "copy(\(f), \(t))"
            }
        }
    }

    private let inner: LocalVirtualFolderAccessBackend
    private var recorded: [Call] = []
    private var offline = false
    private var commitDelay: TimeInterval = 0

    init(inner: LocalVirtualFolderAccessBackend) {
        self.inner = inner
    }

    // MARK: Recording

    func calls() -> [Call] { recorded }
    func calls(matching filter: (Call) -> Bool) -> [Call] { recorded.filter(filter) }
    func count(matching filter: (Call) -> Bool) -> Int { recorded.filter(filter).count }
    func clearRecorded() { recorded = [] }
    func setOffline(_ flag: Bool) { offline = flag }
    func setCommitDelay(_ delay: TimeInterval) { commitDelay = delay }
    func callDescriptions() -> [String] { recorded.map(\.description) }

    private func ensureOnline() throws {
        if offline { throw VirtualFolderAccessError.primaryUnavailable("spy backend offline") }
    }

    var backendID: String {
        get async { await inner.backendID }
    }

    func metadata(folder: String, path: String?) async throws -> VirtualFileMetadata {
        recorded.append(.metadata(path))
        try ensureOnline()
        return try await inner.metadata(folder: folder, path: path)
    }

    func listDirectory(folder: String, path: String?) async throws -> [VirtualFileMetadata] {
        recorded.append(.listDirectory(path))
        try ensureOnline()
        return try await inner.listDirectory(folder: folder, path: path)
    }

    func openRead(folder: String, path: String) async throws -> VirtualReadHandle {
        recorded.append(.openRead(path))
        try ensureOnline()
        return try await inner.openRead(folder: folder, path: path)
    }

    func read(_ handle: VirtualReadHandle, offset: UInt64, length: Int) async throws -> VirtualReadChunk {
        recorded.append(.read(offset, length))
        try ensureOnline()
        return try await inner.read(handle, offset: offset, length: length)
    }

    func closeRead(_ handle: VirtualReadHandle) async {
        recorded.append(.closeRead)
        await inner.closeRead(handle)
    }

    func beginUpload(folder: String, path: String, condition: VirtualWriteCondition,
                     expectedSize: UInt64?) async throws -> VirtualUploadHandle {
        recorded.append(.beginUpload(path))
        try ensureOnline()
        return try await inner.beginUpload(folder: folder, path: path, condition: condition,
                                           expectedSize: expectedSize)
    }

    func appendUpload(_ handle: VirtualUploadHandle, offset: UInt64, data: Data) async throws {
        recorded.append(.appendUpload(offset, data.count))
        try ensureOnline()
        try await inner.appendUpload(handle, offset: offset, data: data)
    }

    func commitUpload(_ handle: VirtualUploadHandle) async throws -> VirtualCommitResult {
        recorded.append(.commitUpload)
        try ensureOnline()
        if commitDelay > 0 {
            try await Task.sleep(nanoseconds: UInt64(commitDelay * 1_000_000_000))
        }
        return try await inner.commitUpload(handle)
    }

    func abortUpload(_ handle: VirtualUploadHandle) async {
        recorded.append(.abortUpload)
        await inner.abortUpload(handle)
    }

    @discardableResult
    func mkdir(folder: String, path: String) async throws -> VirtualFolderOpResult {
        recorded.append(.mkdir(path))
        try ensureOnline()
        return try await inner.mkdir(folder: folder, path: path)
    }

    @discardableResult
    func delete(folder: String, path: String, condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult {
        recorded.append(.delete(path))
        try ensureOnline()
        return try await inner.delete(folder: folder, path: path, condition: condition)
    }

    @discardableResult
    func rename(folder: String, from: String, to: String, overwrite: Bool,
                condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult {
        recorded.append(.rename(from, to))
        try ensureOnline()
        return try await inner.rename(folder: folder, from: from, to: to, overwrite: overwrite,
                                      condition: condition)
    }

    @discardableResult
    func copy(folder: String, from: String, to: String, overwrite: Bool,
              condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult {
        recorded.append(.copy(from, to))
        try ensureOnline()
        return try await inner.copy(folder: folder, from: from, to: to, overwrite: overwrite,
                                    condition: condition)
    }
}
