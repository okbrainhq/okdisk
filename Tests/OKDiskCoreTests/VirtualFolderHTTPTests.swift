import Foundation
import OKDiskCore

// MARK: - T2.1 incremental HTTP/1.1 codec tests

extension OKDiskCoreTestRunner {

    /// Feeds a request one byte at a time and returns the parsed events.
    static func parseByteByByte(_ raw: String) throws -> [HTTPParserEvent] {
        var parser = HTTPRequestParser()
        var events: [HTTPParserEvent] = []
        for byte in raw.utf8 {
            events.append(contentsOf: try parser.feed(Data([byte])))
        }
        return events
    }

    static func testHTTPParserValidRequestAtEveryByteBoundary() async throws {
        let raw = "GET /dav/v1/cap/a.txt HTTP/1.1\r\nHost: localhost\r\n\r\n"
        let oneShot = try { () throws -> [HTTPParserEvent] in
            var parser = HTTPRequestParser()
            return try parser.feed(Data(raw.utf8))
        }()
        let byteByByte = try parseByteByByte(raw)
        try expectEqual(oneShot, byteByByte, "byte-by-byte and one-shot feeds must produce identical events")
        try expectEqual(byteByByte.count, 2, "expect head + endRequest")
        guard case .requestHead(let head, let framing) = byteByByte[0] else {
            throw TestFailure(message: "first event must be a request head")
        }
        try expectEqual(head.method, "GET", "method")
        try expectEqual(head.target, "/dav/v1/cap/a.txt", "target")
        try expectEqual(head.version, "HTTP/1.1", "version")
        try expectEqual(framing, .none, "no body framing")
        try expectEqual(byteByByte[1], .endRequest, "endRequest follows head")
    }

    static func testHTTPParserPipelinedAndCoalesced() async throws {
        var parser = HTTPRequestParser()
        let raw = "GET /a HTTP/1.1\r\nHost: h\r\n\r\n"
            + "HEAD /b HTTP/1.1\r\nHost: h\r\nConnection: close\r\n\r\n"
            + "OPTIONS * HTTP/1.1\r\n\r\n"
        let events = try parser.feed(Data(raw.utf8))
        let heads = events.filter {
            if case .requestHead = $0 { return true }
            return false
        }
        try expectEqual(heads.count, 3, "three coalesced requests")
        let ends = events.filter { $0 == .endRequest }
        try expectEqual(ends.count, 3, "three endRequest events")
        guard case .requestHead(let second, _) = heads[1] else { throw TestFailure(message: "head") }
        try expectEqual(second.method, "HEAD", "second method")
        guard case .requestHead(let third, _) = heads[2] else { throw TestFailure(message: "head") }
        try expectEqual(third.target, "*", "OPTIONS * target")
        // parser is idle and ready for a fourth request
        let more = try parser.feed(Data("GET /c HTTP/1.0\r\n\r\n".utf8))
        try expect(more.contains(.endRequest), "fourth request parsed after pipelined batch")
        let finishEvents = try parser.finish()
        try expectEqual(finishEvents, [], "clean EOF at idle yields no events")
    }

    static func testHTTPParserContentLengthBodiesSplitEverywhere() async throws {
        let raw = "PUT /f HTTP/1.1\r\nHost: h\r\nContent-Length: 12\r\n\r\nhello world!"
            + "GET /next HTTP/1.1\r\nHost: h\r\n\r\n"
        // Split at every byte boundary and verify the same heads/body/end sequence as one-shot.
        var reference: [HTTPParserEvent] = []
        do {
            var parser = HTTPRequestParser()
            reference = try parser.feed(Data(raw.utf8))
        }
        var parser = HTTPRequestParser()
        var combined: [HTTPParserEvent] = []
        for byte in raw.utf8 {
            combined.append(contentsOf: try parser.feed(Data([byte])))
        }
        try expectEqual(Self.httpSemantics(of: combined), Self.httpSemantics(of: reference),
                        "split-inside-CRLF/body feeds must match one-shot semantics")
        // Body slices are bounded at 1 MiB and the body is not retained: feed a big body in one chunk.
        var big = HTTPRequestParser()
        let bigPayload = Data(repeating: 0x61, count: 2 * 1024 * 1024 + 17)
        var bigHead = Data("PUT /big HTTP/1.1\r\nHost: h\r\nContent-Length: \(bigPayload.count)\r\n\r\n".utf8)
        bigHead.append(bigPayload)
        let bigEvents = try big.feed(bigHead)
        var totalBody = 0
        for event in bigEvents {
            if case .body(let data) = event {
                totalBody += data.count
                try expect(data.count <= 1024 * 1024, "body slices must be <= 1 MiB")
            }
        }
        try expectEqual(totalBody, bigPayload.count, "all body bytes emitted")
        try expect(bigEvents.contains(.endRequest), "endRequest after big body")
    }

