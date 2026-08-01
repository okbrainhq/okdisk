# OKDisk True On-Demand Mounts — Implementation Tickets

Status: execution plan for macOS 13+, SwiftPM, Swift language mode 5, and zero third-party dependencies. This document supersedes the mount implementation order in `.agent/design/virtual-folders.md`; `RESEARCH_PLAN.md` remains the rationale and compatibility record.

## 1. Non-negotiable invariants

1. A mounted directory is a real WebDAV filesystem mount. Mounting must not enumerate the full tree, fetch file bodies, or leave payload copies under the mountpoint.
2. The primary destination remains authoritative. Metadata and reads come from the primary; a mutation succeeds only after the primary commit and the existing online-replica policy complete. A cache hit must never turn a primary/server outage into a successful authoritative read or save.
3. All mutations end in `VirtualFolderManager`; DAV, RPC, cache, CLI, and app code never mutate destination payloads directly.
4. Support regular files and directories. Detect symlinks without following them, return an explicit unsupported/`403` result, and do not claim POSIX owner/group/mode, ACL, xattr, hard-link, or symlink fidelity.
5. Use only Foundation, Network.framework, Darwin, CryptoKit, Security where required for random bytes, and the system SQLite3 already used by the package. New value types are `Codable`, `Equatable`, and `Sendable` where their fields permit it; mutable shared services are actors or use an explicit lock plus `@unchecked Sendable`.
6. Keep the executable test-runner pattern. There are no XCTest targets: add test functions through `extension OKDiskCoreTestRunner`, register them in `Tests/OKDiskCoreTests/OKDiskCoreTests.swift`, and run `swift run --disable-sandbox OKDiskCoreTests`.
7. Keep the current copy-on-mount implementation only as explicitly named **legacy mirror** behavior. A type or command named simply “mount” must mean the on-demand WebDAV mount after M3.

## 2. Mandatory go/no-go gate before M1

### G0 — WebDAVFS mount compatibility spike (not merged)

Use a throwaway Swift/NWListener Class 2 DAV fixture under `$TMPDIR`, not repository production code. It must serve one directory and one regular file and implement enough `OPTIONS`, `PROPFIND`, `HEAD`, `GET`, `LOCK`/`UNLOCK`, chunked `PUT`, and `MOVE` to exercise the built-in client.

Run, from an ordinary logged-in interactive Terminal:

```bash
MOUNT_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/okdisk-dav-spike.XXXXXX")"
/sbin/mount_webdav -S -v "OKDisk-Test" \
  -o nodev,nosuid,noexec \
  "http://127.0.0.1:<port>/dav/v1/<capability>/" \
  "$MOUNT_ROOT"
mount | grep -F " on $MOUNT_ROOT "
/sbin/umount "$MOUNT_ROOT"
```

Record direct user-owned-path behavior, prompts, reads, writes, Finder/TextEdit safe-save, server loss, and unmount on macOS 13, 14, 15, and 26.4+ on Apple Silicon. Also test Finder **Connect to Server** to `/Volumes`; custom-path rejection alone is acceptable only if product accepts `/Volumes/<actual-name>` plus a symlink at the requested path. Stop this plan and pivot to FSKit if WebDAVFS cannot provide reliable Class 2 reads/writes, or if exact prompt-free arbitrary paths remain mandatory and the direct-path test requires recurring UI/root.

## 3. Milestone scope and acceptance gates

| Milestone | Scope | Exit gate |
|---|---|---|
| **M1 — protocol-neutral core** | Metadata, immediate-child listing, stable validators, read handles/ranges, bounded upload sessions, streamed authoritative commit, explicit mutation preconditions, rename/copy semantics, local backend. | Core runner proves primary-only reads, no full-tree/full-file behavior, streamed fan-out, offline/partial-failure semantics, and copy/overwrite rules. No DAV code is required. |
| **M2 — localhost DAV Class 2 gateway** | Incremental HTTP/1.1, DAV XML/path handling, read methods, gateway disk cache, then writable methods and real lock enforcement. Loopback only. | Raw-TCP tests pass without `mount(2)`. Enumeration calls metadata/immediate listing only; range GET and chunked PUT are bounded; safe-save and locks work. |
| **M3 — local foreground mount** | Real `mount_webdav -S` session, verified unmount order, CLI foreground lifecycle/status, explicit legacy-mirror commands, macOS-only real-mount script. | On this host, `ls` transfers no existing file bodies; opening one file fetches only that resource; ordinary filesystem mutations fan out; unmount leaves an empty underlying mountpoint. |
| **M4 — LAN RPC v2** | Version/auth handshake, bounded metadata/range/upload/lock RPC, server-wide leases, remote backend, remote on-demand mount through the same localhost DAV gateway. | Gateway → RPC server → manager tests pass with multi-chunk files and two-client lock contention; remote mounting performs no initial tree copy. |
| **M5 — durable lifecycle and UX** | Long-lived mount broker, validated registry/recovery, background CLI, mount doctor, `/Volumes` interactive fallback, app model/views, explicit legacy-mirror mode. | Mount survives initiating CLI exit, stale state self-repairs, app and CLI see the same sessions, and shutdown always unmounts before gateway termination. |
| **Later hardening** | TLS/pairing for untrusted LANs, primary-side change notifications/generations, manual app/OS matrix, fuzzing, >4 GiB/fault tests, cache controls, and an FSKit front end if the G0 pivot rule fires. | Production sign-off; these do not weaken M1–M5 correctness gates. |

M1 is the first merged implementation milestone. Do not combine M1 with DAV details: its contracts must remain reusable by a future FSKit front end.

---

## 4. M1 tickets — protocol-neutral core

### T1.1 — Metadata, safe paths, validators, and typed errors

**Depends on:** G0 decision to continue.

**Files**

- Create `Sources/OKDiskCore/VirtualFolderMetadata.swift`.
- Create `Sources/OKDiskCore/VirtualFolderPath.swift`.
- Modify `Sources/OKDiskCore/Models.swift`.
- Modify `Sources/OKDiskCore/VirtualFolder.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderMetadataTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` only to register the new tests.

**Required public model**

```swift
public struct VirtualFileMetadata: Codable, Equatable, Sendable {
    public var relativePath: String       // "" is the folder root
    public var kind: VirtualNodeKind
    public var size: Int64                // exact; 0 for directories
    public var modifiedAtNanoseconds: Int64
    public var createdAtNanoseconds: Int64?
    public var etag: String               // unquoted opaque value: okd1-<sha256>
    public var fileID: String             // stable primary store + dev/inode identity
    public var isReadable: Bool
    public var isWritable: Bool
    public var isExecutable: Bool
    public var childCount: Int?
}

public enum VirtualWriteCondition: Codable, Equatable, Sendable {
    case none
    case ifMatch(etag: String)
    case mustNotExist
}

public enum VirtualFolderAccessError: Error, Equatable, Sendable {
    case invalidPath(String)
    case notFound(String)
    case alreadyExists(String)
    case notDirectory(String)
    case isDirectory(String)
    case unsupportedNode(String)
    case preconditionFailed(String)
    case staleRead(String)
    case invalidHandle(String)
    case locked(String)
    case primaryUnavailable(String)
    case quotaExceeded(String)
    case partialCommit(committedStoreIDs: [String], failedStoreID: String, primaryCommitted: Bool)
}
```

