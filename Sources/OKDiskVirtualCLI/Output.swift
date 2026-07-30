import Foundation

/// Output rendering for the CLI: human-readable lines by default, or stable machine-readable JSON
/// when `--json` is passed. JSON is pretty-printed with sorted keys so test assertions are stable.
struct Printer {
    let json: Bool

    private static let encoder: JSONEncoder = {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        return encoder
    }()

    /// Prints a single human-readable line (suppressed in JSON mode).
    func line(_ text: String = "") {
        guard !json else { return }
        Swift.print(text)
    }

    /// Prints raw bytes to stdout with no added newline (used for `read`, so content can be piped).
    /// Suppressed in JSON mode, where `read` emits a JSON object instead.
    func raw(_ data: Data) {
        guard !json else { return }
        FileHandle.standardOutput.write(data)
    }

    /// Emits a Codable value as pretty JSON (only in JSON mode).
    func jsonObject(_ value: some Encodable) {
        guard json else { return }
        if let data = try? Self.encoder.encode(value), let text = String(data: data, encoding: .utf8) {
            Swift.print(text)
        }
    }

    /// Emits a simple `{"ok": true, ...}`-style JSON result (only in JSON mode).
    func jsonResult(_ object: [String: JSONValue]) {
        guard json else { return }
        if let data = try? Self.encoder.encode(object), let text = String(data: data, encoding: .utf8) {
            Swift.print(text)
        }
    }

    /// Flushes stdout so a long-running command's banner (e.g. the serve port) is visible to a reader
    /// of a pipe before the process blocks.
    func flush() {
        fflush(stdout)
    }
}

/// A small JSON-serializable value type for building ad-hoc result objects without a dedicated struct.
enum JSONValue: Encodable {
    case string(String)
    case int(Int)
    case uint(UInt16)
    case bool(Bool)
    case strings([String])
    case null

    func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        switch self {
        case .string(let value): try container.encode(value)
        case .int(let value): try container.encode(value)
        case .uint(let value): try container.encode(value)
        case .bool(let value): try container.encode(value)
        case .strings(let value): try container.encode(value)
        case .null: try container.encodeNil()
        }
    }
}
