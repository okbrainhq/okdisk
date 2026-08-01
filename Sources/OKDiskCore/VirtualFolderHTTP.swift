import Foundation

// MARK: - T2.1 Incremental HTTP/1.1 codec (loopback DAV gateway)
//
// NOTE (deviation from ticket §5 T2.1 "internal API"): these types are `public` because the
// executable test runner imports OKDiskCore without `@testable`, and T2.1 requires direct parser
// unit tests (every-byte-boundary feeds, smuggling/limit rejection, range/date/ETag round trips).
// They remain implementation detail of the DAV gateway and are documented as such.

/// One header field (name + value). A struct (not a labeled tuple) so the codec types can
/// synthesize `Equatable`/`Sendable` for ordered header lists.
public struct HTTPHeaderField: Equatable, Sendable {
    public var name: String
    public var value: String

    public init(name: String, value: String) {
        self.name = name
        self.value = value
    }
}

/// The request head: method, request target, protocol version, and ordered header fields.
public struct HTTPRequestHead: Equatable, Sendable {
    public var method: String
    public var target: String
    public var version: String
    /// Ordered header fields exactly as received (names as sent; lookup is case-insensitive).
    public var headers: [HTTPHeaderField]

    public init(method: String, target: String, version: String, headers: [HTTPHeaderField]) {
        self.method = method
        self.target = target
        self.version = version
        self.headers = headers
    }

    /// First header value matching `name` (case-insensitive), or nil.
    public func header(_ name: String) -> String? {
        headers.first { $0.name.lowercased() == name.lowercased() }?.value
    }

    /// All header values matching `name` (case-insensitive), in order.
    public func headers(named name: String) -> [String] {
        headers.filter { $0.name.lowercased() == name.lowercased() }.map { $0.value }
    }

    /// `Expect: 100-continue` (case-insensitive).
    public var expectContinue: Bool {
        header("Expect")?.lowercased() == "100-continue"
    }

    public var isHTTP11: Bool { version == "HTTP/1.1" }

    /// Lowercased `Connection` tokens.
    public var connectionTokens: Set<String> {
        Set((header("Connection") ?? "").split(separator: ",").map {
            $0.trimmingCharacters(in: .whitespaces).lowercased()
        })
    }
}

/// How a request body is framed. `.none` means the message has no body.
public enum HTTPBodyFraming: Equatable, Sendable {
    case none
    case contentLength(UInt64)
    case chunked
}

/// One incremental parser event. A complete request is: `requestHead`, zero or more `body`,
/// `endRequest`. Body slices are at most 1 MiB and are never retained by the parser.
public enum HTTPParserEvent: Equatable, Sendable {
    case requestHead(HTTPRequestHead, HTTPBodyFraming)
    case body(Data)
    case endRequest
}

/// Response head used by the gateway serializer. Bodies are appended by the caller.
public struct HTTPResponseHead: Equatable, Sendable {
    public var status: Int
    public var reason: String
    public var headers: [HTTPHeaderField]

    public init(status: Int, reason: String, headers: [HTTPHeaderField] = []) {
        self.status = status
        self.reason = reason
        self.headers = headers
    }
}

/// Exactly one `bytes` range, already clamped to the file size. `length` is never zero.
public struct HTTPByteRange: Equatable, Sendable {
    public var start: UInt64
    public var length: UInt64

    public init(start: UInt64, length: UInt64) {
        self.start = start
        self.length = length
    }

    /// Inclusive end offset (`start + length - 1`); valid while `length > 0`.
    public var end: UInt64 { start + length - 1 }
}

/// Result of parsing a `Range` header against a known file size.
public enum HTTPRangeParseResult: Equatable, Sendable {
    /// No `Range` header (serve the whole representation).
    case none
    /// One satisfiable range, clamped to `fileSize`.
    case single(HTTPByteRange)
    /// A syntactically valid single range that cannot be satisfied (start past EOF, zero suffix).
    case unsatisfiable
    /// Multiple ranges, malformed syntax, or overflow — unsupported and mapped to 416.
    case unsupported
}

