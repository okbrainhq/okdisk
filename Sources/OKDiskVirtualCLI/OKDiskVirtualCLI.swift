import Darwin
import Foundation
import OKDiskCore

/// A usage error (bad/missing arguments). Reported on stderr with exit code 2, followed by usage.
struct UsageError: Error, CustomStringConvertible {
    var message: String
    var description: String { message }
}

/// A runtime precondition error (e.g. operating on a folder that is not mounted). Reported on stderr
/// with exit code 1 and NO usage dump — these are state problems, not syntax problems.
struct CLIError: Error, CustomStringConvertible {
    var message: String
    var description: String { message }
}

/// Shared state threaded through every command: the engine (bound to the chosen config/DB), the
/// virtual-folder manager, the persisted mount registry, and the output printer.
struct Context {
    let engine: OKDiskEngine
    let manager: VirtualFolderManager
    let registry: MountRegistry
    let printer: Printer
}

@main
struct OKDiskVirtualCLI {
    static func main() async {
        let arguments = Array(CommandLine.arguments.dropFirst())
        do {
            try await run(arguments: arguments)
        } catch let error as UsageError {
            FileHandle.standardError.write(Data("error: \(error.message)\n\n".utf8))
            FileHandle.standardError.write(Data(usageText.utf8))
            exit(2)
        } catch {
            FileHandle.standardError.write(Data("error: \(describe(error))\n".utf8))
            exit(1)
        }
    }

    /// The env-gated non-interactive test mode: gateway-only (loopback DAV without any mount
    /// syscall). Enabled ONLY by the exact value "1" of `OKDISK_E2E_NONINTERACTIVE`, which
    /// `scripts/e2e-virtual-mounts.sh` exports for its non-interactive branch. The broker process
    /// spawned by `VirtualFolderBrokerLauncher` inherits the same environment, so both sides agree.
    static var gatewayOnlyMode: Bool {
        ProcessInfo.processInfo.environment["OKDISK_E2E_NONINTERACTIVE"] == "1"
    }

    static func run(arguments: [String]) async throws {
        let args = try ArgParser.parse(arguments)

        if args.hasFlag("help") || args.hasFlag("h") || args.command == nil {
            // Explicit --help exits 0; a missing command is a usage error (exit 2) after printing help.
            let missing = args.command == nil && !args.hasFlag("help") && !args.hasFlag("h")
            print(usageText)
            if missing { exit(2) }
            return
        }

        let printer = Printer(json: args.hasFlag("json"))
        let configPath = args.option("config")
        let engine = OKDiskEngine(configPath: configPath, environment: .development)
        let dbDir = (LocalStore.defaultDBPath(configPath: configPath, environment: .development) as NSString).deletingLastPathComponent
        let context = Context(
            engine: engine,
            manager: VirtualFolderManager(engine: engine),
            registry: MountRegistry(path: dbDir + "/okdisk-vfolder-mounts.json"),
            printer: printer
        )

        let command = args.command ?? ""
        switch command {
        // Destinations (supporting scaffolding so virtual folders can be set up from the CLI).
        case "dest-attach": try cmdDestAttach(context, args)
        case "dest-list": try cmdDestList(context, args)
        case "dest-remove": try cmdDestRemove(context, args)
        // Virtual folder lifecycle.
        case "add": try cmdAdd(context, args)
        case "list": try cmdList(context, args)
        case "remove": try cmdRemove(context, args)
        // On-demand local mounts (real WebDAV, M3/M5).
        case "mount": try await cmdMount(context, args)
        case "unmount": try await cmdUnmount(context, args)
        case "mounts": try await cmdMounts(context, args)
        case "mount-doctor": try await cmdMountDoctor(context, args)
        // Legacy copy-mirror mounts (pre-M3 behavior, explicitly named).
        case "mirror-mount": try cmdMirrorMount(context, args)
        case "mirror-unmount": try cmdMirrorUnmount(context, args)
        case "mirror-mounts": try cmdMirrorMounts(context, args)
        case "mirror-watch": try await cmdMirrorWatch(context, args)
        case "mirror-write": try cmdMirrorWrite(context, args)
        case "mirror-read": try cmdMirrorRead(context, args)
        case "mirror-ls": try cmdMirrorLS(context, args)
        case "mirror-mkdir": try cmdMirrorMkdir(context, args)
        case "mirror-rm": try cmdMirrorRm(context, args)
        // LAN server.
        case "serve": try await cmdServe(context, args)
        // Client mode.
        case "connect": try await cmdConnect(context, args)
        // On-demand remote mounts (M4: local DAV gateway backed by the RPC server).
        case "remote-mount": try await cmdRemoteMount(context, args)
        case "remote-unmount": try await cmdRemoteUnmount(context, args)
        case "remote-mounts": try cmdRemoteMounts(context, args)
        // Legacy v1 remote copy-mounts (initial sync over LAN; migration-only).
        case "mirror-remote-mount": try await cmdMirrorRemoteMount(context, args)
        case "mirror-remote-unmount": try cmdMirrorRemoteUnmount(context, args)
        case "mirror-remote-mounts": try cmdMirrorRemoteMounts(context, args)
        default:
            throw UsageError(message: "unknown command: \(command)")
        }
    }

    // MARK: - Destinations

    static func cmdDestAttach(_ ctx: Context, _ args: ParsedArgs) throws {
        let path = try requirePositional(args, 0, "<path>")
        let status = try ctx.engine.attachDestination(.init(rootPath: path))
        ctx.printer.line("attached destination")
        ctx.printer.line("  path:     \(status.canonicalRootPath ?? status.rootPath)")
        ctx.printer.line("  store_id: \(status.storeID ?? "-")")
        ctx.printer.line("  state:    \(status.state.rawValue)")
        ctx.printer.jsonObject(status)
    }

    static func cmdDestList(_ ctx: Context, _ args: ParsedArgs) throws {
        let destinations = try ctx.engine.listDestinations()
        if destinations.isEmpty {
            ctx.printer.line("no destinations attached")
        } else {
            ctx.printer.line("STORE_ID                          STATE    PATH")
            for status in destinations {
                ctx.printer.line("\(pad(status.storeID ?? "-", 34))\(pad(status.state.rawValue, 9))\(status.canonicalRootPath ?? status.rootPath)")
            }
        }
        ctx.printer.jsonObject(destinations)
    }

    static func cmdDestRemove(_ ctx: Context, _ args: ParsedArgs) throws {
        let path = try requirePositional(args, 0, "<path>")
        try ctx.engine.removeDestination(rootPath: path)
        ctx.printer.line("removed destination: \(path)")
        ctx.printer.jsonResult(["ok": .bool(true), "path": .string(path)])
    }

    // MARK: - Virtual folder lifecycle

    static func cmdAdd(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let replicas = try parseReplicas(args)
        let config = try ctx.manager.createVirtualFolder(name: name, replicaCount: replicas)
        let paths = try storePathMap(ctx)
        ctx.printer.line("created virtual folder: \(config.name)")
        ctx.printer.line("  primary:  \(describeStore(config.primaryStoreID, paths))")
        ctx.printer.line("  replicas: \(config.replicaStoreIDs.map { describeStore($0, paths) }.joined(separator: ", "))")
        ctx.printer.jsonObject(VirtualFolderJSON(config: config, paths: paths))
    }

    static func cmdList(_ ctx: Context, _ args: ParsedArgs) throws {
        let folders = try ctx.manager.listVirtualFolders()
        let paths = try storePathMap(ctx)
        if folders.isEmpty {
            ctx.printer.line("no virtual folders")
        } else {
            ctx.printer.line("NAME                 PRIMARY                                  REPLICAS")
            for folder in folders {
                let primary = describeStore(folder.primaryStoreID, paths)
                let replicas = folder.replicaStoreIDs.map { $0 }.joined(separator: ",")
                ctx.printer.line("\(pad(folder.name, 21))\(pad(primary, 41))\(replicas)")
            }
        }
        ctx.printer.jsonObject(folders.map { VirtualFolderJSON(config: $0, paths: paths) })
    }

