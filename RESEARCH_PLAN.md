# OKDisk True Virtual Mount Research and Implementation Plan

**Research date:** 2026-08-01  
**Target examined:** macOS 26.5.1 (build 25F80), Apple Silicon (`arm64`)  
**Repository baseline:** SwiftPM, macOS 13 minimum, ad-hoc-signed menu-bar app, CLI products, no third-party packages

## 1. Executive verdict

### Decision

**Conditional GO: implement a localhost WebDAV gateway and use macOS's built-in WebDAV filesystem client as the primary design.** Use the same gateway for local and LAN mounts: locally it calls `VirtualFolderManager`; remotely it translates WebDAV operations to an expanded version of the existing length-prefixed JSON-RPC protocol. This is the only near-term design that preserves the current macOS 13 SwiftPM/ad-hoc build, adds no third-party runtime, and makes file contents lazy rather than copying the tree at mount time.

The qualification is important:

- It is a true network filesystem mount: the target directory does not contain authoritative copies, directory enumeration fetches metadata, and file content is fetched on access.
- Apple's WebDAV client may download/cache a whole file on first open rather than issue ideal block-sized reads. The server must support HTTP ranges, but the client controls request granularity.
- WebDAV does not preserve POSIX ownership, permissions, hard links, symlinks, ACLs, or extended attributes with native fidelity. Apple documents that WebDAV has no users/groups and presents unknown ownership with broad default permissions. [source](https://developer.apple.com/library/archive/documentation/FileManagement/Conceptual/FileSystemProgrammingGuide/FileSystemDetails/FileSystemDetails.html)
- **Do not promise an exact arbitrary `--at` path with no system interaction on every current macOS build.** A direct user mount may work at a user-owned empty directory, but macOS 26.4 introduced additional confirmation/permission behavior for network mounts outside `/Volumes`. [source](https://www.pixeleyes.co.nz/automounter/support) A Finder/NetAuth mount under `/Volumes` is the reliable non-root GUI path; `--at` can then be a symlink to that volume. An exact silent custom mount needs a previously approved privileged helper, `sudo`, or FSKit.

Accordingly, the product-level verdict is:

- **GO** if OKDisk accepts file-level laziness, regular-file/directory fidelity, and either a user-confirmed custom path or `/Volumes/OKDisk-<name>` plus a symlink at the requested path.
- **NO-GO for WebDAV** if exact arbitrary-path mounting, prompt-free headless mounting, full POSIX metadata/symlink fidelity, or guaranteed range-lazy behavior is non-negotiable.

### Runner-up

**Direct FSKit extension on macOS 26+** is the technical long-term winner. Apple's current sample supports URL/path-backed user-space filesystems, offset reads/writes, and mounting at an arbitrary user directory. [source](https://developer.apple.com/documentation/fskit/building-a-passthrough-file-system) It is not the first implementation because it requires:

- Raising or splitting the current macOS 13 deployment target; the URL-backed passthrough sample is macOS 26.0+.
- An app extension rather than a standalone SwiftPM executable.
- The restricted `com.apple.developer.fskit.fsmodule` entitlement, a provisioning profile, and a paid Apple Developer team. [source](https://developer.apple.com/forums/thread/817501)
- User enablement in **System Settings → General → Login Items & Extensions → File System Extensions**.
- A signed/notarized distribution and test path that the current `scripts/build.sh` ad-hoc bundle does not provide.

The backend, range-read, write-session, cache, and RPC work in the WebDAV design should therefore be protocol-neutral so an FSKit front end can replace WebDAV later.

### Effort estimate

For one experienced Swift/macOS/network-filesystem engineer:

- Mount compatibility spike: **2–4 days**.
- Read-only local prototype: **1–2 weeks**.
- Correct read-write WebDAV Class 2 behavior, streaming, and manager changes: **3–5 weeks**.
- LAN RPC extensions, broker lifecycle, CLI, and app UI: **2–4 weeks**.
- Hardening, manual compatibility matrix, security, and failure recovery: **2–4 weeks**.
- **Production-candidate total: approximately 8–12 engineer-weeks**, assuming the phase-zero mount-path test passes. A demo can exist in 2–3 weeks; it should not be called production-ready then.

A direct FSKit implementation is roughly **9–15 engineer-weeks plus signing/distribution work**, but has a cleaner long-term semantics ceiling.

---

## 2. What the repository does today

The relevant current behavior is internally consistent but is not a mount:

- `VirtualFolderManager` in `VirtualFolder.swift` validates paths; reads `readFile`/`listTree` only from the primary; and synchronously applies `writeFile`, `mkdir`, `delete`, and `rename` to the primary plus online replicas under destination locks. An offline primary fails; offline non-primary replicas are skipped and returned in `skippedOfflineStoreIDs`.
- `VirtualFolderMount.swift` performs `initialSync`, a full `FileMirror.copySubset` into a real local directory. The local directory is therefore a second materialized tree.
- `VirtualFolderWatcher.swift` detects direct edits by FSEvents, snapshots the whole mount, and sends delete/mkdir/whole-file-write batches. It cannot provide on-demand reads and deliberately skips symlinks.
- The LAN protocol in `VirtualFolderRPC.swift` is a 4-byte big-endian length followed by JSON. File bodies are base64 and a frame is capped at 256 MiB. `readFile` and `writeFile` load the whole file in memory.
- `remote-mount` calls `listTree`, then `readFile` once per regular file, so it is also a full copy.
- The app's mount managers are in memory; the CLI persists only declarative JSON mount entries. The current one-shot CLI cannot own a real mount because a serving process must remain alive.
- `Package.swift` targets macOS 13. `scripts/build.sh` hand-assembles an app bundle and signs it ad hoc. `OKDisk.entitlements` is empty. This directly rules out treating an FSKit or File Provider extension as a small source-only change.

The core reuse opportunity is good: all protocol writes can continue to end in `VirtualFolderManager`, preserving the authoritative-primary and replica policy.

---

## 3. Option-by-option feasibility

| Option | Zero third-party runtime | Lazy/on-demand | Exact arbitrary path without root | Fidelity and reliability | Verdict / deciding factor |
|---|---:|---:|---:|---|---|
| **Swift WebDAV server + `mount_webdav`** | Yes | Yes, at file access; ranges are possible but client-controlled | Conditional; reliable GUI path is `/Volumes`, exact custom paths can prompt/fail on macOS 26.4+ | Regular files/directories are workable; locks and Finder quirks require substantial conformance work; weak POSIX metadata | **Recommended, conditional GO.** Best fit for current SwiftPM/macOS 13/ad-hoc packaging. |
| **Pure Swift NFSv3 server + `mount_nfs`** | Yes | Yes, offset/block reads | Conditional; `resvport` requires root, while non-reserved ports can avoid it | Better Unix file model, but stable handles, random writes, duplicate RPCs, mountd, locking, and cache coherence are a large implementation | **Feasible but not proportionate.** Protocol and correctness effort is the deciding loss. |
| **Direct FSKit extension** | Yes | Yes, native offset I/O | Yes after extension install/enable | Best native semantics and arbitrary-path story | **Runner-up / strategic target.** macOS 26+, restricted entitlement, signed app-extension packaging, and user enablement conflict with today's repo. |
| **File Provider replicated extension** | Yes | Yes; APFS dataless placeholders materialize on read and the OS evicts clean LRU files under pressure | No; domain lives in Finder/`~/Library/CloudStorage` rather than an arbitrary mount point | Excellent safe-save, sync, cache, and Finder integration, but it is a cloud-sync model that materializes files | **Wrong product surface.** Use only if OKDisk accepts a CloudStorage/sidebar domain instead of `mount --at`. |
| **FUSE-T** | No | Yes | Generally yes, subject to macOS network-volume permissions | Good FUSE API; NFS/SMB/FSKit backends | **Technically viable, policy failure.** Requires installing and servicing a third-party runtime/package. |
| **macFUSE** | No | Yes | Generally yes | Mature FUSE API. macOS 26 has a no-kext FSKit backend; legacy backend still has Apple Silicon security/consent burden | **Not zero-dependency.** Cannot be silently bundled as an ordinary SwiftPM CLI dependency. |
| **SMB client + custom Swift SMB server** | Client yes; server implementation no | Yes | Same NetFS/mount privilege constraints | Strong Finder compatibility, but SMB2/3 auth, signing, leases, compound requests, and Apple extensions are much larger than WebDAV | **No.** Implementation/security scope is excessive. |
| **Built-in `smbd`** | Yes | Yes | GUI-managed | Exports real local directories only and is configured as a machine-wide sharing service | **No.** It cannot call `VirtualFolderManager` for virtual VFS operations. |
| **Remote/sparse disk image (`hdiutil`)** | Yes | Remote read can fetch blocks lazily | Can mount a volume | Presents a block image, not the primary's ordinary directory tree; remote images are effectively read-only and a shadow file keeps writes local | **No.** Writes cannot map atomically to primary + replicas. |
| **Symlink/hardlink farm** | Yes | No | Not a filesystem | Materializes namespace and cannot intercept write/truncate/rename semantics | **No.** It is another mirror/indirection tree. |
| **NetFS / Finder `mount volume`** | Yes | Depends on WebDAV/NFS/SMB underneath | Normally chooses `/Volumes`; custom paths are constrained | Useful mount broker and authentication UI, not a filesystem protocol | **Integration mechanism only**, not an alternative backend. |

### 3.1 WebDAV details

macOS officially supports connecting to WebDAV through Finder's **Go → Connect to Server** flow. [source](https://support.apple.com/guide/mac-help/connect-disconnect-a-webdav-server-mac-mchlp1546/mac) WebDAV itself standardizes collection properties, `PROPFIND`, `MKCOL`, `PUT`, `DELETE`, `MOVE`, `COPY`, and locking. [source](https://datatracker.ietf.org/doc/html/rfc4918)

The deciding compatibility requirements are:

- Advertise **DAV Class 2** and implement working `LOCK`/`UNLOCK`; Apple's `mount_webdav` mounts a Class 1 server read-only because write-open requires DAV locking. [source](https://www.unix.com/man_page/osx/8/mount_webdav/)
- Implement `PROPFIND` with `Depth: 0` and `Depth: 1`, well-formed `207 Multi-Status`, escaped/percent-encoded `href` values, and exact 64-bit `getcontentlength`.
- Implement `Content-Length` and HTTP/1.1 chunked request bodies for `PUT`. Finder/WebDAVFS has historically used chunked uploads. [source](https://serverfault.com/questions/10309/webdav-troubleshooting-on-mac-os-x)
- Implement `HEAD`, single-byte `Range` requests, ETags, and `Last-Modified`; otherwise large-file behavior and cache validation degrade.
- Expect many metadata/resource-fork requests, `.DS_Store`, and `._AppleDouble` files. Finder can issue a high volume of `PROPFIND` calls. [source](https://www.qnap.com/en-ca/how-to/faq/article/why-is-mac-finder-slow-when-accessing-nas-shared-folders-via-webdav)
- Do not claim POSIX metadata or symlink fidelity. WebDAV does not model local users/groups, and symlinks are not a portable DAV resource type. [source](https://developer.apple.com/library/archive/documentation/FileManagement/Conceptual/FileSystemProgrammingGuide/FileSystemDetails/FileSystemDetails.html)
- Do not claim offline write support. With `mount_webdav -S`, UI is suppressed and a nonresponsive server is unmounted immediately. [source](https://leopard-adc.pepas.com/documentation/Darwin/Reference/ManPages/man8/mount_webdav.8.html)

### 3.2 NFSv3 details

A pure Swift implementation is possible. NFSv3 defines the needed attribute, lookup, offset read/write, create, directory, rename, remove, filesystem-info, and commit procedures. [source](https://datatracker.ietf.org/doc/html/rfc1813) TCP ONC RPC adds its own record marking: a 4-byte fragment word, with the high bit marking the last fragment and the low 31 bits giving its length. [source](https://datatracker.ietf.org/doc/html/rfc5531) The mount protocol is a separate RPC program, and normal discovery uses rpcbind/portmapper on port 111. [source](https://datatracker.ietf.org/doc/html/rfc1833)

A rootless-ish static-port setup could avoid running system `rpcbind`:

```text
mount_nfs -o vers=3,tcp,port=<high-nfs-port>,mountport=<high-mount-port>,noresvport,nolocks \
  127.0.0.1:/notes <owned-empty-directory>
```

macOS supports explicit `port=` and `mountport=` options. [source](https://leopard-adc.pepas.com/documentation/Darwin/Reference/ManPages/man8/mount_nfs.8.html) `resvport` requires root; accepting a non-reserved client source port avoids that server-side assumption. A hard NFS mount can hang file operations indefinitely when the server disappears; `soft` makes calls eventually fail but introduces uncertain write outcomes. [source](https://ss64.com/mac/mount_nfs.html)

The hidden cost is not XDR syntax. A correct server also needs stable opaque file handles across rename, duplicate-request suppression for non-idempotent RPCs, weak-cache-consistency attributes, random-offset write staging plus `COMMIT`, directory cookies/verifiers, AUTH_SYS UID/GID policy, and either NLM/statd or a deliberate `nolocks` limitation. Those requirements do not map naturally to today's path-based, whole-file `VirtualFolderManager`. Estimate **12–20 engineer-weeks** for a trustworthy subset. NFS is therefore not the fallback; FSKit is.

### 3.3 FUSE-T and macFUSE: re-examining the old note

The repository statement that “real FUSE is impractical” is now **too broad**:

- FUSE-T is kext-less and converts FUSE operations through local NFSv4, SMB, or FSKit. [source](https://github.com/macos-fuse-t/fuse-t)
- Current macFUSE offers an FSKit backend on macOS 26, so that backend no longer needs Recovery-mode kext enablement. [source](https://macfuse.github.io/)
- macFUSE's legacy kernel backend remains onerous on Apple Silicon because third-party kernel extensions require explicit approval and reduced-security configuration. [source](https://github.com/macfuse/macfuse/wiki/Getting-Started)

The corrected conclusion is: **FUSE is technically practical, but impractical for OKDisk's zero-third-party, ad-hoc SwiftPM distribution constraint.** Both choices install a runtime/framework and supporting files outside the OKDisk executable. They cannot be silently scripted into a normal CLI launch, and they add installer, update, license, architecture, privacy-permission, and support obligations.

### 3.4 File Provider

File Provider is purpose-built for a cloud-sync experience: APFS dataless items trigger a provider download when read, local modifications are presented to the extension for upload, and the OS evicts the least-recently-used clean files under disk pressure. [source](https://developer.apple.com/videos/play/wwdc2021/10182/) That is excellent cache behavior.

It is still the wrong tool for this request because a domain appears as a Finder sidebar location under the system-controlled CloudStorage area, not as a VFS mounted at arbitrary `--at <path>`. It also requires an app extension, signing, app-group/container planning, and lifecycle work. If the user requirement changes from “mount anywhere” to “show as a cloud drive in Finder,” reevaluate it; it would then outrank WebDAV.

### 3.5 Other built-in mechanisms

- Apple's SMB service exposes configured real folders and user accounts through global File Sharing settings. [source](https://support.apple.com/guide/mac-help/set-up-smb-file-sharing-on-mac-mh14107/mac) It cannot delegate VFS callbacks to OKDisk. Implementing SMB2/3 independently entails SPNEGO/NTLM or Kerberos authentication, signing keys, leases/oplocks, query-directory/info, and compound operations. [source](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-smb2/4287490c-602c-41c0-a23e-140a1f137832)
- `hdiutil` can attach a remote image and use a local shadow file, but the image is a block-oriented snapshot and the shadow owns all writes locally. [source](https://keith.github.io/xcode-man-pages/hdiutil.1.html) It cannot preserve the existing ordinary `<destRoot>/virtual/<name>/` source of truth or fan each filesystem mutation to replicas.
- Symlinks, aliases, hard links, and sparse placeholder trees do not intercept opens or mutations. They only relocate or materialize names and therefore do not solve lazy content.

---

## 4. Privilege and session model on current macOS

### 4.1 Concrete answer

A normal user can ask Finder/NetAuth to mount a network volume without running the requesting app as root. Internally, `NetAuthSysAgent` is the system component that mounts network shares. [source](https://manp.gs/mac/8/NetAuthSysAgent) This is why Finder can create a volume under root-owned `/Volumes`.

That does **not** imply that an unsigned CLI can silently mount any network filesystem at any arbitrary path:

- The Darwin `mount(2)` permission model can allow a non-superuser only when the mount object and mountpoint have adequate ownership/permissions; otherwise it returns `EPERM`. [source](https://www.manpagez.com/man/2/mount/)
- `/sbin/mount_webdav` and `/sbin/mount_nfs` are ordinary root-owned executables on the examined host, not setuid helpers.
- macOS can show a “connect to network volume” confirmation, authentication dialog, certificate dialog, Automation prompt, or custom-path confirmation. `-S` suppresses WebDAV UI; suppression means failure rather than a way around authorization.
- Since macOS 26.4, custom network mount paths outside `/Volumes` may prompt on each attempt or fail with permission denied. [source](https://www.pixeleyes.co.nz/automounter/support)

### 4.2 Supported paths

| Context | Cleanest mechanism | Password/prompt behavior | Path behavior |
|---|---|---|---|
| Logged-in GUI user, localhost anonymous DAV | `mount_webdav -S` at a pre-created user-owned empty path; test first | No DAV credential prompt; system policy may still reject/suppress a mount confirmation | Exact path only where current policy allows it |
| Logged-in GUI user, maximum compatibility | Finder **Connect to Server**, `mount volume`, or NetFS | No admin password normally; first-use network-volume confirmation can appear | System chooses `/Volumes/<name>`; expose requested path as symlink |
| Exact arbitrary path, guaranteed | `sudo mount_webdav ... <path>` | Admin password unless sudo is already authorized/configured | Exact path |
| Passwordless after managed setup | Signed `SMAppService` privileged daemon/helper | One-time user/admin approval in System Settings; then brokered | Exact path; adds app-bundle/signing infrastructure. `SMAppService` manages helpers inside an app bundle. [source](https://developer.apple.com/documentation/servicemanagement/smappservice) |
| Headless/SSH with no logged-in GUI session | Root/approved launch daemon, or a direct user mount that needs no UI and is accepted by policy | Finder/AppleScript UI is not dependable; dialogs cannot be answered | Do not promise `/Volumes` or arbitrary-path mount without prior setup |

`open http://127.0.0.1:...` is not a mount API; it normally opens the default browser. `osascript 'mount volume ...'` delegates to GUI/session services and can trigger Automation/TCC behavior. Prefer direct `mount_webdav` for a preflighted user path and Finder/NetFS only for the GUI fallback.

### 4.3 Required phase-zero experiment

Before production implementation, run an unsandboxed signed-development spike on every supported OS family:

1. Start a tiny anonymous Class 2 DAV server on `127.0.0.1`.
2. Pre-create an empty mountpoint owned by the user.
3. Run `/sbin/mount_webdav -S -v OKDisk-Test http://127.0.0.1:<port>/ <path>`.
4. Record return status, `mount` output, prompts, request trace, file access, unmount behavior, and behavior from SSH with and without an active GUI login.
5. Repeat through Finder/NetFS to `/Volumes`.
6. Repeat on macOS 13, 14, 15, and 26 on Apple Silicon.

**Pivot rule:** if exact custom-path behavior is a product requirement and the test needs recurring UI/root on supported systems, stop WebDAV mount integration and move to FSKit rather than building around private APIs.

---

## 5. Recommended architecture: localhost WebDAV gateway

### 5.1 Shape

```text
Any macOS app / Finder / shell
            |
       VFS syscalls
            |
macOS webdavfs (mounted directory)
            |
 HTTP/1.1 WebDAV on 127.0.0.1 + random capability path
            |
     OKDisk Mount Broker
       /                 \
local backend          remote backend
       |                   |
VirtualFolderManager   VirtualFolderClient
                           |
                 4-byte length + JSON RPC
                           |
                  existing `serve` process
                           |
                  VirtualFolderManager
                           |
              primary + online replicas
```

There is one DAV URL per mounted virtual folder. The DAV root maps directly to that folder's root; it never exposes destination IDs or sibling virtual folders.

Why a **client-local gateway** for LAN instead of exposing WebDAV directly from the server:

- It reuses the existing `serve` process and RPC trust/lifecycle model.
- The built-in DAV client always talks to loopback, so DAV authentication, TLS certificates, and Finder credential prompts are avoided.
- Local and remote mounts exercise the same DAV implementation.
- A future FSKit front end can reuse the same local/remote backend contracts.
- It gives OKDisk one place for request tracing, cache policy, mount status, and translation of replica skip reports.

### 5.2 Backend contract

Add a protocol that is independent of WebDAV and FSKit:

```swift
protocol VirtualFolderAccessBackend: Sendable {
    func metadata(folder: String, path: String?) async throws -> VirtualFileMetadata
    func listDirectory(folder: String, path: String?) async throws -> [VirtualFileMetadata]
    func openRead(folder: String, path: String) async throws -> VirtualReadHandle
    func read(_ handle: VirtualReadHandle, offset: UInt64, length: Int) async throws -> Data
    func closeRead(_ handle: VirtualReadHandle) async

    func beginUpload(folder: String, path: String, expectedETag: String?) async throws -> VirtualUploadHandle
    func appendUpload(_ handle: VirtualUploadHandle, offset: UInt64, data: Data) async throws
    func commitUpload(_ handle: VirtualUploadHandle) async throws -> VirtualFolderOpResult
    func abortUpload(_ handle: VirtualUploadHandle) async

    func mkdir(folder: String, path: String) async throws -> VirtualFolderOpResult
    func delete(folder: String, path: String) async throws -> VirtualFolderOpResult
    func rename(folder: String, from: String, to: String, overwrite: Bool) async throws -> VirtualFolderOpResult
    func copy(folder: String, from: String, to: String, overwrite: Bool) async throws -> VirtualFolderOpResult
}
```

Implementations:

- `LocalVirtualFolderAccessBackend`: wraps new range/metadata/streaming methods on `VirtualFolderManager`.
- `RemoteVirtualFolderAccessBackend`: wraps `VirtualFolderClient` and the new RPC methods.

`VirtualFileMetadata` needs at least:

```text
relativePath, kind, size:Int64, modifiedAtNs, createdAtNs?, etag,
fileID, readable, writable, executable, childCount?
```

The ETag should be derived from stable primary attributes such as store ID, device/inode, size, nanosecond mtime, and ctime, then hashed. It is a cache validator, not a cryptographic content identity. Reads check the opening attributes before/after a range and return stale/retry if the file changes mid-read.

### 5.3 HTTP/WebDAV surface

Bind only `127.0.0.1` and `::1`. Use an unguessable 128- or 256-bit session capability in the URL:

```text
http://127.0.0.1:<ephemeral-port>/dav/v1/<capability>/
```

A typical mount invocation is:

```bash
/sbin/mount_webdav -S -v "OKDisk notes" \
  -o nodev,nosuid,noexec \
  "http://127.0.0.1:<port>/dav/v1/<capability>/" \
  "<empty-mountpoint>"
```

Uppercase `-S` suppresses UI. Lowercase `-s` means “require credentials to be sent securely”; they are different options. The loopback endpoint should use no HTTP authentication, because a 401 challenge can cause a Finder credential prompt. The capability protects against accidental cross-session use, not a hostile process running as the same local user.

Required methods:

| Method | Behavior |
|---|---|
| `OPTIONS` | Return `DAV: 1, 2`, `MS-Author-Via: DAV`, and a complete `Allow` list. |
| `PROPFIND` | Support `Depth: 0` and `1`; reject `infinity` with a finite-depth DAV error. Parse `allprop`, `propname`, and named `prop`. Return exact size, resource type, ETag, and dates. |
| `HEAD` | Same validators/length as `GET`, no body. |
| `GET` | Stream from `openRead`/`read`; support one byte range (`206`, `Content-Range`) and `416`. Never load the whole file solely to answer a range. |
| `PUT` | Accept `Content-Length` or chunked transfer encoding. Stage/stream the body, then commit through the manager. Return only after authoritative commit. |
| `MKCOL` | Require the parent to exist, then call manager `mkdir`; return `201`. |
| `DELETE` | Pre-stat for DAV `404` behavior, then call manager `delete`; return `204`. |
| `MOVE` | Decode `Destination`, require the same DAV root, honor `Overwrite`, then call manager `rename`. This is Finder/editor safe-save critical. |
| `COPY` | Add a manager/backend copy operation; support regular files first and recursive directories before claiming Finder compatibility. |
| `LOCK`/`UNLOCK` | Issue opaque lock tokens, support create/refresh/unlock and timeouts, expose `supportedlock`/`lockdiscovery`, and enforce tokens on mutating requests. |
| `PROPPATCH` | Return a valid `207`; persist only explicitly supported properties. Return per-property `403` for unsupported arbitrary DAV properties. |

Minimal `PROPFIND` response sketch:

```xml
HTTP/1.1 207 Multi-Status
Content-Type: application/xml; charset=utf-8
DAV: 1, 2

<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/v1/CAP/docs/report.txt</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>report.txt</D:displayname>
        <D:resourcetype/>
        <D:getcontentlength>4294967297</D:getcontentlength>
        <D:getlastmodified>Sat, 01 Aug 2026 10:00:00 GMT</D:getlastmodified>
        <D:getetag>"okd-..."</D:getetag>
        <D:supportedlock>...</D:supportedlock>
        <D:lockdiscovery/>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>
```

HTTP error mapping:

| OKDisk condition | HTTP | Mounted-app effect |
|---|---:|---|
| Unsafe/invalid path | `400` or `403` | `EINVAL`/permission error |
| Missing path | `404` | `ENOENT` |
| ETag/lock/overwrite conflict | `412` or `423` | Save conflict/locked error |
| Primary offline | `503 Service Unavailable` | Read/write I/O failure; never acknowledge local cache as saved |
| Insufficient staging space | `507 Insufficient Storage` | Disk-full-style save failure |
| Online target I/O failure | `500`/`507` | Save failure; report partial-target detail out of band |
| Offline non-primary replicas only | Success (`201`/`204`) | Operation succeeds; UI/log records skipped IDs |

### 5.4 RPC v2 additions for LAN mode

Keep the existing frame format:

```text
uint32_be jsonLength
jsonLength bytes of UTF-8 JSON
```

Do not put an entire large file in one frame. Negotiate protocol/capabilities and use bounded chunks, for example 4 MiB before base64 expansion.

New methods:

```text
serverInfo
stat
listDirectory
openRead
readRange
closeRead
beginUpload
uploadChunk
commitUpload
abortUpload
copy
acquireLock
refreshLock
releaseLock
pollChanges          # phase 2 cache/coherence enhancement
```

Read example:

```json
{
  "id": "req-42",
  "method": "readRange",
  "params": {
    "handleID": "read-uuid",
    "offset": 1048576,
    "length": 4194304
  }
}
```

```json
{
  "id": "req-42",
  "result": {
    "dataBase64": "...",
    "offset": 1048576,
    "eof": false,
    "etag": "okd-..."
  }
}
```

Upload flow:

1. `beginUpload(name, path, expectedETag, expectedSize?)` returns `uploadID`, max chunk size, and expiry.
2. `uploadChunk(uploadID, offset, dataBase64)` accepts bounded ordered chunks. For v1, require contiguous offsets; random writes are assembled by WebDAVFS before `PUT` anyway.
3. `commitUpload(uploadID)` streams the server spool through `VirtualFolderManager` to primary + online replicas and returns `VirtualFolderOpResult` plus new metadata.
4. `abortUpload` or expiry removes non-authoritative temporary data.

The current 256 MiB frame ceiling remains a defense, but normal chunks stay far below it. Add per-connection and global upload quotas, timeouts, and cleanup on restart.

Before shipping writable LAN mounts, fix the existing “no auth” posture. At minimum add a generated bearer/capability token to the RPC handshake. Prefer Network.framework TLS with certificate pinning or a pairing flow; a plaintext reusable token on LAN is sniffable. This security work is mandatory for production because the protocol exposes delete and overwrite, not merely reads.

### 5.5 Mapping VFS writes to current replica semantics

All authoritative mutations must end in `VirtualFolderManager`; the DAV layer must never write the primary directly.

| Filesystem intent | DAV/RPC | Manager mapping |
|---|---|---|
| Create/truncate/edit file | `PUT`, upload session | New `writeFile(name:path:from:)`, sharing `resolveTargets` and destination locking with current `writeFile(Data)` |
| Create directory | `MKCOL` | Existing `mkdir` after DAV parent validation |
| Delete file/tree | `DELETE` | Existing `delete` |
| Rename/move | `MOVE` | Existing `rename`, with explicit overwrite preflight |
| Copy | `COPY` | New manager `copy`, reading primary and writing all online targets |
| Read attributes/list | `PROPFIND` | New `metadata` and immediate-child `listDirectory`; reads primary only |
| Read content | `GET`/range | New `openRead`/`readRange`; reads primary only |
| Truncate via editor | Whole-file `PUT` from webdavfs | Same atomic full-file commit |

For a streaming write:

1. Validate the relative path exactly once after percent decoding.
2. Resolve targets using the current primary-required logic.
3. Receive into bounded temporary storage; do not alter the mounted namespace or clean cache.
4. Under the same destination lock scope, create sibling temporary files for every online target and stream chunks to them.
5. `fsync` each temporary file, atomically rename into place per destination, and `fsync` parent directories.
6. Return success only after the primary commit and the existing policy for online replicas completes.
7. Return `skippedOfflineStoreIDs` for configured non-primary replicas that were offline. DAV cannot express that list to a normal POSIX caller, so record it in mount status/activity and optionally an `X-OKDisk-Skipped-Replicas` response header for diagnostics.
8. If the primary is offline at resolution or commit, fail. Do not update/publish a clean cache entry.

There is no atomic transaction across independent destination volumes today. Staging all targets narrows the failure window, but a crash between destination renames can still leave replicas different. Preserve the current semantics, report partial failure clearly, and add a later reconciliation job rather than claiming cross-volume atomicity.

### 5.6 Lock semantics

Class 2 locks are required for writable macOS WebDAV. A fake always-success lock is insufficient under concurrent clients.

- Local mount: broker lock table keyed by folder/path, with opaque UUID token, owner, depth, and expiry.
- Remote mount: lock leases must live on the `serve` side through new RPC methods so two client gateways see the same locks.
- Validate `If` and `Lock-Token` on `PUT`, `DELETE`, `MOVE`, and `COPY`.
- Support lock refresh and lock-null resource behavior needed by create/save sequences.
- Expire leases after a bounded timeout and release all locks when a client session definitively closes.

Locks are advisory interoperability state; primary data remains authoritative.

---

## 6. Cache model

### Phase 1: no OKDisk persistent read cache

Use two caches already inherent in the stack:

1. The macOS VFS/page cache in memory.
2. WebDAVFS's system-managed file cache. Apple's published WebDAVFS source includes file-cache descriptors, validation timestamps, ETags, and eviction bookkeeping. [source](https://opensource.apple.com/source/webdavfs/webdavfs-334.2/mount.tproj/webdav_cache.c.auto.html)

Treat that cache as opaque and evictable:

- Do not depend on a stable path, size, lifetime, or offline availability.
- Do not expose “available offline.”
- Do not count a cached copy as an OKDisk replica.
- On gateway/server failure, cached reads may sometimes work, but this is not contractual.
- `-S` favors failure/unmount over a hanging disconnected mount.

This avoids double-caching large files and gets the true-lazy behavior shipped first. The gateway must still stream and support ranges so it does not itself force whole-file memory use.

### Write interaction

- Incoming `PUT` data may be spooled under `~/Library/Caches/OKDisk/VirtualMounts/<session>/staging/` to bound RAM.
- A staging file is not authoritative, is not listed as mounted content, is removed after commit/abort/expiry, and is never reported as saved before manager commit.
- After successful commit, invalidate metadata and any clean content entries for the old ETag, source/destination paths, and parent directory listings.
- After failed commit, return an HTTP error and leave the primary unchanged where possible. WebDAVFS may retain its own dirty retry state; OKDisk must show a save error rather than treating that client cache as truth.

### Optional phase-2 cache

Add only if measurements show repeated LAN downloads are a problem:

```text
~/Library/Caches/OKDisk/VirtualMounts/<mountUUID>/
  index.sqlite
  objects/<etag>/<segment-number>
  staging/<uploadUUID>.tmp
```

Policy:

- Clean read ranges only, keyed by server identity + folder + path + ETag + segment.
- Default 2 GiB cap, user-configurable; evict at 100% down to an 80% low-water mark.
- True LRU by last successful read; never evict active handles.
- Metadata TTL of a few seconds plus ETag revalidation. Add `pollChanges`/folder generation before allowing long TTLs.
- Failed/uncommitted writes are not promoted into the clean cache.
- Successful local or remote mutation invalidates old path/ETag and both affected parent listings synchronously.
- A rename may reuse clean segments only when the returned ETag is unchanged; otherwise invalidate.

This cache improves network reuse but cannot prevent WebDAVFS from also caching. Measure SSD write amplification before enabling it by default.

---

## 7. Concrete repository changes

### New core files

- `Sources/OKDiskCore/VirtualFolderMetadata.swift`
  - `VirtualFileMetadata`, ETag/version creation, root-path representation.
- `Sources/OKDiskCore/VirtualFolderAccessBackend.swift`
  - Protocol above plus local and remote adapters.
- `Sources/OKDiskCore/VirtualFolderDAVServer.swift`
  - `NWListener`, per-connection state, request dispatch, DAV methods.
- `Sources/OKDiskCore/VirtualFolderHTTP.swift`
  - Incremental HTTP/1.1 parser/serializer, chunked bodies, limits, date/range parsing, XML escaping.
- `Sources/OKDiskCore/VirtualFolderDAVLocks.swift`
  - Local lease table and DAV `If`/lock-token handling.
- `Sources/OKDiskCore/VirtualFolderUploadStore.swift`
  - Bounded temporary uploads, expiry, quotas, cleanup.
- `Sources/OKDiskCore/VirtualFolderMountSession.swift`
  - Starts gateway, invokes mount helper, validates `statfs`, unmounts in safe order, publishes status.
- `Sources/OKDiskMountBroker/OKDiskMountBroker.swift`
  - Long-lived executable owning CLI mount sessions and a private Unix-domain control socket.

### Modified core files

- `VirtualFolder.swift`
  - Add primary metadata, immediate-child listing, read handles/ranges, streamed file commit, copy, and explicit overwrite checks. Reuse `resolveTargets` and `withLocks`.
- `VirtualFolderRPC.swift`
  - Version/capabilities; metadata/range/upload/lock/change fields and methods. Keep existing framing.
- `VirtualFolderServer.swift`
  - Dispatch RPC v2, own upload/lock session tables, authentication/pairing gate, quotas, cleanup.
- `VirtualFolderClient.swift`
  - Async RPC v2 methods and remote backend. Remove full-tree initial sync from the new mount path.
- `VirtualFolderMount.swift`
  - Rename current implementation conceptually to “mirror mount” and add the real mount-session facade. Do not silently leave two different meanings under one type.
- `VirtualFolderWatcher.swift`
  - Keep only for legacy mirrored mounts. Real DAV mounts intercept operations directly and must not use FSEvents snapshot propagation.

### CLI and lifecycle

Modify:

- `Package.swift`: add `OKDiskMountBroker` executable product/target.
- `Sources/OKDiskVirtualCLI/MountRegistry.swift`: registry v2 with session ID, broker PID, requested path, actual mount path, gateway port, backend kind, host/port, and state. Validate live process + mount table; do not trust stale JSON.
- `Sources/OKDiskVirtualCLI/OKDiskVirtualCLI.swift`:
  - `mount <name> --at <path> [--foreground] [--actual-path volumes|direct]`
  - `unmount <name> [--force]`
  - `mounts [--verbose]`
  - `remote-mount <name> --at <path> --host <h> --port N [--token ...]`
  - `remote-unmount`, `remote-mounts`
  - `mount-doctor` to report helper presence, GUI session, path ownership, policy, server reachability, and stale mounts.
  - Preserve the old behavior as explicit `mirror-mount`/`mirror-watch` during migration; deprecate later.
- `scripts/e2e-virtual-mounts.sh`: unsandboxed real-mount suite with cleanup traps.
- `README.md` and `.agent/design/virtual-folders.md`: distinguish real virtual mounts from legacy mirrors and document privilege limitations.

The broker is necessary because a true mount needs a live gateway after the initiating CLI exits. `unmount` must first unmount/eject the filesystem, wait until it disappears from `getfsstat`/`mount`, and only then stop the gateway. Reversing that order creates a dead/stuck mount.

### App changes

Modify `VirtualFolderModel.swift` and `VirtualFolderViews.swift`:

- Replace initial-sync mount calls with mount sessions.
- Show requested path and actual volume path separately when a `/Volumes` mount + symlink is used.
- Add mode choice: **On-demand mount** and **Legacy mirrored folder** during transition.
- Show `Mounted`, `Primary unavailable`, `Server unavailable`, `Saving`, `Saved`, `Replica(s) skipped`, and `Unmount required` states.
- Add **Reveal in Finder**, **Unmount**, **Retry**, and **Run Mount Doctor**.
- Explain first-use network-volume confirmation and the macOS 26.4 custom-path caveat in the mount sheet.
- For LAN client mode, keep the RPC connection and local gateway alive in the controller/broker; remove the “initial sync” wording and live-sync watcher status.
- Later show cache bytes/limit/clear-cache only if the optional cache is implemented.

---

## 8. Test plan

OKDisk uses executable Swift test runners because this host toolchain does not provide XCTest. Keep that pattern: `OKDiskCoreTests` and `OKDiskE2ETests`, invoked with `swift run --disable-sandbox ...` where needed.

### 8.1 Unit tests: fully sandbox-compatible

Add deterministic tests for:

- Incremental HTTP parsing across arbitrary TCP chunk boundaries.
- Header limits, request-line limits, timeouts, `Content-Length`, and chunked bodies.
- URL percent decoding exactly once; reject `..`, encoded separators, NULs, backslashes, and root escape.
- XML namespace parsing and escaping.
- `PROPFIND` `Depth: 0/1`, `allprop`, named properties, missing properties, and finite-depth rejection.
- Exact 64-bit sizes, RFC 1123 dates, ETags, directory trailing slashes, and Unicode names.
- Single-range `GET`, EOF, `416`, `If-Match`, and `If-None-Match`.
- `LOCK` create/refresh/expiry/unlock, lock-null resources, and token enforcement.
- `MOVE` destination validation and overwrite behavior.
- Upload quota, abort, timeout, restart cleanup, and no whole-file memory buffering.
- RPC frame fragmentation/coalescing plus bounded range/upload frames.

### 8.2 Core integration tests: temporary directories, sandbox-compatible

Extend `OKDiskCoreTests` to cover:

- Metadata and immediate directory listing read only from primary.
- Range reads do not read/copy unrelated files.
- Streamed write fans out to all online targets and reports offline replicas.
- Primary offline rejects begin/commit and does not publish cache/content.
- Online-replica failure and partial-commit reporting.
- Copy, overwrite conflict, rename, recursive delete, and directory semantics.
- In-process DAV server exercised by a raw TCP test client: list causes only metadata calls; first read causes `GET`; mutations hit every replica.
- In-process remote gateway → RPC server → manager, including multi-chunk files larger than the old practical one-frame path.
- Two remote clients contend on the server-side lock table.

These tests do not call `mount(2)` and should run in the current build sandbox with SwiftPM's own sandbox disabled when required.

### 8.3 Real-mount e2e: macOS host only, outside the agent/build sandbox

A dedicated script must:

1. Create temporary primary and replica roots plus a virtual folder.
2. Start the broker and mount with `/sbin/mount_webdav -S`.
3. Assert `ls`/Finder enumeration causes `PROPFIND` but no `GET` for file bodies.
4. Read one file and assert only that file/range is requested; verify a large and sparse file.
5. Create, edit, truncate, safe-save (`temp + MOVE`), copy, rename, mkdir, and delete using ordinary shell/FileManager operations through the mounted path.
6. Verify primary and every online replica on disk.
7. Remove a non-primary destination and verify success plus skipped-replica status.
8. Remove the primary and verify reads/writes fail and no local cache is reported authoritative.
9. Repeat through `serve` + remote gateway.
10. Kill gateway/broker during reads and writes, verify bounded failure, then force-unmount and recover stale registry state.
11. Unmount normally and assert the underlying mountpoint is empty/no longer mounted.

This cannot be a required generic CI test: an outer Seatbelt sandbox can deny `file-mount`, and Finder/NetAuth prompts need a GUI session. `--disable-sandbox` only disables SwiftPM's inner sandbox; it does not grant mount entitlement to an enclosing runner. Run this suite on a dedicated interactive macOS CI host or manually.

### 8.4 Manual compatibility matrix

Test at least macOS 13, 14, 15, and 26 on Apple Silicon with:

- Finder copy/duplicate/trash, Quick Look, TextEdit safe-save, Xcode, Pages/Office if supported.
- Filenames with spaces, `%`, `#`, composed/decomposed Unicode, emoji, and case-only rename.
- 0-byte, >4 GiB, sparse, package/bundle, and rapidly changing files.
- Sleep/wake, Wi-Fi change, LAN server restart, primary disconnect, replica disconnect.
- `/Volumes` mount, direct home-directory mount, custom path on macOS 26.4+, SSH with active GUI session, and truly headless SSH.
- First-use network-volume confirmation, `-S`, Finder/NetFS fallback, and stale unmount.

Acceptance requires no silent data loss, no successful save before primary commit, no full-tree initial content transfer, and bounded failure when the network disappears.

---

## 9. Phased build order

### Phase 0 — kill-risk spike first

Build the smallest Class 2 loopback DAV server and run the privilege/path/client matrix above. Test `PROPFIND`, `GET`, `LOCK`, `PUT`, `MOVE`, large files, unmount, and current macOS 26.4+ path confirmation. **Do not build the full backend until this passes.**

### Phase 1 — protocol-neutral core

Add metadata, immediate-child listing, ETag/version, read handles/ranges, upload sessions, streamed manager commit, and copy. Add unit/integration coverage for primary/replica semantics. This work is reusable by WebDAV and FSKit.

### Phase 2 — read-only DAV mount

Implement HTTP parser, `OPTIONS`, `PROPFIND`, `HEAD`, and range `GET`; start with a foreground mount session. Prove enumeration does not fetch content and one file opens on demand.

### Phase 3 — correct writable DAV Class 2

Implement chunked `PUT`, `MKCOL`, `DELETE`, `MOVE`, `COPY`, `LOCK`, `UNLOCK`, preconditions, quotas, and status translation. Test editor safe-save before claiming write support.

### Phase 4 — LAN reuse

Add RPC v2 metadata/ranges/upload/locks and `RemoteVirtualFolderAccessBackend`. Convert `remote-mount` from initial sync to a local gateway backed by the existing server. Add authentication/pairing before exposing writable LAN access as production-ready.

### Phase 5 — durable lifecycle and UX

Add mount broker, live registry validation, crash recovery, CLI commands, app UI/status, `/Volumes` + symlink fallback, and mount doctor. Keep legacy mirror mode explicit during migration.

### Phase 6 — hardening, then optional cache

Run the manual app/OS matrix, fuzz HTTP/XML/path parsing, test >4 GiB files and faults, document unsupported POSIX features, and measure WebDAVFS behavior. Add an OKDisk disk cache only if measurements justify double-caching.

### FSKit pivot/upgrade phase

If phase 0 fails the required mount-path or application-compatibility gates, reuse phases 1 and 4 behind an `OKDiskFS.appex`:

- `FSGenericURLResource` identifies a local or remote mount session.
- `FSVolume.Operations`, `ReadWriteOperations`, `OpenCloseOperations`, and `XattrOperations` map to the backend.
- Build/sign via an Xcode app-extension target with `com.apple.developer.fskit.fsmodule`.
- Require macOS 26 for real virtual mounts while retaining legacy mirror/WebDAV for macOS 13–15.
- Add onboarding to enable the File System Extension.

---

## 10. Known traps for the implementer

1. **`mount_webdav -s` and `-S` are different.** Lowercase requires secure credential transport; uppercase suppresses UI and aggressively unmounts on nonresponse.
2. **No working `LOCK` means read-only.** Advertising `DAV: 1,2` without correct lock behavior will create subtle save failures.
3. **Finder safe-save is not just `PUT`.** Expect temporary create/write followed by `MOVE`, overwrite preconditions, and cleanup.
4. **Parse HTTP incrementally.** Network.framework does not preserve request boundaries; support keep-alive, partial headers/bodies, and multiple requests per receive.
5. **Support chunked request bodies.** Assuming every `PUT` has `Content-Length` breaks macOS clients.
6. **`PROPFIND Depth: 1` is readdir.** Do not call today's full-tree `listTree` for every directory listing; add immediate-child listing.
7. **Report exact file sizes.** `getcontentlength` and RPC metadata must be `Int64`; wrong/zero sizes break Finder progress and random access.
8. **Encode each path segment once.** Double-decoding `%2F` or accepting encoded `..` is a root-escape vulnerability.
9. **Collections need trailing-slash-consistent `href`s.** Inconsistency creates duplicates, missing folders, or redirect loops.
10. **WebDAV metadata is not POSIX metadata.** Owners/groups/modes, ACLs, xattrs, hard links, and symlinks will not round-trip natively.
11. **AppleDouble and Finder junk are real writes.** Decide to store `._*`/`.DS_Store` as ordinary content or explicitly filter with documented fidelity loss.
12. **The OS may cache whole files to disk.** Range-capable server code does not guarantee range-only client behavior; do not promise streaming-video semantics without measurement.
13. **Do not build a second default cache prematurely.** WebDAVFS and the VFS already cache; an OKDisk cache can double SSD usage.
14. **ETag invalidation races matter.** Validate on open/range/commit and invalidate source, destination, and parent directory metadata after every mutation.
15. **Primary-offline must fail visibly.** Never turn a failed `PUT` into a successful local save because WebDAVFS retained bytes.
16. **Replica skip reports are out of band.** POSIX/WebDAV success cannot return store IDs; surface them through mount status/activity logs.
17. **No cross-volume transaction exists.** Atomic rename is per destination, not across all replicas. Crash ordering and repair must be documented.
18. **Unmount before stopping the gateway.** Stopping first leaves a dead network mount and can hang Finder/processes.
19. **Registry entries can be stale.** Validate PID identity, control socket, capability, and actual mount table; PID alone can be reused.
20. **`/Volumes` names can acquire `-1` suffixes.** Discover the actual mounted URL/path rather than assuming the requested volume name.
21. **Custom mount paths changed on macOS 26.4+.** A path that worked on macOS 15 can now prompt or fail; keep the `/Volumes` fallback.
22. **Finder/AppleScript is session-bound.** It is not a dependable headless mounting service. `open http://...` normally opens a browser.
23. **The current RPC whole-file/base64 path is not usable for large lazy files.** Add bounded range and upload chunks before remote virtual mount.
24. **The current RPC has no authentication.** Writable filesystem access over LAN makes that an urgent security issue.
25. **DAV locks must be server-wide for remote clients.** Per-client fake locks do not prevent two gateways overwriting one file.
26. **NFS `resvport` needs root.** Static high ports plus `noresvport` avoid rpcbind/root assumptions, but reduce the already weak AUTH_SYS trust model.
27. **NFS hard mounts can hang indefinitely; soft mounts can make writes uncertain.** Neither is a free offline policy.
28. **NFSv3 file handles must survive rename.** Encoding only relative paths yields stale/broken handles and forces a per-file identity design.
29. **FUSE-T/macFUSE are still third-party dependencies.** Kext-less does not mean install-free or SwiftPM-bundle-free.
30. **macFUSE legacy Apple Silicon setup requires security consent; do not script around it.** The macOS 26 FSKit backend improves this but remains an external runtime.
31. **FSKit is not “just another Swift file.”** It needs an app-extension target, restricted entitlement, provisioning, installation, and user enablement.
32. **File Provider materializes into a system domain.** Its excellent cache/eviction model does not satisfy arbitrary `mount --at` semantics.
33. **Large uploads need quotas and cleanup.** Bound per-request, per-mount, and global staging use; expire abandoned sessions after crashes.
34. **Rename overwrite semantics differ by node type.** Preflight file vs directory, non-empty directories, case-only renames, and destination locks.
35. **External edits to the primary bypass RPC generations.** A later coherence phase needs a primary-side FSEvents/change monitor or short metadata TTLs.

---

## 11. Research evidence and cost report

### Repository work

- Read the requested core, mount, watcher, RPC, CLI, app, package, README, build scripts, virtual-folder design, and test strategy files: approximately **5,000 relevant lines**.
- Confirmed the working tree was clean before the deliverable.
- No source, configuration, build, or test file was modified.

### Host probes

Read-only checks established:

- macOS 26.5.1, build 25F80, `arm64`.
- `/sbin/mount_webdav`, `/sbin/mount_nfs`, `/sbin/mount_smbfs`, `/usr/sbin/rpcbind`, `/usr/sbin/smbd`, `hdiutil`, `diskutil`, `open`, and `osascript` are present.
- `mount_webdav` advertises `-i`, `-s`, `-S`, mount options, and volume naming.
- `mount_nfs` is present; the examined OS image does not ship `/usr/sbin/nfsd`, which is irrelevant to a custom Swift server but confirms OKDisk cannot delegate server implementation to that binary.
- The console user was a logged-in GUI user.

No actual filesystem was mounted. A real mount inside the remote agent/Seatbelt environment would not prove ordinary user-session behavior and risk a stuck mount; the required phase-zero experiment is explicitly separated as an unsandboxed/manual gate.

### Cost

- Monetary/tooling cost: **$0**.
- Side effects during research: **none** outside this requested document.
- Sole repository change: `RESEARCH_PLAN.md`.