    /// Reduces an event stream to its parse semantics: request heads (with framing) and the
    /// concatenated body bytes per request. Body slice boundaries are intentionally not part of the
    /// contract (any split <= 1 MiB is valid).
    struct HTTPSemantics: Equatable {
        var method: String
        var target: String
        var framing: HTTPBodyFraming
        var body: Data
    }

    static func httpSemantics(of events: [HTTPParserEvent]) -> [HTTPSemantics] {
        var result: [HTTPSemantics] = []
        var current: HTTPSemantics?
        for event in events {
            switch event {
            case .requestHead(let head, let framing):
                if let current { result.append(current) }
                current = HTTPSemantics(method: head.method, target: head.target, framing: framing, body: Data())
            case .body(let data):
                current?.body.append(data)
            case .endRequest:
                break
            }
        }
        if let current { result.append(current) }
        return result
    }

    static func testHTTPParserChunkedBodiesSplitEverywhere() async throws {
        let raw = "PUT /c HTTP/1.1\r\nHost: h\r\nTransfer-Encoding: chunked\r\n\r\n"
            + "5\r\nhello\r\n"
            + "6;ext=1\r\n world\r\n"
            + "0\r\nX-Trailer: v\r\n\r\n"
            + "GET /after HTTP/1.1\r\nHost: h\r\n\r\n"
        var reference: [HTTPParserEvent] = []
        do {
            var parser = HTTPRequestParser()
            reference = try parser.feed(Data(raw.utf8))
        }
        var parser = HTTPRequestParser()
        var combined: [HTTPParserEvent] = []
        for byte in raw.utf8 {
            combined.append(contentsOf: try parser.feed(Data([byte])))
        }
        try expectEqual(Self.httpSemantics(of: combined), Self.httpSemantics(of: reference),
                        "chunked feeds at every byte boundary must match one-shot semantics")
        guard case .requestHead(_, let framing) = combined[0] else { throw TestFailure(message: "head") }
        try expectEqual(framing, .chunked, "chunked framing detected")
        var body = Data()
        for event in combined {
            if case .body(let data) = event { body.append(data) }
        }
        try expectEqual(String(decoding: body, as: UTF8.self), "hello world", "chunked body reassembled")
        let ends = combined.filter { $0 == .endRequest }
        try expectEqual(ends.count, 2, "chunked request + pipelined next request")
    }

