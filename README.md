# Pando

Pando ships two local-first tools in one standalone Go binary with zero third-party dependencies:

1. **Pando Reversible Memory:** An append-only verbatim log paired with a hierarchical binary summary tree and logarithmic zoom (`expand` / `zoom`), so any compressed memory can always be unfolded back to its exact source.
2. **Willow Shared Team Rooms:** Pure-Go BFT hash-graph CRDT rooms (`pando willow`) for multi-human and multi-model collaboration over Git, HTTP, SSH, or shared folders, complete with a 4-tool stdio MCP server.

## Install and Build

Pando uses only the Go standard library and builds offline in about two seconds:

```sh
# Install directly
go install github.com/levitatingflyfisher/pando/cmd/pando@latest

# Or build from source
go build -o pando ./cmd/pando
go test -race -p 1 ./...
```

## Quickstart: Pando Reversible Memory

```sh
# Append notes or import transcripts / Obsidian vaults
pando append "Selected append-only JSONL storage with SQLite-free reads."
pando import --from claude --dir ./exports
pando import --from obsidian --vault ~/vault

# Build summary nodes (any OpenAI-compatible API, or offline --profile extractive)
export PANDO_API_BASE="http://127.0.0.1:11434/v1"
export PANDO_MODEL="your-model-name"
pando tend --workers 4 --mode chat

# Search summaries and unfold verbatim source text
pando search "append-only JSONL" -k 8
pando expand 0+4
pando expand 0 1

# Run the read-only Pando MCP server (zoom, date, recall, view)
pando mcp --store work

# Bidirectional Obsidian vault sync and portable JSONL interchange
pando sync obsidian both --vault ~/obsidian-pando
pando sync jsonl push --file memories.jsonl

# Launch the embedded interactive visual memory graph UI
pando ui --addr 127.0.0.1:8787
```

## Quickstart: Willow Shared Rooms + MCP

Willow stores each room under `<data_home>/rooms/<room>/` (`room.json`, `events/<id>.json`, `summaries/<id>.json`) using canonical SHA-256 content addressing. Every sync transport converges to the same digest regardless of message arrival order, and tampered files are rejected on load.

```sh
# Create a local room and post an event
pando willow init team-sync
pando willow post team-sync "Drafted the API schema for v2." --author alice

# Sync over Git (supports dedicated orphan branches with zero leakage from main)
pando willow sync team-sync --git git@github.com:your-org/team-rooms.git --branch willow

# Generate a one-line invite URI for teammates or models
pando willow invite team-sync

# On another machine: join, save the default remote, and pull immediately
pando willow join "willow://git/team-sync?target=git%40github.com%3Ayour-org%2Fteam-rooms.git&branch=willow"

# Inspect bounded room context (<= 32 KiB) or fetch full verbatim event/blob text
pando willow view team-sync
pando willow show team-sync <event-id-prefix>
pando willow status team-sync

# Optional: run a self-hosted HTTP delta relay (/manifest + /sync)
pando willow serve team-sync --bind 127.0.0.1:8097 --token secret-token
pando willow sync team-sync --http http://127.0.0.1:8097 --token secret-token

# Run the 4-tool stdio MCP server (willow_view, willow_post, willow_show, willow_sync)
pando willow mcp --room team-sync
```

## Core Architecture

- **Reversible Memory (`internal/pando`):** Append-only daily JSONL logs (`main/YYYY-MM-DD.jsonl`), hierarchical power-of-two summary trees (`tree/YYYY-MM-DD.jsonl`), `mode: chat` and `mode: corpus` prompt modes, flat branches with parallel `--workers N` tending, rule-generated metadata headers, and zero-model 4096-dim BLAKE2b lexical recall.
- **Willow Hash-Graph CRDT (`internal/willow`):** Content-addressed causal DAG with `before(u)` quarantine, mandatory 1-240 character single-line summaries (auto-derived for human posts), automatic blob compaction above 1 KiB with verbatim `pando willow show` retrieval, and four transports (`--git`, `--http`, `--ssh`, `--dir`).
- **Connectors & Embedded UI (`internal/connectors`, `web/graph`):** Lossless Obsidian Markdown sync with YAML frontmatter and `[[wikilinks]]`, portable JSONL and MCP memory bridges, and a zero-CDN Vanilla JS force-directed memory graph UI embedded in the binary.

## Lineage and Credit

Pando's reversible summary tree follows the OptMem, OptChat, and UniiChat lineage originated by Victor Taelin: a lossless append-only transcript paired with a power-of-two binary summary tree and logarithmic zoom.

## License

MIT License. See [LICENSE](LICENSE).
