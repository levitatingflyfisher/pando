package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/levitatingflyfisher/pando/internal/connectors"
	"github.com/levitatingflyfisher/pando/internal/pando"
	"github.com/levitatingflyfisher/pando/web"
)

const standaloneUsage = `Usage: pando [OPTIONS] COMMAND [ARGS]...

  Pando: standalone reversible memory engine + Willow shared CRDT rooms.
  An append-only verbatim log, a hierarchical binary summary tree, a bounded
  view on disk, and pure-Go Willow BFT hash-graph rooms for multi-human and
  multi-model sync.

Global Options:
  --store NAME       Store name (default: work).
  --data-dir DIR     Root data directory holding pando/<store> and rooms/.
  --branch NAME      Target a branch inside the store.
  --json             Emit structured JSON output where supported.
  -h, --help         Show this help and exit.

Primary Commands:
  import             Import chats, pieces, or an Obsidian vault
                     (--from claude|codex|web|obsidian --vault DIR | --pieces FILE).
  tend               Build pending summary nodes [--workers N] [--mode chat|corpus]
                     [--trial-stratified N] [--profile MODEL|extractive] [--max N].
  search QUERY       Search summaries and verbatim messages (alias: recall) [-k N].
  expand ID [N]      Unfold a node (ID N or ID+N) down to verbatim text (alias: zoom).
  mcp                Run read-only stdio MCP server (alias: serve).
  willow             Shared Willow BFT CRDT rooms & 4-tool MCP server:
                       pando willow init|post|sync|serve|view|show|status|log|invite|join|mcp
  graph-export       Export the full memory graph as JSON (--out graph.json).
  sync obsidian      Bidirectional Obsidian vault sync:
                       pando sync obsidian export --vault DIR
                       pando sync obsidian import --vault DIR
                       pando sync obsidian both   --vault DIR
  sync jsonl         Portable JSONL interchange (Mem0/Graphiti/Zep/SQLite):
                       pando sync jsonl push --file FILE
                       pando sync jsonl pull --file FILE
  ui                 Launch interactive Obsidian-style visual memory graph UI
                     [--addr 127.0.0.1:8787] [--graph FILE].

Store & Branch Commands:
  stores, status, log, view, date, append, pending, branches, branch, close,
  flatten, context, hook, follow, profile, usage
`

type appIO struct {
	Stdin  io.Reader
	Out    io.Writer
	Err    io.Writer
	Getenv func(string) string
	Home   string
}

func defaultDataHome(getenv func(string) string, home string) string {
	if v := strings.TrimSpace(getenv("PANDO_HOME")); v != "" {
		return v
	}
	if xdg := strings.TrimSpace(getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "pando")
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".pando")
}

func main() {
	home, _ := os.UserHomeDir()
	ioEnv := appIO{
		Stdin:  os.Stdin,
		Out:    os.Stdout,
		Err:    os.Stderr,
		Getenv: os.Getenv,
		Home:   home,
	}
	os.Exit(runCLI(os.Args[1:], ioEnv))
}