    static func cmdRemove(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        // A folder that is on-demand mounted must be unmounted first (its gateway serves the
        // folder's live tree; deleting underneath it would break the mount).
        if let onDemand = ctx.registry.onDemandEntry(name: name, mode: .onDemandLocal)
            ?? ctx.registry.onDemandEntry(name: name, mode: .onDemandRemote) {
            throw CLIError(message: "virtual folder \(name) is on-demand mounted at \(onDemand.actualMountPath); unmount it first")
        }
        let result = try ctx.manager.deleteVirtualFolder(name: name)
        // Deleting a folder orphans any persisted legacy-mirror entry + its mount-dir content; empty
        // the mount dir and deregister it (mirrors `mirror-unmount`) so nothing points at a deleted
        // folder.
        if let entry = try ctx.registry.removeLegacyMirror(name: name) {
            try? okdiskEmptyMountDirectory(entry.actualMountPath)
            ctx.printer.line("  (unmounted \(entry.name) mirror directory: \(entry.actualMountPath))")
        }
        ctx.printer.line("removed virtual folder: \(name)")
        if !result.skippedOfflineStoreIDs.isEmpty {
            ctx.printer.line("  skipped (offline): \(result.skippedOfflineStoreIDs.joined(separator: ", "))")
        }
        ctx.printer.jsonResult([
            "ok": .bool(true),
            "name": .string(name),
            "writtenStoreIDs": .strings(result.writtenStoreIDs),
            "skippedOfflineStoreIDs": .strings(result.skippedOfflineStoreIDs)
        ])
    }

    // MARK: - On-demand local mounts (real WebDAV, M3/M5)

