import Darwin
import Foundation

// MARK: - T3.1 On-demand local mount session
//
// A `VirtualFolderMountSession` is the M3 lifecycle for a REAL local WebDAV mount: it owns a
// loopback DAV gateway (M2) and drives `/sbin/mount_webdav -S` against it, verifying the kernel
// mount table before publishing `mounted`, and enforcing the unmount-before-gateway-stop invariant
// on teardown. A true mount NEVER starts the legacy-mirror watcher — the DAV gateway is the
// filesystem; there is no mirror to watch.
//
// The process runner and mount-table reader are injectable so unit tests never invoke
// mount(2)/umount(2) yet still assert the exact command shape and stop ordering.

/// Where the mount is placed. M3 automates `.direct`; `.volumes` is the M5 interactive Finder
/// fallback and returns a clear error for now.
public enum VirtualMountPathMode: String, Codable, Sendable {
    case direct
    case volumes
}

/// How a mount session executes.
///
/// - `.filesystem` is the production M3/M5 behavior: start the loopback DAV gateway, run
///   `/sbin/mount_webdav -S`, verify the kernel mount table, and enforce unmount-before-gateway-stop.
/// - `.gatewayOnly` starts ONLY the loopback DAV gateway. It is enabled exclusively by the env-gated
///   `OKDISK_E2E_NONINTERACTIVE=1` test mode so the non-interactive e2e can exercise the full DAV
///   flow from an SSH/agent shell WITHOUT any mount(2)/umount(2) syscall. It never runs the helper,
///   never reads or fakes the mount table, and never places a symlink.
public enum VirtualFolderMountExecutionMode: Sendable {
    case filesystem
    case gatewayOnly
}

/// Lifecycle state of a mount session.
public enum VirtualMountSessionState: String, Codable, Sendable {
    case starting
    case mounted
    case unmounting
    case stopped
    case failed
}

/// A snapshot of a mount session, as returned by `start()`/`info()`.
public struct OnDemandVirtualFolderMountInfo: Codable, Equatable, Sendable {
    public var sessionID: String
    public var name: String
    public var requestedPath: String
    /// The canonical path the filesystem is actually mounted at (empty until mounted).
    public var actualMountPath: String
    /// When the mount was established (ISO-8601 UTC; empty until mounted).
    public var mountedAt: String
    /// The loopback gateway port serving the mounted folder (0 until mounted).
    public var gatewayPort: UInt16
    /// The full loopback DAV root URL including the capability (`endpoint.rootURL.absoluteString`).
    /// Set ONLY on live gateway-only (env-gated test-mode) responses; nil in production responses
    /// and never persisted.
    public var gatewayRootURL: String?
    /// Execution-mode marker: `false` only for `.gatewayOnly` sessions (the label directory is not
    /// a filesystem mount); `true` for filesystem sessions.
    public var filesystemMounted: Bool
    public var state: VirtualMountSessionState

    public init(sessionID: String, name: String, requestedPath: String, actualMountPath: String,
                mountedAt: String, gatewayPort: UInt16, state: VirtualMountSessionState,
                gatewayRootURL: String? = nil, filesystemMounted: Bool = true) {
        self.sessionID = sessionID
        self.name = name
        self.requestedPath = requestedPath
        self.actualMountPath = actualMountPath
        self.mountedAt = mountedAt
        self.gatewayPort = gatewayPort
        self.gatewayRootURL = gatewayRootURL
        self.filesystemMounted = filesystemMounted
        self.state = state
    }
}

/// The result of running an external command (mount_webdav / umount).
public struct VirtualMountProcessResult: Equatable, Sendable {
    public var terminationStatus: Int32
    public var standardOutput: String
    public var standardError: String

    public init(terminationStatus: Int32, standardOutput: String = "", standardError: String = "") {
        self.terminationStatus = terminationStatus
        self.standardOutput = standardOutput
        self.standardError = standardError
    }
}

