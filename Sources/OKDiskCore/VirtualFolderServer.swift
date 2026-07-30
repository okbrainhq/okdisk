import Foundation
import Network
import os

/// A TCP server that exposes a `VirtualFolderManager` over the LAN using the `VirtualFolderRPC`
/// wire protocol (Network.framework `NWListener`, 4-byte length-prefixed JSON frames, no auth).
///
/// Each accepted connection is handled independently on its own serial queue. Requests are dispatched
/// **synchronously** to the wrapped `VirtualFolderManager`, whose mutating operations already fan out
/// to the primary + online replicas and are serialized by the destinations' `.okdisk.lock` files — so
/// the server adds no new concurrency hazards. A thrown `OKDiskError` is returned to the client as an
/// `RPCResponse.error` carrying the error's description.
///
/// Construct with `port: 0` (the default) to bind an ephemeral port; after `start()` resolves, read
/// `port` for the actual bound port (used by tests to connect on 127.0.0.1).
public final class VirtualFolderServer {
    public let manager: VirtualFolderManager
    private let requestedPort: UInt16
    private let queue = DispatchQueue(label: "okdisk.virtual-folder-server")
    private var listener: NWListener?
    private var connections: [FramedConnection] = []
    private let lock = NSLock()

    /// The port the server is actually listening on. Meaningful only after `start()` resolves; `0`
    /// before then. When constructed with an ephemeral port this is the OS-assigned port.
    public private(set) var port: UInt16 = 0

    public init(manager: VirtualFolderManager, port: UInt16 = 0) {
        self.manager = manager
        self.requestedPort = port
    }