    /// `mount <name> --at <path> [--foreground] [--actual-path direct|volumes|auto]`
    ///
    /// M5 default: spawns (or connects to) the long-lived mount broker, asks it to mount, and
    /// returns — the mount survives this CLI process. `--foreground` retains the M3 inline mode
    /// where THIS process owns the gateway until SIGINT/SIGTERM.
    static func cmdMount(_ ctx: Context, _ args: ParsedArgs) async throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let at = args.option("at") else { throw UsageError(message: "mount requires --at <path>") }
        if args.hasFlag("foreground") {
            try await cmdMountForeground(ctx, args, name: name, at: at)
            return
        }
        let broker = brokerClient(ctx, args)
        try broker.ensureBroker(configPath: args.option("config"))
        let pathMode = try parsePathMode(args)
        let record = try broker.mountLocal(name: name, at: at, pathMode: pathMode)
        if gatewayOnlyMode {
            ctx.printer.line("DAV gateway ready (no filesystem mount) at \(record.actualMountPath)")
        } else {
            ctx.printer.line("mounted \(record.name) at \(record.actualMountPath) (real WebDAV mount)")
        }
        if record.actualMountPath.hasPrefix("/Volumes/") {
            ctx.printer.line("  requested: \(record.requestedPath) (symlink to the /Volumes mount)")
        }
        ctx.printer.line("  gateway: 127.0.0.1:\(record.gatewayPort) — owned by the mount broker (survives this CLI)")
        ctx.printer.jsonObject(record)
    }

    /// The M3 inline mount: this process owns the gateway in the foreground. The registry is written
    /// only AFTER statfs verification, readiness is printed and stdout flushed, then the process
    /// waits for SIGINT/SIGTERM and runs the session stop (unmount before gateway teardown).
    static func cmdMountForeground(_ ctx: Context, _ args: ParsedArgs, name: String, at: String) async throws {
        let backend = LocalVirtualFolderAccessBackend(manager: ctx.manager)
        let accessLog = AccessLog(path: ProcessInfo.processInfo.environment["OKDISK_VMOUNT_ACCESS_LOG"]
                                  ?? ((LocalStore.defaultDBPath(configPath: args.option("config"), environment: .development) as NSString).deletingLastPathComponent + "/okdisk-vfolder-access.log"))
        defer { accessLog.close() }
        let session = VirtualFolderMountSession(
            name: name,
            requestedPath: at,
            backend: backend,
            lockBackend: LocalVirtualFolderLockBackend(),
            cache: VirtualFolderReadCache(configuration: cacheConfiguration()),
            executionMode: gatewayOnlyMode ? .gatewayOnly : .filesystem,
            onRequest: { method, relativePath in accessLog.append(method, relativePath) }
        )
        // Start = validate dir → loopback DAV → mount_webdav -S → statfs verify → mounted.
        // Any failure throws here and writes NO registry entry.
        let info = try await session.start()

        if gatewayOnlyMode {
            // Gateway-only (env-gated test mode): no registry entry — the registry models kernel
            // mounts and the direct-unmount fallback assumes a real WebDAV row. The capability URL
            // is emitted ONLY in this env-gated JSON response (the e2e captures it into a mode-0600
            // temp file); it is never persisted and never printed in human mode.
            ctx.printer.line("DAV gateway ready (no filesystem mount) at \\(info.actualMountPath)")
            ctx.printer.line("  gateway: 127.0.0.1:\\(info.gatewayPort) — Ctrl-C / SIGTERM stops")
            ctx.printer.jsonObject(GatewayOnlyMountJSON(info: info, mode: "gatewayOnlyLocal"))
            ctx.printer.flush()
            let watcher = SignalWatcher()
            await watcher.wait()
            try await session.stop()
            ctx.printer.line("stopped")
            return
        }

        // Registry write only after statfs verification. The capability is never stored — only the
        // SHA-256 of the live mount source (which embeds the capability).
        let table = VirtualFolderMountTable()
        let capabilityHash = table.stat(at: info.actualMountPath).map { okdiskSHA256Hex($0.source) } ?? ""
        let entry = VirtualFolderMountRegistryEntry(
            schemaVersion: 2,
            sessionID: info.sessionID,
            name: info.name,
            mode: .onDemandLocal,
            requestedPath: info.requestedPath,
            actualMountPath: info.actualMountPath,
            ownerPID: getpid(),
            ownerProcessStartTime: okdiskProcessStartTime(pid: getpid()) ?? 0,
            gatewayPort: info.gatewayPort,
            capabilityHash: capabilityHash,
            mountedAt: info.mountedAt,
            state: info.state.rawValue,
            failure: nil
        )
        try ctx.registry.addOnDemand(entry)
        ctx.printer.line("mounted \(info.name) at \(info.actualMountPath) (real WebDAV mount)")
        ctx.printer.line("  gateway: 127.0.0.1:\(info.gatewayPort) — Ctrl-C / SIGTERM unmounts")
        ctx.printer.jsonObject(OnDemandMountJSON(entry: entry))
        ctx.printer.flush()

        let watcher = SignalWatcher()
        await watcher.wait()
        do {
            try await session.stop()
        } catch {
            // Keep the entry (state unmounting) so `unmount --force` can clean up; report failure.
            _ = try? ctx.registry.updateOnDemandState(name: name, state: "unmounting", failure: error.localizedDescription)
            throw error
        }
        _ = try? ctx.registry.removeOnDemand(name: name)
        ctx.printer.line("unmounted \(info.name)")
    }

    /// `unmount <name> [--force]`
    ///
    /// M5: asks the long-lived broker to unmount (it validates the live mount, unmounts FIRST, then
    /// stops the gateway and drops the registry entry). When the broker is dead, falls back to the
    /// M3 direct path: validate the live mount (WebDAV row + capability-hash match), unmount it
    /// FIRST, then signal the recorded owner only after PID + start-time identity — a reused PID is
    /// never killed. Handles both local and remote on-demand mounts.
    static func cmdUnmount(_ ctx: Context, _ args: ParsedArgs) async throws {
        let name = try requirePositional(args, 0, "<name>")
        let force = args.hasFlag("force")
        let broker = brokerClient(ctx, args)
        if broker.isRunning() {
            do {
                let record = try broker.unmount(name: name, force: force)
                ctx.printer.line("unmounted \(record.name) from \(record.actualMountPath)")
                ctx.printer.jsonResult(["ok": .bool(true), "name": .string(record.name), "actualMountPath": .string(record.actualMountPath)])
                return
            } catch {
                // The broker is up but could not unmount (e.g. the mount belongs to an M3 foreground
                // process, or the session stop failed): fall back to the direct M3 path, which
                // validates the registry + live mount table and cleans stale state.
            }
        }
        try await cmdUnmountDirect(ctx, args, name: name, force: force)
    }

    /// The M3 direct unmount used when the broker is unreachable (stale mounts stay cleanable).
    static func cmdUnmountDirect(_ ctx: Context, _ args: ParsedArgs, name: String, force: Bool) async throws {
        guard let entry = ctx.registry.onDemandEntry(name: name, mode: .onDemandLocal)
            ?? ctx.registry.onDemandEntry(name: name, mode: .onDemandRemote) else {
            throw CLIError(message: "no on-demand mount registered: \(name) (run 'mount \(name) --at <path>' or 'remote-mount \(name) --at <path> --host <h> --port N' first)")
        }
        // Validate the live mount before touching anything.
        let table = VirtualFolderMountTable()
        guard let row = table.stat(at: entry.actualMountPath),
              row.filesystemType.lowercased().hasPrefix("webdav"),
              okdiskSHA256Hex(row.source) == entry.capabilityHash else {
            throw CLIError(message: "mount \(name) is not a live OKDisk WebDAV mount at \(entry.actualMountPath)")
        }
        // Unmount FIRST — this process drives /sbin/umount directly (the owner may be gone).
        let runner = VirtualMountProcessRunner()
        let result = try await runner.run(
            executableURL: URL(fileURLWithPath: "/sbin/umount"),
            arguments: force ? ["-f", entry.actualMountPath] : [entry.actualMountPath]
        )
        if result.terminationStatus != 0, table.isMounted(path: entry.actualMountPath) {
            throw CLIError(message: "unmount failed (status \(result.terminationStatus)): \(result.standardError)")
        }
        // Poll until the mount-table row disappears.
        let deadline = Date().addingTimeInterval(10)
        while table.isMounted(path: entry.actualMountPath) {
            if Date() > deadline {
                throw CLIError(message: "timed out waiting for \(entry.actualMountPath) to unmount")
            }
            try await Task.sleep(nanoseconds: 100_000_000)
        }
        // Signal the owner ONLY after PID + start-time identity check.
        if okdiskOwnerIdentityMatches(pid: entry.ownerPID, expectedStartTime: entry.ownerProcessStartTime) {
            kill(entry.ownerPID, SIGTERM)
            // Give the owner a moment to run its (now mostly no-op) session stop and exit.
            try? await Task.sleep(nanoseconds: 300_000_000)
        }
        _ = try ctx.registry.removeOnDemand(name: name, mode: entry.mode)
        ctx.printer.line("unmounted \(entry.name) from \(entry.actualMountPath)")
        ctx.printer.jsonResult(["ok": .bool(true), "name": .string(entry.name), "actualMountPath": .string(entry.actualMountPath)])
    }

    /// `mounts [--verbose]`
    ///
    /// M5: queries the broker for its live session records (requested path reported separately from
    /// the discovered actual path — macOS may append `-1` under /Volumes). When the broker is dead,
    /// falls back to the M3 registry + mount-table reconciliation, which never trusts JSON alone:
    /// stale entries are pruned and each row is checked against the gateway-process state and the
    /// live mount table.
    static func cmdMounts(_ ctx: Context, _ args: ParsedArgs) async throws {
        let verbose = args.hasFlag("verbose")
        let broker = brokerClient(ctx, args)
        if broker.isRunning(), let records = try? broker.list() {
            let pong = broker.ping()
            if records.isEmpty {
                ctx.printer.line("no on-demand mounts")
            } else if verbose {
                ctx.printer.line("NAME                 REQUESTED PATH                   ACTUAL PATH                    STATE     GATEWAY  MODE")
                for record in records {
                    let remote = record.remoteHost.map { "  [\($0):\(record.remotePort ?? 0)]" } ?? ""
                    ctx.printer.line("\(pad(record.name, 21))\(pad(record.requestedPath, 32))\(pad(record.actualMountPath, 31))\(pad(record.state, 11))\(pad(String(record.gatewayPort), 9))\(record.mode)\(remote)")
                }
                if let pong {
                    ctx.printer.line("broker: pid \(pong.brokerPID), socket \(pong.socketPath)")
                }
            } else {
                ctx.printer.line("NAME                 ACTUAL PATH")
                for record in records {
                    let remote = record.remoteHost.map { "  [\($0):\(record.remotePort ?? 0)]" } ?? ""
                    ctx.printer.line("\(pad(record.name, 21))\(record.actualMountPath)\(remote)")
                }
            }
            ctx.printer.jsonObject(records)
            return
        }
        _ = try ctx.registry.pruneStale()
        let entries = ctx.registry.onDemandEntries()
        let table = VirtualFolderMountTable()
        let statuses = entries.map { entry -> MountStatusJSON in
            let identity = entry.ownerIdentity
            let processState = okdiskOwnerIdentityMatches(pid: identity.pid, expectedStartTime: identity.startTime)
                ? "alive" : "dead"
            let row = table.stat(at: entry.actualMountPath)
            let mountState: String
            if let row, row.filesystemType.lowercased().hasPrefix("webdav"),
               okdiskSHA256Hex(row.source) == entry.capabilityHash {
                mountState = "mounted"
            } else if row != nil {
                mountState = "unexpected"
            } else {
                mountState = "absent"
            }
            return MountStatusJSON(entry: entry, process: processState, mountTable: mountState)
        }
        if statuses.isEmpty {
            ctx.printer.line("no on-demand mounts")
        } else if verbose {
            ctx.printer.line("NAME                 REQUESTED PATH                   ACTUAL PATH                    REGISTRY   PROCESS  MOUNT TABLE")
            for status in statuses {
                let suffix = status.remoteHost.map { "  [\($0):\(status.remotePort ?? 0)]" } ?? ""
                ctx.printer.line("\(pad(status.name, 21))\(pad(status.requestedPath, 32))\(pad(status.actualMountPath, 31))\(pad(status.state, 11))\(pad(status.process, 9))\(status.mountTable)\(suffix)")
            }
        } else {
            ctx.printer.line("NAME                 ACTUAL PATH")
            for status in statuses {
                let suffix = status.remoteHost.map { "  [\($0):\(status.remotePort ?? 0)]" } ?? ""
                ctx.printer.line("\(pad(status.name, 21))\(status.actualMountPath)\(suffix)")
            }
        }
        ctx.printer.jsonObject(statuses)
    }

    /// `mount-doctor [--at <path>] [--host <h> --port N] [--token-file <path>]`
    ///
    /// M5 diagnostics: broker presence/alive, mount-helper presence, OS version, active GUI session,
    /// path existence/ownership/emptiness, the macOS 26.4+ direct-path caveat, RPC server
    /// reachability/auth, every mount record, and stale mounted filesystems.
    static func cmdMountDoctor(_ ctx: Context, _ args: ParsedArgs) async throws {
        let broker = brokerClient(ctx, args)
        try broker.ensureBroker(configPath: args.option("config"))
        let port = try parsePort(args, required: false)
        let report = try broker.doctor(
            path: args.option("at"),
            host: args.option("host"),
            port: port,
            tokenFile: args.option("token-file")
        )
        MountDoctorRenderer.render(report, printer: ctx.printer)
    }

    // MARK: - Legacy copy-mirror mounts (explicitly named; pre-M3 behavior)

    static func cmdMirrorMount(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let at = args.option("at") else { throw UsageError(message: "mirror-mount requires --at <path>") }
        let mountManager = MirroredVirtualFolderMountManager(manager: ctx.manager)
        let mount = try mountManager.mount(name: name, at: at)
        try ctx.registry.addLegacyMirror(VirtualFolderMountRegistryEntry(
            schemaVersion: 2,
            sessionID: UUID().uuidString,
            name: mount.name,
            mode: .legacyMirror,
            requestedPath: mount.mountPath,
            actualMountPath: mount.mountPath,
            ownerPID: 0,
            ownerProcessStartTime: 0,
            gatewayPort: 0,
            capabilityHash: "",
            mountedAt: mount.mountedAt,
            state: "mounted",
            failure: nil
        ))
        ctx.printer.line("mirror-mounted \(mount.name) at \(mount.mountPath)")
        ctx.printer.line("  (initial sync complete; writes via 'mirror-write/mirror-mkdir/mirror-rm' fan out to the destinations)")
        ctx.printer.jsonObject(MirrorMountJSON(name: mount.name, mountPath: mount.mountPath, mountedAt: mount.mountedAt))
    }

    static func cmdMirrorUnmount(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let entry = try ctx.registry.removeLegacyMirror(name: name) else {
            throw CLIError(message: "virtual folder is not mirror-mounted: \(name)")
        }
        try okdiskEmptyMountDirectory(entry.actualMountPath)
        ctx.printer.line("mirror-unmounted \(entry.name) (mount directory emptied: \(entry.actualMountPath))")
        ctx.printer.jsonResult(["ok": .bool(true), "name": .string(entry.name), "mountPath": .string(entry.actualMountPath)])
    }

    static func cmdMirrorMounts(_ ctx: Context, _ args: ParsedArgs) throws {
        let entries = ctx.registry.legacyMirrors()
        if entries.isEmpty {
            ctx.printer.line("no legacy mirror mounts")
        } else {
            ctx.printer.line("NAME                 MOUNT PATH")
            for entry in entries {
                ctx.printer.line("\(pad(entry.name, 21))\(entry.actualMountPath)")
            }
        }
        ctx.printer.jsonObject(entries.map { MirrorMountJSON(name: $0.name, mountPath: $0.actualMountPath, mountedAt: $0.mountedAt) })
    }

    /// Mirror-mounts a virtual folder and keeps a LIVE-SYNC watcher running in the foreground: any
    /// direct change made in the mount directory (Finder, `echo >`, `mv`, `rm`, …) propagates to the
    /// primary + replicas until SIGINT/SIGTERM, then the mirror is unmounted (watcher stopped, dir
    /// emptied). This is the long-lived host for live sync in the CLI (a one-shot command can't
    /// watch).
    static func cmdMirrorWatch(_ ctx: Context, _ args: ParsedArgs) async throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let at = args.option("at") else { throw UsageError(message: "mirror-watch requires --at <path>") }
        let mountManager = MirroredVirtualFolderMountManager(manager: ctx.manager, liveSync: true)
        let mount = try mountManager.mount(name: name, at: at)
        try ctx.registry.addLegacyMirror(VirtualFolderMountRegistryEntry(
            schemaVersion: 2,
            sessionID: UUID().uuidString,
            name: mount.name,
            mode: .legacyMirror,
            requestedPath: mount.mountPath,
            actualMountPath: mount.mountPath,
            ownerPID: 0,
            ownerProcessStartTime: 0,
            gatewayPort: 0,
            capabilityHash: "",
            mountedAt: mount.mountedAt,
            state: "mounted",
            failure: nil
        ))
        ctx.printer.line("watching \(mount.name) at \(mount.mountPath)")
        ctx.printer.line("  (direct filesystem changes propagate to the destinations; Ctrl-C / SIGTERM stops)")
        ctx.printer.jsonObject(MirrorMountJSON(name: mount.name, mountPath: mount.mountPath, mountedAt: mount.mountedAt))
        ctx.printer.flush()

        let watcher = SignalWatcher()
        await watcher.wait()
        try mountManager.unmount(name: name)
        _ = try? ctx.registry.removeLegacyMirror(name: name)
        ctx.printer.line("stopped")
    }

    // MARK: - File operations through a legacy mirror

    static func cmdMirrorWrite(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let relativePath = try requirePositional(args, 1, "<relative-path>")
        let data = try resolveWriteData(args)
        let mount = try attachLocalMirror(ctx, name: name)
        let result = try mount.writeFile(relativePath: relativePath, data: data)
        ctx.printer.line("wrote \(data.count) byte(s) to \(relativePath)")
        printOpResult(ctx, result)
        ctx.printer.jsonObject(result)
    }

    static func cmdMirrorRead(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let relativePath = try requirePositional(args, 1, "<relative-path>")
        let mount = try attachLocalMirror(ctx, name: name)
        let data = try mount.readFile(relativePath: relativePath)
        if ctx.printer.json {
            ctx.printer.jsonObject(FileJSON(relativePath: relativePath, size: data.count, dataBase64: data.base64EncodedString()))
        } else {
            ctx.printer.raw(data)
        }
    }

    static func cmdMirrorLS(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let mount = try attachLocalMirror(ctx, name: name)
        let nodes = try mount.listTree()
        printTree(ctx, nodes)
        ctx.printer.jsonObject(nodes)
    }

    static func cmdMirrorMkdir(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let relativePath = try requirePositional(args, 1, "<relative-path>")
        let mount = try attachLocalMirror(ctx, name: name)
        let result = try mount.mkdir(relativePath: relativePath)
        ctx.printer.line("created directory \(relativePath)")
        printOpResult(ctx, result)
        ctx.printer.jsonObject(result)
    }

    static func cmdMirrorRm(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let relativePath = try requirePositional(args, 1, "<relative-path>")
        let mount = try attachLocalMirror(ctx, name: name)
        let result = try mount.delete(relativePath: relativePath)
        ctx.printer.line("deleted \(relativePath)")
        printOpResult(ctx, result)
        ctx.printer.jsonObject(result)
    }

    // MARK: - LAN server

    /// `serve [--port N] [--token-file <path>] [--dev-v1]`
    ///
    /// M4 default posture: v2-only, authenticated. The server ID + token SHA-256 hash persist in
    /// `okdisk-vfolder-server.json` beside the config DB (mode 0600); the plaintext token lives only
    /// in the token file (0600), never in logs or the registry. `--dev-v1` explicitly re-enables the
    /// legacy unauthenticated v1 protocol.
    static func cmdServe(_ ctx: Context, _ args: ParsedArgs) async throws {
        let port = try parsePort(args, required: false) ?? 0
        let dbDir = (LocalStore.defaultDBPath(configPath: args.option("config"), environment: .development) as NSString).deletingLastPathComponent
        let tokenFile = args.option("token-file")
        let identity: VirtualFolderServerIdentity
        let generatedToken: String
        do {
            let loaded = try VirtualFolderServerIdentity.loadOrCreate(inDirectory: dbDir, tokenFile: tokenFile)
            identity = loaded.identity
            generatedToken = loaded.token
        } catch {
            throw CLIError(message: "cannot initialize server identity: \(error.localizedDescription)")
        }
        let server = VirtualFolderServer(
            manager: ctx.manager,
            port: port,
            tokenHash: identity.tokenHash,
            allowUnauthenticatedV1: args.hasFlag("dev-v1"),
            serverID: identity.serverID
        )
        let bound = try await server.start()
        let tokenPath = tokenFile ?? (dbDir + "/okdisk-vfolder-server.token")
        let modeDescription = args.hasFlag("dev-v1") ? "v2 (authenticated) + legacy v1 (dev flag)" : "v2 (authenticated)"
        ctx.printer.line("serving virtual folders on 127.0.0.1:\(bound) (\(modeDescription))")
        ctx.printer.line("  server id: \(identity.serverID)")
        if !generatedToken.isEmpty {
            ctx.printer.line("  token:     written to \(tokenPath) (mode 0600; share with clients via --token-file)")
        }
        ctx.printer.jsonResult([
            "ok": .bool(true),
            "port": .uint(bound),
            "protocolVersion": .uint(2),
            "serverID": .string(identity.serverID),
            "tokenFile": .string(tokenPath)
        ])
        ctx.printer.flush()

        let watcher = SignalWatcher()
        await watcher.wait()
        server.stop()
        ctx.printer.line("stopped")
    }

    // MARK: - Client mode

    static func cmdConnect(_ ctx: Context, _ args: ParsedArgs) async throws {
        let host = try requirePositional(args, 0, "<host>")
        guard let port = try parsePort(args, required: true) else {
            throw UsageError(message: "connect requires --port <n>")
        }
        let token = try readTokenFileOption(args)
        let client = VirtualFolderClient(host: host, port: port)
        let info: VirtualFolderServerInfo
        if let token {
            info = try await client.connectV2(token: token)
        } else {
            info = try await client.connectV2(token: nil)
        }
        let folders = try await client.v2ListVirtualFolders()
        client.close()
        ctx.printer.line("connected to \(host):\(port) (v\(info.protocolVersion), server \(info.serverID))")
        if folders.isEmpty {
            ctx.printer.line("  (no virtual folders on server)")
        } else {
            for folder in folders {
                ctx.printer.line("  \(folder.name) (primary \(folder.primaryStoreID), \(folder.replicaStoreIDs.count) replica(s))")
            }
        }
        ctx.printer.jsonObject(folders)
    }

    /// `remote-mount <name> --at <path> --host <h> --port N --token-file <path> [--foreground]`
    /// `[--actual-path direct|volumes|auto]`
    ///
    /// M4/M5 on-demand remote mount: authenticates with the server (v2 hello), starts a LOCAL
    /// loopback DAV gateway backed by `RemoteVirtualFolderAccessBackend`, then runs the same M3 mount
    /// session against that gateway. No initial tree copy — the mounted filesystem reads over the
    /// LAN. Without `--foreground` the long-lived broker owns the gateway and RPC client; with
    /// `--foreground` this CLI process does (M3 inline). The registry records host/port but NEVER
    /// the token.
    static func cmdRemoteMount(_ ctx: Context, _ args: ParsedArgs) async throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let at = args.option("at") else { throw UsageError(message: "remote-mount requires --at <path>") }
        guard let host = args.option("host") else { throw UsageError(message: "remote-mount requires --host <host>") }
        guard let port = try parsePort(args, required: true) else {
            throw UsageError(message: "remote-mount requires --port <n>")
        }
        guard let tokenFile = args.option("token-file") else {
            throw UsageError(message: "remote-mount requires --token-file <path> (the server's bearer token)")
        }
        if !args.hasFlag("foreground") {
            let broker = brokerClient(ctx, args)
            try broker.ensureBroker(configPath: args.option("config"))
            let pathMode = try parsePathMode(args)
            let record = try broker.mountRemote(name: name, at: at, pathMode: pathMode,
                                                host: host, port: port, tokenFile: tokenFile)
            if gatewayOnlyMode {
                ctx.printer.line("DAV gateway ready (no filesystem mount) at \(record.actualMountPath)")
            } else {
                ctx.printer.line("remote-mounted \(record.name) from \(host):\(port) at \(record.actualMountPath) (real WebDAV mount, on-demand)")
            }
            if record.actualMountPath.hasPrefix("/Volumes/") {
                ctx.printer.line("  requested: \(record.requestedPath) (symlink to the /Volumes mount)")
            }
            ctx.printer.line("  gateway: 127.0.0.1:\(record.gatewayPort) — owned by the mount broker (survives this CLI)")
            ctx.printer.jsonObject(record)
            return
        }
        guard let token = try readTokenFileOption(args) else {
            throw UsageError(message: "remote-mount requires --token-file <path> (the server's bearer token)")
        }
        let client = VirtualFolderClient(host: host, port: port)
        let serverInfo = try await client.connectV2(token: token)
        let backend = RemoteVirtualFolderAccessBackend(client: client, serverInfo: serverInfo)
        let accessLog = AccessLog(path: ProcessInfo.processInfo.environment["OKDISK_VMOUNT_ACCESS_LOG"]
                                  ?? ((LocalStore.defaultDBPath(configPath: args.option("config"), environment: .development) as NSString).deletingLastPathComponent + "/okdisk-vfolder-access.log"))
        defer { accessLog.close() }
        let session = VirtualFolderMountSession(
            name: name,
            requestedPath: at,
            backend: backend,
            lockBackend: backend,
            cache: VirtualFolderReadCache(configuration: cacheConfiguration()),
            executionMode: gatewayOnlyMode ? .gatewayOnly : .filesystem,
            onRequest: { method, relativePath in accessLog.append(method, relativePath) }
        )
        let info = try await session.start()

        if gatewayOnlyMode {
            // Gateway-only (env-gated test mode): no registry entry — the registry models kernel
            // mounts and the direct-unmount fallback assumes a real WebDAV row. The capability URL
            // is emitted ONLY in this env-gated JSON response (the e2e captures it into a mode-0600
            // temp file); it is never persisted and never printed in human mode.
            ctx.printer.line("DAV gateway ready (no filesystem mount) at \(info.actualMountPath)")
            ctx.printer.line("  gateway: 127.0.0.1:\(info.gatewayPort) — Ctrl-C / SIGTERM stops")
            ctx.printer.jsonObject(GatewayOnlyMountJSON(info: info, mode: "gatewayOnlyRemote"))
            ctx.printer.flush()
            let watcher = SignalWatcher()
            await watcher.wait()
            try await session.stop()
            client.close()
            ctx.printer.line("stopped")
            return
        }

        let table = VirtualFolderMountTable()
        let capabilityHash = table.stat(at: info.actualMountPath).map { okdiskSHA256Hex($0.source) } ?? ""
        let entry = VirtualFolderMountRegistryEntry(
            schemaVersion: 2,
            sessionID: info.sessionID,
            name: info.name,
            mode: .onDemandRemote,
            requestedPath: info.requestedPath,
            actualMountPath: info.actualMountPath,
            ownerPID: getpid(),
            ownerProcessStartTime: okdiskProcessStartTime(pid: getpid()) ?? 0,
            gatewayPort: info.gatewayPort,
            capabilityHash: capabilityHash,
            mountedAt: info.mountedAt,
            state: info.state.rawValue,
            failure: nil,
            remoteHost: host,
            remotePort: port
        )
        try ctx.registry.addOnDemand(entry)
        ctx.printer.line("remote-mounted \(info.name) from \(host):\(port) at \(info.actualMountPath) (real WebDAV mount, on-demand)")
        ctx.printer.line("  gateway: 127.0.0.1:\(info.gatewayPort) — Ctrl-C / SIGTERM unmounts")
        ctx.printer.jsonObject(OnDemandMountJSON(entry: entry))
        ctx.printer.flush()

        let watcher = SignalWatcher()
        await watcher.wait()
        do {
            try await session.stop()
        } catch {
            _ = try? ctx.registry.updateOnDemandState(name: name, state: "unmounting", failure: error.localizedDescription, mode: .onDemandRemote)
            throw error
        }
        _ = try? ctx.registry.removeOnDemand(name: name, mode: .onDemandRemote)
        ctx.printer.line("unmounted \(info.name)")
    }

    /// `remote-unmount <name> [--force]` — same live-mount validation as `unmount`, scoped to
    /// on-demand remote mounts. M5: broker-first with the M3 direct fallback.
    static func cmdRemoteUnmount(_ ctx: Context, _ args: ParsedArgs) async throws {
        let name = try requirePositional(args, 0, "<name>")
        let force = args.hasFlag("force")
        let broker = brokerClient(ctx, args)
        if broker.isRunning() {
            do {
                let record = try broker.unmount(name: name, force: force)
                ctx.printer.line("remote-unmounted \(record.name) from \(record.actualMountPath)")
                ctx.printer.jsonResult(["ok": .bool(true), "name": .string(record.name), "actualMountPath": .string(record.actualMountPath)])
                return
            } catch {
                // Broker up but could not unmount: fall back to the direct M3 path.
            }
        }
        guard let entry = ctx.registry.onDemandEntry(name: name, mode: .onDemandRemote) else {
            throw CLIError(message: "no on-demand remote mount registered: \(name) (run 'remote-mount \(name) --at <path> --host <h> --port N --token-file <path>' first)")
        }
        let table = VirtualFolderMountTable()
        guard let row = table.stat(at: entry.actualMountPath),
              row.filesystemType.lowercased().hasPrefix("webdav"),
              okdiskSHA256Hex(row.source) == entry.capabilityHash else {
            throw CLIError(message: "mount \(name) is not a live OKDisk WebDAV mount at \(entry.actualMountPath)")
        }
        let runner = VirtualMountProcessRunner()
        let result = try await runner.run(
            executableURL: URL(fileURLWithPath: "/sbin/umount"),
            arguments: force ? ["-f", entry.actualMountPath] : [entry.actualMountPath]
        )
        if result.terminationStatus != 0, table.isMounted(path: entry.actualMountPath) {
            throw CLIError(message: "unmount failed (status \(result.terminationStatus)): \(result.standardError)")
        }
        let deadline = Date().addingTimeInterval(10)
        while table.isMounted(path: entry.actualMountPath) {
            if Date() > deadline {
                throw CLIError(message: "timed out waiting for \(entry.actualMountPath) to unmount")
            }
            try await Task.sleep(nanoseconds: 100_000_000)
        }
        if okdiskOwnerIdentityMatches(pid: entry.ownerPID, expectedStartTime: entry.ownerProcessStartTime) {
            kill(entry.ownerPID, SIGTERM)
            try? await Task.sleep(nanoseconds: 300_000_000)
        }
        _ = try ctx.registry.removeOnDemand(name: name, mode: .onDemandRemote)
        ctx.printer.line("remote-unmounted \(entry.name) from \(entry.actualMountPath)")
        ctx.printer.jsonResult(["ok": .bool(true), "name": .string(entry.name), "actualMountPath": .string(entry.actualMountPath)])
    }

    /// `remote-mounts [--verbose]` — lists on-demand remote mounts (host/port shown, token never).
    static func cmdRemoteMounts(_ ctx: Context, _ args: ParsedArgs) throws {
        let verbose = args.hasFlag("verbose")
        _ = try ctx.registry.pruneStale()
        let entries = ctx.registry.onDemandEntries(mode: .onDemandRemote)
        let table = VirtualFolderMountTable()
        if entries.isEmpty {
            ctx.printer.line("no on-demand remote mounts")
        } else if verbose {
            ctx.printer.line("NAME                 REQUESTED PATH                   ACTUAL PATH                    SERVER")
            for entry in entries {
                let server = "\(entry.remoteHost ?? "?"):\(entry.remotePort ?? 0)"
                let row = table.stat(at: entry.actualMountPath)
                let mountState = row?.filesystemType.lowercased().hasPrefix("webdav") == true ? "mounted" : "absent"
                ctx.printer.line("\(pad(entry.name, 21))\(pad(entry.requestedPath, 32))\(pad(entry.actualMountPath, 31))\(pad(server, 20))\(mountState)")
            }
        } else {
            ctx.printer.line("NAME                 ACTUAL PATH")
            for entry in entries {
                let server = "\(entry.remoteHost ?? "?"):\(entry.remotePort ?? 0)"
                ctx.printer.line("\(pad(entry.name, 21))\(entry.actualMountPath)  [\(server)]")
            }
        }
        ctx.printer.jsonObject(entries.map { RemoteMountJSON(name: $0.name, mountPath: $0.actualMountPath, host: $0.remoteHost, port: $0.remotePort, mountedAt: $0.mountedAt) })
    }

    // MARK: - Legacy v1 remote copy-mounts (migration; initial sync over LAN)

    static func cmdMirrorRemoteMount(_ ctx: Context, _ args: ParsedArgs) async throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let at = args.option("at") else { throw UsageError(message: "mirror-remote-mount requires --at <path>") }
        guard let host = args.option("host") else { throw UsageError(message: "mirror-remote-mount requires --host <host>") }
        guard let port = try parsePort(args, required: true) else {
            throw UsageError(message: "mirror-remote-mount requires --port <n>")
        }
        let client = VirtualFolderClient(host: host, port: port)
        try await client.connect()
        let remoteManager = RemoteVirtualFolderMountManager(client: client, host: host, port: port)
        let mount = try await remoteManager.mount(name: name, at: at)
        try ctx.registry.addLegacyRemote(VirtualFolderLegacyRemoteMountEntry(
            name: mount.name,
            mountPath: mount.mountPath,
            host: host,
            port: port,
            mountedAt: mount.mountedAt
        ))
        client.close()
        ctx.printer.line("mirror-remote-mounted \(mount.name) from \(host):\(port) at \(mount.mountPath)")
        ctx.printer.line("  (LEGACY: initial sync over LAN complete; prefer 'remote-mount' for on-demand access)")
        ctx.printer.jsonObject(RemoteMountJSON(name: mount.name, mountPath: mount.mountPath, host: host, port: port, mountedAt: mount.mountedAt))
    }

    static func cmdMirrorRemoteUnmount(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let entry = try ctx.registry.removeLegacyRemote(name: name) else {
            throw CLIError(message: "virtual folder is not legacy-remote-mounted: \(name)")
        }
        try okdiskEmptyMountDirectory(entry.mountPath)
        ctx.printer.line("mirror-remote-unmounted \(entry.name) (mount directory emptied: \(entry.mountPath))")
        ctx.printer.jsonResult(["ok": .bool(true), "name": .string(entry.name), "mountPath": .string(entry.mountPath)])
    }

    static func cmdMirrorRemoteMounts(_ ctx: Context, _ args: ParsedArgs) throws {
        let entries = ctx.registry.legacyRemotes()
        if entries.isEmpty {
            ctx.printer.line("no legacy remote mounts")
        } else {
            ctx.printer.line("NAME                 MOUNT PATH")
            for entry in entries {
                let suffix: String
                if let host = entry.host, let port = entry.port { suffix = "  [\(host):\(port)]" } else { suffix = "" }
                ctx.printer.line("\(pad(entry.name, 21))\(entry.mountPath)\(suffix)")
            }
        }
        ctx.printer.jsonObject(entries.map { RemoteMountJSON(name: $0.name, mountPath: $0.mountPath, host: $0.host, port: $0.port, mountedAt: $0.mountedAt) })
    }

    // MARK: - Helpers

    /// Re-attaches a legacy mirror (registered by an earlier `mirror-mount`) so a fresh CLI process
    /// can perform write-through file operations on it.
    static func attachLocalMirror(_ ctx: Context, name: String) throws -> MirroredVirtualFolderMount {
        guard let entry = ctx.registry.legacyMirror(name: name) else {
            throw CLIError(message: "virtual folder is not mirror-mounted: \(name) (run 'mirror-mount \(name) --at <path>' first)")
        }
        let mountManager = MirroredVirtualFolderMountManager(manager: ctx.manager)
        return try mountManager.attachExisting(name: name, at: entry.actualMountPath)
    }

    /// The gateway read-cache root for on-demand mounts: `~/Library/Caches/OKDisk/VirtualMounts/v1`
    /// unless `OKDISK_VMOUNT_CACHE_DIR` overrides it (the e2e script uses an isolated cache).
    static func cacheConfiguration() -> VirtualFolderReadCache.Configuration {
        let defaultRoot = FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask)[0]
            .appendingPathComponent("OKDisk/VirtualMounts/v1", isDirectory: true)
        let root: URL
        if let override = ProcessInfo.processInfo.environment["OKDISK_VMOUNT_CACHE_DIR"], !override.isEmpty {
            root = URL(fileURLWithPath: override)
        } else {
            root = defaultRoot
        }
        return VirtualFolderReadCache.Configuration(rootURL: root)
    }

    /// The M5 broker client for the current config's DB directory.
    static func brokerClient(_ ctx: Context, _ args: ParsedArgs) -> MountBrokerClient {
        let dbDir = (LocalStore.defaultDBPath(configPath: args.option("config"), environment: .development) as NSString).deletingLastPathComponent
        return MountBrokerClient(dbDirectory: dbDir)
    }

    /// Parses `--actual-path direct|volumes|auto` (default `auto`: direct unless the requested path
    /// already lives under /Volumes, where the volumes fallback applies).
    static func parsePathMode(_ args: ParsedArgs) throws -> VirtualMountPathModePreference {
        guard let raw = args.option("actual-path") else { return .auto }
        switch raw {
        case "direct": return .direct
        case "volumes": return .volumes
        case "auto": return .auto
        default: throw UsageError(message: "invalid --actual-path: \(raw) (expected direct|volumes|auto)")
        }
    }

    static func requirePositional(_ args: ParsedArgs, _ index: Int, _ label: String) throws -> String {
        let commandArgs = args.commandArgs
        guard index < commandArgs.count, !commandArgs[index].isEmpty else {
            throw UsageError(message: "missing argument \(label)")
        }
        return commandArgs[index]
    }

    static func parseReplicas(_ args: ParsedArgs) throws -> Int {
        guard let raw = args.option("replicas") else { return 1 }
        guard let value = Int(raw), value >= 1 else { throw UsageError(message: "invalid --replicas: \(raw)") }
        return value
    }

    static func parsePort(_ args: ParsedArgs, required: Bool) throws -> UInt16? {
        guard let raw = args.option("port") else { return required ? nil : 0 }
        guard let value = Int(raw), value >= 0, value <= 65535 else { throw UsageError(message: "invalid --port: \(raw)") }
        return UInt16(value)
    }

    static func resolveWriteData(_ args: ParsedArgs) throws -> Data {
        if args.hasFlag("stdin") {
            return FileHandle.standardInput.readDataToEndOfFile()
        }
        if let text = args.option("text") {
            return Data(text.utf8)
        }
        if let from = args.option("from") {
            guard let data = try? Data(contentsOf: URL(fileURLWithPath: from)) else {
                throw UsageError(message: "cannot read --from file: \(from)")
            }
            return data
        }
        throw UsageError(message: "mirror-write requires one of --text <s>, --from <file>, or --stdin")
    }

    /// Reads the bearer token from `--token-file <path>` (trimmed). Throws a usage error when the
    /// file is missing/unreadable; returns nil when the option is absent. The token is never logged
    /// and never written to the mount registry.
    static func readTokenFileOption(_ args: ParsedArgs) throws -> String? {
        guard let path = args.option("token-file") else { return nil }
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else {
            throw UsageError(message: "cannot read --token-file: \(path)")
        }
        let trimmed = String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            throw UsageError(message: "--token-file is empty: \(path)")
        }
        return trimmed
    }

    static func storePathMap(_ ctx: Context) throws -> [String: String] {
        var map: [String: String] = [:]
        for status in try ctx.engine.listDestinations() {
            if let storeID = status.storeID, let path = status.canonicalRootPath {
                map[storeID] = path
            }
        }
        return map
    }

    static func describeStore(_ storeID: String, _ paths: [String: String]) -> String {
        if let path = paths[storeID] { return "\(storeID) (\(path))" }
        return storeID
    }

    static func printOpResult(_ ctx: Context, _ result: VirtualFolderOpResult) {
        ctx.printer.line("  written stores: \(result.writtenStoreIDs.joined(separator: ", "))")
        if !result.skippedOfflineStoreIDs.isEmpty {
            ctx.printer.line("  skipped (offline): \(result.skippedOfflineStoreIDs.joined(separator: ", "))")
        }
    }

    static func printTree(_ ctx: Context, _ nodes: [VirtualFileNode]) {
        if nodes.isEmpty {
            ctx.printer.line("(empty)")
            return
        }
        for node in nodes {
            ctx.printer.line("\(pad(node.kind.rawValue, 10))\(pad(String(node.size), 10))\(node.relativePath)")
        }
    }

    static func pad(_ text: String, _ width: Int) -> String {
        if text.count >= width { return text + " " }
        return text + String(repeating: " ", count: width - text.count)
    }

    static func describe(_ error: Error) -> String {
        if let okdisk = error as? OKDiskError { return okdisk.description }
        if let access = error as? VirtualFolderAccessError { return access.description }
        if let usage = error as? UsageError { return usage.message }
        if let cli = error as? CLIError { return cli.message }
        if let session = error as? VirtualFolderMountSessionError { return session.description }
        if let broker = error as? VirtualFolderBrokerError { return broker.description }
        return error.localizedDescription
    }
}