/// Runs an external command. Injectable so tests can assert exact arguments without invoking the
/// real helper binaries.
public protocol VirtualMountProcessRunning: Sendable {
    func run(executableURL: URL, arguments: [String]) async throws -> VirtualMountProcessResult
}

/// The real `Process`-based runner for `/sbin/mount_webdav` and `/sbin/umount`.
public struct VirtualMountProcessRunner: VirtualMountProcessRunning {
    public init() {}

    public func run(executableURL: URL, arguments: [String]) async throws -> VirtualMountProcessResult {
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<VirtualMountProcessResult, Error>) in
            let process = Process()
            process.executableURL = executableURL
            process.arguments = arguments
            let outPipe = Pipe()
            let errPipe = Pipe()
            process.standardOutput = outPipe
            process.standardError = errPipe
            process.terminationHandler = { finished in
                let out = String(data: outPipe.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
                let err = String(data: errPipe.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
                continuation.resume(returning: VirtualMountProcessResult(
                    terminationStatus: finished.terminationStatus,
                    standardOutput: out,
                    standardError: err
                ))
            }
            do {
                try process.run()
            } catch {
                continuation.resume(throwing: error)
            }
        }
    }
}

/// Errors thrown by a mount session.
public enum VirtualFolderMountSessionError: Error, Equatable, CustomStringConvertible {
    /// `.volumes` path mode is not automated until M5.
    case volumesModeUnavailable(String)
    /// The requested mount path is invalid (empty, not a directory, not user-owned, or non-empty).
    case invalidRequestedPath(String)
    /// The requested path is already the mountpoint of a live filesystem.
    case pathAlreadyMounted(String)
    /// The mount helper exited non-zero.
    case helperFailed(status: Int32, stderr: String)
    /// The helper succeeded but the kernel mount table does not show our WebDAV mount.
    case mountVerificationFailed(String)
    /// The helper could not be launched at all.
    case helperLaunchFailed(String)
    /// `start()` was called twice on the same session.
    case alreadyStarted
    /// Unmounting did not clear the mount table within the poll timeout.
    case stopTimedOut(String)
    /// `stop()` was unable to unmount the filesystem.
    case unmountFailed(String)

    public var description: String {
        switch self {
        case .volumesModeUnavailable(let message): return message
        case .invalidRequestedPath(let message): return message
        case .pathAlreadyMounted(let path): return "mount path is already mounted: \(path)"
        case .helperFailed(let status, let stderr):
            return "mount_webdav failed (status \(status)): \(stderr)"
        case .mountVerificationFailed(let path):
            return "mount verification failed: no WebDAV mount at \(path)"
        case .helperLaunchFailed(let message): return "could not launch mount_webdav: \(message)"
        case .alreadyStarted: return "mount session has already been started"
        case .stopTimedOut(let path): return "timed out waiting for \(path) to unmount"
        case .unmountFailed(let message): return "unmount failed: \(message)"
        }
    }
}

