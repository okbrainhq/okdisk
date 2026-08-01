import Foundation

/// A tiny, dependency-free argument parser for the OKDisk virtual-folder CLI.
///
/// The codebase has no external packages (no swift-argument-parser), so this hand-rolls just enough
/// parsing for the command surface: a command word, positional arguments, `--key value` /
/// `--key=value` options, and boolean flags. Options may appear before or after the command word;
/// `--config` and `--json` are treated as global and are lifted out regardless of position.
struct ParsedArgs {
    /// Positional arguments in order. The first is the command word; the rest are command arguments.
    var positionals: [String] = []
    /// Options that take a value (`--at /tmp/x`, `--port=9000`), keyed without the leading dashes.
    var options: [String: String] = [:]
    /// Boolean flags that were present (`--json`, `--stdin`, `--help`), keyed without leading dashes.
    var flags: Set<String> = []

    func option(_ name: String) -> String? { options[name] }
    func hasFlag(_ name: String) -> Bool { flags.contains(name) }

    /// The command word (first positional), or `nil` if none was given.
    var command: String? { positionals.first }
    /// The positional arguments after the command word.
    var commandArgs: [String] { Array(positionals.dropFirst()) }
}

enum ArgParseError: Error, CustomStringConvertible {
    case missingValue(String)
    var description: String {
        switch self {
        case .missingValue(let name): return "Option '--\(name)' requires a value"
        }
    }
}

enum ArgParser {
    /// Options that are boolean flags (never consume a following token as a value). Every other
    /// `--key` is assumed to take a value.
    static let booleanFlags: Set<String> = ["json", "help", "h", "stdin", "foreground", "force", "verbose", "dev-v1"]

    static func parse(_ arguments: [String]) throws -> ParsedArgs {
        var parsed = ParsedArgs()
        var index = 0
        while index < arguments.count {
            let token = arguments[index]
            if token == "--" {
                // Everything after a bare `--` is positional, verbatim.
                parsed.positionals.append(contentsOf: arguments[(index + 1)...])
                break
            }
            if token.hasPrefix("--") || (token.hasPrefix("-") && token != "-" && token.count == 2) {
                let stripped = String(token.drop(while: { $0 == "-" }))
                if let equals = stripped.firstIndex(of: "=") {
                    let key = String(stripped[..<equals])
                    let value = String(stripped[stripped.index(after: equals)...])
                    parsed.options[key] = value
                } else if booleanFlags.contains(stripped) {
                    parsed.flags.insert(stripped)
                } else {
                    guard index + 1 < arguments.count else { throw ArgParseError.missingValue(stripped) }
                    index += 1
                    parsed.options[stripped] = arguments[index]
                }
            } else {
                parsed.positionals.append(token)
            }
            index += 1
        }
        return parsed
    }
}
