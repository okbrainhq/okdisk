import Foundation
import Network
import os

/// The JSON-RPC-style wire protocol used by the OKDisk virtual-folder LAN server + client.
///
/// Every message is a single JSON document, framed on the wire as a **4-byte big-endian length
/// prefix** followed by exactly that many bytes of UTF-8 JSON. A receiver therefore never has to
/// guess message boundaries: it reads 4 bytes, then reads that many payload bytes. (Network.framework
/// delivers bytes in arbitrary chunks, so a connection may receive many frames, or a fraction of one,
/// in a single `receive` — the `FramedConnection` below accumulates a buffer and drains only complete
/// frames.)
///
/// There is **no authentication** (per the LAN requirements): the server trusts any client that can
/// reach its TCP port. Binary file content travels as base64 inside the JSON.
enum VirtualFolderRPC {
    /// The maximum frame payload we will accept (256 MiB). Guards against a corrupt/huge length prefix
    /// exhausting memory; virtual-folder files in scope are far smaller.
    static let maxFrameLength = 256 * 1024 * 1024

    /// The method names understood by the server. Kept as plain strings so the JSON is self-describing.
    enum Method {
        static let listVirtualFolders = "listVirtualFolders"
        static let listTree = "listTree"
        static let readFile = "readFile"
        static let writeFile = "writeFile"
        static let delete = "delete"
        static let rename = "rename"
        static let mkdir = "mkdir"
    }

    /// Encodes a payload into a length-prefixed wire frame.
    static func frame(_ payload: Data) -> Data {
        var frame = Data()
        var length = UInt32(payload.count).bigEndian
        withUnsafeBytes(of: &length) { frame.append(contentsOf: $0) }
        frame.append(payload)
        return frame
    }
}

/// A request from a client to the server. `id` correlates the response; `params` carries the
/// method-specific arguments (all optional — each method reads only the fields it needs).
struct RPCRequest: Codable {
    var id: String
    var method: String
    var params: RPCParams

    init(id: String, method: String, params: RPCParams = RPCParams()) {
        self.id = id
        self.method = method
        self.params = params
    }
}

/// The union of all method parameters. A given method populates only the fields it uses.
struct RPCParams: Codable {
    var name: String?
    var relativePath: String?
    var from: String?
    var to: String?
    /// File content, base64-encoded (used by `writeFile`).
    var dataBase64: String?

    init(
        name: String? = nil,
        relativePath: String? = nil,
        from: String? = nil,
        to: String? = nil,
        dataBase64: String? = nil
    ) {
        self.name = name
        self.relativePath = relativePath
        self.from = from
        self.to = to
        self.dataBase64 = dataBase64
    }
}

/// A server response. Exactly one of `result`/`error` is populated: `error` carries a human-readable
/// failure description (the `OKDiskError.description`), `result` carries the method's return value.
struct RPCResponse: Codable {
    var id: String
    var result: RPCResult?
    var error: String?

    init(id: String, result: RPCResult? = nil, error: String? = nil) {
        self.id = id
        self.result = result
        self.error = error
    }
}

/// The union of all method results. A given method populates only the field it returns.
struct RPCResult: Codable {
    var folders: [VirtualFolderConfig]?
    var nodes: [VirtualFileNode]?
    /// File content, base64-encoded (returned by `readFile`).
    var dataBase64: String?
    var op: VirtualFolderOpResult?

    init(
        folders: [VirtualFolderConfig]? = nil,
        nodes: [VirtualFileNode]? = nil,
        dataBase64: String? = nil,
        op: VirtualFolderOpResult? = nil
    ) {
        self.folders = folders
        self.nodes = nodes
        self.dataBase64 = dataBase64
        self.op = op
    }
}

/// A thin wrapper around an `NWConnection` that speaks the length-prefixed frame protocol: it
/// accumulates received bytes and delivers each **complete** frame payload to a handler, and sends
/// outgoing payloads already framed. All buffer handling happens on the connection's serial dispatch
/// queue, so no extra locking is needed for the receive buffer.
final class FramedConnection {
    let connection: NWConnection
    private let queue: DispatchQueue
    private var buffer = Data()
    private var onFrame: ((Data) -> Void)?
    private var onState: ((NWConnection.State) -> Void)?
    private var onClosed: (() -> Void)?
    private var started = false
    /// The current frame-length ceiling. Starts at the 256 MiB hard cap (so the pre-negotiation
    /// `hello` frame is bounded by the protocol-wide ceiling) and is tightened to the negotiated v2
    /// ceiling once a connection negotiates v2. Lock-protected because negotiation happens off the
    /// connection queue.
    private let maxFrameLength = OSAllocatedUnfairLock<Int>(initialState: VirtualFolderRPC.maxFrameLength)