/// Parses one `Range` header (`bytes=...`) against `fileSize`. Exactly one closed, open-ended, or
/// suffix range is supported; multiple/unsatisfiable/malformed map to `.unsupported`/`.unsatisfiable`.
public func okdiskParseRange(_ headerValue: String?, fileSize: UInt64) -> HTTPRangeParseResult {
    guard let value = headerValue, !value.isEmpty else { return .none }
    let trimmed = value.trimmingCharacters(in: .whitespaces)
    guard let eq = trimmed.firstIndex(of: "=") else { return .unsupported }
    guard String(trimmed[trimmed.startIndex..<eq]).lowercased() == "bytes" else { return .unsupported }
    let spec = String(trimmed[trimmed.index(after: eq)...])
    let parts = spec.split(separator: ",", omittingEmptySubsequences: false)
    guard parts.count == 1 else { return .unsupported }
    let part = parts[0].trimmingCharacters(in: .whitespaces)
    guard let dash = part.firstIndex(of: "-") else { return .unsupported }

    let startText = String(part[part.startIndex..<dash])
    let endText = String(part[part.index(after: dash)...])

    if startText.isEmpty {
        // Suffix form: -N → last N bytes.
        guard !endText.isEmpty, let n = UInt64(endText) else { return .unsupported }
        guard n > 0, fileSize > 0 else { return .unsatisfiable }
        let length = min(n, fileSize)
        return .single(HTTPByteRange(start: fileSize - length, length: length))
    }
    guard let start = UInt64(startText) else { return .unsupported }
    if start >= fileSize { return .unsatisfiable }
    if endText.isEmpty {
        // Open-ended: N- → to EOF.
        return .single(HTTPByteRange(start: start, length: fileSize - start))
    }
    guard let end = UInt64(endText) else { return .unsupported }
    if end < start { return .unsatisfiable }
    let length = min(end - start + 1, fileSize - start)
    return .single(HTTPByteRange(start: start, length: length))
}

/// One entity tag from an `If-Match`/`If-None-Match` list. `value == "*"` represents the wildcard.
public struct HTTPETag: Equatable, Sendable {
    public var value: String
    public var isWeak: Bool

    public init(value: String, isWeak: Bool = false) {
        self.value = value
        self.isWeak = isWeak
    }
}

/// Parses a comma-separated entity-tag list (quoted tags, optional `W/` prefix, `*`). Returns nil on
/// malformed input.
public func okdiskParseETagList(_ value: String) -> [HTTPETag]? {
    var result: [HTTPETag] = []
    for rawPart in value.split(separator: ",") {
        var part = rawPart.trimmingCharacters(in: .whitespaces)
        if part == "*" {
            result.append(HTTPETag(value: "*"))
            continue
        }
        var weak = false
        if part.hasPrefix("W/") {
            weak = true
            part = String(part.dropFirst(2))
        }
        guard part.hasPrefix("\""), part.hasSuffix("\""), part.count >= 2 else { return nil }
        let inner = String(part.dropFirst().dropLast())
        guard !inner.contains("\""),
              inner.utf8.allSatisfy({ $0 >= 0x20 && $0 != 0x7F }) else { return nil }
        result.append(HTTPETag(value: inner, isWeak: weak))
    }
    return result.isEmpty ? nil : result
}

/// Evaluates an entity-tag list against a resource.
///
/// - `strong == true` implements `If-Match` semantics (weak tags never match).
/// - `strong == false` implements `If-None-Match` semantics (weak comparison).
/// - `*` matches any current representation (i.e. the resource exists).
public func okdiskETagMatches(_ tags: [HTTPETag], resourceExists: Bool,
                              resourceETag: String?, strong: Bool) -> Bool {
    if tags.contains(where: { $0.value == "*" }) {
        return resourceExists
    }
    guard resourceExists, let etag = resourceETag else { return false }
    for tag in tags where tag.value == etag {
        if strong {
            if !tag.isWeak { return true }
        } else {
            return true
        }
    }
    return false
}