func runCLI(args []string, ioEnv appIO) int {
	if ioEnv.Getenv == nil {
		ioEnv.Getenv = os.Getenv
	}
	if len(args) == 0 || (len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help")) {
		fmt.Fprint(ioEnv.Out, standaloneUsage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}

	// Find first non-flag command word to inspect standalone extensions while
	// keeping global flags like --store and --data-dir anywhere in argv.
	cmdIdx, cmd := findCommand(args)
	switch cmd {
	case "willow":
		return cmdWillow(args[:cmdIdx], args[cmdIdx+1:], ioEnv)
	case "graph-export":
		return cmdGraphExport(removeAt(args, cmdIdx), ioEnv)
	case "sync":
		return cmdSync(removeAt(args, cmdIdx), ioEnv)
	case "ui":
		return cmdUI(removeAt(args, cmdIdx), ioEnv)
	case "import":
		if hasObsidianFrom(args) {
			return cmdImportObsidian(removeAt(args, cmdIdx), ioEnv)
		}
	case "search":
		args = replaceAt(args, cmdIdx, "recall")
	case "mcp":
		args = replaceAt(args, cmdIdx, "serve")
	case "expand":
		args = rewriteExpand(args, cmdIdx)
	}

	env := pando.CLIEnv{
		Stdin:         ioEnv.Stdin,
		Out:           ioEnv.Out,
		Err:           ioEnv.Err,
		DataHome:      defaultDataHome(ioEnv.Getenv, ioEnv.Home),
		Home:          ioEnv.Home,
		Getenv:        ioEnv.Getenv,
		NewSummarizer: newStandaloneSummarizer(ioEnv.Getenv),
	}
	return pando.Run(args, env)
}

func findCommand(args []string) (int, string) {
	valueFlags := map[string]bool{
		"--store": true, "--data-dir": true, "--branch": true, "--day": true,
		"--kind": true, "--profile": true, "--from": true, "--since": true,
		"--dir": true, "--web": true, "--pieces": true, "--propose": true,
		"--accept": true, "--folder": true, "--session": true, "--map": true,
		"--offset": true, "--size": true, "-k": true, "--max": true,
		"--trial": true, "--trial-stratified": true, "--report": true,
		"--pairs": true, "--redo-level": true, "--workers": true, "--mode": true,
		"--interval": true, "--vault": true, "--out": true, "--addr": true,
		"--graph": true, "--file": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if valueFlags[a] {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return i, a
	}
	return -1, ""
}

func hasObsidianFrom(args []string) bool {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--from" && strings.EqualFold(args[i+1], "obsidian") {
			return true
		}
	}
	return false
}

func removeAt(args []string, idx int) []string {
	out := make([]string, 0, len(args)-1)
	out = append(out, args[:idx]...)
	out = append(out, args[idx+1:]...)
	return out
}

func replaceAt(args []string, idx int, val string) []string {
	out := append([]string(nil), args...)
	out[idx] = val
	return out
}

// rewriteExpand translates `expand ID+N` or `expand ID N` to `zoom ID N`.
func rewriteExpand(args []string, cmdIdx int) []string {
	out := make([]string, 0, len(args)+1)
	for i := 0; i < len(args); i++ {
		if i == cmdIdx {
			out = append(out, "zoom")
			continue
		}
		// Support `pando expand 0+4` shorthand in addition to `pando expand 0 4`.
		if i > cmdIdx && !strings.HasPrefix(args[i], "-") && strings.Contains(args[i], "+") {
			if left, right, ok := strings.Cut(args[i], "+"); ok && left != "" && right != "" {
				out = append(out, left, right)
				continue
			}
		}
		out = append(out, args[i])
	}
	return out
}

type extFlags struct {
	store   string
	dataDir string
	vault   string
	outPath string
	file    string
	addr    string
	graph   string
	asJSON  bool
	words   []string
}

func parseExtFlags(args []string) (extFlags, error) {
	f := extFlags{store: pando.DefaultStore, addr: "127.0.0.1:8787"}
	for i := 0; i < len(args); i++ {
		a := args[i]
		need := func(dst *string) error {
			if i+1 >= len(args) {
				return fmt.Errorf("%s needs a value", a)
			}
			i++
			*dst = args[i]
			return nil
		}
		var err error
		switch a {
		case "--store":
			err = need(&f.store)
		case "--data-dir":
			err = need(&f.dataDir)
		case "--vault":
			err = need(&f.vault)
		case "--out":
			err = need(&f.outPath)
		case "--file":
			err = need(&f.file)
		case "--addr":
			err = need(&f.addr)
		case "--graph":
			err = need(&f.graph)
		case "--from":
			var ignored string
			err = need(&ignored)
		case "--json":
			f.asJSON = true
		default:
			if strings.HasPrefix(a, "-") {
				return f, fmt.Errorf("unknown option %s", a)
			}
			f.words = append(f.words, a)
		}
		if err != nil {
			return f, err
		}
	}
	return f, nil
}

func resolveStore(f extFlags, ioEnv appIO) (string, error) {
	data := f.dataDir
	if data == "" {
		data = defaultDataHome(ioEnv.Getenv, ioEnv.Home)
	}
	return pando.StoreDir(data, f.store)
}

