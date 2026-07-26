import Foundation

/// The self-describing marker file (`folder.json`) written as a **sibling** of each replica `tree/`
/// on a destination (design: `implementation-plan-local-db-redesign.md` §4). It is written atomically
/// (tmp + rename) after every successful mirror, and refreshed on `addFolder`/`updateFolder` when the
/// destination is online.
///
/// Markers let a lost local database be rebuilt by scanning the destinations (§6). They live at
/// `data/hosts/<hostname>/<folder_id>/folder.json` — never inside `tree/` — so restore and verify
/// (which only ever look inside `tree/`) never see them.
struct FolderMarker: Codable, Equatable {
    var version: Int
    var folderID: String
    var sourcePath: String
    var hostname: String
    var excludedPatterns: [String]
    var replicaCount: Int
    var lastSyncedAt: String

    enum CodingKeys: String, CodingKey {
        case version
        case folderID = "folder_id"
        case sourcePath = "source_path"
        case hostname
        case excludedPatterns = "excluded_patterns"
        case replicaCount = "replica_count"
        case lastSyncedAt = "last_synced_at"
    }

    init(folder: FolderConfig, lastSyncedAt: String = okdiskNowUTC()) {
        self.version = 1
        self.folderID = folder.folderID
        self.sourcePath = folder.sourcePath
        self.hostname = folder.hostname
        self.excludedPatterns = folder.excludedPatterns
        self.replicaCount = folder.replicaCount
        self.lastSyncedAt = lastSyncedAt
    }
}

enum FolderMarkerStore {
    /// The marker path for a folder on a destination: a sibling of `tree/`.
    static func markerPath(destinationRoot: String, hostname: String, folderID: String) -> String {
        destinationRoot + "/data/hosts/\(hostname)/\(folderID)/folder.json"
    }

    /// Atomically writes (or refreshes) the marker for `folder` on the destination rooted at
    /// `destinationRoot`. The parent directory is created if needed (so markers can exist before the
    /// first backup creates `tree/`).
    static func write(_ folder: FolderConfig, toDestinationRoot destinationRoot: String, lastSyncedAt: String = okdiskNowUTC()) throws {
        let marker = FolderMarker(folder: folder, lastSyncedAt: lastSyncedAt)
        let data = try okdiskJSONEncoder(pretty: true).encode(marker)
        let path = markerPath(destinationRoot: destinationRoot, hostname: folder.hostname, folderID: folder.folderID)
        try okdiskAtomicWrite(data, to: path)
    }

    /// Reads the marker for a folder on a destination, or `nil` if absent/unreadable.
    static func read(destinationRoot: String, hostname: String, folderID: String) -> FolderMarker? {
        let path = markerPath(destinationRoot: destinationRoot, hostname: hostname, folderID: folderID)
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else { return nil }
        return try? okdiskJSONDecoder().decode(FolderMarker.self, from: data)
    }

    /// Removes the marker for a folder on a destination (best-effort).
    static func remove(destinationRoot: String, hostname: String, folderID: String) {
        let path = markerPath(destinationRoot: destinationRoot, hostname: hostname, folderID: folderID)
        try? okdiskRemoveItemIfExists(path)
    }
}