// MARK: - JSON output models

struct VirtualFolderJSON: Encodable {
    var name: String
    var primaryStoreID: String
    var primaryPath: String?
    var replicaStoreIDs: [String]
    var createdAt: String
    var updatedAt: String

    init(config: VirtualFolderConfig, paths: [String: String]) {
        self.name = config.name
        self.primaryStoreID = config.primaryStoreID
        self.primaryPath = paths[config.primaryStoreID]
        self.replicaStoreIDs = config.replicaStoreIDs
        self.createdAt = config.createdAt
        self.updatedAt = config.updatedAt
    }
}

/// JSON for a legacy mirror mount (`mirror-mount` / `mirror-mounts`).
struct MirrorMountJSON: Encodable {
    var name: String
    var mountPath: String
    var mode: String
    var mountedAt: String

    init(name: String, mountPath: String, mountedAt: String) {
        self.name = name
        self.mountPath = mountPath
        self.mode = "legacyMirror"
        self.mountedAt = mountedAt
    }
}

/// JSON for an on-demand mount (`mount`). Deliberately excludes the capability and its hash.
struct OnDemandMountJSON: Encodable {
    var schemaVersion: Int
    var sessionID: String
    var name: String
    var mode: String
    var requestedPath: String
    var actualMountPath: String
    var ownerPID: Int32
    var gatewayPort: UInt16
    var mountedAt: String
    var state: String