func cmdGraphExport(args []string, ioEnv appIO) int {
	f, err := parseExtFlags(args)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 2
	}
	dir, err := resolveStore(f, ioEnv)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 2
	}
	opts := pando.GraphExportOpts{StoreName: f.store, VaultDir: f.vault}
	if f.outPath == "" || f.outPath == "-" {
		g, err := pando.ExportGraph(dir, opts)
		if err != nil {
			fmt.Fprintln(ioEnv.Err, err)
			return 1
		}
		b, _ := json.MarshalIndent(g, "", "  ")
		fmt.Fprintln(ioEnv.Out, string(b))
		return 0
	}
	g, err := pando.WriteGraphJSON(dir, f.outPath, opts)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 1
	}
	if f.asJSON {
		b, _ := json.Marshal(g.Stats)
		fmt.Fprintln(ioEnv.Out, string(b))
		return 0
	}
	fmt.Fprintf(ioEnv.Out, "exported graph to %s (%d nodes, %d edges: %d branches, %d summaries, %d leaves, %d obsidian notes, %d entities)\n",
		f.outPath, len(g.Nodes), len(g.Edges), g.Stats.Branches, g.Stats.SummaryNodes, g.Stats.VerbatimLeafs, g.Stats.ObsidianNotes, g.Stats.Entities)
	return 0
}

func cmdImportObsidian(args []string, ioEnv appIO) int {
	f, err := parseExtFlags(args)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 2
	}
	if f.vault == "" {
		fmt.Fprintln(ioEnv.Err, "import --from obsidian requires --vault DIR")
		return 2
	}
	dir, err := resolveStore(f, ioEnv)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 2
	}
	rep, err := connectors.ImportFromVault(f.vault, dir)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 1
	}
	if f.asJSON {
		b, _ := json.Marshal(rep)
		fmt.Fprintln(ioEnv.Out, string(b))
		return 0
	}
	fmt.Fprintf(ioEnv.Out, "obsidian import: scanned %d, imported %d, skipped %d (links: %d, tags: %d)\n",
		rep.Scanned, rep.Imported, rep.Skipped, rep.Links, rep.Tags)
	return 0
}