    init(connection: NWConnection, queue: DispatchQueue) {
        self.connection = connection
        self.queue = queue
    }

    /// Tightens the accepted frame ceiling (e.g. to the negotiated v2 limit after `hello`). Callers
    /// must never RAISE the ceiling above the initial hard cap.
    func setMaxFrameLength(_ newMax: Int) {
        maxFrameLength.withLock { current in
            current = min(current, newMax)
        }
    }

    /// Begins driving the connection: wires the single state handler, starts the connection (if not
    /// already started by a listener), and arms the receive loop.
    ///
    /// - `onFrame` is invoked (on `queue`) for every complete frame payload.
    /// - `onState` is invoked for every connection state change (e.g. so a client can detect `.ready`
    ///   or `.failed`). This wrapper owns the connection's `stateUpdateHandler`, so callers observe
    ///   state through this callback rather than setting the handler themselves.
    /// - `onClosed` is invoked once when the connection ends (failed/cancelled/complete).
    func start(
        onFrame: @escaping (Data) -> Void,
        onState: ((NWConnection.State) -> Void)? = nil,
        onClosed: @escaping () -> Void = {}
    ) {
        self.onFrame = onFrame
        self.onState = onState
        self.onClosed = onClosed
        connection.stateUpdateHandler = { [weak self] state in
            guard let self else { return }
            self.onState?(state)
            switch state {
            case .failed, .cancelled:
                self.handleClosed()
            default:
                break
            }
        }
        if !started {
            started = true
            connection.start(queue: queue)
        }
        receiveNext()
    }

    /// Frames `payload` and sends it. Errors surface through the connection's state handler (which
    /// closes the connection) rather than here — the RPC layer treats a dropped connection as a
    /// failed in-flight request.
    func send(_ payload: Data) {
        let framed = VirtualFolderRPC.frame(payload)
        connection.send(content: framed, completion: .contentProcessed { _ in })
    }

    /// Sends `payload` and closes the connection only AFTER the bytes are handed to the transport, so
    /// a receiver still reads the final response (e.g. a typed auth rejection) before the close.
    func sendAndThenClose(_ payload: Data) {
        let framed = VirtualFolderRPC.frame(payload)
        connection.send(content: framed, completion: .contentProcessed { [weak self] _ in
            self?.close()
        })
    }

    func close() {
        connection.cancel()
    }

    private var closed = false
    private func handleClosed() {
        guard !closed else { return }
        closed = true
        onClosed?()
    }

    private func receiveNext() {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 1024 * 1024) { [weak self] data, _, isComplete, error in
            guard let self else { return }
            if let data, !data.isEmpty {
                self.buffer.append(data)
                self.drainFrames()
            }
            if error != nil || isComplete {
                self.handleClosed()
                return
            }
            self.receiveNext()
        }
    }

    /// Extracts and dispatches every complete frame currently buffered, leaving any partial trailing
    /// frame for the next `receive`.
    ///
    /// Note: `Data` indices are not guaranteed to start at 0 (e.g. after `removeFirst`), so every
    /// range here is built relative to `buffer.startIndex` — using literal `0`-based indices traps.
    private func drainFrames() {
        while buffer.count >= 4 {
            // `withUnsafeBytes` exposes the content from offset 0 == startIndex, so this reads the
            // first 4 bytes regardless of the buffer's current startIndex. `loadUnaligned` because the
            // Data backing store has no UInt32 alignment guarantee.
            let length = buffer.withUnsafeBytes { $0.loadUnaligned(fromByteOffset: 0, as: UInt32.self).bigEndian }
            let ceiling = maxFrameLength.withLock { $0 }
            guard length <= ceiling else {
                // A frame this large is either corrupt or an attack: drop the connection BEFORE
                // allocating the declared payload (the buffer only holds the 4-byte prefix here).
                handleClosed()
                close()
                return
            }
            let total = 4 + Int(length)
            if buffer.count < total { break }
            let start = buffer.startIndex
            let frame = buffer.subdata(in: (start + 4)..<(start + total))
            buffer.removeFirst(total)
            onFrame?(frame)
        }
    }
}
