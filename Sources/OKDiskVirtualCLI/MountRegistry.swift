import Foundation

/// A persisted record of an active mount, kept by the CLI (not the core). Because the core mount
/// managers are in-memory only and a CLI command is a short-lived process, this registry is what lets
/// `mounts`/`unmount` (and the write-through file commands re-attach a mount) work across separate
/// invocations. It lives beside the local database and is written atomically (tmp + rename).
struct MountEntry: Codable, Equatable {
    enum Mode: String, Codable {
        case local
        case remote
    }

    var name: String
    var mountPath: String
    var mode: Mode
    /// Remote mounts only: the server the folder was mounted from.
    var host: String?
    var port: UInt16?
    var mountedAt: String
}

/// A tiny JSON-file-backed registry of mount entries, keyed by (mode, name).
struct MountRegistry {
    let path: String

    func load() -> [MountEntry] {
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else { return [] }
        return (try? JSONDecoder().decode([MountEntry].self, from: data)) ?? []
    }

    private func save(_ entries: [MountEntry]) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        let data = try encoder.encode(entries)
        let url = URL(fileURLWithPath: path)
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let tmp = url.appendingPathExtension("tmp-\(UUID().uuidString)")
        try data.write(to: tmp, options: .atomic)
        _ = try FileManager.default.replaceItemAt(url, withItemAt: tmp)
    }

    /// Adds or replaces the entry for (mode, name), keeping the list sorted by (mode, name).
    func add(_ entry: MountEntry) throws {
        var entries = load().filter { !($0.mode == entry.mode && $0.name == entry.name) }
        entries.append(entry)
        entries.sort { ($0.mode.rawValue, $0.name) < ($1.mode.rawValue, $1.name) }
        try save(entries)
    }

    /// Removes and returns the entry for (mode, name), or `nil` if absent.
    @discardableResult
    func remove(name: String, mode: MountEntry.Mode) throws -> MountEntry? {
        var entries = load()
        guard let index = entries.firstIndex(where: { $0.mode == mode && $0.name == name }) else { return nil }
        let removed = entries.remove(at: index)
        try save(entries)
        return removed
    }

    func find(name: String, mode: MountEntry.Mode) -> MountEntry? {
        load().first { $0.mode == mode && $0.name == name }
    }

    func list(mode: MountEntry.Mode) -> [MountEntry] {
        load().filter { $0.mode == mode }.sorted { $0.name < $1.name }
    }
}