/// The M3 local on-demand mount session.
///
/// Start order (all-or-nothing, `mounted` published only at the end):
///   1. validate/create a user-owned, empty requested directory (reject already-mounted paths);
///   2. start the loopback DAV gateway;
///   3. run `/sbin/mount_webdav -S -v "OKDisk <name>" -o nodev,nosuid,noexec <rootURL> <mountPath>`;
///   4. verify the kernel mount table (filesystem type WebDAV, canonical mountpoint, source embeds
///      this session's capability);
///   5. publish `mounted`.
///
/// Stop order is INVARIANT — the gateway must never be stopped under a live mount:
///   1. `/sbin/umount <actualMountPath>` (or `-f` when forced);
///   2. poll the mount table until the row disappears;
///   3. stop the DAV gateway (aborting in-flight uploads/handles);
///   4. update state to `stopped`.
public actor VirtualFolderMountSession {
    private static let mountHelperPath = "/sbin/mount_webdav"
    private static let unmountHelperPath = "/sbin/umount"

    private let name: String
    private let requestedPath: String
    private let backend: any VirtualFolderAccessBackend
    private let lockBackend: any VirtualFolderLockBackend
    private let cache: VirtualFolderReadCache
    private let pathMode: VirtualMountPathMode
    /// `.filesystem` (production) or `.gatewayOnly` (env-gated non-interactive e2e; no mount syscall).
    private let executionMode: VirtualFolderMountExecutionMode
    private let processRunner: any VirtualMountProcessRunning
    private let mountTable: any VirtualFolderMountTableVerifying
    private let umountPollInterval: TimeInterval
    private let umountPollTimeout: TimeInterval
    /// Observability hook (CLI logging / test ordering assertions). Events: `start:begin`,
    /// `start:dir-ready:<path>`, `start:gateway:<port>`, `start:helper:<status>`,
    /// `start:verified:<path>`, `state:mounted`, `stop:begin`, `stop:umount:<path>`,
    /// `stop:umount-force:<path>`, `stop:unmounted`, `stop:gateway`, `state:stopped`, `state:failed`.
    private let onEvent: (@Sendable (String) -> Void)?
    /// Forwarded to the DAV gateway: invoked for every completed DAV request `(method, relativePath)`.
    /// Used by the CLI to write an access log for the real-mount e2e script.
    private let onRequest: (@Sendable (String, String) -> Void)?

    private var server: VirtualFolderDAVServer?
    private var endpoint: VirtualFolderDAVEndpoint?
    private var actualMountPath: String?
    /// In `.volumes` mode, the symlink placed at the requested path pointing at the /Volumes mount
    /// (removed only AFTER the volume is unmounted, and only when it still points at that volume).
    private var symlinkPath: String?
    /// The canonical path handed to the mount helper (set before the helper runs, so a failed start
    /// can still attempt a best-effort unmount).
    private var pendingMountPath: String?
    private var mountedAt = ""
    private var sessionID = UUID().uuidString
    private var state: VirtualMountSessionState = .starting
    private var started = false
    private var stopped = false

    public init(name: String, requestedPath: String,
                backend: any VirtualFolderAccessBackend,
                lockBackend: any VirtualFolderLockBackend,
                cache: VirtualFolderReadCache,
                pathMode: VirtualMountPathMode = .direct,
                executionMode: VirtualFolderMountExecutionMode = .filesystem,
                processRunner: any VirtualMountProcessRunning = VirtualMountProcessRunner(),
                mountTable: any VirtualFolderMountTableVerifying = VirtualFolderMountTable(),
                umountPollInterval: TimeInterval = 0.1,
                umountPollTimeout: TimeInterval = 10,
                onEvent: (@Sendable (String) -> Void)? = nil,
                onRequest: (@Sendable (String, String) -> Void)? = nil) {
        self.name = name
        self.requestedPath = requestedPath
        self.backend = backend
        self.lockBackend = lockBackend
        self.cache = cache
        self.pathMode = pathMode
        self.executionMode = executionMode
        self.processRunner = processRunner
        self.mountTable = mountTable
        self.umountPollInterval = umountPollInterval
        self.umountPollTimeout = umountPollTimeout
        self.onEvent = onEvent
        self.onRequest = onRequest
    }

    /// Starts the mount and returns the published `mounted` info. On any failure the session
    /// performs best-effort cleanup (unmount if the helper ran, stop the gateway) and ends in
    /// `failed`; nothing is published and no registry entry should be written by callers.
    public func start() async throws -> OnDemandVirtualFolderMountInfo {
        guard !started else { throw VirtualFolderMountSessionError.alreadyStarted }
        started = true
        state = .starting
        emit("start:begin")
        do {
            // 1. Validate/create a user-owned, empty requested directory. In `.volumes` mode this is
            //    where the symlink to the /Volumes mount lives; in `.direct` mode it IS the mountpoint.
            //    Gateway-only mode runs the same ownership/type/emptiness validation but never reads
            //    the mount table (there is no row to check and none is ever created).
            let canonical = try validateRequestedPath(requestedPath, checkMountTable: executionMode == .filesystem)
            emit("start:dir-ready:\(canonical)")

            // 2. Start the loopback DAV gateway.
            let server = VirtualFolderDAVServer(
                folder: name,
                backend: backend,
                cache: cache,
                lockBackend: lockBackend,
                onRequest: onRequest
            )
            self.server = server
            let endpoint = try await server.start()
            self.endpoint = endpoint
            emit("start:gateway:\(endpoint.port)")

            if executionMode == .gatewayOnly {
                // Gateway-only: the DAV gateway is the whole session. NO helper, NO mount-table
                // verification, NO symlink. `actualMountPath` is the canonical requested directory
                // used only as a diagnostic label - nothing is mounted there.
                actualMountPath = canonical
                mountedAt = okdiskNowUTC()
                state = .mounted
                emit("state:mounted")
                return info()
            }

            // 3. Choose the actual mountpoint: the requested path (direct) or the first free
            //    /Volumes/OKDisk <name>[-N] path (volumes fallback — macOS 26.4+ direct-path caveat).
            let mountPath: String
            switch pathMode {
            case .direct:
                mountPath = canonical
            case .volumes:
                mountPath = try Self.pickVolumesPath(name: name, mountTable: mountTable)
                emit("start:volumes-path:\\(mountPath)")
            }
            let arguments = Self.mountArguments(name: name, rootURL: endpoint.rootURL.absoluteString, mountPath: mountPath)
            pendingMountPath = mountPath
            let result: VirtualMountProcessResult
            do {
                result = try await processRunner.run(
                    executableURL: URL(fileURLWithPath: Self.mountHelperPath),
                    arguments: arguments
                )
            } catch {
                throw VirtualFolderMountSessionError.helperLaunchFailed(error.localizedDescription)
            }
            emit("start:helper:\(result.terminationStatus)")
            guard result.terminationStatus == 0 else {
                throw VirtualFolderMountSessionError.helperFailed(
                    status: result.terminationStatus,
                    stderr: result.standardError
                )
            }

            // 4. Verify the kernel mount table before publishing.
            guard mountTable.verifyWebDAV(mountPath: mountPath, capability: endpoint.capability) else {
                throw VirtualFolderMountSessionError.mountVerificationFailed(mountPath)
            }
            emit("start:verified:\(mountPath)")

            // 6. Volumes mode: expose the requested path as a symlink to the actual /Volumes mount.
            //    Only an empty OKDisk-created directory is ever removed to make room for the link.
            if pathMode == .volumes {
                try Self.placeSymlink(at: canonical, pointingTo: mountPath)
                symlinkPath = canonical
                emit("start:symlink:\(canonical) -> \(mountPath)")
            }

            // 7. Publish mounted.
            actualMountPath = mountPath
            mountedAt = okdiskNowUTC()
            state = .mounted
            emit("state:mounted")
            return info()
        } catch {
            state = .failed
            emit("state:failed")
            await cleanupAfterFailedStart()
            throw error
        }
    }

    /// Unmounts (first), polls the mount table, then stops the gateway. The order is invariant.
    public func stop(force: Bool = false) async throws {
        guard !stopped else { return }
        stopped = true
        state = .unmounting
        emit("stop:begin")

        // Gateway-only sessions have no filesystem row: cancel the DAV server directly without
        // reading or changing the mount table. Filesystem sessions keep the T3.1 invariant:
        // unmount FIRST, poll the mount table, then stop the gateway.
        if executionMode == .filesystem, let actual = actualMountPath {
            let arguments = force ? ["-f", actual] : [actual]
            emit(force ? "stop:umount-force:\(actual)" : "stop:umount:\(actual)")
            let result = try await processRunner.run(
                executableURL: URL(fileURLWithPath: Self.unmountHelperPath),
                arguments: arguments
            )
            // A non-zero status is tolerable only if the row is already gone (idempotent unmount).
            if result.terminationStatus != 0, mountTable.isMounted(path: actual) {
                state = .failed
                throw VirtualFolderMountSessionError.unmountFailed(
                    "\(Self.unmountHelperPath) exited \(result.terminationStatus): \(result.standardError)"
                )
            }
            // Poll until the mount-table row disappears.
            let deadline = Date().addingTimeInterval(umountPollTimeout)
            while mountTable.isMounted(path: actual) {
                if Date() > deadline {
                    state = .failed
                    throw VirtualFolderMountSessionError.stopTimedOut(actual)
                }
                try await Task.sleep(nanoseconds: UInt64(umountPollInterval * 1_000_000_000))
            }
            emit("stop:unmounted")
            // The symlink is removed ONLY AFTER the volume is unmounted, and only when it still
            // points at the actual mount path (never a path the user has since repurposed).
            if let link = symlinkPath, !link.isEmpty {
                Self.removeSymlink(at: link, pointingTo: actual)
            }
        }

        // The gateway is only ever stopped AFTER the filesystem is gone.
        await server?.stop()
        server = nil
        endpoint = nil
        emit("stop:gateway")
        state = .stopped
        emit("state:stopped")
    }

    /// A snapshot of the session.
    public func info() -> OnDemandVirtualFolderMountInfo {
        OnDemandVirtualFolderMountInfo(
            sessionID: sessionID,
            name: name,
            requestedPath: requestedPath,
            actualMountPath: actualMountPath ?? "",
            mountedAt: mountedAt,
            gatewayPort: endpoint?.port ?? 0,
            state: state,
            gatewayRootURL: endpoint?.rootURL.absoluteString,
            filesystemMounted: executionMode == .filesystem
        )
    }

    // MARK: - Internals

    /// The single fixed argument builder for `mount_webdav` (T3.1 owns this shape; the unit tests
    /// assert uppercase `-S` and the absence of lowercase `-s`).
    static func mountArguments(name: String, rootURL: String, mountPath: String) -> [String] {
        [
            "-S",                                   // uppercase: no credential UI, user-supplied URL
            "-v", "OKDisk \(name)",                 // volume name shown to the user
            "-o", "nodev,nosuid,noexec",            // no device/nosuid/noexec, like the G0 spike
            rootURL,
            mountPath,
        ]
    }

    /// Validates/creates the requested mount directory: it must canonicalize, be absent-or-an-empty
    /// directory owned by the current user, and (when `checkMountTable` is true) not already be a
    /// live mountpoint. Returns the canonical path. Gateway-only sessions pass `false`: the same
    /// ownership/type/emptiness checks keep the label directory safe without reading the mount table.
    private func validateRequestedPath(_ raw: String, checkMountTable: Bool) throws -> String {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            throw VirtualFolderMountSessionError.invalidRequestedPath("mount path is empty")
        }
        let canonical = okdiskCanonicalPathAllowingMissing(trimmed)
        if checkMountTable, mountTable.isMounted(path: canonical) {
            throw VirtualFolderMountSessionError.pathAlreadyMounted(canonical)
        }

        var isDirectory: ObjCBool = false
        if FileManager.default.fileExists(atPath: canonical, isDirectory: &isDirectory) {
            guard isDirectory.boolValue else {
                throw VirtualFolderMountSessionError.invalidRequestedPath(
                    "mount path is not a directory: \(canonical)"
                )
            }
            let attributes = try? FileManager.default.attributesOfItem(atPath: canonical)
            let owner = (attributes?[.ownerAccountID] as? NSNumber)?.intValue
            guard owner == Int(getuid()) else {
                throw VirtualFolderMountSessionError.invalidRequestedPath(
                    "mount path is not owned by the current user: \(canonical)"
                )
            }
            let contents = (try? FileManager.default.contentsOfDirectory(atPath: canonical)) ?? []
            guard contents.isEmpty else {
                throw VirtualFolderMountSessionError.invalidRequestedPath(
                    "mount path is not empty: \(canonical)"
                )
            }
        } else {
            // Create a user-owned, empty directory (the mountpoint survives unmount, left empty).
            try FileManager.default.createDirectory(atPath: canonical, withIntermediateDirectories: true)
            try? FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: canonical)
        }
        return canonical
    }

    /// Best-effort teardown after a failed start: unmount if the helper may have mounted, then stop
    /// the gateway. Never throws (the original error is rethrown by `start`). Gateway-only sessions
    /// never run the helper, so they only stop the gateway.
    private func cleanupAfterFailedStart() async {
        if executionMode == .filesystem, let actual = actualMountPath ?? pendingMountPath {
            let result = try? await processRunner.run(
                executableURL: URL(fileURLWithPath: Self.unmountHelperPath),
                arguments: [actual]
            )
            if result?.terminationStatus == 0 || !mountTable.isMounted(path: actual) {
                emit("stop:unmounted")
                if let link = symlinkPath, !link.isEmpty {
                    Self.removeSymlink(at: link, pointingTo: actual)
                }
            }
        }
        await server?.stop()
        server = nil
        endpoint = nil
        emit("stop:gateway")
    }

    private func emit(_ event: String) {
        onEvent?(event)
    }

    // MARK: - .volumes fallback helpers (M5 T5.2)

    /// The volume display name used for the /Volumes mount: `OKDisk <name>`.
    static func volumeDisplayName(name: String) -> String {
        "OKDisk " + name
    }

    /// Picks the first free `/Volumes/OKDisk <name>[-N]` path (Finder-style suffixing). A candidate
    /// is free when it does not exist AND is not already a live mountpoint.
    public static func pickVolumesPath(name: String, mountTable: any VirtualFolderMountTableVerifying) throws -> String {
        let base = "/Volumes/" + volumeDisplayName(name: name)
        var candidate = base
        var suffix = 0
        while FileManager.default.fileExists(atPath: candidate) || mountTable.isMounted(path: candidate) {
            suffix += 1
            candidate = base + "-\(suffix)"
            guard suffix < 1000 else {
                throw VirtualFolderMountSessionError.invalidRequestedPath(
                    "no free /Volumes path for \(base)"
                )
            }
        }
        return candidate
    }

    /// Places a symlink at `linkPath` pointing at `target`. The path must be absent, or an empty
    /// directory that OKDisk created (only an empty directory is ever removed — never user content).
    static func placeSymlink(at linkPath: String, pointingTo target: String) throws {
        var isDirectory: ObjCBool = false
        if FileManager.default.fileExists(atPath: linkPath, isDirectory: &isDirectory) {
            guard isDirectory.boolValue else {
                throw VirtualFolderMountSessionError.invalidRequestedPath(
                    "requested path exists and is not a directory: \(linkPath)"
                )
            }
            let contents = (try? FileManager.default.contentsOfDirectory(atPath: linkPath)) ?? []
            guard contents.isEmpty else {
                throw VirtualFolderMountSessionError.invalidRequestedPath(
                    "requested path is not empty: \(linkPath)"
                )
            }
            // Only an EMPTY directory is removed to make room for the symlink.
            try FileManager.default.removeItem(atPath: linkPath)
        }
        try FileManager.default.createSymbolicLink(atPath: linkPath, withDestinationPath: target)
    }

    /// Removes the symlink at `linkPath` only when it still points at `target` (canonical
    /// comparison). Never touches a path the user has since repurposed.
    static func removeSymlink(at linkPath: String, pointingTo target: String) {
        guard let destination = try? FileManager.default.destinationOfSymbolicLink(atPath: linkPath) else {
            return
        }
        let canonicalDestination = okdiskCanonicalPathAllowingMissing(destination)
        let canonicalTarget = okdiskCanonicalPathAllowingMissing(target)
        guard canonicalDestination == canonicalTarget else { return }
        try? FileManager.default.removeItem(atPath: linkPath)
    }
}
