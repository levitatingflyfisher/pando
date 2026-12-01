# AGENTS.md

Architectural guide for contributors and AI agents working in `pando`.

Authority order when sources disagree: reality > tests > code > comments > prose.

## Canonical Architecture ("One Thing For Everything")

`pando` is a standalone, zero-dependency Go binary (standard library only) shipping two local-first engines:

1. **Canonical Pando Reversible Memory (`internal/pando/`):**
   - Go `pando` (`internal/pando/`) is the **ONE canonical writer** for Pando memory stores.
   - Storage is plain, human-readable, append-only JSONL: daily verbatim transcripts in `main/YYYY-MM-DD.jsonl` and hierarchical power-of-two summary trees in `tree/YYYY-MM-DD.jsonl`.
   - Kept at **0 drift** with `openDaisugi/clients/go/pando/` (same core package; sync changes across both repositories).
   - **Concurrency & durability:** Background writers register via `flock`-backed `WriterLease` (`internal/pando/move_proc.go`), and summary commits use concurrent-safe `CommitJob` (`internal/pando/build.go`) so live appends never block or lose work.
   - **Machine interface & fallback:** CLI commands support structured `--json` RPC output, and offline tending provides an instant extractive fallback (`--profile extractive`) requiring no remote LLM.
2. **Willow Shared Team Rooms (`internal/willow/`):**
   - Content-addressed BFT hash-graph CRDT rooms (`room.json`, `events/<id>.json`, `summaries/<id>.json`) with `before(u)` quarantine and four transports (`--git`, `--http`, `--ssh`, `--dir`).
   - Pure-stdlib security primitives: Meadowcap capability chains (`meadowcap.go`), deterministic path-prefix LWW pruning (`prune.go`), causal-key E2EE (`e2ee.go`), and neutral 4 MiB opaque relay wire framing (`WLF1`, `opaque_wire.go`).
3. **Connectors & Embedded UI (`internal/connectors/`, `web/graph/`):**
   - Lossless Obsidian Markdown sync, portable JSONL/MCP bridges, and zero-CDN embedded graph UI (`pando ui`).
4. **Data Home Resolution (`internal/wardenhome/`):**
   - Unified `DH-R-1` data-home resolution honoring explicit `XDG_DATA_HOME`.

## Demolished Approaches (Never Re-Introduce)

- **No `internal/pystr/` CPython quirk emulation**: Match spec-level behavior, not CPython string/parsing quirks.
- **No `/proc` process scraping**: Writer liveness and exclusion use `flock` `WriterLease`, never `/proc` scans.
- **No opaque binary databases**: Never replace `main/*.jsonl` or `tree/*.jsonl` with SQLite or binary blobs that break plain-text human inspection and `grep`/`git` composability.
- **No third-party Go dependencies**: Keep `go.mod` strictly Go standard library only.

## Verification Commands

```bash
go vet ./...
go test -race -p 1 ./...
go build -o pando ./cmd/pando
```

## Working Rules & Hygiene

- **TDD**: Write a failing test, fix, verify `go test -race -p 1 ./...` green, then commit.
- **Zero private leaks**: Never commit home paths, private firewall terms, hostnames, Tailscale IPs, or personal identifiers.
- **Midnight-UTC commits**: Set `GIT_AUTHOR_DATE` and `GIT_COMMITTER_DATE` to `YYYY-MM-01T00:00:00Z`. No AI attribution trailers.
- **Default branch**: `master`.
