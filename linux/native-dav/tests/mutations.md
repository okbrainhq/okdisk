# Standalone native DAV mutation tests

Run from the repository root:

```sh
linux/native-dav/tests/run-mutations.sh
TEST_CFLAGS='-fsanitize=address,undefined -fno-omit-frame-pointer' linux/native-dav/tests/run-mutations.sh
```

The harness uses the real companion and DAV store on a disposable catalog and two replicas. It fakes HTTP and metadata and can inject a corrupt COPY stream; it does not exercise a listening server, authentication, DAV `If`/locks, or live Finder. It verifies that the metadata hook runs after the content mutation and never on failures.

## Integration and limits

- Initialize once before requests. `nd_mutate` returns the result of sending the HTTP response; `nd_touch_empty` sends nothing and returns zero or an HTTP error status. The dispatcher owns path/Destination canonicalization, locking, and precondition enforcement under the single DAV write mutex. `nd_lookup` supplies decoded, canonical absolute DAV paths for targets, parents and children; `nd_open` receives the same paths. Only the companion CLI receives share-relative paths.
- `max_bytes` applies to a PUT and to the combined file sizes of a recursive COPY. Tree planning permits 4,096 resources, the root included, and 128 levels below the root. The core's 1,024-byte relative path limit applies to both final and staging paths. No extended MKCOL or partial PUT is implemented. Failures return one HTTP status rather than a per-member multistatus.
- An absent file is created with the core's atomic `put-if-absent`. Existing destinations are rechecked and writes are serialized within DAV; the current core CLI has no compare-and-swap for a whole-file replacement or `move`/`delete`. Independent CLI/API writers are not covered by the DAV mutex or the DAV preconditions. A file-to-file MOVE uses one core operation, including Finder's temp-file replacement. Ordinary file replacement follows core semantics and does not send the old file to the bin; explicit DELETE does.
- A recursive COPY or file COPY over a collection prepares a logical staging resource before removing the old destination. A collection/cross-kind replacement that needs to remove the old destination bins it and attempts to restore it on a failed publish if the target is still vacant. This is not crash-atomic across core commands. The old destination may remain recoverable only in the bin; interrupted or failed cleanup can leave a logical staging name or a staging bin item. Concurrent readers can see these logical staging names; no raw replica path is used or returned.
- The worker captures at most 64 KiB of CLI output. It waits for the trusted CLI to finish rather than killing a writer mid-commit; there is no additional wall-clock deadline beyond core behavior. COPY verifies byte count and SHA-256 against the source listing. MOVE is a core metadata operation, not a full re-read of source payloads.
