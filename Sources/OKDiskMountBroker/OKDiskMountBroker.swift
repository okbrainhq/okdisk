import Darwin
import Foundation
import OKDiskCore

// MARK: - M5 T5.1 OKDiskMountBroker executable
//
// The long-lived mount broker process. It owns every background DAV gateway, cache, RPC client, and
// mount session for the on-demand virtual-folder mounts, and serves a private per-user Unix-domain
// control socket to the CLI and the app. Mounts survive the initiating CLI process; the broker
// reconciles the persisted registry on startup and unmounts everything before it exits.
//
// Usage:
//   OKDiskMountBroker --config <path> [--socket <path>] [--registry <path>] [--pid-file <path>]
//
// Signals: SIGINT/SIGTERM trigger a graceful shutdown (unmount all sessions FIRST, then stop
// gateways, remove the socket, exit 0).

@main
struct OKDiskMountBrokerMain {
    static func main() async {
        let arguments = Array(CommandLine.arguments.dropFirst())

        var configPath: String?
        var socketPath: String?
        var registryPath: String?
        var pidFilePath: String?
        var index = 0
        while index < arguments.count {
            let token = arguments[index]
            func nextValue(_ flag: String) throws -> String {
                guard index + 1 < arguments.count else { throw BrokerUsageError(message: "\(flag) requires a value") }
                index += 1
                return arguments[index]
            }
            do {
                switch token {
                case "--config": configPath = try nextValue("--config")
                case "--socket": socketPath = try nextValue("--socket")
                case "--registry": registryPath = try nextValue("--registry")
                case "--pid-file": pidFilePath = try nextValue("--pid-file")
                case "-h", "--help":
                    print(usageText)
                    return
                default:
                    throw BrokerUsageError(message: "unknown argument: \(token)")
                }
            } catch let error as BrokerUsageError {
                FileHandle.standardError.write(Data("error: \(error.message)\n\n".utf8))
                FileHandle.standardError.write(Data(usageText.utf8))
                exit(2)
            } catch {
                exit(2)
            }
            index += 1
        }

        guard let configPath, !configPath.isEmpty else {
            FileHandle.standardError.write(Data("error: --config <path> is required\n\n".utf8))
            FileHandle.standardError.write(Data(usageText.utf8))
            exit(2)
        }

        do {
            // The broker binds the same engine/database the CLI and app use for the chosen config.
            let engine = OKDiskEngine(configPath: configPath, environment: .development)
            let config = VirtualFolderMountBroker.Configuration(
                configDirectory: (LocalStore.defaultDBPath(configPath: configPath, environment: .development) as NSString).deletingLastPathComponent,
                registryPath: registryPath,
                socketPath: socketPath,
                // The broker is spawned by the CLI/app launcher and inherits its environment: the
                // env-gated non-interactive test mode (gateway-only, no mount syscall) must agree
                // with the CLI on both sides of the control socket.
                executionMode: ProcessInfo.processInfo.environment["OKDISK_E2E_NONINTERACTIVE"] == "1"
                    ? .gatewayOnly : .filesystem,
                onLog: { message in
                    FileHandle.standardError.write(Data("broker: \(message)\n".utf8))
                }
            )
            if let pidFilePath {
                try? Data("\(getpid())\n".utf8).write(to: URL(fileURLWithPath: pidFilePath), options: .atomic)
            }

            let broker = VirtualFolderMountBroker(engine: engine, configuration: config)
            try await broker.start()   // reconcile + bind the control socket (throws if already running)

            print("OKDiskMountBroker ready: pid \(getpid()), socket \(config.socketPath)")
            fflush(stdout)

            await waitForTerminationSignal()
            await broker.shutdown()    // unmount all (unmount BEFORE gateway stop), close socket
            print("OKDiskMountBroker stopped")
        } catch {
            FileHandle.standardError.write(Data("error: \(describe(error))\n".utf8))
            exit(1)
        }
    }

    /// Suspends until SIGINT/SIGTERM, resuming exactly once (mirrors the CLI's SignalWatcher, which
    /// the e2e scripts rely on for clean stops).
    static func waitForTerminationSignal() async {
        let watcher = BrokerSignalWatcher()
        await watcher.wait()
    }

    static func describe(_ error: Error) -> String {
        if let okdisk = error as? OKDiskError { return okdisk.description }
        if let broker = error as? VirtualFolderBrokerError { return broker.description }
        if let posix = error as? POSIXError { return posix.localizedDescription }
        return error.localizedDescription
    }
}

/// Suspends an async task until SIGINT or SIGTERM arrives, then resumes it exactly once so the
/// broker can shut down cleanly (unmount all, remove the socket, exit 0). The default signal
/// disposition is ignored so the process is not killed before the handler runs; the DispatchSource
/// signal sources deliver the signal to a queue instead.
final class BrokerSignalWatcher: @unchecked Sendable {
    private let lock = NSLock()
    private var continuation: CheckedContinuation<Void, Never>?
    private var sources: [DispatchSourceSignal] = []

    func wait() async {
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
            lock.lock()
            self.continuation = continuation
            lock.unlock()
            install()
        }
    }

    private func install() {
        for sig in [SIGINT, SIGTERM] {
            signal(sig, SIG_IGN)
            let source = DispatchSource.makeSignalSource(signal: sig, queue: .global())
            source.setEventHandler { [weak self] in self?.fire() }
            source.resume()
            lock.lock()
            sources.append(source)
            lock.unlock()
        }
    }

    private func fire() {
        lock.lock()
        let continuation = self.continuation
        self.continuation = nil
        let sources = self.sources
        self.sources = []
        lock.unlock()
        sources.forEach { $0.cancel() }
        continuation?.resume()
    }
}

struct BrokerUsageError: Error, CustomStringConvertible {
    var message: String
    var description: String { message }
}

let usageText = """
OKDiskMountBroker — OKDisk's long-lived on-demand mount broker

USAGE:
  OKDiskMountBroker --config <path> [--socket <path>] [--registry <path>] [--pid-file <path>]

OPTIONS:
  --config <path>    Anchor for the local database + mount registry (the DB lives beside it as
                     okdisk.db; the control socket + registry default to that directory).
  --socket <path>    Override the control-socket path (default <db-dir>/okdisk-vfolder-broker.sock).
  --registry <path>  Override the mount-registry path (default <db-dir>/okdisk-vfolder-mounts.json).
  --pid-file <path>  Write the broker PID to this file (optional).
  -h, --help         Show this help.

The broker reconciles the persisted registry against live mounts on startup, serves the private
control socket, and unmounts every session (never a gateway under a live mount) on SIGINT/SIGTERM.
"""