/// RFC 1123 date formatting (the only HTTP date format this gateway emits).
public func okdiskHTTPDate(_ date: Date) -> String {
    var calendar = Calendar(identifier: .gregorian)
    calendar.timeZone = TimeZone(secondsFromGMT: 0)!
    let comps = calendar.dateComponents([.weekday, .day, .month, .year, .hour, .minute, .second], from: date)
    let weekdays = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"]
    let months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"]
    let wd = weekdays[max(0, (comps.weekday ?? 1) - 1)]
    let mo = months[max(0, (comps.month ?? 1) - 1)]
    return String(format: "%@, %02d %@ %04d %02d:%02d:%02d GMT",
                  wd, comps.day ?? 1, mo, comps.year ?? 1970,
                  comps.hour ?? 0, comps.minute ?? 0, comps.second ?? 0)
}

/// Parses an RFC 1123 date ("Sat, 01 Aug 2026 10:00:00 GMT") using the POSIX locale and GMT.
public func okdiskParseHTTPDate(_ string: String) -> Date? {
    let formatter = DateFormatter()
    formatter.locale = Locale(identifier: "en_US_POSIX")
    formatter.timeZone = TimeZone(secondsFromGMT: 0)
    formatter.dateFormat = "EEE, dd MMM yyyy HH:mm:ss 'GMT'"
    return formatter.date(from: string)
}

/// Standard reason phrases for the status codes this gateway emits.
public func okdiskStatusReason(_ status: Int) -> String {
    switch status {
    case 100: return "Continue"
    case 200: return "OK"
    case 201: return "Created"
    case 204: return "No Content"
    case 206: return "Partial Content"
    case 207: return "Multi-Status"
    case 304: return "Not Modified"
    case 400: return "Bad Request"
    case 403: return "Forbidden"
    case 404: return "Not Found"
    case 405: return "Method Not Allowed"
    case 409: return "Conflict"
    case 412: return "Precondition Failed"
    case 413: return "Content Too Large"
    case 414: return "URI Too Long"
    case 415: return "Unsupported Media Type"
    case 416: return "Range Not Satisfiable"
    case 423: return "Locked"
    case 431: return "Request Header Fields Too Large"
    case 500: return "Internal Server Error"
    case 501: return "Not Implemented"
    case 502: return "Bad Gateway"
    case 503: return "Service Unavailable"
    case 507: return "Insufficient Storage"
    default: return "Unknown"
    }
}

/// Serializes a response head: status line, mandatory `Date`, then headers and the terminator.
/// The caller appends the body (and is responsible for `Content-Length` semantics).
public func okdiskSerializeResponseHead(_ head: HTTPResponseHead, date: Date = Date()) -> Data {
    var s = "HTTP/1.1 \(head.status) \(head.reason)\r\n"
    s += "Date: \(okdiskHTTPDate(date))\r\n"
    for field in head.headers {
        s += "\(field.name): \(field.value)\r\n"
    }
    s += "\r\n"
    return Data(s.utf8)
}

/// Deterministic parse failures. A failed parse never dispatches a partial mutation: the connection
/// is closed after a mapped error response.
public enum HTTPParseError: Error, Equatable, Sendable {
    case requestLineTooLong
    case malformedRequestLine
    case unsupportedVersion(String)
    case invalidMethod
    case invalidTarget
    case headersTooLarge
    case tooManyHeaders
    case malformedHeader
    case obsFold
    case bareLF
    case nulByte
    case invalidContentLength
    case conflictingContentLength
    case multipleTransferEncoding
    case transferEncodingWithContentLength
    case unsupportedTransferEncoding(String)
    case chunkLineTooLong
    case invalidChunkSize
    case malformedChunk
    case incomplete
}