Add an internal `VirtualFolderPath` with `.root` and `init(relativePath:allowRoot:) throws`. New backend paths reject NUL, backslash, absolute paths, empty interior components, `.`/`..`, and any symlink component; old CLI APIs may retain their existing normalization for legacy compatibility. Resolve components with directory descriptors plus `openat`/`fstatat(AT_SYMLINK_NOFOLLOW)` so an existing symlink cannot escape `<primary>/virtual/<name>` and an external rename cannot redirect a checked path.

Build ETags from `primaryStoreID`, `st_dev`, `st_ino`, exact `st_size`, nanosecond mtime, and nanosecond ctime, then SHA-256 with an `okdisk.virtual.etag.v1` domain separator. Do not hash file contents to answer metadata. HTTP quoting is an M2 concern; core ETags remain unquoted.

**Required behavior and traps covered**

- Use `lstat`/`fstatat`, never follow a symlink. Return `.symlink` metadata but reject content/mutations that would require following it.
- Represent root only as `relativePath == ""`; do not invent `/` as an internal relative path.
- Preserve exact `Int64` sizes, including sparse files above 4 GiB.
- Read metadata only from the online primary. Never fall back to a replica.
- Do not normalize composed/decomposed Unicode or lowercase names.

**Executable-runner tests**

- Root, regular-file, directory, zero-byte, Unicode, and symlink metadata.
- Sparse `ftruncate` file above 4 GiB reports the exact size without allocating or reading its contents.
- ETag is stable without a stat change and changes after content/mtime/ctime replacement.
- Divergent replica metadata is ignored; offline primary returns `primaryUnavailable`.
- Reject raw/encoded-equivalent unsafe path forms at the appropriate core or M2 boundary; prove a symlinked parent cannot escape the virtual root.

### T1.2 — Immediate-child listing and read handles/ranges

**Depends on:** T1.1.

**Files**

- Create `Sources/OKDiskCore/VirtualFolderAccessBackend.swift`.
- Modify `Sources/OKDiskCore/VirtualFolder.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderAccessTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register tests.

**Required API**

```swift
public struct VirtualReadHandle: Codable, Equatable, Hashable, Sendable {
    public var id: String
    public var metadata: VirtualFileMetadata
}

public struct VirtualReadChunk: Codable, Equatable, Sendable {
    public var offset: UInt64
    public var data: Data
    public var eof: Bool
    public var etag: String
}

public protocol VirtualFolderReadBackend: Sendable {
    var backendID: String { get async }
    func metadata(folder: String, path: String?) async throws -> VirtualFileMetadata
    func listDirectory(folder: String, path: String?) async throws -> [VirtualFileMetadata]
    func openRead(folder: String, path: String) async throws -> VirtualReadHandle
    func read(_ handle: VirtualReadHandle, offset: UInt64, length: Int) async throws -> VirtualReadChunk
    func closeRead(_ handle: VirtualReadHandle) async
}

public actor LocalVirtualFolderAccessBackend: VirtualFolderReadBackend { /* manager */ }
```

T1.2 intentionally lands a read-only protocol so the ticket compiles and tests independently. T1.3 adds bounded upload requirements, and T1.4 adds mutation requirements under the final `VirtualFolderAccessBackend` name used by DAV/FSKit.

Add manager methods matching the read half:

```swift
public func metadata(name: String, relativePath: String? = nil) throws -> VirtualFileMetadata
public func listDirectory(name: String, relativePath: String? = nil) throws -> [VirtualFileMetadata]
public func openRead(name: String, relativePath: String) throws -> VirtualReadHandle
public func read(_ handle: VirtualReadHandle, offset: UInt64, length: Int) throws -> VirtualReadChunk
public func closeRead(_ handle: VirtualReadHandle)
```

`listDirectory` opens exactly one directory and returns only immediate children, sorted by raw relative path; it must never call `listTree` or recurse. A local read handle owns an `O_RDONLY | O_NOFOLLOW` descriptor and its opening stat signature. Use `pread`, cap a single call at 4 MiB, reject negative/overflow conversions, allow offset equal to EOF as an empty EOF chunk, and return `.staleRead` if pre/post-read attributes no longer match the opening ETag. Close is idempotent; close all descriptors on backend teardown.

**Traps covered**

- `PROPFIND Depth: 1` will map to this immediate listing, not `listTree`.
- A handle survives a path rename at the descriptor level but must fail stale validation when attributes/version change.
- No method loads a whole file unless the caller explicitly requests a whole file in bounded chunks.

**Tests**

- A nested tree listing returns immediate children only and performs no file-content reads.
- Exact first/middle/last/EOF ranges, 0-byte files, a request larger than remaining bytes, and invalid handle/length.
- Changing/replacing a file after `openRead` yields stale/retry, never mixed-version bytes.
- Two simultaneous handles have independent lifetime; close is idempotent and no descriptor remains after teardown.
- A range read of one file neither stats recursively nor reads/copies unrelated files.

### T1.3 — Bounded upload store and streamed authoritative commit

**Depends on:** T1.2.

**Files**

- Create `Sources/OKDiskCore/VirtualFolderUploadStore.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderMetadata.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderAccessBackend.swift`.
- Modify `Sources/OKDiskCore/VirtualFolder.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderUploadTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register tests.

**Required types/API**

```swift
public struct VirtualUploadHandle: Codable, Equatable, Hashable, Sendable {
    public var id: String
    public var maxChunkSize: Int          // 4 MiB
    public var expiresAtUTC: String
}

public struct VirtualUploadLimits: Equatable, Sendable {
    public var maxChunkBytes: Int         // default 4 MiB
    public var maxSingleUploadBytes: UInt64 // default 64 GiB
    public var maxSessionBytes: UInt64    // default 80 GiB
    public var minimumFreeBytes: UInt64   // default 1 GiB
    public var idleTimeout: TimeInterval  // default 15 minutes
}

public struct VirtualCommitResult: Codable, Equatable, Sendable {
    public var operation: VirtualFolderOpResult
    public var metadata: VirtualFileMetadata
}

public protocol VirtualFolderTransferBackend: VirtualFolderReadBackend {
    func beginUpload(folder: String, path: String, condition: VirtualWriteCondition,
                     expectedSize: UInt64?) async throws -> VirtualUploadHandle
    func appendUpload(_ handle: VirtualUploadHandle, offset: UInt64, data: Data) async throws
    func commitUpload(_ handle: VirtualUploadHandle) async throws -> VirtualCommitResult
    func abortUpload(_ handle: VirtualUploadHandle) async
}

// T1.3 updates LocalVirtualFolderAccessBackend to conform to this protocol.
public actor VirtualFolderUploadStore {
    public func begin(folder: String, path: String, condition: VirtualWriteCondition,
                      expectedSize: UInt64?) throws -> VirtualUploadHandle
    public func append(_ handle: VirtualUploadHandle, offset: UInt64, data: Data) throws
    public func finish(_ handle: VirtualUploadHandle) throws -> URL
    public func abort(_ handle: VirtualUploadHandle)
    public func reapExpired() -> Int
}

public func commitStagedFile(name: String, relativePath: String, stagedURL: URL,
                             condition: VirtualWriteCondition) throws -> VirtualCommitResult
```