func cmdSync(args []string, ioEnv appIO) int {
	f, err := parseExtFlags(args)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 2
	}
	if len(f.words) == 0 {
		fmt.Fprintln(ioEnv.Err, "usage: pando sync <obsidian|jsonl> <export|import|both|push|pull> [--vault DIR | --file FILE]")
		return 2
	}
	target := strings.ToLower(f.words[0])
	action := ""
	if len(f.words) >= 2 {
		action = strings.ToLower(f.words[1])
	}
	dir, err := resolveStore(f, ioEnv)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 2
	}

	switch target {
	case "obsidian":
		if f.vault == "" {
			fmt.Fprintln(ioEnv.Err, "pando sync obsidian requires --vault DIR")
			return 2
		}
		if action == "" {
			action = "both"
		}
		switch action {
		case "export":
			rep, err := connectors.ExportToVault(dir, f.vault)
			if err != nil {
				fmt.Fprintln(ioEnv.Err, err)
				return 1
			}
			if f.asJSON {
				b, _ := json.Marshal(rep)
				fmt.Fprintln(ioEnv.Out, string(b))
				return 0
			}
			fmt.Fprintf(ioEnv.Out, "obsidian export -> %s: %d branches, %d summaries, %d leaves, %d entities (Index.md written)\n",
				rep.VaultDir, rep.Branches, rep.SummaryNodes, rep.LeafNotes, rep.Entities)
			return 0
		case "import":
			rep, err := connectors.ImportFromVault(f.vault, dir)
			if err != nil {
				fmt.Fprintln(ioEnv.Err, err)
				return 1
			}
			if f.asJSON {
				b, _ := json.Marshal(rep)
				fmt.Fprintln(ioEnv.Out, string(b))
				return 0
			}
			fmt.Fprintf(ioEnv.Out, "obsidian import <- %s: scanned %d, imported %d, skipped %d (links: %d, tags: %d)\n",
				rep.VaultDir, rep.Scanned, rep.Imported, rep.Skipped, rep.Links, rep.Tags)
			return 0
		case "both":
			imp, err := connectors.ImportFromVault(f.vault, dir)
			if err != nil {
				fmt.Fprintln(ioEnv.Err, err)
				return 1
			}
			exp, err := connectors.ExportToVault(dir, f.vault)
			if err != nil {
				fmt.Fprintln(ioEnv.Err, err)
				return 1
			}
			if f.asJSON {
				b, _ := json.Marshal(map[string]any{"import": imp, "export": exp})
				fmt.Fprintln(ioEnv.Out, string(b))
				return 0
			}
			fmt.Fprintf(ioEnv.Out, "obsidian sync (%s): imported %d (skipped %d), exported %d summaries + %d leaves + %d entities\n",
				f.vault, imp.Imported, imp.Skipped, exp.SummaryNodes, exp.LeafNotes, exp.Entities)
			return 0
		default:
			fmt.Fprintf(ioEnv.Err, "unknown obsidian sync action %q: use export, import, or both\n", action)
			return 2
		}
	case "jsonl":
		if f.file == "" {
			fmt.Fprintln(ioEnv.Err, "pando sync jsonl requires --file PATH")
			return 2
		}
		conn := &connectors.JSONLMemoryConnector{Path: f.file}
		ctx := context.Background()
		switch action {
		case "push", "export":
			rep, err := connectors.BridgePushFromStore(ctx, dir, conn)
			if err != nil {
				fmt.Fprintln(ioEnv.Err, err)
				return 1
			}
			if f.asJSON {
				b, _ := json.Marshal(rep)
				fmt.Fprintln(ioEnv.Out, string(b))
				return 0
			}
			fmt.Fprintf(ioEnv.Out, "jsonl push -> %s: pushed %d, skipped %d\n", f.file, rep.Pushed, rep.Skipped)
			return 0
		case "pull", "import":
			rep, err := connectors.BridgePullToStore(ctx, conn, dir, time.Time{})
			if err != nil {
				fmt.Fprintln(ioEnv.Err, err)
				return 1
			}
			if f.asJSON {
				b, _ := json.Marshal(rep)
				fmt.Fprintln(ioEnv.Out, string(b))
				return 0
			}
			fmt.Fprintf(ioEnv.Out, "jsonl pull <- %s: pulled %d, skipped %d\n", f.file, rep.Pulled, rep.Skipped)
			return 0
		default:
			fmt.Fprintf(ioEnv.Err, "unknown jsonl sync action %q: use push or pull\n", action)
			return 2
		}
	default:
		fmt.Fprintf(ioEnv.Err, "unknown sync connector %q: use obsidian or jsonl\n", target)
		return 2
	}
}

func newUIHandler(storeDir, storeName, graphFile string) (http.Handler, error) {
	sub, err := fs.Sub(web.GraphFS, "graph")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/graph.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if graphFile != "" {
			raw, err := os.ReadFile(graphFile)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(raw)
			return
		}
		if storeDir != "" {
			if _, err := os.Stat(storeDir); err == nil {
				g, err := pando.ExportGraph(storeDir, pando.GraphExportOpts{StoreName: storeName})
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				_ = json.NewEncoder(w).Encode(g)
				return
			}
		}
		raw, err := fs.ReadFile(sub, "graph.json")
		if err != nil {
			http.Error(w, "no store or graph.json available", http.StatusNotFound)
			return
		}
		_, _ = w.Write(raw)
	})
	mux.Handle("/", http.FileServer(http.FS(sub)))
	return mux, nil
}

func cmdUI(args []string, ioEnv appIO) int {
	f, err := parseExtFlags(args)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 2
	}
	dir, err := resolveStore(f, ioEnv)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 2
	}
	handler, err := newUIHandler(dir, f.store, f.graph)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 1
	}
	ln, err := net.Listen("tcp", f.addr)
	if err != nil {
		fmt.Fprintln(ioEnv.Err, err)
		return 1
	}
	fmt.Fprintf(ioEnv.Out, "pando ui listening at http://%s/\n", ln.Addr().String())
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		fmt.Fprintln(ioEnv.Err, err)
		return 1
	}
	return 0
}