extension HTTPParseError: CustomStringConvertible {
    public var description: String {
        switch self {
        case .requestLineTooLong: return "request line exceeds 8 KiB"
        case .malformedRequestLine: return "malformed request line"
        case .unsupportedVersion(let v): return "unsupported HTTP version: \(v)"
        case .invalidMethod: return "invalid method token"
        case .invalidTarget: return "invalid request target"
        case .headersTooLarge: return "headers exceed 64 KiB"
        case .tooManyHeaders: return "more than 100 header fields"
        case .malformedHeader: return "malformed header field"
        case .obsFold: return "obs-fold header continuation is rejected"
        case .bareLF: return "bare LF is rejected"
        case .nulByte: return "NUL byte is rejected"
        case .invalidContentLength: return "invalid Content-Length"
        case .conflictingContentLength: return "conflicting Content-Length values"
        case .multipleTransferEncoding: return "multiple Transfer-Encoding fields"
        case .transferEncodingWithContentLength: return "Transfer-Encoding with Content-Length"
        case .unsupportedTransferEncoding(let v): return "unsupported transfer coding: \(v)"
        case .chunkLineTooLong: return "chunk/trailer line exceeds 8 KiB"
        case .invalidChunkSize: return "invalid chunk size"
        case .malformedChunk: return "malformed chunk framing"
        case .incomplete: return "incomplete request at end of stream"
        }
    }
}

// MARK: - Incremental parser

/// Event-based incremental HTTP/1.1 request parser.
///
/// - Arbitrary receive boundaries; keep-alive and pipelining.
/// - `Content-Length` and HTTP/1.1 chunked bodies (bounded trailers, chunk extensions tolerated).
/// - Body slices are emitted at most 1 MiB and never retained.
/// - Limits: 8 KiB request line, 64 KiB aggregate headers, 100 headers, 8 KiB chunk/trailer line.
/// - Rejects request-smuggling forms: obs-fold, bare LF, NUL, conflicting/multiple unequal
///   `Content-Length`, `Content-Length` plus `Transfer-Encoding`, unsupported transfer codings.
public struct HTTPRequestParser {
    public enum Phase: Equatable, Sendable {
        case requestLine
        case headers
        case contentLengthBody
        case chunkSize
        case chunkData
        case chunkTrailers
    }

    private static let maxRequestLineBytes = 8192
    private static let maxHeaderBytes = 64 * 1024
    private static let maxHeaderCount = 100
    private static let maxChunkLineBytes = 8192
    private static let maxBodySliceBytes = 1024 * 1024

    private var buffer = Data()
    private var cursor = 0
    private var phase: Phase = .requestLine
    private var method = ""
    private var target = ""
    private var version = ""
    private var headers: [HTTPHeaderField] = []
    private var headerLineCount = 0
    private var trailerBytes = 0
    private var framing: HTTPBodyFraming = .none
    private var contentRemaining: UInt64 = 0
    private var chunkRemaining: UInt64 = 0
    private var inRequest = false

    public init() {}

    /// The current parse phase (used by the server for idle-timeout selection).
    public var currentPhase: Phase { phase }

    /// True while a request head or body is incomplete.
    public var isMidRequest: Bool { inRequest }

    /// Idle timeout to apply before the next receive: 30s while parsing the head, 60s mid-body.
    public var idleTimeout: TimeInterval {
        switch phase {
        case .contentLengthBody, .chunkSize, .chunkData, .chunkTrailers: return 60
        case .requestLine, .headers: return 30
        }
    }

    /// Feeds arbitrary bytes and returns any events produced. Throws a deterministic `HTTPParseError`
    /// on any malformed input; after a throw the parser must not be reused.
    public mutating func feed(_ bytes: Data) throws -> [HTTPParserEvent] {
        guard !bytes.isEmpty else { return [] }
        buffer.append(bytes)
        var events: [HTTPParserEvent] = []
        var progressed = true
        while progressed && cursor < buffer.count {
            progressed = false
            switch phase {
            case .requestLine:
                if try consumeRequestLine() { progressed = true }
            case .headers:
                if try consumeHeaders(&events) { progressed = true }
            case .contentLengthBody:
                if consumeContentLengthBody(&events) { progressed = true }
            case .chunkSize:
                if try consumeChunkSize(&events) { progressed = true }
            case .chunkData:
                if try consumeChunkData(&events) { progressed = true }
            case .chunkTrailers:
                if try consumeChunkTrailers(&events) { progressed = true }
            }
        }
        compactIfNeeded()
        return events
    }