Uploads are contiguous in M1: `offset` must equal bytes already accepted. Write each chunk directly to a non-authoritative staging descriptor; never accumulate the body in `Data`. Enforce expected size, integer overflow, all quotas, free-space reserve, idle expiry, and startup cleanup of abandoned `*.tmp` files. `finish` fsyncs and closes the spool but does not publish it.

`commitStagedFile` validates the write condition against the primary **inside the destination lock scope**, creates sibling temporary files on every online target, streams the spool to all target temps in bounded chunks, fsyncs them, then renames non-primary online replicas first and the primary last, fsyncing parent directories. Report offline non-primary IDs as today. On a target failure, delete uncommitted temps and throw `.partialCommit` with the stores already renamed and whether the primary changed; there is no claim of cross-volume atomicity. A failed/offline-primary commit must not produce metadata or a cache entry.

Retain `writeFile(...data:)` as a compatibility wrapper that stages the supplied data and uses the same commit path; do not keep two fan-out implementations with different durability semantics.

**Tests**

- Ordered multi-chunk upload, wrong offset, oversized chunk/upload, expected-size mismatch, abort, idle expiry, restart cleanup, and low-space/quota errors.
- A payload several times larger than the 4 MiB chunk cap commits while observed in-memory buffering stays bounded to one chunk per destination.
- Commit fans out byte-identically to all online targets and returns new metadata/ETag.
- Offline non-primary is skipped/reported; primary offline at begin or commit fails and leaves no published file/cache.
- Inject failure before and during destination renames; assert temp cleanup and exact partial-commit details.
- `ifMatch` and `mustNotExist` are rechecked at commit, including a race where the primary changes after upload begins.

### T1.4 — DAV-ready mkdir/delete/rename/copy semantics

**Depends on:** T1.3.

**Files**