    init(entry: VirtualFolderMountRegistryEntry) {
        self.schemaVersion = entry.schemaVersion
        self.sessionID = entry.sessionID
        self.name = entry.name
        self.mode = entry.mode.rawValue
        self.requestedPath = entry.requestedPath
        self.actualMountPath = entry.actualMountPath
        self.ownerPID = entry.ownerPID
        self.gatewayPort = entry.gatewayPort
        self.mountedAt = entry.mountedAt
        self.state = entry.state
    }
}

/// JSON for the env-gated gateway-only foreground mode (`OKDISK_E2E_NONINTERACTIVE=1`). The full
/// DAV root URL including the capability is emitted ONLY here — the e2e captures it into a mode-0600
/// temp file — and is never persisted and never printed in human mode. `mode` is `gatewayOnlyLocal`
/// or `gatewayOnlyRemote`.
struct GatewayOnlyMountJSON: Encodable {
    var sessionID: String
    var name: String
    var requestedPath: String
    var actualMountPath: String
    var gatewayPort: UInt16
    var gatewayRootURL: String
    var filesystemMounted: Bool
    var mode: String
    var state: String

    init(info: OnDemandVirtualFolderMountInfo, mode: String) {
        self.sessionID = info.sessionID
        self.name = info.name
        self.requestedPath = info.requestedPath
        self.actualMountPath = info.actualMountPath
        self.gatewayPort = info.gatewayPort
        self.gatewayRootURL = info.gatewayRootURL ?? ""
        self.filesystemMounted = info.filesystemMounted
        self.mode = mode
        self.state = info.state.rawValue
    }
}