    /// Called at end of stream. Returns `[]` when the stream ended cleanly between requests; throws
    /// `.incomplete` when a request was cut off mid-head or mid-body.
    public mutating func finish() throws -> [HTTPParserEvent] {
        if !inRequest { return [] }
        throw HTTPParseError.incomplete
    }

    // MARK: Request line

    private mutating func consumeRequestLine() throws -> Bool {
        guard let cr = try findCRLF(limit: Self.maxRequestLineBytes) else {
            if buffer.count - cursor >= Self.maxRequestLineBytes {
                throw HTTPParseError.requestLineTooLong
            }
            return false
        }
        let lineLen = cr - cursor
        if lineLen >= Self.maxRequestLineBytes { throw HTTPParseError.requestLineTooLong }
        let line = String(decoding: buffer[cursor..<cr], as: UTF8.self)
        cursor = cr + 2
        let parts = line.split(separator: " ", omittingEmptySubsequences: true).map(String.init)
        guard parts.count == 3 else { throw HTTPParseError.malformedRequestLine }
        guard okdiskHTTPTokenChars(parts[0]) else { throw HTTPParseError.invalidMethod }
        guard okdiskHTTPTargetChars(parts[1]) else { throw HTTPParseError.invalidTarget }
        guard parts[2] == "HTTP/1.1" || parts[2] == "HTTP/1.0" else {
            throw HTTPParseError.unsupportedVersion(parts[2])
        }
        method = parts[0]
        target = parts[1]
        version = parts[2]
        headers = []
        headerLineCount = 0
        trailerBytes = 0
        inRequest = true
        phase = .headers
        return true
    }

    // MARK: Headers

    private mutating func consumeHeaders(_ events: inout [HTTPParserEvent]) throws -> Bool {
        var lineStart = cursor
        var total = 0
        var i = cursor
        let count = buffer.count
        while i < count {
            let b = buffer[i]
            if b == 0x0A {
                if i > cursor && buffer[i - 1] == 0x0D {
                    let lineLen = (i - 1) - lineStart
                    if lineLen == 0 {
                        // End of header section.
                        cursor = i + 1
                        try beginBody(&events)
                        return true
                    }
                    if total + lineLen + 2 > Self.maxHeaderBytes { throw HTTPParseError.headersTooLarge }
                    headerLineCount += 1
                    if headerLineCount > Self.maxHeaderCount { throw HTTPParseError.tooManyHeaders }
                    total += lineLen + 2
                    if buffer[lineStart] == 0x20 || buffer[lineStart] == 0x09 {
                        throw HTTPParseError.obsFold
                    }
                    try parseHeaderLine(buffer[lineStart..<(i - 1)])
                    // Advance the cursor past the consumed line so a later feed continues after it
                    // (byte-by-byte feeds must not re-parse earlier lines).
                    cursor = i + 1
                    lineStart = i + 1
                    i += 1
                } else {
                    throw HTTPParseError.bareLF
                }
            } else if b == 0x00 {
                throw HTTPParseError.nulByte
            }
            i += 1
        }
        if total + (count - cursor) > Self.maxHeaderBytes { throw HTTPParseError.headersTooLarge }
        return false
    }

    private mutating func beginBody(_ events: inout [HTTPParserEvent]) throws {
        let tes = headers.filter { $0.name.lowercased() == "transfer-encoding" }
        let cls = headers.filter { $0.name.lowercased() == "content-length" }
        if !tes.isEmpty {
            guard tes.count == 1 else { throw HTTPParseError.multipleTransferEncoding }
            let value = tes[0].value.trimmingCharacters(in: .whitespaces).lowercased()
            guard value == "chunked" else { throw HTTPParseError.unsupportedTransferEncoding(tes[0].value) }
            guard cls.isEmpty else { throw HTTPParseError.transferEncodingWithContentLength }
            framing = .chunked
        } else if !cls.isEmpty {
            var parsed: [UInt64] = []
            for field in cls {
                let v = field.value.trimmingCharacters(in: .whitespaces)
                guard !v.isEmpty, v.utf8.allSatisfy({ $0 >= 0x30 && $0 <= 0x39 }) else {
                    throw HTTPParseError.invalidContentLength
                }
                guard let n = UInt64(v) else { throw HTTPParseError.invalidContentLength }
                parsed.append(n)
            }
            guard let first = parsed.first else { throw HTTPParseError.invalidContentLength }
            if parsed.contains(where: { $0 != first }) { throw HTTPParseError.conflictingContentLength }
            framing = .contentLength(first)
        } else {
            framing = .none
        }
        events.append(.requestHead(HTTPRequestHead(method: method, target: target, version: version, headers: headers), framing))
        switch framing {
        case .none:
            events.append(.endRequest)
            resetRequest()
        case .contentLength(let n):
            contentRemaining = n
            phase = .contentLengthBody
            if n == 0 {
                events.append(.endRequest)
                resetRequest()
            }
        case .chunked:
            phase = .chunkSize
        }
    }