- Modify `Sources/OKDiskCore/VirtualFolder.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderAccessBackend.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderMount.swift` only as needed to call compatibility defaults.
- Modify `Sources/OKDiskCore/VirtualFolderWatcher.swift` only as needed to call compatibility defaults.
- Create `Tests/OKDiskCoreTests/VirtualFolderMutationTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register tests.

**Required final backend and manager signatures**

```swift
public protocol VirtualFolderAccessBackend: VirtualFolderTransferBackend {
    func mkdir(folder: String, path: String) async throws -> VirtualFolderOpResult
    func delete(folder: String, path: String,
                condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult
    func rename(folder: String, from: String, to: String, overwrite: Bool,
                condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult
    func copy(folder: String, from: String, to: String, overwrite: Bool,
              condition: VirtualWriteCondition) async throws -> VirtualFolderOpResult
}

// T1.4 updates LocalVirtualFolderAccessBackend to this final conformance.
public func delete(name: String, relativePath: String,
                   condition: VirtualWriteCondition = .none,
                   requireExists: Bool = false) throws -> VirtualFolderOpResult
public func rename(name: String, from: String, to: String,
                   overwrite: Bool = true,
                   condition: VirtualWriteCondition = .none) throws -> VirtualFolderOpResult
public func copy(name: String, from: String, to: String,
                 overwrite: Bool = false,
                 condition: VirtualWriteCondition = .none) throws -> VirtualFolderOpResult
```

Keep the existing `mkdir` compatibility behavior, but the local backend must offer a direct-parent-exists path used by DAV `MKCOL`; it must not silently create DAV intermediates. Preflight every online target under the same deterministic destination lock scope. Handle file-vs-directory mismatch, non-empty destination directories, destination-inside-source, source-equals-destination, and case-only rename on case-insensitive APFS. `overwrite == false` is a conflict; replacing a directory is allowed only with an empty directory of the same kind. Recursive directory `copy` must stream regular files, create directories in order, reject symlinks, and publish the destination tree only after its temporary tree is complete on each target.

**Tests**

- File and recursive-directory copy to every online target; no whole-file `Data` load.
- Missing parent, missing source, overwrite true/false, file↔directory conflicts, non-empty target directory, copy into descendant, and case-only rename.
- Delete precondition and `requireExists` behavior, including recursive directories.
- Every successful mutation returns skipped offline replicas; online-target failure is explicit.
- Existing legacy mount/watcher tests remain green through default arguments.

**M1 completion command**

```bash
swift run --disable-sandbox OKDiskCoreTests
```

---

## 5. M2 tickets — loopback DAV gateway

### Disk-cache decision for M2/M3

Ship a small gateway-level persistent read cache in M2, enabled by default with a 2 GiB cap, because a disk cache is an explicit product requirement and it materially avoids repeated LAN reads once M4 lands. It is still only a clean range cache: every GET must first obtain current primary/server metadata or a read handle with the same ETag, so cached bytes are never served as authority or as an offline promise. This deliberately duplicates some WebDAVFS/VFS caching; keep the cap configurable and collect hit/byte metrics so the default can be revisited if SSD write amplification is excessive. Never promote an upload spool or failed write into the clean cache.

Exact layout:

```text
~/Library/Caches/OKDisk/VirtualMounts/v1/
  index.sqlite3
  objects/<first-two-key-chars>/<segment-key>.seg
  staging/<sessionUUID>/<uploadUUID>.tmp
```

The stable segment key is SHA-256 of `backendID + NUL + folder + NUL + relativePath + NUL + etag + NUL + segmentIndex`; local `backendID` is `local:<sha256(canonical-okdisk.db-path)>`, and M4 remote identity is `rpc:<serverID>`. The folder and ETag (which already includes the primary store identity) keep entries distinct if a folder's primary changes. Segments are 4 MiB except the final segment. `index.sqlite3` uses WAL and a `segments` table with `key TEXT PRIMARY KEY, backend_id TEXT, folder TEXT, relative_path TEXT, etag TEXT, segment_index INTEGER, byte_count INTEGER, sha256 TEXT, relative_file TEXT, last_access_ns INTEGER`; active references remain in memory, and an already-open descriptor remains valid if another process evicts its pathname.

On a successful PUT/MKCOL/DELETE/MOVE/COPY, synchronously invalidate the affected path or subtree and both source/destination parent listing metadata before returning; MOVE invalidates both trees even if the ETag happens to survive. Failed mutations do not promote bytes. Evict true LRU at 100% of the configured cap down to an 80% low-water mark, skipping process-local active/filling entries; startup reconciliation removes stale temp files, missing-index rows, orphan object files, and checksum-invalid segments. An unreadable/corrupt index is disposable: close it, remove the cache tree, and rebuild rather than failing the mount.

### T2.1 — Incremental HTTP/1.1 codec

**Depends on:** M1.

**Files**

- Create `Sources/OKDiskCore/VirtualFolderHTTP.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderHTTPTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register tests.

**Required internal API**

```swift
struct HTTPRequestHead: Equatable, Sendable { /* method, target, version, ordered headers */ }
enum HTTPBodyFraming: Equatable, Sendable { case none, contentLength(UInt64), chunked }
enum HTTPParserEvent: Equatable, Sendable {
    case requestHead(HTTPRequestHead, HTTPBodyFraming)
    case body(Data)
    case endRequest
}
struct HTTPResponseHead: Equatable, Sendable { /* status, reason, headers */ }
struct HTTPByteRange: Equatable, Sendable { var start: UInt64; var length: UInt64 }

struct HTTPRequestParser {
    mutating func feed(_ bytes: Data) throws -> [HTTPParserEvent]
    mutating func finish() throws -> [HTTPParserEvent]
}
```

Parse arbitrary receive boundaries, keep-alive, and multiple/pipelined requests. Emit body slices no larger than 1 MiB and do not retain emitted bytes. Support `Content-Length`, HTTP/1.1 chunked bodies (extensions and bounded trailers), and `Expect: 100-continue`; reject conflicting/multiple unequal lengths, `Content-Length` plus transfer encoding, unsupported transfer codings, obs-fold, bare LF, NUL, malformed chunk syntax, and request smuggling forms.

Limits: 8 KiB request line, 64 KiB aggregate headers, 100 headers, 8 KiB chunk/trailer line, 30-second header idle timeout, 60-second body idle timeout, and the upload store's byte quota as the body ceiling. Serialize all responses with `Date`, explicit `Content-Length` where known, and correct connection semantics. Implement RFC 1123 dates, ETag lists, and exactly one `bytes` range (closed, open-ended, or suffix); multiple/unsatisfiable ranges are unsupported and map to `416` with `Content-Range: bytes */<size>`.

**Tests**

- Feed valid requests at every byte boundary and with several requests coalesced in one feed.
- Content-Length and chunked bodies split inside size lines, data, CRLF, trailers, and the next request.
- All ambiguity/limit/timeout cases above fail deterministically and never dispatch a partial mutation.
- Range forms `0-0`, `N-`, `-N`, EOF, overflow, multiple ranges, and exact >4 GiB lengths.
- Date and ETag parser/serializer round trips use POSIX locale/GMT.

### T2.2 — Read-only DAV server and raw TCP integration tests

**Depends on:** T2.1.

**Files**

- Create `Sources/OKDiskCore/VirtualFolderDAVXML.swift`.
- Create `Sources/OKDiskCore/VirtualFolderDAVServer.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderDAVTestClient.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderDAVReadTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register tests.

**Required API**

```swift
public struct VirtualFolderDAVEndpoint: Equatable, Sendable {
    public var port: UInt16
    public var capability: String
    public var rootURL: URL
}

public struct VirtualFolderDAVServerConfiguration: Sendable {
    public var capability: String?        // nil => 32 random bytes, base64url
    public var maxRequestsPerConnection: Int // default 100
    public var idleTimeout: TimeInterval // default 30 seconds
}

public actor VirtualFolderDAVServer {
    public init(folder: String,
                backend: any VirtualFolderAccessBackend,
                configuration: VirtualFolderDAVServerConfiguration = .init())
    public func start() async throws -> VirtualFolderDAVEndpoint
    public func stop() async
}
```

Bind with `NWListener` only to `127.0.0.1`; optionally add `::1` on the same selected port, but never wildcard/LAN. The only exported root is `/dav/v1/<256-bit-capability>/`. Use no HTTP Basic/Bearer challenge on loopback—`401` can trigger WebDAVFS credential UI. Apply receive backpressure: do not arm another `NWConnection.receive` until the current parser events/body chunk have been consumed.

Implement in this ticket:

- `OPTIONS`: advertise `DAV: 1` and only the read-method `Allow` list in this ticket. T2.4 upgrades the response to `DAV: 1, 2` and the complete writable list only after real lock behavior exists; never advertise fake Class 2 support.
- `PROPFIND`: `Depth: 0`/`1`; empty body/allprop, propname, and named properties; valid `207 Multi-Status`; unknown properties in a `404` propstat. Reject `infinity` with `403` plus `DAV:propfind-finite-depth`.
- `HEAD`: same ETag, dates, type, and exact length as GET with no body.
- `GET`: bounded streaming from a read handle, single ranges (`206`), `416`, `If-Match`, `If-None-Match`/`304`, and no full-file buffering.

Decode each URL path segment exactly once after capability matching. Reject malformed percent escapes, encoded `/` or `\`, encoded dot segments, NUL, duplicate separators, and root escape. Encode each response href segment once; collection hrefs always have a trailing slash. Parse DAV XML with Foundation `XMLParser` by namespace URI, not hard-coded prefixes, and escape XML text/attributes. Include `displayname`, `resourcetype`, exact `getcontentlength`, `getlastmodified`, `creationdate` when known, `getetag`, `supportedlock`, and `lockdiscovery`.

**Tests**

The test client sends literal HTTP bytes over a localhost socket/NWConnection; it is not URLSession and does not mount. Use a spy backend that records method/path/range calls.

- OPTIONS and PROPFIND allprop/propname/named/unknown properties, root and nested paths, Unicode/reserved characters, and trailing-slash consistency.
- Depth 1 performs one metadata call plus one immediate listing and zero open/read calls; nested grandchildren are absent.
- HEAD performs no read; GET opens only the requested file and closes its handle on success, error, and disconnect.
- Full and range GET return exact headers/body for zero-byte and sparse >4 GiB metadata.
- Conditional requests, stale read, primary offline (`503`), invalid path (`400/403`), missing (`404`), unsupported symlink (`403`), and keep-alive/pipelining.

### T2.3 — Persistent segment cache

**Depends on:** T2.2.

**Files**

- Create `Sources/OKDiskCore/VirtualFolderReadCache.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderDAVServer.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderReadCacheTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register tests.

**Required API**

```swift
public actor VirtualFolderReadCache {
    public struct Configuration: Equatable, Sendable {
        public var rootURL: URL
        public var segmentBytes: Int      // default 4 MiB
        public var maximumBytes: UInt64   // default 2 GiB; 0 disables
        public var lowWaterFraction: Double // default 0.80
    }

    public func read(folder: String, backendID: String,
                     handle: VirtualReadHandle, offset: UInt64, length: Int,
                     loader: @Sendable (UInt64, Int) async throws -> VirtualReadChunk) async throws -> Data
    public func invalidate(folder: String, path: String, recursive: Bool) async
    public func invalidateParentListing(folder: String, path: String) async
    public func statistics() -> VirtualFolderCacheStatistics
    public func clear() async
}
```

This ticket adds `cache: VirtualFolderReadCache? = nil` to the DAV server initializer; T2.2 therefore remains independently buildable before the cache type exists. A DAV GET must successfully call `openRead` first; only then may this cache satisfy segments matching that handle's ETag. A cache hit while the backend/primary cannot be opened is forbidden. Fill missing aligned segments through `loader`, write `*.tmp`, fsync, verify SHA-256, atomically rename, and transactionally insert the row. Deduplicate concurrent fills for the same key. Cache maintenance failure degrades to direct reads; it never fails a valid authoritative read.

**Tests**

- First range is a miss; repeated and overlapping ranges hit without another backend range call.
- Partial final segment, zero-byte file, concurrent same-segment fills, checksum corruption, and index/object crash reconciliation.
- ETag change misses old bytes; direct path/subtree/parent invalidation APIs prevent stale reuse. T2.4 wires and tests those APIs after each DAV mutation.
- A populated segment plus offline backend still yields `503`, not cached success.
- LRU crosses the cap and evicts to ≤80%, while an active/filling segment remains usable.
- Staging files are never index entries and failed commits are never promoted.

### T2.4 — Writable DAV Class 2 and real lock enforcement

**Depends on:** T2.3.

**Files**

- Create `Sources/OKDiskCore/VirtualFolderDAVLocks.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderDAVXML.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderDAVServer.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderDAVWriteTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register tests.

**Required lock contract**

```swift
public enum VirtualLockDepth: String, Codable, Equatable, Sendable { case zero, infinity }
public struct VirtualLockLease: Codable, Equatable, Sendable {
    public var token: String              // opaquelocktoken:<UUID>
    public var folder: String
    public var path: String
    public var ownerXML: String?
    public var depth: VirtualLockDepth
    public var expiresAtUTC: String
    public var lockNull: Bool
}

public protocol VirtualFolderLockBackend: Sendable {
    func acquire(folder: String, path: String, ownerXML: String?, depth: VirtualLockDepth,
                 timeout: TimeInterval, presentedTokens: Set<String>) async throws -> VirtualLockLease
    func refresh(token: String, timeout: TimeInterval) async throws -> VirtualLockLease
    func release(token: String) async throws
    func discover(folder: String, path: String) async -> [VirtualLockLease]
    func validate(folder: String, paths: [String], presentedTokens: Set<String>) async throws
}

public actor LocalVirtualFolderLockBackend: VirtualFolderLockBackend { }
```

This ticket adds a required `lockBackend: any VirtualFolderLockBackend` initializer argument, upgrades OPTIONS to `DAV: 1, 2` plus the complete writable `Allow` list, and emits real `supportedlock`/`lockdiscovery`. Do not make that Class 2 claim earlier.

Implement `PUT`, `MKCOL`, `DELETE`, `MOVE`, `COPY`, `LOCK`, `UNLOCK`, and `PROPPATCH`:

- PUT accepts Content-Length or chunked events, appends directly to an upload session, and replies only after manager commit. Return `201` for create and `204` for replace.
- MKCOL requires an existing directory parent, absent destination, and no request body; return `201`.
- DELETE pre-stats for DAV `404`, enforces conditions/locks, recursively deletes, and returns `204`.
- MOVE validates a same-authority/same-capability `Destination`, parses `Overwrite: T/F`, locks source/destination, and uses manager rename. This is the required Finder/editor temp-file safe-save path.
- COPY supports regular files and recursive collections before M2 can pass; honor `Depth: 0/infinity` and `Overwrite`.
- LOCK supports create, refresh, lock-null resources, Depth 0/infinity, and `Timeout: Second-n`/`Infinite` mapped to a bounded 60–3600 second lease. UNLOCK requires the exact token.
- Parse tagged and untagged DAV `If` lists, `Lock-Token`, ETag conditions, and `Not`; enforce ancestor depth-infinity locks on PUT/MKCOL/DELETE/MOVE/COPY. A fake always-success lock is forbidden.
- PROPPATCH returns a valid `207`; unsupported dead properties get per-property `403` and are not persisted.

Treat `.DS_Store`, `._AppleDouble`, and other Finder files as ordinary content. Map precondition conflict to `412`, lock conflict to `423`, primary offline to `503`, quota/free-space to `507`, and unexpected online-target failure to `500`/`507`. Include skipped replica IDs only in structured gateway activity/metrics or `X-OKDisk-Skipped-Replicas`; HTTP success remains success.

**Tests**

- Content-Length and chunked PUT with arbitrary fragmentation, `100 Continue`, quota failure, disconnect/abort, create/replace status, and no acknowledgement before commit.
- LOCK create/refresh/expiry/unlock, lock-null create, conflicting client, depth-infinity ancestor, malformed `If`, and token enforcement on every mutating method.
- Finder safe-save sequence: LOCK target, PUT temp, MOVE temp over target, cleanup, exact final bytes on primary and every online replica.
- MKCOL parent rules; DELETE; MOVE/COPY Destination escape and overwrite matrix; recursive COPY; PROPPATCH multi-status.
- Successful mutations synchronously apply all cache/path/parent invalidations.

**M2 completion command**

```bash
swift run --disable-sandbox OKDiskCoreTests
```

---

## 6. M3 tickets — local foreground mount and CLI

### T3.1 — Mount session and explicit legacy mirror types

**Depends on:** M2.

**Files**

- Create `Sources/OKDiskCore/VirtualFolderMountSession.swift`.
- Create `Sources/OKDiskCore/VirtualFolderMountTable.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderMount.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderWatcher.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderMountSessionTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register non-mount unit tests.

**Required API**

```swift
public enum VirtualMountPathMode: String, Codable, Sendable { case direct, volumes }
public enum VirtualMountSessionState: String, Codable, Sendable {
    case starting, mounted, unmounting, stopped, failed
}
public struct OnDemandVirtualFolderMountInfo: Codable, Equatable, Sendable {
    public var sessionID: String
    public var name: String
    public var requestedPath: String
    public var actualMountPath: String
    public var mountedAt: String
    public var gatewayPort: UInt16
    public var state: VirtualMountSessionState
}

public actor VirtualFolderMountSession {
    public init(name: String, requestedPath: String,
                backend: any VirtualFolderAccessBackend,
                lockBackend: any VirtualFolderLockBackend,
                cache: VirtualFolderReadCache,
                pathMode: VirtualMountPathMode = .direct)
    public func start() async throws -> OnDemandVirtualFolderMountInfo
    public func stop(force: Bool = false) async throws
    public func info() -> OnDemandVirtualFolderMountInfo
}
```

For M3, `.direct` is automated and `.volumes` returns a clear “interactive fallback arrives in M5” error. Start order: validate/create a user-owned empty requested directory; start loopback DAV; run the helper; verify the mount table; publish mounted. Use `Process` with an injectable command runner and this exact argument shape:

```text
/sbin/mount_webdav -S -v "OKDisk <name>" -o nodev,nosuid,noexec <rootURL> <mountPath>
```

Uppercase `-S` is mandatory; lowercase `-s` must never appear. Verify with `statfs`/`getmntinfo`: filesystem type is WebDAV, mountpoint is the canonical requested path, and mount source contains this session capability. On failed verification, unmount best-effort, stop the gateway, and leave no registry entry.

Stop order is invariant: run `/sbin/umount <actualMountPath>` (or `/sbin/umount -f` only when explicitly forced), poll the mount table until gone, then stop DAV, close backend handles, abort staging, and update state. Never stop the gateway first.

Rename the current copy implementation types to `MirroredVirtualFolderMount`, `MirroredVirtualFolderMountInfo`, and `MirroredVirtualFolderMountManager`; rename watcher comments/types to “legacy mirror” where practical. Temporary deprecated typealiases may preserve source compatibility, but production callers and tests must migrate to explicit names. A true mount never starts `VirtualFolderMountWatcher`.

**Tests without `mount(2)`**

- Injected process runner asserts exact `-S` arguments and rejects `-s` regression.
- Start failure, helper success but statfs mismatch, duplicate/non-empty path, and cleanup.
- Recorded ordering proves unmount completes before gateway stop, including forced fallback.
- Legacy mirror tests remain under explicit mirrored names; on-demand session creates no payload under the underlying mountpoint.

### T3.2 — Foreground CLI lifecycle, registry v2, and status

**Depends on:** T3.1.

**Files**

- Modify `Sources/OKDiskVirtualCLI/ArgParser.swift`.
- Modify `Sources/OKDiskVirtualCLI/MountRegistry.swift`.
- Modify `Sources/OKDiskVirtualCLI/OKDiskVirtualCLI.swift`.
- Modify `Sources/OKDiskVirtualCLI/SignalWait.swift`.
- Modify `Sources/OKDiskVirtualCLI/Output.swift`.
- Modify `scripts/e2e-virtual-folders.sh` to use explicit legacy-mirror command names.

**Command surface in M3**

```text
mount <name> --at <path> [--foreground]
unmount <name> [--force]
mounts [--verbose]

mirror-mount <name> --at <path>
mirror-unmount <name>
mirror-mounts
mirror-watch <name> --at <path>
mirror-write|mirror-read|mirror-ls|mirror-mkdir|mirror-rm ...
```

Until M5, `mount` owns the gateway in the foreground; `--foreground` is accepted/documented and is the future-proof explicit spelling. It writes the registry only after statfs verification, prints readiness, flushes stdout, waits for SIGINT/SIGTERM, and executes session `stop`. `unmount` validates the live mount, unmounts it first, then signals the recorded owner only after checking PID identity; `mounts` never trusts JSON alone.

Registry v2 entries contain: schema version, session ID, name, mode (`onDemandLocal` or `legacyMirror`), requested path, actual mount path, owner PID and process start time, gateway port, capability hash (never the capability), mounted-at time, state, and optional failure. Save atomically with file mode `0600`. Validate owner identity with PID + process start time/executable path, expected mount source/capability hash, and the live mount table; prune stale entries and never kill a reused PID.

Add `foreground`, `force`, and `verbose` to `ArgParser.booleanFlags`. Preserve machine-readable JSON, typed exit codes, and current config-isolated registry location beside `okdisk.db`.

**Tests/acceptance**

- Parser and JSON registry migration from current local/remote records; corrupt/stale registry is non-fatal and preserved for diagnostics before pruning.
- Separate-process unmount cannot kill an unrelated reused PID.
- Existing mirror CLI e2e remains green under renamed commands.
- `mounts --verbose` distinguishes registry state, gateway-process state, and actual mount-table state.

### T3.3 — Real local mount e2e script

**Depends on:** T3.2; macOS interactive host.

**Files**

- Create `scripts/e2e-virtual-mounts.sh`.
- Do not add this script to the mandatory generic `scripts/test.sh` run.

The script uses temporary config, primary, replica, cache override, mountpoint, and logs. It starts `mount ... --foreground` in the background, waits for readiness/statfs, then performs ordinary `ls`, `cat`, `dd`, `cp`, `mv`, `mkdir`, truncate, safe-save (`temp + mv`), and delete operations through the mounted path.

Required assertions:

1. Before mount and after unmount, the underlying mountpoint is empty.
2. `ls`/directory enumeration logs PROPFIND but no GET for existing payloads.
3. Opening one file logs GET only for that path; exercise 0-byte, Unicode, large, and sparse files plus a byte range where WebDAVFS chooses one.
4. PUT/create/edit/truncate, temp+MOVE safe-save, COPY, rename, mkdir, and delete reach primary and every online replica.
5. Offline non-primary succeeds and appears in mount activity; offline primary produces visible I/O failure and never cache-authoritative success.
6. Killing the foreground gateway causes bounded failure; stale state can be force-unmounted and cleaned.

Cleanup trap order is exact:

```bash
if mount | grep -Fq " on $MOUNT_POINT "; then
  /sbin/umount "$MOUNT_POINT" 2>/dev/null || /sbin/umount -f "$MOUNT_POINT" 2>/dev/null || true
  while mount | grep -Fq " on $MOUNT_POINT "; do sleep 0.1; done
fi
if [[ -n "${GATEWAY_PID:-}" ]] && kill -0 "$GATEWAY_PID" 2>/dev/null; then
  kill -TERM "$GATEWAY_PID" 2>/dev/null || true
  wait "$GATEWAY_PID" 2>/dev/null || true
fi
rm -rf "$TEST_ROOT"
```

Run from an ordinary Terminal:

```bash
swift run --disable-sandbox OKDiskCoreTests
swift build --disable-sandbox --product OKDiskVirtualCLI
OKDISK_BUILD_FLAGS="--disable-sandbox" ./scripts/e2e-virtual-mounts.sh
```

`--disable-sandbox` disables SwiftPM's inner sandbox only. If the code-project agent's outer Seatbelt profile denies `file-mount`, no shell flag can fix that; run in interactive Terminal or, only with explicit user approval, use the agent's unsandboxed/bypass execution mode. A direct custom path may prompt or fail on macOS 26.4+; record that result and repeat via Finder `/Volumes` as the compatibility fallback rather than weakening the test.

---

## 7. M4 tickets — LAN RPC v2 and remote on-demand mounts

### T4.1 — Versioned, authenticated, bounded RPC schema

**Depends on:** M3.

**Files**

- Modify `Sources/OKDiskCore/VirtualFolderRPC.swift`.
- Create `Sources/OKDiskCore/VirtualFolderRPCModelsV2.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderClient.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderServer.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderRPCV2Tests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register tests.

Keep `uint32_be length + UTF-8 JSON`, the 256 MiB defensive hard ceiling, and fragmentation/coalescing support. Normal binary chunks are at most 4 MiB before base64; reject negotiated v2 frames above 8 MiB plus a small JSON allowance.

Add a mandatory first `hello` request containing supported versions, client session ID, and a 256-bit token. Reply with `protocolVersion: 2`, stable `serverID`, capabilities, max chunk size, read/upload timeouts, and auth status. Persist server ID and a token hash beside the config database in `okdisk-vfolder-server.json` with mode `0600`; accept a token from `serve --token-file`/client `--token-file` and compare in constant time. Do not log or store the plaintext token in mount registries. Legacy unauthenticated v1 is allowed only behind an explicit development flag and must not be the default writable LAN mode. A plaintext bearer token makes M4 suitable only for a trusted LAN; production on an untrusted network remains blocked until the later TLS/pairing ticket.

Required v2 methods:

```text
hello, listVirtualFolders, stat, listDirectory,
openRead, readRange, closeRead,
beginUpload, uploadChunk, commitUpload, abortUpload,
mkdir, delete, rename, copy,
acquireLock, refreshLock, releaseLock, discoverLocks
```

Use typed `RPCErrorPayload { code, message, retryable, details }`; stop reducing all server failures to `OKDiskError.unrecoverable(String)`. Include offsets, EOF, ETag, and operation/metadata in read/commit results. Reject unknown fields only where security-sensitive; reject unknown methods/version cleanly.

**Tests**

- v1/v2 negotiation, missing/wrong token, token secrecy in logs/registry, capability list, and stable server identity across restart.
- Frames split/coalesced at every prefix/payload boundary; oversize length closes without allocation.
- Encoded range/upload chunks stay within negotiated frame size.
- Every typed backend error round-trips to the expected client error.

### T4.2 — Server-side handle/upload/lock sessions

**Depends on:** T4.1.

**Files**

- Create `Sources/OKDiskCore/VirtualFolderRPCSession.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderServer.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderClient.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderDAVLocks.swift` to share protocol-neutral lease rules, not per-client fake locks.
- Extend `Tests/OKDiskCoreTests/VirtualFolderRPCV2Tests.swift`.

The server owns read handles and upload sessions scoped to an authenticated client session: 5-minute read idle timeout, 15-minute upload idle timeout, 4 MiB chunk max, existing global/per-session upload quotas, and cleanup on close/restart. Require contiguous upload offsets. `commitUpload` delegates to `VirtualFolderManager.commitStagedFile` and returns operation plus new metadata.

The server owns one lock table per served virtual-folder namespace, shared by all client connections/gateways. Lock leases survive ordinary request boundaries, contend across clients, and expire/UNLOCK centrally; release leases when a client session definitively closes. Never let separate gateways mint independent locks for the same remote resource.

**Tests**

- Multi-chunk file larger than the old practical whole-frame path; no whole-file frame or allocation.
- Read handle close/expiry, stale read, upload abort/expiry/restart cleanup, quotas, and connection loss.
- Two authenticated clients contend on the same file and a depth-infinity collection; refresh/release/expiry behavior is shared server-wide.
- Primary disconnect during range or commit fails; cache/upload data is not reported authoritative.

### T4.3 — Remote backend and remote CLI mount

**Depends on:** T4.2.

**Files**

- Create `Sources/OKDiskCore/VirtualFolderRemoteAccessBackend.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderClient.swift`.
- Modify `Sources/OKDiskCore/VirtualFolderMountSession.swift`.
- Modify `Sources/OKDiskVirtualCLI/ArgParser.swift`.
- Modify `Sources/OKDiskVirtualCLI/MountRegistry.swift`.
- Modify `Sources/OKDiskVirtualCLI/OKDiskVirtualCLI.swift`.
- Create `Tests/OKDiskCoreTests/VirtualFolderRemoteDAVTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register tests.
- Extend `scripts/e2e-virtual-mounts.sh` with an opt-in remote phase.

**Required type**

```swift
public actor RemoteVirtualFolderAccessBackend:
    VirtualFolderAccessBackend, VirtualFolderLockBackend {
    public init(client: VirtualFolderClient, serverInfo: VirtualFolderServerInfo)
    public var backendID: String { get async } // rpc:<stable serverID>
}
```

Map every backend call to its bounded RPC method and preserve typed errors, offsets, ETags, upload limits, operation results, and lock tokens. Add request timeouts/cancellation; closing a local DAV request closes/aborts its remote handle/session. The cache key uses stable server ID, not hostname/IP.

CLI surface:

```text
remote-mount <name> --at <path> --host <h> --port N --token-file <path> [--foreground]
remote-unmount <name> [--force]
remote-mounts [--verbose]
```

`remote-mount` starts a **local** loopback DAV gateway backed by `RemoteVirtualFolderAccessBackend`, then invokes the same M3 mount session. Delete the initial-sync path from on-demand commands; retain it only as explicit `mirror-remote-mount` legacy behavior during migration.

**Tests**

- In-process DAV raw client → remote backend → RPC server → manager: Depth 1 metadata causes no `readRange`; first GET causes only requested ranges.
- Chunked PUT, safe-save MOVE, recursive COPY, skipped replica reporting, and shared remote locks.
- Remote cache hit avoids another `readRange` but still performs current server open/ETag validation; server loss fails despite cached bytes.
- Real-mount remote phase repeats M3 filesystem operations and proves no initial tree transfer.

---

## 8. M5 tickets — broker, durable lifecycle, and app UX

### T5.1 — Long-lived mount broker and control protocol

**Depends on:** M4.

**Files**

- Modify `Package.swift` to add executable product/target `OKDiskMountBroker`.
- Create `Sources/OKDiskCore/VirtualFolderBrokerProtocol.swift`.
- Create `Sources/OKDiskMountBroker/OKDiskMountBroker.swift`.
- Create `Sources/OKDiskMountBroker/MountBroker.swift`.
- Create `Sources/OKDiskMountBroker/MountBrokerControlSocket.swift`.
- Modify `Sources/OKDiskVirtualCLI/MountRegistry.swift`.
- Modify `scripts/build.sh`.
- Create `Tests/OKDiskCoreTests/VirtualFolderBrokerProtocolTests.swift`.
- Modify `Tests/OKDiskCoreTests/OKDiskCoreTests.swift` to register tests.

Use a per-user Unix-domain socket under the selected config/DB directory, mode `0600`, with length-prefixed Codable requests: `ping`, `mountLocal`, `mountRemote`, `unmount`, `list`, `doctor`, and `shutdown`. The broker is the sole owner of background DAV servers, caches, RPC clients, and mount sessions; serialize lifecycle changes in an actor.

Registry v3 records session ID, broker PID/start time, socket path, requested and actual paths, gateway port, backend kind/identity, host/port without token, mount source/capability hash, state, skipped replicas, and last error. On startup reconcile registry against socket identity, capability, process identity, and `getmntinfo`; adopt valid live sessions, remove stale unmounted entries, and report dead mounted filesystems for force-unmount. PID alone is never proof.

Build products with separate commands—do not pass multiple `--product` flags to one Swift build—and copy the broker into `OKDisk[-Dev].app/Contents/Helpers/` after building it. Tests use an isolated socket/registry and injected mount runner; they never mount.

### T5.2 — Background CLI, mount doctor, and `/Volumes` fallback

**Depends on:** T5.1.

**Files**

- Modify `Sources/OKDiskVirtualCLI/OKDiskVirtualCLI.swift`.
- Modify `Sources/OKDiskVirtualCLI/MountRegistry.swift`.
- Create `Sources/OKDiskVirtualCLI/MountBrokerClient.swift`.
- Create `Sources/OKDiskVirtualCLI/MountDoctor.swift`.
- Modify `Sources/OKDiskVirtualCLI/Output.swift`.
- Extend `scripts/e2e-virtual-mounts.sh` with broker/restart/stale-state cases.

Without `--foreground`, local and remote `mount` commands connect to or launch the broker and return after verified mount. `--foreground` retains M3 behavior. `unmount` asks the owner to unmount, waits for mount-table disappearance, then allows gateway teardown. `mounts` reports requested path separately from discovered actual path and never assumes `/Volumes/Name` because macOS may append `-1`.

Add:

```text
mount-doctor [--at <path>] [--host <h> --port N]
mount ... --actual-path direct|volumes|auto
```

Doctor reports helper presence, OS version, active GUI/console session, path existence/ownership/emptiness, direct-path policy result, server reachability/auth, broker/socket identity, stale registry, and matching mount-table rows. `auto` tries direct only where preflight says it is viable. On macOS 26.4+ direct denial, `volumes` is an explicitly interactive logged-in-GUI fallback through Finder/NetAuth (it may prompt and is not promised over headless SSH); discover the resulting mount by source URL/capability, then place a symlink at the requested path after safely removing only an empty OKDisk-created directory. Never use `open http://...` as a mount API. Remove the symlink only after the volume is unmounted.

### T5.3 — App model and views

**Depends on:** T5.2.

**Files**

- Modify `Sources/OKDiskApp/VirtualFolderModel.swift`.
- Modify `Sources/OKDiskApp/VirtualFolderViews.swift`.
- Modify `Sources/OKDiskApp/AppModel.swift` only for broker ownership/shutdown wiring.
- Modify `Sources/OKDiskApp/OKDiskMenuBarApp.swift` only for broker startup/shutdown wiring.
- Modify `.agent/design/virtual-folders.md` and `README.md` after behavior is implemented.

Replace in-memory initial-sync mount calls with broker sessions. Model each row with requested path, actual path, backend kind, state (`Mounted`, `Primary unavailable`, `Server unavailable`, `Saving`, `Saved`, `Replica(s) skipped`, `Unmount required`), cache bytes/limit, and last error. Add **Reveal in Finder**, **Unmount**, **Retry**, **Clear Cache**, and **Run Mount Doctor**.

The mount sheet offers **On-demand mount** (default) and **Legacy mirrored folder**. Explain regular-file/directory-only fidelity, first-use network-volume confirmation, the macOS 26.4+ custom-path caveat, and `/Volumes` plus symlink fallback. Remote mode keeps the RPC connection and local gateway in the broker; remove “initial sync” and watcher wording. App shutdown requests unmount and waits; it never terminates a gateway under a live mount.

**M5 acceptance**

- Background CLI mount survives the initiating CLI process and appears identically in app/CLI status.
- Broker restart reconciles valid mounts and stale entries without PID-reuse mistakes.
- Requested path and actual `/Volumes/...[-1]` path are shown correctly.
- Legacy mirror remains explicit and cannot be confused with on-demand mode.

---

## 9. Testing strategy and commands

### In-process DAV tests: no real mount

All M1/M2/M4 automated tests run inside `OKDiskCoreTests` with temporary destinations, cache roots, upload roots, and an ephemeral loopback listener. `VirtualFolderDAVTestClient` sends raw TCP bytes so tests control fragmentation, pipelining, chunked encoding, malformed headers, disconnects, and response framing; URLSession is insufficient for parser coverage. Spy backends count metadata/list/open/range/upload/mutation calls, allowing assertions that PROPFIND never reads content and GET never touches unrelated files. Preserve the existing runner behavior: print each named result and preserve the current temp root on failure.

Run:

```bash
swift run --disable-sandbox OKDiskCoreTests
swift run --disable-sandbox OKDiskE2ETests
OKDISK_BUILD_FLAGS="--disable-sandbox" ./scripts/test.sh
```

### Real WebDAVFS mount tests: macOS host only

Run `scripts/e2e-virtual-mounts.sh` only from a logged-in interactive macOS session with `/sbin/mount_webdav`. It mounts into a user-owned temporary directory using uppercase `-S`, never uses `sudo` in the normal test, and always installs the unmount-before-kill trap shown in T3.3. Repeat manually through Finder `/Volumes` on macOS 26.4+ if the direct custom path is denied/confirmed; discover the actual volume path instead of assuming its name.

If SwiftPM reports a nested `sandbox_apply` error, use `--disable-sandbox` as shown. If the mount syscall itself is denied by the outer agent Seatbelt profile, stop—do not confuse that with SwiftPM's sandbox—and run in Terminal or obtain explicit approval for the agent's bypass mode. After every run, verify both commands are empty before removing fixtures:

```bash
mount | grep -F " on $MOUNT_POINT " || true
ps -p "$GATEWAY_PID" -o pid=,command= 2>/dev/null || true
```

The clean order is always: normal/forced unmount → poll until mount row disappears → terminate/wait for gateway or broker → remove symlink if any → remove temporary directories.

### Manual compatibility matrix before production

Cover macOS 13, 14, 15, and 26.4+ on Apple Silicon; Finder copy/duplicate/trash, Quick Look, TextEdit safe-save, Xcode, and at least one large-document app; spaces, `%`, `#`, emoji, composed/decomposed Unicode, and case-only rename; 0-byte, sparse, >4 GiB, package directories, and rapidly replaced files; sleep/wake, Wi-Fi change, server restart, primary/replica disconnect; direct path, `/Volumes`, active-GUI SSH, and headless SSH. Acceptance is no silent data loss, no successful save before primary commit, no initial full-tree content transfer, and bounded failure when the backend disappears.

---

## 10. Top five M1–M3 implementation risks

| Likely failure | Prevention in these tickets |
|---|---|
| **`mount_webdav -s` is used instead of `-S`.** Lowercase changes credential policy; it does not suppress UI. | T3.1 owns one fixed argument builder and a unit regression asserting uppercase `-S` and absence of lowercase `-s`; T3.3 records the real invocation. |
| **Server advertises Class 2 but locks are fake/missing, so WebDAVFS is read-only or saves fail.** | T2.4 implements create/refresh/expiry/lock-null/UNLOCK and enforces tokens on all mutations; raw two-client contention and real writable mount tests are exit gates. |
| **Finder/editor safe-save is treated as only PUT.** | T1.4 provides explicit overwrite-safe rename; T2.4 handles temp PUT + lock-aware MOVE and tests replacement, cleanup, and replica fan-out before M3. |
| **HTTP assumes receive boundaries or Content-Length, causing hangs/corruption with partial, pipelined, or chunked requests.** | T2.1 is an event-based incremental parser with backpressure, chunked support, limits, ambiguity rejection, and every-boundary tests; PUT streams events directly to staging. |
| **PROPFIND Depth 1 calls `listTree`, turning readdir into recursive enumeration/content work.** | T1.2 adds a descriptor-based immediate-child API; T2.2 spy tests require one list call and zero read calls; T3.3 requires `ls` to produce PROPFIND and no existing-file GET. |

## 11. Definition of done for each ticket

A ticket is complete only when its listed executable-runner tests pass, new failure paths clean descriptors/staging/temp files, public types compile in Swift 5 language mode with concurrency diagnostics addressed, no third-party package is added, and logs/errors contain no capability or LAN token. Do not mark a mount milestone complete from raw HTTP tests alone, and do not mark core/DAV tickets complete solely from a real-mount smoke test.