/// JSON for `mounts [--verbose]`: registry state reconciled with gateway-process and mount-table
/// state (the CLI never trusts JSON alone).
struct MountStatusJSON: Encodable {
    var sessionID: String
    var name: String
    var mode: String
    var requestedPath: String
    var actualMountPath: String
    var state: String
    /// Registry state of the owner gateway process: `alive` or `dead`.
    var process: String
    /// Live mount-table state: `mounted`, `unexpected`, or `absent`.
    var mountTable: String
    var gatewayPort: UInt16
    var mountedAt: String
    var failure: String?
    /// RPC server identity for remote on-demand mounts (never a token).
    var remoteHost: String?
    var remotePort: UInt16?

    init(entry: VirtualFolderMountRegistryEntry, process: String, mountTable: String) {
        self.sessionID = entry.sessionID
        self.name = entry.name
        self.mode = entry.mode.rawValue
        self.requestedPath = entry.requestedPath
        self.actualMountPath = entry.actualMountPath
        self.state = entry.state
        self.process = process
        self.mountTable = mountTable
        self.gatewayPort = entry.gatewayPort
        self.mountedAt = entry.mountedAt
        self.failure = entry.failure
        self.remoteHost = entry.remoteHost
        self.remotePort = entry.remotePort
    }
}