    private mutating func parseHeaderLine(_ line: Data) throws {
        guard let colon = line.firstIndex(of: 0x3A) else { throw HTTPParseError.malformedHeader }
        let nameData = line[line.startIndex..<colon]
        guard !nameData.isEmpty,
              String(decoding: nameData, as: UTF8.self).utf8.allSatisfy({ okdiskHTTPTokenByte($0) }) else {
            throw HTTPParseError.malformedHeader
        }
        let valueData = line[line.index(after: colon)..<line.endIndex]
        // Trim OWS (SP/HT) and reject control characters other than HT.
        var lo = valueData.startIndex
        var hi = valueData.endIndex
        while lo < hi, valueData[lo] == 0x20 || valueData[lo] == 0x09 { lo = valueData.index(after: lo) }
        while hi > lo, valueData[valueData.index(before: hi)] == 0x20 || valueData[valueData.index(before: hi)] == 0x09 {
            hi = valueData.index(before: hi)
        }
        for b in valueData[lo..<hi] {
            if b < 0x20 && b != 0x09 { throw HTTPParseError.malformedHeader }
            if b == 0x7F { throw HTTPParseError.malformedHeader }
        }
        headers.append(HTTPHeaderField(
            name: String(decoding: nameData, as: UTF8.self),
            value: String(decoding: valueData[lo..<hi], as: UTF8.self)
        ))
    }

    // MARK: Bodies

    private mutating func consumeContentLengthBody(_ events: inout [HTTPParserEvent]) -> Bool {
        if contentRemaining == 0 {
            events.append(.endRequest)
            resetRequest()
            return true
        }
        let available = buffer.count - cursor
        guard available > 0 else { return false }
        let take = min(available, Int(min(contentRemaining, UInt64(Self.maxBodySliceBytes))))
        let end = cursor + take
        events.append(.body(buffer.subdata(in: cursor..<end)))
        contentRemaining -= UInt64(take)
        cursor = end
        // Emit endRequest immediately when the body ends at the current buffer boundary; the feed
        // loop would otherwise exit (`cursor == buffer.count`) before the next iteration runs.
        if contentRemaining == 0 {
            events.append(.endRequest)
            resetRequest()
        }
        return true
    }

    private mutating func consumeChunkSize(_ events: inout [HTTPParserEvent]) throws -> Bool {
        guard let cr = try findCRLF(limit: Self.maxChunkLineBytes) else {
            if buffer.count - cursor >= Self.maxChunkLineBytes { throw HTTPParseError.chunkLineTooLong }
            return false
        }
        let lineLen = cr - cursor
        if lineLen >= Self.maxChunkLineBytes { throw HTTPParseError.chunkLineTooLong }
        let lineData = buffer[cursor..<cr]
        cursor = cr + 2
        var sizeText = ""
        for b in lineData {
            if b == 0x3B { break } // chunk extension
            guard okdiskHexDigit(b) else { throw HTTPParseError.invalidChunkSize }
            sizeText.append(Character(UnicodeScalar(b)))
        }
        guard let size = UInt64(sizeText, radix: 16) else { throw HTTPParseError.invalidChunkSize }
        if size == 0 {
            phase = .chunkTrailers
        } else {
            chunkRemaining = size
            phase = .chunkData
        }
        return true
    }

