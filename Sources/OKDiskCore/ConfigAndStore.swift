import Foundation

/// The identity guard written at the root of every destination (`okdisk.store.json`). Unchanged by the
/// redesign — it is how OKDisk recognises a destination and gives it a stable `store_id`.
struct StoreIdentity: Codable, Equatable {
    var schemaVersion: Int
    var storeID: String
    var createdAtUTC: String
    var createdByHostname: String
    var app: String

    enum CodingKeys: String, CodingKey {
        case schemaVersion = "schema_version"
        case storeID = "store_id"
        case createdAtUTC = "created_at_utc"
        case createdByHostname = "created_by_hostname"
        case app
    }

    init(storeID: String = UUID().uuidString, hostname: String) {
        self.schemaVersion = 1
        self.storeID = storeID
        self.createdAtUTC = okdiskNowUTC()
        self.createdByHostname = hostname
        self.app = "OKDisk"
    }
}

/// A reachable ("online") destination. The redesign stripped this down to identity + paths + a
/// writable probe: there is no replayed log and no derived health beyond online/offline (design §2).
struct DestinationContext: Equatable {
    var configuredRootPath: String
    var canonicalRootPath: String
    var identity: StoreIdentity
    var isWritable: Bool
    var status: DestinationStatus

    var storeID: String { identity.storeID }
    var storeIdentityPath: String { canonicalRootPath + "/okdisk.store.json" }
    var lockPath: String { canonicalRootPath + "/.okdisk.lock" }
    var dataRootPath: String { canonicalRootPath + "/data" }
    var tmpRootPath: String { canonicalRootPath + "/tmp" }

    func treeRoot(for folder: FolderConfig) -> String {
        dataRootPath + "/hosts/\(folder.hostname)/\(folder.folderID)/tree"
    }

    /// The folder directory that holds `tree/` and the `folder.json` marker for a folder.
    func folderDir(for folder: FolderConfig) -> String {
        dataRootPath + "/hosts/\(folder.hostname)/\(folder.folderID)"
    }
}

enum DestinationStore {
    /// Initialises a destination root: ensures `data/` + `tmp/` exist and writes `okdisk.store.json`
    /// if absent. The redesign no longer creates a metadata log here (design §2/§7).
    static func initialize(rootPath: String, hostname: String) throws -> DestinationContext {
        let fm = FileManager.default
        let standardized = okdiskStandardPath(rootPath)
        try okdiskEnsureDirectory(standardized)
        let canonical = okdiskCanonicalExistingPath(standardized)
        try okdiskEnsureDirectory(canonical + "/data")
        try okdiskEnsureDirectory(canonical + "/tmp")

        let storePath = canonical + "/okdisk.store.json"
        if !fm.fileExists(atPath: storePath) {
            let identity = StoreIdentity(hostname: hostname)
            let data = try okdiskJSONEncoder(pretty: true).encode(identity)
            try okdiskAtomicWrite(data, to: storePath)
        }

        return try loadExisting(rootPath: canonical)
    }

    static func loadExisting(rootPath: String) throws -> DestinationContext {
        let canonical = okdiskCanonicalExistingPath(rootPath)
        guard okdiskIsDirectory(canonical) else {
            throw OKDiskError.destinationUnavailable(rootPath)
        }
        let storePath = canonical + "/okdisk.store.json"
        guard FileManager.default.fileExists(atPath: storePath) else {
            throw OKDiskError.destinationUnavailable("Missing okdisk.store.json at \(canonical)")
        }
        let identity: StoreIdentity
        do {
            identity = try okdiskJSONDecoder().decode(StoreIdentity.self, from: Data(contentsOf: URL(fileURLWithPath: storePath)))
        } catch {
            throw OKDiskError.invalidConfig("Invalid store identity at \(canonical): \(error.localizedDescription)")
        }
        guard identity.schemaVersion == 1, identity.app == "OKDisk" else {
            throw OKDiskError.invalidConfig("Unsupported store identity at \(canonical)")
        }
        try okdiskEnsureDirectory(canonical + "/data")
        try okdiskEnsureDirectory(canonical + "/tmp")
        let writable = isWritable(root: canonical)
        let status = DestinationStatus(
            rootPath: rootPath,
            canonicalRootPath: canonical,
            storeID: identity.storeID,
            state: .online,
            isWritable: writable,
            message: nil
        )
        return DestinationContext(
            configuredRootPath: rootPath,
            canonicalRootPath: canonical,
            identity: identity,
            isWritable: writable,
            status: status
        )
    }

    static func isWritable(root: String) -> Bool {
        let probe = root + "/.okdisk-write-probe-\(UUID().uuidString)"
        do {
            try Data("ok".utf8).write(to: URL(fileURLWithPath: probe))
            try FileManager.default.removeItem(atPath: probe)
            return true
        } catch {
            return false
        }
    }
}
