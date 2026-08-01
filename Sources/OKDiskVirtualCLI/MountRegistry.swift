import Foundation
import OKDiskCore

/// The CLI-facing mount registry (schema v2), backed by the core `VirtualFolderMountRegistry`
/// which lives beside `okdisk.db` and is written atomically with mode 0600.
///
/// It exposes three namespaces to the commands:
/// - on-demand local mounts (`mount`/`unmount`/`mounts`), mode `.onDemandLocal`;
/// - legacy local mirrors (`mirror-*`), mode `.legacyMirror`;
/// - legacy v1 remote records (`remote-mount`/`remote-unmount`/`remote-mounts`) until M4.
struct MountRegistry {
    let core: VirtualFolderMountRegistry

    init(path: String) {
        self.core = VirtualFolderMountRegistry(path: path)
    }

    // MARK: On-demand mounts (local + remote)

    func addOnDemand(_ entry: VirtualFolderMountRegistryEntry) throws {
        try core.addEntry(entry)
    }

    @discardableResult
    func removeOnDemand(name: String, mode: VirtualFolderMountRegistryMode = .onDemandLocal) throws -> VirtualFolderMountRegistryEntry? {
        try core.removeEntry(name: name, mode: mode)
    }

    func onDemandEntry(name: String, mode: VirtualFolderMountRegistryMode = .onDemandLocal) -> VirtualFolderMountRegistryEntry? {
        core.entry(name: name, mode: mode)
    }

    func onDemandEntries(mode: VirtualFolderMountRegistryMode? = nil) -> [VirtualFolderMountRegistryEntry] {
        if let mode {
            return core.entries(mode: mode)
        }
        return core.entries(mode: .onDemandLocal) + core.entries(mode: .onDemandRemote)
    }

    /// Updates the state/failure of an on-demand entry in place (no-op when absent).
    func updateOnDemandState(name: String, state: String, failure: String?,
                             mode: VirtualFolderMountRegistryMode = .onDemandLocal) throws {
        try core.updateState(name: name, mode: mode, state: state, failure: failure)
    }

    /// Removes stale on-demand entries (dead owner + no live mount) and returns them.
    @discardableResult
    func pruneStale() throws -> [VirtualFolderMountRegistryEntry] {
        try core.pruneStale()
    }

    // MARK: Legacy local mirrors

    func addLegacyMirror(_ entry: VirtualFolderMountRegistryEntry) throws {
        try core.addEntry(entry)
    }

    @discardableResult
    func removeLegacyMirror(name: String) throws -> VirtualFolderMountRegistryEntry? {
        try core.removeEntry(name: name, mode: .legacyMirror)
    }

    func legacyMirror(name: String) -> VirtualFolderMountRegistryEntry? {
        core.entry(name: name, mode: .legacyMirror)
    }

    func legacyMirrors() -> [VirtualFolderMountRegistryEntry] {
        core.entries(mode: .legacyMirror)
    }

    // MARK: Legacy v1 remote records

    func addLegacyRemote(_ entry: VirtualFolderLegacyRemoteMountEntry) throws {
        try core.addLegacyRemote(entry)
    }

    @discardableResult
    func removeLegacyRemote(name: String) throws -> VirtualFolderLegacyRemoteMountEntry? {
        try core.removeLegacyRemote(name: name)
    }

    func legacyRemote(name: String) -> VirtualFolderLegacyRemoteMountEntry? {
        core.legacyRemote(name: name)
    }

    func legacyRemotes() -> [VirtualFolderLegacyRemoteMountEntry] {
        core.legacyRemoteEntries()
    }
}
