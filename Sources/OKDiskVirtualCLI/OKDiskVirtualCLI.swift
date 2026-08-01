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
        // Local mounts.
        case "mount": try cmdMount(context, args)
        case "unmount": try cmdUnmount(context, args)
        case "mounts": try cmdMounts(context, args)
        case "watch": try await cmdWatch(context, args)
        // File operations through a local mount.
        case "write": try cmdWrite(context, args)
        case "read": try cmdRead(context, args)
        case "ls": try cmdLS(context, args)
        case "mkdir": try cmdMkdir(context, args)
        case "rm": try cmdRm(context, args)
        // LAN server.
        case "serve": try await cmdServe(context, args)
        // Client mode.
        case "connect": try await cmdConnect(context, args)
        case "remote-mount": try await cmdRemoteMount(context, args)
        case "remote-unmount": try cmdRemoteUnmount(context, args)
        case "remote-mounts": try cmdRemoteMounts(context, args)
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
        let result = try ctx.manager.deleteVirtualFolder(name: name)
        // Deleting a folder orphans any persisted local-mount entry + its mount-dir content; empty
        // the mount dir and deregister it (mirrors `unmount`) so nothing points at a deleted folder.
        if let entry = try ctx.registry.remove(name: name, mode: .local) {
            try? okdiskEmptyMountDirectory(entry.mountPath)
            ctx.printer.line("  (unmounted \(entry.name) mount directory: \(entry.mountPath))")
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

    // MARK: - Local mounts

    static func cmdMount(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let at = args.option("at") else { throw UsageError(message: "mount requires --at <path>") }
        let mountManager = VirtualFolderMountManager(manager: ctx.manager)
        let mount = try mountManager.mount(name: name, at: at)
        try ctx.registry.add(MountEntry(name: mount.name, mountPath: mount.mountPath, mode: .local, mountedAt: mount.mountedAt))
        ctx.printer.line("mounted \(mount.name) at \(mount.mountPath)")
        ctx.printer.line("  (initial sync complete; writes via 'write/mkdir/rm' fan out to the destinations)")
        ctx.printer.jsonObject(MountJSON(entry: MountEntry(name: mount.name, mountPath: mount.mountPath, mode: .local, mountedAt: mount.mountedAt)))
    }

    static func cmdUnmount(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let entry = try ctx.registry.remove(name: name, mode: .local) else {
            throw CLIError(message: "virtual folder is not mounted: \(name)")
        }
        try okdiskEmptyMountDirectory(entry.mountPath)
        ctx.printer.line("unmounted \(entry.name) (mount directory emptied: \(entry.mountPath))")
        ctx.printer.jsonResult(["ok": .bool(true), "name": .string(entry.name), "mountPath": .string(entry.mountPath)])
    }

    static func cmdMounts(_ ctx: Context, _ args: ParsedArgs) throws {
        let entries = ctx.registry.list(mode: .local)
        printMountTable(ctx, entries, title: "local mounts")
        ctx.printer.jsonObject(entries.map(MountJSON.init))
    }

    /// Mounts a virtual folder and keeps a LIVE-SYNC watcher running in the foreground: any direct
    /// change made in the mount directory (Finder, `echo >`, `mv`, `rm`, …) propagates to the primary
    /// + replicas until SIGINT/SIGTERM, then the mount is unmounted (watcher stopped, dir emptied).
    /// This is the long-lived host for live sync in the CLI (a one-shot command can't watch).
    static func cmdWatch(_ ctx: Context, _ args: ParsedArgs) async throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let at = args.option("at") else { throw UsageError(message: "watch requires --at <path>") }
        let mountManager = VirtualFolderMountManager(manager: ctx.manager, liveSync: true)
        let mount = try mountManager.mount(name: name, at: at)
        let entry = MountEntry(name: mount.name, mountPath: mount.mountPath, mode: .local, mountedAt: mount.mountedAt)
        try ctx.registry.add(entry)
        ctx.printer.line("watching \(mount.name) at \(mount.mountPath)")
        ctx.printer.line("  (direct filesystem changes propagate to the destinations; Ctrl-C / SIGTERM stops)")
        ctx.printer.jsonObject(MountJSON(entry: entry))
        ctx.printer.flush()

        let watcher = SignalWatcher()
        await watcher.wait()
        try mountManager.unmount(name: name)
        ctx.printer.line("stopped")
    }

    // MARK: - File operations through a local mount

    static func cmdWrite(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let relativePath = try requirePositional(args, 1, "<relative-path>")
        let data = try resolveWriteData(args)
        let mount = try attachLocalMount(ctx, name: name)
        let result = try mount.writeFile(relativePath: relativePath, data: data)
        ctx.printer.line("wrote \(data.count) byte(s) to \(relativePath)")
        printOpResult(ctx, result)
        ctx.printer.jsonObject(result)
    }

    static func cmdRead(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let relativePath = try requirePositional(args, 1, "<relative-path>")
        let mount = try attachLocalMount(ctx, name: name)
        let data = try mount.readFile(relativePath: relativePath)
        if ctx.printer.json {
            ctx.printer.jsonObject(FileJSON(relativePath: relativePath, size: data.count, dataBase64: data.base64EncodedString()))
        } else {
            ctx.printer.raw(data)
        }
    }

    static func cmdLS(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let mount = try attachLocalMount(ctx, name: name)
        let nodes = try mount.listTree()
        printTree(ctx, nodes)
        ctx.printer.jsonObject(nodes)
    }

    static func cmdMkdir(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let relativePath = try requirePositional(args, 1, "<relative-path>")
        let mount = try attachLocalMount(ctx, name: name)
        let result = try mount.mkdir(relativePath: relativePath)
        ctx.printer.line("created directory \(relativePath)")
        printOpResult(ctx, result)
        ctx.printer.jsonObject(result)
    }

    static func cmdRm(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        let relativePath = try requirePositional(args, 1, "<relative-path>")
        let mount = try attachLocalMount(ctx, name: name)
        let result = try mount.delete(relativePath: relativePath)
        ctx.printer.line("deleted \(relativePath)")
        printOpResult(ctx, result)
        ctx.printer.jsonObject(result)
    }

    // MARK: - LAN server

    static func cmdServe(_ ctx: Context, _ args: ParsedArgs) async throws {
        let port = try parsePort(args, required: false) ?? 0
        let server = VirtualFolderServer(manager: ctx.manager, port: port)
        let bound = try await server.start()
        ctx.printer.line("serving virtual folders on 127.0.0.1:\(bound) (Ctrl-C to stop)")
        ctx.printer.jsonResult(["ok": .bool(true), "port": .uint(bound)])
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
        let client = VirtualFolderClient(host: host, port: port)
        try await client.connect()
        let folders = try await client.listVirtualFolders()
        client.close()
        ctx.printer.line("connected to \(host):\(port)")
        if folders.isEmpty {
            ctx.printer.line("  (no virtual folders on server)")
        } else {
            for folder in folders {
                ctx.printer.line("  \(folder.name) (primary \(folder.primaryStoreID), \(folder.replicaStoreIDs.count) replica(s))")
            }
        }
        ctx.printer.jsonObject(folders)
    }

    static func cmdRemoteMount(_ ctx: Context, _ args: ParsedArgs) async throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let at = args.option("at") else { throw UsageError(message: "remote-mount requires --at <path>") }
        guard let host = args.option("host") else { throw UsageError(message: "remote-mount requires --host <host>") }
        guard let port = try parsePort(args, required: true) else {
            throw UsageError(message: "remote-mount requires --port <n>")
        }
        let client = VirtualFolderClient(host: host, port: port)
        try await client.connect()
        let remoteManager = RemoteVirtualFolderMountManager(client: client, host: host, port: port)
        let mount = try await remoteManager.mount(name: name, at: at)
        let entry = MountEntry(name: mount.name, mountPath: mount.mountPath, mode: .remote, host: host, port: port, mountedAt: mount.mountedAt)
        try ctx.registry.add(entry)
        client.close()
        ctx.printer.line("remote-mounted \(mount.name) from \(host):\(port) at \(mount.mountPath)")
        ctx.printer.line("  (initial sync over LAN complete)")
        ctx.printer.jsonObject(MountJSON(entry: entry))
    }

    static func cmdRemoteUnmount(_ ctx: Context, _ args: ParsedArgs) throws {
        let name = try requirePositional(args, 0, "<name>")
        guard let entry = try ctx.registry.remove(name: name, mode: .remote) else {
            throw CLIError(message: "virtual folder is not remote-mounted: \(name)")
        }
        try okdiskEmptyMountDirectory(entry.mountPath)
        ctx.printer.line("remote-unmounted \(entry.name) (mount directory emptied: \(entry.mountPath))")
        ctx.printer.jsonResult(["ok": .bool(true), "name": .string(entry.name), "mountPath": .string(entry.mountPath)])
    }

    static func cmdRemoteMounts(_ ctx: Context, _ args: ParsedArgs) throws {
        let entries = ctx.registry.list(mode: .remote)
        printMountTable(ctx, entries, title: "remote mounts")
        ctx.printer.jsonObject(entries.map(MountJSON.init))
    }

    // MARK: - Helpers

    /// Re-attaches a locally mounted folder (registered by an earlier `mount`) so a fresh CLI process
    /// can perform write-through file operations on it.
    static func attachLocalMount(_ ctx: Context, name: String) throws -> VirtualFolderMount {
        guard let entry = ctx.registry.find(name: name, mode: .local) else {
            throw CLIError(message: "virtual folder is not mounted: \(name) (run 'mount \(name) --at <path>' first)")
        }
        let mountManager = VirtualFolderMountManager(manager: ctx.manager)
        return try mountManager.attachExisting(name: name, at: entry.mountPath)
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
        throw UsageError(message: "write requires one of --text <s>, --from <file>, or --stdin")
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

    static func printMountTable(_ ctx: Context, _ entries: [MountEntry], title: String) {
        if entries.isEmpty {
            ctx.printer.line("no \(title)")
            return
        }
        ctx.printer.line("NAME                 MOUNT PATH")
        for entry in entries {
            let suffix: String
            if let host = entry.host, let port = entry.port { suffix = "  [\(host):\(port)]" } else { suffix = "" }
            ctx.printer.line("\(pad(entry.name, 21))\(entry.mountPath)\(suffix)")
        }
    }

    static func pad(_ text: String, _ width: Int) -> String {
        if text.count >= width { return text + " " }
        return text + String(repeating: " ", count: width - text.count)
    }

    static func describe(_ error: Error) -> String {
        if let okdisk = error as? OKDiskError { return okdisk.description }
        if let usage = error as? UsageError { return usage.message }
        if let cli = error as? CLIError { return cli.message }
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

struct MountJSON: Encodable {
    var name: String
    var mountPath: String
    var mode: String
    var host: String?
    var port: UInt16?
    var mountedAt: String

    init(entry: MountEntry) {
        self.name = entry.name
        self.mountPath = entry.mountPath
        self.mode = entry.mode.rawValue
        self.host = entry.host
        self.port = entry.port
        self.mountedAt = entry.mountedAt
    }
}

struct FileJSON: Encodable {
    var relativePath: String
    var size: Int
    var dataBase64: String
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

LOCAL MOUNTS (mirror a virtual folder to a local directory, write-through):
  mount <name> --at <path>    Mount: initial sync from the primary into <path>.
  unmount <name>              Unmount (empties the mount directory; the directory itself is kept).
  mounts                      List active local mounts.
  watch <name> --at <path>    Mount + watch in the foreground: DIRECT filesystem changes in <path>
                              (Finder/terminal/any app) propagate to the primary + replicas until
                              Ctrl-C / SIGTERM, then the mount is unmounted.

FILE OPERATIONS (through a local mount; fan out to primary + replicas):
  write <name> <rel> (--text <s> | --from <file> | --stdin)
  read <name> <rel>           Print file content (raw; base64 in --json mode).
  ls <name>                   List the mount's tree.
  mkdir <name> <rel>          Create a directory.
  rm <name> <rel>             Delete a file or directory.

LAN SERVER:
  serve [--port N]            Run the LAN server in the foreground (prints the bound port;
                              Ctrl-C / SIGTERM stops it). Port 0 (default) picks a free port.

CLIENT MODE (mount a server-hosted virtual folder over the LAN):
  connect <host> --port N     Connect and list the server's virtual folders.
  remote-mount <name> --at <path> --host <h> --port N
                              Remote-mount: initial sync over the LAN into <path>.
  remote-unmount <name>       Remove a remote mount (empties the mount directory).
  remote-mounts               List active remote mounts.

EXAMPLES:
  okdisk-vfolder --config /tmp/vf/config dest-attach /tmp/vf/dest1
  okdisk-vfolder --config /tmp/vf/config add notes --replicas 2
  okdisk-vfolder --config /tmp/vf/config mount notes --at /tmp/vf/mnt
  okdisk-vfolder --config /tmp/vf/config write notes hello.txt --text "hi"
  okdisk-vfolder --config /tmp/vf/config remove notes
  okdisk-vfolder --config /tmp/vf/config serve --port 9555
  okdisk-vfolder --config /tmp/vf2/config remote-mount notes --at /tmp/vf2/mnt --host 127.0.0.1 --port 9555
"""
