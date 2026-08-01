import Foundation
import OKDiskCore

// MARK: - M5 T5.2 CLI broker client
//
// The CLI talks to the long-lived OKDiskMountBroker over its private Unix-domain control socket.
// `mount` (without --foreground) spawns the broker if it is not running, asks it to mount, and
// returns — the mount survives this CLI process. `unmount`/`mounts`/`mount-doctor` read and write
// through the broker; when the broker is dead, `unmount`/`mounts` fall back to the M3 direct
// registry + mount-table path so stale mounts stay cleanable.

struct MountBrokerClient {
    let socketPath: String
    let control: VirtualFolderBrokerControlClient

    init(dbDirectory: String) {
        self.socketPath = VirtualFolderBrokerLauncher.socketPath(dbDirectory: dbDirectory)
        self.control = VirtualFolderBrokerControlClient(socketPath: socketPath)
    }

    /// Whether a broker currently answers at the socket.
    func isRunning() -> Bool {
        control.ping() != nil
    }

    /// Connects to the running broker or spawns one, waiting until it answers `ping`.
    @discardableResult
    func ensureBroker(configPath: String?) throws -> Process? {
        if isRunning() { return nil }
        return try VirtualFolderBrokerLauncher.launch(configPath: configPath, socketPath: socketPath)
    }

    func ping() -> VirtualFolderBrokerPong? {
        control.ping()
    }

    @discardableResult
    func mountLocal(name: String, at path: String,
                    pathMode: VirtualMountPathModePreference) throws -> VirtualFolderBrokerMountRecord {
        let request = VirtualFolderBrokerRequest(
            id: UUID().uuidString,
            method: VirtualFolderBrokerRequest.methodMountLocal,
            mount: VirtualFolderBrokerMountRequest(name: name, requestedPath: path, pathMode: pathMode)
        )
        let response = try control.send(request)
        guard let mount = response.mount else {
            throw VirtualFolderBrokerError.protocolError("mountLocal returned no record")
        }
        return mount
    }

    @discardableResult
    func mountRemote(name: String, at path: String, pathMode: VirtualMountPathModePreference,
                     host: String, port: UInt16, tokenFile: String) throws -> VirtualFolderBrokerMountRecord {
        let request = VirtualFolderBrokerRequest(
            id: UUID().uuidString,
            method: VirtualFolderBrokerRequest.methodMountRemote,
            mount: VirtualFolderBrokerMountRequest(
                name: name, requestedPath: path, pathMode: pathMode,
                host: host, port: port, tokenFile: tokenFile
            )
        )
        let response = try control.send(request)
        guard let mount = response.mount else {
            throw VirtualFolderBrokerError.protocolError("mountRemote returned no record")
        }
        return mount
    }

    @discardableResult
    func unmount(name: String, force: Bool) throws -> VirtualFolderBrokerMountRecord {
        let request = VirtualFolderBrokerRequest(
            id: UUID().uuidString,
            method: VirtualFolderBrokerRequest.methodUnmount,
            name: name,
            force: force
        )
        let response = try control.send(request)
        guard let mount = response.mount else {
            throw VirtualFolderBrokerError.protocolError("unmount returned no record")
        }
        return mount
    }

    func list() throws -> [VirtualFolderBrokerMountRecord] {
        let request = VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodList)
        let response = try control.send(request)
        return response.mounts ?? []
    }

    func doctor(path: String?, host: String?, port: UInt16?, tokenFile: String?) throws -> VirtualFolderBrokerDoctorReport {
        let request = VirtualFolderBrokerRequest(
            id: UUID().uuidString,
            method: VirtualFolderBrokerRequest.methodDoctor,
            doctorPath: path,
            doctorHost: host,
            doctorPort: port,
            doctorTokenFile: tokenFile
        )
        let response = try control.send(request)
        guard let doctor = response.doctor else {
            throw VirtualFolderBrokerError.protocolError("doctor returned no report")
        }
        return doctor
    }

    @discardableResult
    func shutdown() throws -> VirtualFolderBrokerResponse {
        let request = VirtualFolderBrokerRequest(id: UUID().uuidString, method: VirtualFolderBrokerRequest.methodShutdown)
        return try control.send(request)
    }
}
