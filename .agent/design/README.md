# OKDisk Design

This directory holds the design for OKDisk: a native macOS, application-level backup system for
personal folders.

## ⭐ Current direction (implemented)

- [**Design Specification v2**](./design-spec-v2.md) — the system **as built** after the local DB
  redesign: a single local SQLite database, plain `tree/` mirrors with `folder.json` markers,
  non-blocking backup, verify-as-deep-backup, orphan-sweep prune, and rebuild-from-destinations.
  **Read this first.**
- [**Local DB Redesign Plan**](./implementation-plan-local-db-redesign.md) — the approved plan that
  drove the rewrite (now implemented).
- [**Virtual Folders**](./virtual-folders.md) — the live, replicated-folder primitive: replica fan-out
  semantics, on-disk layout, local write-through mounts, the LAN server/client, the `okdisk-vfolder`
  CLI, and how to run the end-to-end script.

## Superseded

The documents below describe the **previous** multi-destination JSONL-log architecture (conflict
detection, reconciliation, compaction, repair). They are kept for history only; where they conflict
with `design-spec-v2.md`, the v2 design wins.

- [Design Specification (v1)](./design-spec.md) — original architecture. The file-mirroring,
  atomic-write, and restore principles remain valid; the multi-destination log-coordination sections
  (§9 reconcile, §12 compaction, repair) are removed.
- [Implementation Plan](./implementation-plan.md) — superseded.
- [Core + Engine Plan](./implementation-plan-core-service.md) — superseded.
- [CLI Plan](./implementation-plan-cli.md) — not implemented; superseded direction.
- [GUI Plan](./implementation-plan-gui.md) — superseded (conflict/compaction UI removed).
- [Testing Strategy](./testing-strategy.md) — general approach still applies; the executable
  test-runner pattern is retained.