    /// Starts listening and suspends until the listener is `.ready`, returning the bound port. Throws
    /// if the listener fails to start (e.g. the requested port is already in use).
    @discardableResult
    public func start() async throws -> UInt16 {
        let endpointPort: NWEndpoint.Port = requestedPort == 0 ? .any : (NWEndpoint.Port(rawValue: requestedPort) ?? .any)
        let listener = try NWListener(using: .tcp, on: endpointPort)
        self.listener = listener

        listener.newConnectionHandler = { [weak self] connection in
            self?.accept(connection)
        }

        return try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<UInt16, Error>) in
            // A one-shot guard so the continuation is resumed exactly once even if the listener fires
            // several state updates. An unfair lock (not a bare captured `var`) keeps the flag safe to
            // read/write from the `@Sendable` state-update handler without a Swift 6 concurrency warning.
            let resumed = OSAllocatedUnfairLock<Bool>(initialState: false)
            listener.stateUpdateHandler = { [weak self] state in
                guard let self else { return }
                switch state {
                case .ready:
                    let bound = listener.port?.rawValue ?? 0
                    self.port = bound
                    if Self.claimOnce(resumed) {
                        continuation.resume(returning: bound)
                    }
                case let .failed(error):
                    if Self.claimOnce(resumed) {
                        continuation.resume(throwing: OKDiskError.unrecoverable("Virtual folder server failed to start: \(error)"))
                    }
                default:
                    break
                }
            }
            listener.start(queue: queue)
        }
    }

    /// Atomically claims a one-shot flag: returns `true` for the first caller only, `false` afterwards.
    private static func claimOnce(_ flag: OSAllocatedUnfairLock<Bool>) -> Bool {
        flag.withLock { claimed in
            if claimed { return false }
            claimed = true
            return true
        }
    }

    /// Stops listening and closes every active connection.
    public func stop() {
        listener?.cancel()
        listener = nil
        lock.lock()
        let active = connections
        connections = []
        lock.unlock()
        active.forEach { $0.close() }
    }

    deinit {
        stop()
    }

    private func accept(_ connection: NWConnection) {
        let connectionQueue = DispatchQueue(label: "okdisk.virtual-folder-server.conn")
        let framed = FramedConnection(connection: connection, queue: connectionQueue)
        lock.lock()
        connections.append(framed)
        lock.unlock()

        framed.start(onFrame: { [weak self] payload in
            self?.handle(frame: payload, over: framed)
        }, onClosed: { [weak self] in
            self?.forget(framed)
        })
    }

    private func forget(_ framed: FramedConnection) {
        lock.lock()
        connections.removeAll { $0 === framed }
        lock.unlock()
    }

    /// Decodes one request frame, dispatches it, and sends the response frame back on the same
    /// connection. Runs on the connection's serial queue, so requests from one client are serialized.
    private func handle(frame: Data, over framed: FramedConnection) {
        let decoder = okdiskJSONDecoder()
        let encoder = okdiskJSONEncoder()

        guard let request = try? decoder.decode(RPCRequest.self, from: frame) else {
            // Undecodable request: we have no id to correlate, so reply with an empty id + error.
            let response = RPCResponse(id: "", error: "Malformed request frame")
            send(response, encoder: encoder, over: framed)
            return
        }

        let response: RPCResponse
        do {
            let result = try dispatch(request)
            response = RPCResponse(id: request.id, result: result)
        } catch {
            response = RPCResponse(id: request.id, error: String(describing: error))
        }
        send(response, encoder: encoder, over: framed)
    }

    private func send(_ response: RPCResponse, encoder: JSONEncoder, over framed: FramedConnection) {
        guard let payload = try? encoder.encode(response) else { return }
        framed.send(payload)
    }

    /// Routes a decoded request to the matching `VirtualFolderManager` call and packs the return value
    /// into an `RPCResult`. Throws the manager's errors verbatim (the caller turns them into an error
    /// response).
    private func dispatch(_ request: RPCRequest) throws -> RPCResult {
        let params = request.params
        switch request.method {
        case VirtualFolderRPC.Method.listVirtualFolders:
            return RPCResult(folders: try manager.listVirtualFolders())

        case VirtualFolderRPC.Method.listTree:
            let name = try requireName(params)
            return RPCResult(nodes: try manager.listTree(name: name))

        case VirtualFolderRPC.Method.readFile:
            let name = try requireName(params)
            let rel = try requireRelativePath(params)
            let data = try manager.readFile(name: name, relativePath: rel)
            return RPCResult(dataBase64: data.base64EncodedString())

        case VirtualFolderRPC.Method.writeFile:
            let name = try requireName(params)
            let rel = try requireRelativePath(params)
            guard let base64 = params.dataBase64, let data = Data(base64Encoded: base64) else {
                throw OKDiskError.invalidConfig("writeFile requires valid base64 'dataBase64'")
            }
            return RPCResult(op: try manager.writeFile(name: name, relativePath: rel, data: data))

        case VirtualFolderRPC.Method.delete:
            let name = try requireName(params)
            let rel = try requireRelativePath(params)
            return RPCResult(op: try manager.delete(name: name, relativePath: rel))

        case VirtualFolderRPC.Method.rename:
            let name = try requireName(params)
            guard let from = params.from, let to = params.to else {
                throw OKDiskError.invalidConfig("rename requires 'from' and 'to'")
            }
            return RPCResult(op: try manager.rename(name: name, from: from, to: to))

        case VirtualFolderRPC.Method.mkdir:
            let name = try requireName(params)
            let rel = try requireRelativePath(params)
            return RPCResult(op: try manager.mkdir(name: name, relativePath: rel))

        default:
            throw OKDiskError.invalidConfig("Unknown RPC method: \(request.method)")
        }
    }

    private func requireName(_ params: RPCParams) throws -> String {
        guard let name = params.name, !name.isEmpty else {
            throw OKDiskError.invalidConfig("RPC requires a 'name' parameter")
        }
        return name
    }

    private func requireRelativePath(_ params: RPCParams) throws -> String {
        guard let rel = params.relativePath else {
            throw OKDiskError.invalidConfig("RPC requires a 'relativePath' parameter")
        }
        return rel
    }
}