    static func testHTTPParserRejectsAmbiguityAndSmuggling() async throws {
        func feed(_ raw: String) throws -> [HTTPParserEvent] {
            var parser = HTTPRequestParser()
            return try parser.feed(Data(raw.utf8))
        }
        // Content-Length + Transfer-Encoding
        try await expectThrows("CL+TE must be rejected") {
            _ = try feed("POST / HTTP/1.1\r\nHost: h\r\nContent-Length: 5\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")
        }
        // Conflicting Content-Length values
        try await expectThrows("conflicting CL must be rejected") {
            _ = try feed("POST / HTTP/1.1\r\nHost: h\r\nContent-Length: 5\r\nContent-Length: 6\r\n\r\nhello")
        }
        // Non-numeric Content-Length
        try await expectThrows("non-numeric CL must be rejected") {
            _ = try feed("POST / HTTP/1.1\r\nHost: h\r\nContent-Length: abc\r\n\r\n")
        }
        // Unsupported transfer coding
        try await expectThrows("unsupported TE must be rejected") {
            _ = try feed("POST / HTTP/1.1\r\nHost: h\r\nTransfer-Encoding: gzip\r\n\r\n")
        }
        // Multiple Transfer-Encoding fields
        try await expectThrows("multiple TE must be rejected") {
            _ = try feed("POST / HTTP/1.1\r\nHost: h\r\nTransfer-Encoding: chunked\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")
        }
        // obs-fold
        try await expectThrows("obs-fold must be rejected") {
            _ = try feed("GET / HTTP/1.1\r\nHost: h\r\nX-A: 1\r\n  folded\r\n\r\n")
        }
        // bare LF
        try await expectThrows("bare LF must be rejected") {
            _ = try feed("GET / HTTP/1.1\nHost: h\r\n\r\n")
        }
        // NUL in request line
        try await expectThrows("NUL in request line must be rejected") {
            _ = try feed("GET /\u{0} HTTP/1.1\r\n\r\n")
        }
        // NUL in header value
        try await expectThrows("NUL in header must be rejected") {
            _ = try feed("GET / HTTP/1.1\r\nX-A: a\u{0}b\r\n\r\n")
        }
        // Request line too long (8 KiB)
        try await expectThrows("request line over 8 KiB must be rejected") {
            let target = "/" + String(repeating: "a", count: 9000)
            _ = try feed("GET \(target) HTTP/1.1\r\n\r\n")
        }
        // Header section over 64 KiB
        try await expectThrows("headers over 64 KiB must be rejected") {
            let big = String(repeating: "a", count: 70 * 1024)
            _ = try feed("GET / HTTP/1.1\r\nHost: h\r\nX-Big: \(big)\r\n\r\n")
        }
        // More than 100 headers
        try await expectThrows("more than 100 headers must be rejected") {
            var raw = "GET / HTTP/1.1\r\n"
            for i in 0..<101 { raw += "X-H\(i): v\r\n" }
            raw += "\r\n"
            _ = try feed(raw)
        }
        // Malformed chunk size
        try await expectThrows("malformed chunk size must be rejected") {
            _ = try feed("POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\nZZZ\r\n\r\n")
        }
        // Chunk line too long
        try await expectThrows("chunk line over 8 KiB must be rejected") {
            let sizeLine = String(repeating: "a", count: 9000)
            _ = try feed("POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n\(sizeLine)\r\n")
        }
        // Malformed chunk data terminator
        try await expectThrows("missing chunk CRLF must be rejected") {
            _ = try feed("POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabcXX0\r\n\r\n")
        }
        // Unsupported HTTP version
        try await expectThrows("unsupported version must be rejected") {
            _ = try feed("GET / HTTP/2.0\r\n\r\n")
        }
        // Malformed request line
        try await expectThrows("malformed request line must be rejected") {
            _ = try feed("GET / HTTP/1.1 extra\r\n\r\n")
        }
        // Incomplete request at EOF
        var mid = HTTPRequestParser()
        _ = try mid.feed(Data("GET / HTTP/1.1\r\nHost: h\r\n".utf8))
        try await expectThrows("EOF mid-head must throw incomplete") {
            _ = try mid.finish()
        }
        var midBody = HTTPRequestParser()
        _ = try midBody.feed(Data("POST / HTTP/1.1\r\nContent-Length: 10\r\n\r\nabc".utf8))
        try await expectThrows("EOF mid-body must throw incomplete") {
            _ = try midBody.finish()
        }
    }

    static func testHTTPParserExpectContinueFlag() async throws {
        var parser = HTTPRequestParser()
        let events = try parser.feed(Data("PUT /f HTTP/1.1\r\nHost: h\r\nContent-Length: 3\r\nExpect: 100-continue\r\n\r\nabc".utf8))
        guard case .requestHead(let head, let framing)? = events.first(where: {
            if case .requestHead = $0 { return true }
            return false
        }) else { throw TestFailure(message: "head event") }
        try expect(head.expectContinue, "Expect: 100-continue detected")
        try expectEqual(framing, .contentLength(3), "framing from Content-Length")
    }

    static func testHTTPRangeParsingForms() async throws {
        try expectEqual(okdiskParseRange(nil, fileSize: 100), .none, "no header -> none")
        try expectEqual(okdiskParseRange("bytes=0-0", fileSize: 100), .single(HTTPByteRange(start: 0, length: 1)), "0-0")
        try expectEqual(okdiskParseRange("bytes=10-19", fileSize: 100), .single(HTTPByteRange(start: 10, length: 10)), "closed")
        try expectEqual(okdiskParseRange("bytes=90-", fileSize: 100), .single(HTTPByteRange(start: 90, length: 10)), "open-ended")
        try expectEqual(okdiskParseRange("bytes=-10", fileSize: 100), .single(HTTPByteRange(start: 90, length: 10)), "suffix")
        try expectEqual(okdiskParseRange("bytes=-1000", fileSize: 100), .single(HTTPByteRange(start: 0, length: 100)), "suffix larger than file")
        try expectEqual(okdiskParseRange("bytes=-0", fileSize: 100), .unsatisfiable, "zero suffix")
        try expectEqual(okdiskParseRange("bytes=100-", fileSize: 100), .unsatisfiable, "start at EOF")
        try expectEqual(okdiskParseRange("bytes=200-300", fileSize: 100), .unsatisfiable, "past EOF")
        try expectEqual(okdiskParseRange("bytes=20-10", fileSize: 100), .unsatisfiable, "start > end")
        try expectEqual(okdiskParseRange("bytes=0-1,3-4", fileSize: 100), .unsupported, "multiple ranges")
        try expectEqual(okdiskParseRange("items=0-1", fileSize: 100), .unsupported, "wrong unit")
        try expectEqual(okdiskParseRange("bytes=abc", fileSize: 100), .unsupported, "malformed")
        // > 4 GiB exact lengths
        let big: UInt64 = 5 * 1024 * 1024 * 1024
        try expectEqual(okdiskParseRange("bytes=0-\(big - 1)", fileSize: big),
                        .single(HTTPByteRange(start: 0, length: big)), "closed > 4 GiB")
        try expectEqual(okdiskParseRange("bytes=\(big - 1)-", fileSize: big),
                        .single(HTTPByteRange(start: big - 1, length: 1)), "open-ended > 4 GiB")
        // Overflow
        try expectEqual(okdiskParseRange("bytes=99999999999999999999999-", fileSize: big), .unsupported, "overflow")
    }