    private mutating func consumeChunkData(_ events: inout [HTTPParserEvent]) throws -> Bool {
        if chunkRemaining == 0 {
            if buffer.count - cursor < 2 { return false }
            guard buffer[cursor] == 0x0D, buffer[cursor + 1] == 0x0A else {
                throw HTTPParseError.malformedChunk
            }
            cursor += 2
            phase = .chunkSize
            return true
        }
        let available = buffer.count - cursor
        guard available > 0 else { return false }
        let take = min(available, Int(min(chunkRemaining, UInt64(Self.maxBodySliceBytes))))
        let end = cursor + take
        events.append(.body(buffer.subdata(in: cursor..<end)))
        chunkRemaining -= UInt64(take)
        cursor = end
        return true
    }

    private mutating func consumeChunkTrailers(_ events: inout [HTTPParserEvent]) throws -> Bool {
        guard let cr = try findCRLF(limit: Self.maxChunkLineBytes) else {
            if buffer.count - cursor >= Self.maxChunkLineBytes { throw HTTPParseError.chunkLineTooLong }
            return false
        }
        let lineLen = cr - cursor
        if lineLen >= Self.maxChunkLineBytes { throw HTTPParseError.chunkLineTooLong }
        if lineLen == 0 {
            cursor = cr + 2
            events.append(.endRequest)
            resetRequest()
            return true
        }
        trailerBytes += lineLen + 2
        if trailerBytes > Self.maxHeaderBytes { throw HTTPParseError.headersTooLarge }
        try parseHeaderLine(buffer[cursor..<cr])
        cursor = cr + 2
        return true
    }

    // MARK: Internals

    private mutating func resetRequest() {
        method = ""
        target = ""
        version = ""
        headers = []
        headerLineCount = 0
        trailerBytes = 0
        framing = .none
        contentRemaining = 0
        chunkRemaining = 0
        inRequest = false
        phase = .requestLine
    }

    private mutating func compactIfNeeded() {
        if cursor > 0 && (cursor >= 65536 || cursor == buffer.count) {
            // `subdata` (not `removeFirst`) so `buffer` stays a zero-based Data: `removeFirst`
            // leaves a slice view whose `startIndex` is non-zero, which traps later integer
            // subscripts like `buffer[i]`.
            buffer = buffer.subdata(in: cursor..<buffer.count)
            cursor = 0
        }
    }

    /// Scans for CRLF starting at `cursor` within `limit` bytes. Throws on bare LF or NUL before it.
    private func findCRLF(limit: Int) throws -> Int? {
        var i = cursor
        let end = min(buffer.count, cursor + limit)
        while i < end {
            let b = buffer[i]
            if b == 0x0A {
                if i > cursor && buffer[i - 1] == 0x0D { return i - 1 }
                throw HTTPParseError.bareLF
            }
            if b == 0x00 { throw HTTPParseError.nulByte }
            i += 1
        }
        return nil
    }
}

private func okdiskHTTPTokenByte(_ b: UInt8) -> Bool {
    (0x41...0x5A).contains(b) || (0x61...0x7A).contains(b) || (0x30...0x39).contains(b)
        || b == 0x21 || b == 0x23 || b == 0x24 || b == 0x25 || b == 0x26 || b == 0x27
        || b == 0x2A || b == 0x2B || b == 0x2D || b == 0x2E || b == 0x5E || b == 0x5F
        || b == 0x60 || b == 0x7C || b == 0x7E
}

private func okdiskHTTPTokenChars(_ s: String) -> Bool {
    !s.isEmpty && s.utf8.allSatisfy { okdiskHTTPTokenByte($0) }
}

private func okdiskHTTPTargetChars(_ s: String) -> Bool {
    !s.isEmpty && s.utf8.allSatisfy { $0 >= 0x21 && $0 <= 0x7E }
}

private func okdiskHexDigit(_ b: UInt8) -> Bool {
    (0x30...0x39).contains(b) || (0x41...0x46).contains(b) || (0x61...0x66).contains(b)
}