/// JSON for a legacy v1 remote mount record.
struct RemoteMountJSON: Encodable {
    var name: String
    var mountPath: String
    var mode: String
    var host: String?
    var port: UInt16?
    var mountedAt: String

    init(name: String, mountPath: String, host: String?, port: UInt16?, mountedAt: String) {
        self.name = name
        self.mountPath = mountPath
        self.mode = "remote"
        self.host = host
        self.port = port
        self.mountedAt = mountedAt
    }
}

struct FileJSON: Encodable {
    var relativePath: String
    var size: Int
    var dataBase64: String
}

/// Appends DAV request lines (`<iso-utc> <METHOD> <relative-path>`) to a log file so the real-mount
/// e2e script can assert that `ls` produces PROPFIND with no GET and that opening a file GETs only
/// that path. Writes are serialized and synced per line.
final class AccessLog: @unchecked Sendable {
    private let lock = NSLock()
    private var handle: FileHandle?

    init(path: String) {
        let url = URL(fileURLWithPath: path)
        try? FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        if !FileManager.default.fileExists(atPath: path) {
            _ = FileManager.default.createFile(atPath: path, contents: nil)
        }
        self.handle = FileHandle(forWritingAtPath: path)
        self.handle?.seekToEndOfFile()
    }

    func append(_ method: String, _ relativePath: String) {
        lock.lock(); defer { lock.unlock() }
        guard let handle else { return }
        handle.write(Data("\(okdiskNowUTC()) \(method) \(relativePath)\n".utf8))
        try? handle.synchronize()
    }