    static func testHTTPDateRoundTrip() async throws {
        let date = Date(timeIntervalSince1970: 1_775_148_000)
        let formatted = okdiskHTTPDate(date)
        try expect(formatted.hasSuffix("GMT"), "date ends in GMT")
        let parsed = okdiskParseHTTPDate(formatted)
        try expect(parsed != nil, "RFC 1123 date parses")
        if let parsed {
            try expectEqual(Int(parsed.timeIntervalSince1970), Int(date.timeIntervalSince1970),
                            "round trip preserves the instant")
        }
        // POSIX locale: month/weekday names must match the calendar (English, not localized).
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(secondsFromGMT: 0)!
        let comps = calendar.dateComponents([.weekday, .month], from: date)
        let weekdays = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"]
        let months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"]
        let expectedWeekday = weekdays[(comps.weekday ?? 1) - 1]
        let expectedMonth = months[(comps.month ?? 1) - 1]
        try expect(formatted.contains(expectedMonth), "English month name")
        try expect(formatted.contains(expectedWeekday), "English weekday name")
    }

    static func testHTTPETagListParsingAndMatching() async throws {
        let tags = try unwrap(okdiskParseETagList("\"abc\", W/\"def\", *"), "etag list parses")
        try expectEqual(tags.count, 3, "three tags")
        try expectEqual(tags[0], HTTPETag(value: "abc", isWeak: false), "strong tag")
        try expectEqual(tags[1], HTTPETag(value: "def", isWeak: true), "weak tag")
        try expectEqual(tags[2], HTTPETag(value: "*"), "wildcard")
        try expect(okdiskParseETagList("\"unterminated") == nil, "malformed list rejected")

        // If-Match uses strong comparison.
        try expect(okdiskETagMatches([HTTPETag(value: "abc")], resourceExists: true, resourceETag: "abc", strong: true), "If-Match exact")
        try expect(!okdiskETagMatches([HTTPETag(value: "abc", isWeak: true)], resourceExists: true, resourceETag: "abc", strong: true), "If-Match weak never matches")
        try expect(!okdiskETagMatches([HTTPETag(value: "xyz")], resourceExists: true, resourceETag: "abc", strong: true), "If-Match mismatch")
        try expect(okdiskETagMatches([HTTPETag(value: "*")], resourceExists: true, resourceETag: "abc", strong: true), "If-Match * on existing")
        try expect(!okdiskETagMatches([HTTPETag(value: "*")], resourceExists: false, resourceETag: nil, strong: true), "If-Match * on missing")
        // If-None-Match uses weak comparison.
        try expect(okdiskETagMatches([HTTPETag(value: "abc", isWeak: true)], resourceExists: true, resourceETag: "abc", strong: false), "If-None-Match weak matches")
        try expect(!okdiskETagMatches([HTTPETag(value: "xyz")], resourceExists: true, resourceETag: "abc", strong: false), "If-None-Match mismatch")
    }

    static func testHTTPResponseSerialization() async throws {
        let date = Date(timeIntervalSince1970: 1_775_148_000)
        let head = HTTPResponseHead(status: 200, reason: "OK", headers: [
            HTTPHeaderField(name: "Content-Length", value: "5"),
            HTTPHeaderField(name: "X-Test", value: "yes"),
        ])
        let data = okdiskSerializeResponseHead(head, date: date)
        let text = String(decoding: data, as: UTF8.self)
        try expect(text.hasPrefix("HTTP/1.1 200 OK\r\n"), "status line first")
        try expect(text.contains("Date: \(okdiskHTTPDate(date))\r\n"), "RFC 1123 Date header matches the given instant")
        try expect(text.contains("Content-Length: 5\r\n"), "header order preserved")
        try expect(text.contains("X-Test: yes\r\n"), "custom header")
        try expect(text.hasSuffix("\r\n\r\n"), "terminator")
        try expectEqual(okdiskStatusReason(416), "Range Not Satisfiable", "reason phrase")
        try expectEqual(okdiskStatusReason(423), "Locked", "reason phrase")
        try expectEqual(okdiskStatusReason(207), "Multi-Status", "reason phrase")
    }
}
