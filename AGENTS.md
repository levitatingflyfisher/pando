# AGENTS.md

Architectural guide for contributors and AI agents working in `pando`. Read [README.md](README.md) for quickstart and command examples. Authority order: **reality > tests > code > comments > prose.**

## Philosophy & Canonical Architecture

**Memory must stay reversible, auditable, and dependency-free.** Every compressed summary in Pando unfolds back to exact verbatim text stored in plain, human-readable JSONL files that survive any binary or tool change. Keeping `go.mod` strictly Go standard library means `pando` builds offline in seconds and carries zero supply-chain bloat.

| Concern | Canonical Architecture | Location |
|---|---|---|
| **Reversible Memory writer** | Single canonical Go writer over plain-text append-only JSONL (`main/YYYY-MM-DD.jsonl` verbatim logs + `tree/YYYY-MM-DD.jsonl` power-of-two summary trees), synced at 0 drift with `openDaisugi/clients/go/pando/` | `internal/pando/` |
| **Concurrency & durability** | `flock`-backed `WriterLease` (`move_proc.go`) for live writer coordination + concurrent-safe `CommitJob` (`build.go`) so tending never blocks or drops live appends | `internal/pando/move_proc.go`, `internal/pando/build.go` |
| **Machine interface & offline fallback** | Structured `--json` RPC output across CLI commands + instant offline extractive fallback (`--profile extractive`) requiring zero remote LLM | `internal/pando/cli.go`, `cmd/pando/` |
| **Willow shared CRDT rooms** | Pure-stdlib BFT hash-graph CRDT (`before(u)` quarantine, `--git`/`--http`/`--ssh`/`--dir` sync) with Meadowcap capabilities, path-prefix LWW pruning, causal-key E2EE, and 4 MiB opaque relay framing (`WLF1`) | `internal/willow/` |
| **Connectors, data home & UI** | Lossless Obsidian Markdown sync, portable JSONL/MCP bridges, `DH-R-1` data-home resolution honoring `XDG_DATA_HOME`, and zero-CDN embedded graph UI (`pando ui`) | `internal/connectors/`, `internal/wardenhome/`, `web/graph/` |

## Non-Negotiables

- **Plain-text JSONL stays canonical.** Keep `main/*.jsonl` and `tree/*.jsonl` human-readable and `grep`/`git` friendly.
- **Zero third-party Go dependencies.** Standard library only (`go.mod` contains no `require` blocks).
- **Spec-level behavior in pure Go.** Match documented contract behavior cleanly using `flock`-backed `WriterLease` coordination.
- **0 drift with `openDaisugi/clients/go/pando/`.** Sync `internal/pando/` changes across both repos.

## Verification Commands

```bash
go vet ./...
go test -race -p 1 ./...
go build -o pando ./cmd/pando
```

## Hygiene

- **TDD:** failing test first, fix, `go test -race -p 1 ./...` green, then commit.
- **Zero private leaks:** never commit home paths, private firewall terms, hostnames, Tailscale IPs, or personal identifiers.
- **Commits:** `master` branch, midnight-UTC (`YYYY-MM-01T00:00:00Z`), zero AI attribution lines, zero Unicode em-dashes.