    func close() {
        lock.lock(); defer { lock.unlock() }
        try? handle?.close()
        handle = nil
    }
}

let usageText = """
okdisk-vfolder — OKDisk virtual-folder CLI

USAGE:
  okdisk-vfolder [--config <path>] [--json] <command> [arguments]

GLOBAL OPTIONS:
  --config <path>   Anchor for the local database + mount registry (DB lives beside it as
                    okdisk.db; defaults to the OKDisk-Dev application-support directory).
  --json            Emit machine-readable JSON instead of human-readable text.
  -h, --help        Show this help.

DESTINATIONS (set up storage before creating virtual folders):
  dest-attach <path>          Attach (initialize) a destination folder.
  dest-list                   List attached destinations.
  dest-remove <path>          Remove a destination from local config (keeps its data).

VIRTUAL FOLDERS:
  add <name> [--replicas N]   Create a virtual folder pinned to up to N online destinations.
  list                        List virtual folders (name, primary, replicas).
  remove <name>               Delete a virtual folder and its data on every destination.

ON-DEMAND MOUNTS (real local WebDAV mounts, M3/M5; macOS interactive session required):
  mount <name> --at <path> [--foreground] [--actual-path direct|volumes|auto]
                              Mount the virtual folder as a REAL WebDAV filesystem (uppercase -S
                              mount_webdav, no initial copy). The default M5 mode hands the mount
                              to the long-lived OKDiskMountBroker and returns: the mount survives
                              this CLI process. --foreground keeps the M3 inline mode (this
                              process owns the gateway until Ctrl-C / SIGTERM, then unmounts
                              before stopping the gateway). --actual-path chooses the placement:
                              direct (default-ish), volumes (/Volumes + symlink at the requested
                              path — the macOS 26.4+ interactive fallback), or auto (direct unless
                              the requested path is already under /Volumes).
  unmount <name> [--force]    Ask the broker to unmount (unmount FIRST, then gateway teardown).
                              Falls back to the direct M3 path when the broker is dead, so stale
                              mounts stay cleanable.
  mounts [--verbose]          List on-demand mounts via the broker; --verbose also shows the
                              requested path separately from the actual /Volumes path, state,
                              gateway port, and broker identity. Falls back to the registry +
                              live mount table when the broker is dead (never trusts JSON alone).
  mount-doctor [--at <path>] [--host <h> --port N] [--token-file <path>]
                              Diagnose the mount stack: broker presence/alive, /sbin/mount_webdav
                              presence, OS version, active GUI session, path existence/ownership/
                              emptiness, the macOS 26.4+ direct-path caveat, optional RPC server
                              reachability/auth, mount records, and stale mounted filesystems.

LEGACY MIRROR MOUNTS (copy-on-mount fallback; explicitly named to distinguish from on-demand):
  mirror-mount <name> --at <path>
                              Mirror: initial sync from the primary into <path>.
  mirror-unmount <name>       Unmount a mirror (empties the mount directory; the dir is kept).
  mirror-mounts               List active legacy mirrors.
  mirror-watch <name> --at <path>
                              Mirror + watch in the foreground: DIRECT filesystem changes in <path>
                              (Finder/terminal/any app) propagate to the primary + replicas until
                              Ctrl-C / SIGTERM, then the mirror is unmounted.
  mirror-write <name> <rel> (--text <s> | --from <file> | --stdin)
  mirror-read <name> <rel>    Print file content (raw; base64 in --json mode).
  mirror-ls <name>            List the mirror's tree.
  mirror-mkdir <name> <rel>   Create a directory.
  mirror-rm <name> <rel>      Delete a file or directory.

LAN SERVER:
  serve [--port N] [--token-file <path>] [--dev-v1]
                              Run the LAN server in the foreground (prints the bound port;
                              Ctrl-C / SIGTERM stops it). Port 0 (default) picks a free port.
                              v2 requires the 256-bit bearer token from the token file (or a
                              generated one written beside the DB, mode 0600); the server stores
                              only the token's SHA-256 hash. --dev-v1 explicitly re-enables the
                              legacy unauthenticated v1 protocol.

CLIENT MODE (mount a server-hosted virtual folder over the LAN):
  connect <host> --port N [--token-file <path>]
                              Connect (v2 hello) and list the server's virtual folders.
  remote-mount <name> --at <path> --host <h> --port N --token-file <path> [--foreground] [--actual-path direct|volumes|auto]
                              On-demand remote mount (M4/M5): a LOCAL loopback DAV gateway backed by
                              the RPC server; real WebDAV mount, NO initial tree copy. The default
                              M5 mode hands the gateway + RPC client to the long-lived broker and
                              returns; --foreground keeps the M3 inline mode (Ctrl-C / SIGTERM
                              unmounts). The token is never logged or stored in the registry.
  remote-unmount <name> [--force]
                              Unmount an on-demand remote mount.
  remote-mounts [--verbose]   List on-demand remote mounts (host:port shown, token never).
  mirror-remote-mount <name> --at <path> --host <h> --port N
                              LEGACY: initial sync over the LAN into <path> (migration only;
                              prefer remote-mount).
  mirror-remote-unmount <name>
                              Remove a legacy remote mount (empties the mount directory).
  mirror-remote-mounts        List active legacy remote mounts.

EXAMPLES:
  okdisk-vfolder --config /tmp/vf/config dest-attach /tmp/vf/dest1
  okdisk-vfolder --config /tmp/vf/config add notes --replicas 2
  okdisk-vfolder --config /tmp/vf/config mirror-mount notes --at /tmp/vf/mnt
  okdisk-vfolder --config /tmp/vf/config mirror-write notes hello.txt --text "hi"
  okdisk-vfolder --config /tmp/vf/config mount notes --at /tmp/vf/mnt
  okdisk-vfolder --config /tmp/vf/config mount notes --at /tmp/vf/mnt --foreground
  okdisk-vfolder --config /tmp/vf/config mounts --verbose
  okdisk-vfolder --config /tmp/vf/config mount-doctor --at /tmp/vf/mnt
  okdisk-vfolder --config /tmp/vf/config remove notes
  okdisk-vfolder --config /tmp/vf/config serve --port 9555 --token-file /tmp/vf/token
  okdisk-vfolder --config /tmp/vf2/config remote-mount notes --at /tmp/vf2/mnt --host 127.0.0.1 --port 9555 --token-file /tmp/vf/token
"""
