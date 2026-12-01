package main

import (
	"context"
	"errors"
	"fmt"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/levitatingflyfisher/pando/internal/willow"
)

const willowUsage = `Usage: pando willow [OPTIONS] COMMAND [ARGS]...

  Willow BFT hash-graph CRDT rooms for multi-human and multi-model sync.

Commands:
  init    Create a local Willow CRDT room directory (idempotent).
  post    Append an immutable content-addressed event to a Willow room.
  sync    Sync a Willow room over Git, SSH, a shared directory, or HTTP.
  serve   Run a zero-dependency in-memory persistent HTTP JSON relay for one Willow room.
  view    Render a bounded room view (default <= 32 KiB) for humans or models.
  show    Print the complete verbatim text (or full JSON) of any room event/blob.
  status  Show Willow room digest, heads, event counts, and rejections.
  log     Print room events in deterministic causal order.
  invite  Build a copy-pasteable willow:// invite URI and 1-line join command.
  join    Join a Willow room from an invite URI, save its default remote, and sync.
  mcp     Run a stdio JSON-RPC 2.0 MCP server exposing 4 Willow room tools.
`

const willowInitUsage = `Usage: pando willow init [OPTIONS] NAME

  Create a local Willow CRDT room directory (idempotent).

Options:
  --root PATH   Rooms directory. Default: <data_home>/rooms.
  --json        Machine-readable JSON output.
  -h, --help    Show this message and exit.
`

const willowPostUsage = `Usage: pando willow post [OPTIONS] NAME TEXT

  Append an immutable content-addressed event to a Willow room.

Options:
  --author ID        Author identifier (human or bot id; defaults to $USER).
  --summary TEXT     One-line summary (1-240 chars). Auto-derived for human posts if omitted; required for bot_reply and system posts (or inline via <summary>...</summary>).
  --kind KIND        Event kind: human | bot_reply | system | lease.
  --reply-to ID      Parent event_id this message replies to (checked in before(u)).
  --model ID         Optional model identifier for bot replies.
  --root PATH        Rooms directory. Default: <data_home>/rooms.
  --json             Machine-readable JSON output.
  -h, --help         Show this message and exit.
`

const willowSyncUsage = `Usage: pando willow sync [OPTIONS] NAME

  Sync a Willow room over Git, SSH, a shared directory, or HTTP.

Options:
  --git REMOTE            Sync via a Git remote URL or bare repo path.
  --ssh TARGET            Sync via SSH rsync target ([user@]host:/remote/path).
  --dir PATH              Sync via a shared local or mounted directory.
  --http URL              Sync via a self-hosted HTTP relay URL.
  --branch NAME           Git branch name for --git sync (default: main).
  --auth-token, --token   Optional Bearer auth secret for --http sync.
  --save / --no-save      Save the explicit transport as this room's default remote (default: --save).
  --root PATH             Rooms directory. Default: <data_home>/rooms.
  --json                  Machine-readable JSON output.
  -h, --help              Show this message and exit.
`

const willowServeUsage = `Usage: pando willow serve [OPTIONS] NAME

  Run a zero-dependency in-memory persistent HTTP JSON relay for one Willow room.

Options:
  --bind ADDR             Bind address as host:port (default: 127.0.0.1:8097).
  --auth-token, --token   Optional Bearer auth secret required on /manifest, /sync, /status, /view, and /events.
  --root PATH             Rooms directory. Default: <data_home>/rooms.
  -h, --help              Show this message and exit.
`

const willowViewUsage = `Usage: pando willow view [OPTIONS] NAME

  Render a bounded room view (default <= 32 KiB) for humans or models.

Options:
  --format FMT       Output format: md | json (default: md).
  --max-bytes INT    Strict UTF-8 byte ceiling for rendered view (default: 32768).
  --root PATH        Rooms directory. Default: <data_home>/rooms.
  --json             Alias for --format json.
  -h, --help         Show this message and exit.
`

const willowShowUsage = `Usage: pando willow show [OPTIONS] NAME EVENT_ID

  Print the complete verbatim text (or full JSON) of any room event/blob.

Options:
  --root PATH   Rooms directory. Default: <data_home>/rooms.
  --json        Print complete event JSON record.
  -h, --help    Show this message and exit.
`

const willowStatusUsage = `Usage: pando willow status [OPTIONS] NAME

  Show Willow room digest, heads, event counts, and rejections.

Options:
  --root PATH   Rooms directory. Default: <data_home>/rooms.
  --json        Machine-readable JSON output.
  -h, --help    Show this message and exit.
`

const willowLogUsage = `Usage: pando willow log [OPTIONS] NAME

  Print room events in deterministic causal order.

Options:
  --limit INT   Show the newest N causal events (0 for all, default: 20).
  --root PATH   Rooms directory. Default: <data_home>/rooms.
  --json        Machine-readable JSON output.
  -h, --help    Show this message and exit.
`

const willowInviteUsage = `Usage: pando willow invite [OPTIONS] NAME

  Build a copy-pasteable willow:// invite URI and 1-line join command.

Options:
  --git REMOTE            Git remote URL or bare repo path.
  --ssh TARGET            SSH rsync target ([user@]host:/remote/path).
  --dir PATH              Shared local or mounted directory.
  --http URL              Self-hosted HTTP relay URL.
  --branch NAME           Git branch name for --git invite (default: main).
  --auth-token, --token   Optional Bearer auth secret for --http invite.
  --root PATH             Rooms directory. Default: <data_home>/rooms.
  --json                  Machine-readable JSON output.
  -h, --help              Show this message and exit.
`

const willowJoinUsage = `Usage: pando willow join [OPTIONS] URI

  Join a Willow room from an invite URI, save its default remote, and sync.

Options:
  --root PATH   Rooms directory. Default: <data_home>/rooms.
  --json        Machine-readable JSON output.
  -h, --help    Show this message and exit.
`

const willowMCPUsage = `Usage: pando willow mcp [OPTIONS]

  Run a stdio JSON-RPC 2.0 MCP server exposing 4 Willow room tools.

Options:
  --room NAME   Optional default room name so MCP tool calls can omit 'room'.
  --root PATH   Rooms directory. Default: <data_home>/rooms.
  -h, --help    Show this message and exit.
`

type willowOptSpec struct {
	names []string
	value bool
	neg   string
}

type willowParsed struct {
	vals  map[string]string
	flags map[string]bool
	args  []string
	help  bool
}

func (p *willowParsed) has(k string) bool     { _, ok := p.vals[k]; return ok }
func (p *willowParsed) flagSet(k string) bool { _, ok := p.flags[k]; return ok }
func (p *willowParsed) flag(k string) bool    { return p.flags[k] }
func (p *willowParsed) str(k, def string) string {
	if v, ok := p.vals[k]; ok {
		return v
	}
	return def
}

func parseWillowArgs(args []string, specs []willowOptSpec, maxPositional int) (*willowParsed, error) {
	byName := make(map[string]willowOptSpec, len(specs)*2)
	byNeg := make(map[string]string, len(specs))
	for _, s := range specs {
		for _, n := range s.names {
			byName[n] = s
		}
		if s.neg != "" && len(s.names) > 0 {
			byNeg[s.neg] = s.names[0]
		}
	}
	p := &willowParsed{
		vals:  make(map[string]string),
		flags: make(map[string]bool),
	}
	literalOnly := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if literalOnly {
			p.args = append(p.args, a)
			continue
		}
		if a == "--" {
			literalOnly = true
			continue
		}
		if a == "-h" || a == "--help" {
			p.help = true
			return p, nil
		}
		if canon, ok := byNeg[a]; ok {
			p.flags[canon] = false
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			name, inlineVal, hasEq := strings.Cut(a, "=")
			spec, ok := byName[name]
			if !ok {
				return nil, fmt.Errorf("No such option: %s", name)
			}
			canon := spec.names[0]
			if spec.value {
				if hasEq {
					p.vals[canon] = inlineVal
				} else {
					if i+1 >= len(args) {
						return nil, fmt.Errorf("Option '%s' requires an argument.", name)
					}
					i++
					p.vals[canon] = args[i]
				}
			} else {
				if hasEq {
					return nil, fmt.Errorf("Option '%s' does not take a value.", name)
				}
				p.flags[canon] = true
			}
			continue
		}
		p.args = append(p.args, a)
	}
	if maxPositional >= 0 && len(p.args) > maxPositional {
		return nil, fmt.Errorf("Got unexpected extra argument (%s)", p.args[maxPositional])
	}
	return p, nil
}

func hasWillowHelpFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

type willowCLI struct {
	ioEnv      appIO
	globalRoot string
	globalJSON bool
}

func (w *willowCLI) root(flagRoot string) string {
	if flagRoot != "" {
		return flagRoot
	}
	return w.globalRoot
}

func (w *willowCLI) usageErr(sub string, err error) int {
	fmt.Fprintf(w.ioEnv.Err, "Usage: pando %s [OPTIONS]\nTry 'pando %s --help' for help.\n\nError: %v\n", sub, sub, err)
	return 2
}

func (w *willowCLI) echoError(err error, jsonOutput bool) {
	var re *willow.RoomError
	if errors.As(err, &re) {
		if jsonOutput {
			raw, _ := willow.CanonicalJSON(re.ToErrorMap())
			fmt.Fprintf(w.ioEnv.Err, "%s\n", raw)
			return
		}
		fmt.Fprintf(w.ioEnv.Err, "error: %s\n", re.Msg)
		if re.Hint != "" {
			fmt.Fprintf(w.ioEnv.Err, "hint: %s\n", re.Hint)
		}
		return
	}
	if jsonOutput {
		raw, _ := willow.CanonicalJSON(map[string]any{"ok": false, "error": err.Error()})
		fmt.Fprintf(w.ioEnv.Err, "%s\n", raw)
		return
	}
	fmt.Fprintf(w.ioEnv.Err, "error: %v\n", err)
}

func cmdWillow(globalArgs, args []string, ioEnv appIO) int {
	w := &willowCLI{ioEnv: ioEnv}
	for i := 0; i < len(globalArgs); i++ {
		switch globalArgs[i] {
		case "--data-dir":
			if i+1 >= len(globalArgs) {
				fmt.Fprintln(ioEnv.Err, "--data-dir needs a value")
				return 2
			}
			i++
			w.globalRoot = filepath.Join(globalArgs[i], "rooms")
		case "--json":
			w.globalJSON = true
		case "--store", "--branch":
			if i+1 < len(globalArgs) {
				i++
			}
		}
	}

	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(ioEnv.Out, willowUsage)
		return 0
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "init":
		return w.cmdInit(rest)
	case "post":
		return w.cmdPost(rest)
	case "sync":
		return w.cmdSync(rest)
	case "serve":
		return w.cmdServe(rest)
	case "view":
		return w.cmdView(rest)
	case "show":
		return w.cmdShow(rest)
	case "status":
		return w.cmdStatus(rest)
	case "log":
		return w.cmdLog(rest)
	case "invite":
		return w.cmdInvite(rest)
	case "join":
		return w.cmdJoin(rest)
	case "mcp":
		return w.cmdMCP(rest)
	}
	fmt.Fprintf(ioEnv.Err, "Usage: pando willow [OPTIONS] COMMAND [ARGS]...\nTry 'pando willow --help' for help.\n\nError: No such command '%s'.\n", sub)
	return 2
}

func (w *willowCLI) cmdInit(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowInitUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--root"}, value: true},
		{names: []string{"--json"}},
	}, 1)
	if err != nil {
		return w.usageErr("willow init", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowInitUsage)
		return 0
	}
	if len(p.args) < 1 {
		return w.usageErr("willow init", errors.New("Missing argument 'NAME'."))
	}
	jsonOut := p.flag("--json") || w.globalJSON
	name := p.args[0]
	rdir, err := willow.InitRoom(name, w.root(p.str("--root", "")), nil, w.ioEnv.Getenv, w.ioEnv.Home)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	rm, err := willow.LoadRoom(rdir)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	pandoStatus := willow.DetectPandoStatus("", w.ioEnv.Getenv, w.ioEnv.Home)
	info := map[string]any{
		"room_id":        rm.RoomID,
		"path":           rdir,
		"digest":         rm.Digest(),
		"events":         len(rm.Delivered),
		"summaries":      len(rm.Summaries),
		"heads":          rm.Heads(),
		"pando_detected": pandoStatus.PandoDetected,
		"pando_stores":   pandoStatus.PandoStores,
	}
	if jsonOut {
		raw, _ := willow.CanonicalJSON(info)
		fmt.Fprintf(w.ioEnv.Out, "%s\n", raw)
		return 0
	}
	fmt.Fprintf(w.ioEnv.Out, "room: %s\n", rm.RoomID)
	fmt.Fprintf(w.ioEnv.Out, "path: %s\n", rdir)
	fmt.Fprintf(w.ioEnv.Out, "digest: %s\n", info["digest"])
	return 0
}

func (w *willowCLI) cmdPost(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowPostUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--author"}, value: true},
		{names: []string{"--summary"}, value: true},
		{names: []string{"--kind"}, value: true},
		{names: []string{"--reply-to"}, value: true},
		{names: []string{"--model"}, value: true},
		{names: []string{"--root"}, value: true},
		{names: []string{"--json"}},
	}, 2)
	if err != nil {
		return w.usageErr("willow post", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowPostUsage)
		return 0
	}
	if len(p.args) < 1 {
		return w.usageErr("willow post", errors.New("Missing argument 'NAME'."))
	}
	if len(p.args) < 2 {
		return w.usageErr("willow post", errors.New("Missing argument 'TEXT'."))
	}
	author := p.str("--author", "")
	if !p.has("--author") {
		author = strings.TrimSpace(w.ioEnv.Getenv("USER"))
		if author == "" {
			author = "user"
		}
	}
	jsonOut := p.flag("--json") || w.globalJSON
	name, text := p.args[0], p.args[1]
	rdir, err := willow.RoomDir(name, w.root(p.str("--root", "")), w.ioEnv.Getenv, w.ioEnv.Home)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	ev, err := willow.PostEvent(rdir, willow.PostEventOptions{
		Author:     author,
		Text:       text,
		Summary:    p.str("--summary", ""),
		HasSummary: p.has("--summary"),
		Kind:       p.str("--kind", "human"),
		ReplyTo:    p.str("--reply-to", ""),
		Model:      p.str("--model", ""),
	})
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	if jsonOut {
		raw, _ := willow.CanonicalJSON(ev.ToMap())
		fmt.Fprintf(w.ioEnv.Out, "%s\n", raw)
		return 0
	}
	fmt.Fprintf(w.ioEnv.Out, "%s  %s  %s\n", ev.EventID, ev.Author, ev.Kind)
	return 0
}

func (w *willowCLI) cmdSync(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowSyncUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--git"}, value: true},
		{names: []string{"--ssh"}, value: true},
		{names: []string{"--dir"}, value: true},
		{names: []string{"--http"}, value: true},
		{names: []string{"--branch"}, value: true},
		{names: []string{"--auth-token", "--token"}, value: true},
		{names: []string{"--save"}, neg: "--no-save"},
		{names: []string{"--root"}, value: true},
		{names: []string{"--json"}},
	}, 1)
	if err != nil {
		return w.usageErr("willow sync", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowSyncUsage)
		return 0
	}
	if len(p.args) < 1 {
		return w.usageErr("willow sync", errors.New("Missing argument 'NAME'."))
	}
	chosen := 0
	for _, k := range []string{"--git", "--ssh", "--dir", "--http"} {
		if p.has(k) {
			chosen++
		}
	}
	if chosen > 1 {
		fmt.Fprintln(w.ioEnv.Err, "error: pass at most one transport: --git, --ssh, --dir, or --http")
		return 2
	}

	jsonOut := p.flag("--json") || w.globalJSON
	saveRemote := true
	if p.flagSet("--save") {
		saveRemote = p.flag("--save")
	}
	authToken := p.str("--auth-token", "")
	hasAuthToken := p.has("--auth-token")

	name := p.args[0]
	rdir, err := willow.RoomDir(name, w.root(p.str("--root", "")), w.ioEnv.Getenv, w.ioEnv.Home)
	if err != nil {
		w.echoError(err, jsonOut)
		return 1
	}

	var res willow.SyncResult
	if chosen == 0 {
		saved, rerr := willow.ReadRoomRemote(rdir)
		if rerr != nil {
			w.echoError(rerr, jsonOut)
			return 1
		}
		if saved == nil {
			fmt.Fprintln(w.ioEnv.Err, "error: no saved remote in room.json; pass one of --git, --ssh, --dir, or --http")
			return 2
		}
		eff := *saved
		if hasAuthToken && eff.Transport == "http" {
			eff.AuthToken = authToken
		}
		res, err = willow.SyncWithRemote(rdir, eff, 15*time.Second)
	} else {
		switch {
		case p.has("--git"):
			gitRemote := p.str("--git", "")
			branch := p.str("--branch", "main")
			res, err = willow.SyncGit(rdir, gitRemote, branch, 4)
			if err == nil && saveRemote {
				_, err = willow.SaveRoomRemote(rdir, "git", gitRemote, branch, "")
			}
		case p.has("--ssh"):
			sshTarget := p.str("--ssh", "")
			res, err = willow.SyncSSH(rdir, sshTarget)
			if err == nil && saveRemote {
				_, err = willow.SaveRoomRemote(rdir, "ssh", sshTarget, "", "")
			}
		case p.has("--dir"):
			dirTarget := p.str("--dir", "")
			res, err = willow.SyncDir(rdir, dirTarget)
			if err == nil && saveRemote {
				_, err = willow.SaveRoomRemote(rdir, "dir", dirTarget, "", "")
			}
		case p.has("--http"):
			httpURL := p.str("--http", "")
			res, err = willow.SyncHTTP(rdir, httpURL, authToken, 15*time.Second)
			if err == nil && saveRemote {
				_, err = willow.SaveRoomRemote(rdir, "http", httpURL, "", authToken)
			}
		}
	}
	if err != nil {
		w.echoError(err, jsonOut)
		return 1
	}

	if jsonOut {
		raw, _ := willow.CanonicalJSON(res)
		fmt.Fprintf(w.ioEnv.Out, "%s\n", raw)
		return 0
	}
	shortDigest := res.Digest
	if len(shortDigest) > 16 {
		shortDigest = shortDigest[:16]
	}
	fmt.Fprintf(w.ioEnv.Out, "room: %s (%s) pulled=%de/%ds pushed=%de/%ds rejected=%de/%ds digest=%s\n",
		res.RoomID, res.Transport,
		res.PulledEvents, res.PulledSummaries,
		res.PushedEvents, res.PushedSummaries,
		res.RejectedEvents, res.RejectedSummaries,
		shortDigest)
	return 0
}

func (w *willowCLI) cmdServe(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowServeUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--bind"}, value: true},
		{names: []string{"--auth-token", "--token"}, value: true},
		{names: []string{"--root"}, value: true},
	}, 1)
	if err != nil {
		return w.usageErr("willow serve", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowServeUsage)
		return 0
	}
	if len(p.args) < 1 {
		return w.usageErr("willow serve", errors.New("Missing argument 'NAME'."))
	}
	name := p.args[0]
	rdir, err := willow.RoomDir(name, w.root(p.str("--root", "")), w.ioEnv.Getenv, w.ioEnv.Home)
	if err != nil {
		w.echoError(err, false)
		return 2
	}
	bind := p.str("--bind", willow.DefaultHTTPBind)
	token := p.str("--auth-token", "")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	err = willow.ServeHTTP(ctx, rdir, bind, token, func(roomID, addr string) {
		fmt.Fprintf(w.ioEnv.Out, "serving room %s on http://%s\n", roomID, addr)
	})
	if err != nil {
		w.echoError(err, false)
		return 2
	}
	return 0
}

func (w *willowCLI) cmdView(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowViewUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--format"}, value: true},
		{names: []string{"--max-bytes"}, value: true},
		{names: []string{"--root"}, value: true},
		{names: []string{"--json"}},
	}, 1)
	if err != nil {
		return w.usageErr("willow view", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowViewUsage)
		return 0
	}
	if len(p.args) < 1 {
		return w.usageErr("willow view", errors.New("Missing argument 'NAME'."))
	}
	selected := p.str("--format", "md")
	if p.flag("--json") || w.globalJSON {
		selected = "json"
	}
	if selected != "md" && selected != "json" {
		fmt.Fprintf(w.ioEnv.Err, "error: --format must be 'md' or 'json', got %q\n", selected)
		return 2
	}
	maxBytes := willow.DefaultMaxViewBytes
	if p.has("--max-bytes") {
		parsed, perr := strconv.Atoi(p.str("--max-bytes", ""))
		if perr != nil {
			fmt.Fprintf(w.ioEnv.Err, "error: invalid --max-bytes %q\n", p.str("--max-bytes", ""))
			return 2
		}
		maxBytes = parsed
	}
	rdir, err := willow.RoomDir(p.args[0], w.root(p.str("--root", "")), w.ioEnv.Getenv, w.ioEnv.Home)
	if err != nil {
		w.echoError(err, selected == "json")
		return 2
	}
	rm, err := willow.LoadRoom(rdir)
	if err != nil {
		w.echoError(err, selected == "json")
		return 2
	}
	if selected == "json" {
		view, verr := rm.RenderView(maxBytes)
		if verr != nil {
			w.echoError(verr, true)
			return 2
		}
		raw, _ := willow.CanonicalJSON(view)
		fmt.Fprint(w.ioEnv.Out, raw)
		return 0
	}
	md, verr := rm.RenderMarkdown(maxBytes)
	if verr != nil {
		w.echoError(verr, false)
		return 2
	}
	fmt.Fprint(w.ioEnv.Out, md)
	return 0
}

func (w *willowCLI) cmdShow(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowShowUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--root"}, value: true},
		{names: []string{"--json"}},
	}, 2)
	if err != nil {
		return w.usageErr("willow show", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowShowUsage)
		return 0
	}
	if len(p.args) < 1 {
		return w.usageErr("willow show", errors.New("Missing argument 'NAME'."))
	}
	if len(p.args) < 2 {
		return w.usageErr("willow show", errors.New("Missing argument 'EVENT_ID'."))
	}
	jsonOut := p.flag("--json") || w.globalJSON
	rdir, err := willow.RoomDir(p.args[0], w.root(p.str("--root", "")), w.ioEnv.Getenv, w.ioEnv.Home)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	rm, err := willow.LoadRoom(rdir)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	ev, err := rm.GetEvent(p.args[1])
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	if jsonOut {
		raw, _ := willow.CanonicalJSON(ev.ToMap())
		fmt.Fprintf(w.ioEnv.Out, "%s\n", raw)
		return 0
	}
	text := ""
	if t, ok := ev.Payload["text"]; ok && t != nil {
		text = fmt.Sprint(t)
	}
	if strings.HasSuffix(text, "\n") {
		fmt.Fprint(w.ioEnv.Out, text)
	} else {
		fmt.Fprintf(w.ioEnv.Out, "%s\n", text)
	}
	return 0
}

func (w *willowCLI) cmdStatus(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowStatusUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--root"}, value: true},
		{names: []string{"--json"}},
	}, 1)
	if err != nil {
		return w.usageErr("willow status", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowStatusUsage)
		return 0
	}
	if len(p.args) < 1 {
		return w.usageErr("willow status", errors.New("Missing argument 'NAME'."))
	}
	jsonOut := p.flag("--json") || w.globalJSON
	rdir, err := willow.RoomDir(p.args[0], w.root(p.str("--root", "")), w.ioEnv.Getenv, w.ioEnv.Home)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	rm, err := willow.LoadRoom(rdir)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	savedRemote, err := willow.ReadRoomRemote(rdir)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	pandoStatus := willow.DetectPandoStatus("", w.ioEnv.Getenv, w.ioEnv.Home)
	heads := rm.Heads()
	info := map[string]any{
		"room_id":        rm.RoomID,
		"path":           rdir,
		"digest":         rm.Digest(),
		"events":         len(rm.Delivered),
		"summaries":      len(rm.Summaries),
		"heads":          heads,
		"quarantined":    len(rm.Quarantine),
		"rejected":       len(rm.Rejected) + len(rm.RejectedSummaries),
		"pando_detected": pandoStatus.PandoDetected,
		"pando_stores":   pandoStatus.PandoStores,
	}
	if savedRemote != nil {
		safeRemote := map[string]any{
			"transport": savedRemote.Transport,
			"target":    savedRemote.Target,
		}
		if savedRemote.Branch != "" {
			safeRemote["branch"] = savedRemote.Branch
		}
		if savedRemote.AuthToken != "" {
			safeRemote["auth_token_configured"] = true
		}
		info["remote"] = safeRemote
	}
	if jsonOut {
		raw, _ := willow.CanonicalJSON(info)
		fmt.Fprintf(w.ioEnv.Out, "%s\n", raw)
		return 0
	}
	headsDisplay := "(none)"
	if len(heads) > 0 {
		headsDisplay = strings.Join(heads, ", ")
	}
	fmt.Fprintf(w.ioEnv.Out, "room: %s\n", rm.RoomID)
	fmt.Fprintf(w.ioEnv.Out, "path: %s\n", rdir)
	fmt.Fprintf(w.ioEnv.Out, "digest: %s\n", info["digest"])
	fmt.Fprintf(w.ioEnv.Out, "events: %d\n", len(rm.Delivered))
	fmt.Fprintf(w.ioEnv.Out, "summaries: %d\n", len(rm.Summaries))
	fmt.Fprintf(w.ioEnv.Out, "heads: %s\n", headsDisplay)
	fmt.Fprintf(w.ioEnv.Out, "quarantined: %d\n", len(rm.Quarantine))
	fmt.Fprintf(w.ioEnv.Out, "rejected: %d\n", len(rm.Rejected)+len(rm.RejectedSummaries))
	if savedRemote != nil {
		fmt.Fprintf(w.ioEnv.Out, "remote: %s %s\n", savedRemote.Transport, savedRemote.Target)
	}
	return 0
}

func (w *willowCLI) cmdLog(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowLogUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--limit"}, value: true},
		{names: []string{"--root"}, value: true},
		{names: []string{"--json"}},
	}, 1)
	if err != nil {
		return w.usageErr("willow log", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowLogUsage)
		return 0
	}
	if len(p.args) < 1 {
		return w.usageErr("willow log", errors.New("Missing argument 'NAME'."))
	}
	limit := 20
	if p.has("--limit") {
		parsed, perr := strconv.Atoi(p.str("--limit", ""))
		if perr != nil {
			fmt.Fprintf(w.ioEnv.Err, "error: invalid --limit %q\n", p.str("--limit", ""))
			return 2
		}
		limit = parsed
	}
	if limit < 0 {
		fmt.Fprintln(w.ioEnv.Err, "error: --limit must be >= 0")
		return 2
	}
	jsonOut := p.flag("--json") || w.globalJSON
	rdir, err := willow.RoomDir(p.args[0], w.root(p.str("--root", "")), w.ioEnv.Getenv, w.ioEnv.Home)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	rm, err := willow.LoadRoom(rdir)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	events := rm.OrderedEvents()
	if limit > 0 && len(events) > limit {
		events = events[len(events)-limit:]
	}
	if jsonOut {
		list := make([]map[string]any, 0, len(events))
		for _, ev := range events {
			list = append(list, ev.ToMap())
		}
		raw, _ := willow.CanonicalJSON(list)
		fmt.Fprintf(w.ioEnv.Out, "%s\n", raw)
		return 0
	}
	for _, ev := range events {
		rawText := ""
		if t, ok := ev.Payload["text"]; ok && t != nil {
			rawText = fmt.Sprint(t)
		}
		summary := ""
		if s, ok := ev.Payload["summary"]; ok && s != nil {
			summary = strings.TrimSpace(fmt.Sprint(s))
		}
		var display string
		if len(rawText) > willow.BlobInlineThresholdBytes && summary != "" {
			display = fmt.Sprintf("%s [blob: %d bytes]", summary, len(rawText))
		} else {
			normalized := strings.ReplaceAll(strings.ReplaceAll(rawText, "\r\n", "\n"), "\r", "\n")
			normalized = strings.TrimSuffix(normalized, "\n")
			display = strings.Join(strings.Split(normalized, "\n"), " ")
			if display == "" {
				display = summary
			}
		}
		var extra strings.Builder
		if m, ok := ev.Payload["model"]; ok && m != nil && fmt.Sprint(m) != "" {
			extra.WriteString(" model=")
			extra.WriteString(fmt.Sprint(m))
		}
		if rt, ok := ev.Payload["reply_to"]; ok && rt != nil && fmt.Sprint(rt) != "" {
			rs := fmt.Sprint(rt)
			if len(rs) > 8 {
				rs = rs[:8]
			}
			extra.WriteString(" reply_to=")
			extra.WriteString(rs)
		}
		shortID := ev.EventID
		if len(shortID) > 8 {
			shortID = shortID[:8]
		}
		fmt.Fprintf(w.ioEnv.Out, "%s  %s  %s%s  %s\n", shortID, ev.Author, ev.Kind, extra.String(), display)
	}
	return 0
}

func (w *willowCLI) cmdInvite(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowInviteUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--git"}, value: true},
		{names: []string{"--ssh"}, value: true},
		{names: []string{"--dir"}, value: true},
		{names: []string{"--http"}, value: true},
		{names: []string{"--branch"}, value: true},
		{names: []string{"--auth-token", "--token"}, value: true},
		{names: []string{"--root"}, value: true},
		{names: []string{"--json"}},
	}, 1)
	if err != nil {
		return w.usageErr("willow invite", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowInviteUsage)
		return 0
	}
	if len(p.args) < 1 {
		return w.usageErr("willow invite", errors.New("Missing argument 'NAME'."))
	}
	chosen := 0
	for _, k := range []string{"--git", "--ssh", "--dir", "--http"} {
		if p.has(k) {
			chosen++
		}
	}
	if chosen > 1 {
		fmt.Fprintln(w.ioEnv.Err, "error: pass at most one transport: --git, --ssh, --dir, or --http")
		return 2
	}

	jsonOut := p.flag("--json") || w.globalJSON
	rid, err := willow.ValidateRoomName(p.args[0])
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}

	var transport, target, effBranch, effToken string
	authToken := p.str("--auth-token", "")
	hasAuthToken := p.has("--auth-token")

	if chosen == 0 {
		rdir, rerr := willow.RoomDir(rid, w.root(p.str("--root", "")), w.ioEnv.Getenv, w.ioEnv.Home)
		if rerr != nil {
			w.echoError(rerr, jsonOut)
			return 2
		}
		saved, rerr := willow.ReadRoomRemote(rdir)
		if rerr != nil {
			w.echoError(rerr, jsonOut)
			return 2
		}
		if saved == nil {
			fmt.Fprintln(w.ioEnv.Err, "error: no saved remote in room.json; pass one of --git, --ssh, --dir, or --http")
			return 2
		}
		transport = saved.Transport
		target = saved.Target
		effBranch = saved.Branch
		if hasAuthToken {
			effToken = authToken
		} else {
			effToken = saved.AuthToken
		}
	} else {
		switch {
		case p.has("--git"):
			transport = "git"
			target = p.str("--git", "")
			effBranch = p.str("--branch", "main")
		case p.has("--ssh"):
			transport = "ssh"
			target = p.str("--ssh", "")
		case p.has("--dir"):
			transport = "dir"
			target = p.str("--dir", "")
		case p.has("--http"):
			transport = "http"
			target = p.str("--http", "")
			effToken = authToken
		}
	}

	uri, err := willow.BuildInviteURI(rid, transport, target, effBranch, effToken)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	command := fmt.Sprintf("pando willow join %q", uri)
	info := map[string]any{
		"room_id":   rid,
		"transport": transport,
		"target":    target,
		"uri":       uri,
		"command":   command,
	}
	if transport == "git" && effBranch != "" {
		info["branch"] = effBranch
	}
	if jsonOut {
		raw, _ := willow.CanonicalJSON(info)
		fmt.Fprintf(w.ioEnv.Out, "%s\n", raw)
		return 0
	}
	fmt.Fprintf(w.ioEnv.Out, "uri: %s\n", uri)
	fmt.Fprintf(w.ioEnv.Out, "join: %s\n", command)
	return 0
}

func (w *willowCLI) cmdJoin(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowJoinUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--root"}, value: true},
		{names: []string{"--json"}},
	}, 1)
	if err != nil {
		return w.usageErr("willow join", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowJoinUsage)
		return 0
	}
	if len(p.args) < 1 {
		return w.usageErr("willow join", errors.New("Missing argument 'URI'."))
	}
	jsonOut := p.flag("--json") || w.globalJSON
	rdir, res, rm, err := willow.JoinRoom(p.args[0], w.root(p.str("--root", "")), 15*time.Second, w.ioEnv.Getenv, w.ioEnv.Home)
	if err != nil {
		w.echoError(err, jsonOut)
		return 2
	}
	pandoStatus := willow.DetectPandoStatus("", w.ioEnv.Getenv, w.ioEnv.Home)
	latest := rm.LatestSummary()
	var latestVal any
	if latest != "" {
		latestVal = latest
	}
	digest := rm.Digest()
	info := map[string]any{
		"room_id": rm.RoomID,
		"path":    rdir,
		"sync":    res,
		"status": map[string]any{
			"digest":      digest,
			"events":      len(rm.Delivered),
			"summaries":   len(rm.Summaries),
			"heads":       rm.Heads(),
			"quarantined": len(rm.Quarantine),
			"rejected":    len(rm.Rejected) + len(rm.RejectedSummaries),
		},
		"latest_summary": latestVal,
		"pando_detected": pandoStatus.PandoDetected,
		"pando_stores":   pandoStatus.PandoStores,
	}
	if jsonOut {
		raw, _ := willow.CanonicalJSON(info)
		fmt.Fprintf(w.ioEnv.Out, "%s\n", raw)
		return 0
	}
	fmt.Fprintf(w.ioEnv.Out, "joined: %s (%s)\n", rm.RoomID, res.Transport)
	fmt.Fprintf(w.ioEnv.Out, "path: %s\n", rdir)
	fmt.Fprintf(w.ioEnv.Out, "synced: pulled=%de/%ds pushed=%de/%ds\n",
		res.PulledEvents, res.PulledSummaries, res.PushedEvents, res.PushedSummaries)
	fmt.Fprintf(w.ioEnv.Out, "digest: %s\n", digest)
	fmt.Fprintf(w.ioEnv.Out, "events: %d  summaries: %d\n", len(rm.Delivered), len(rm.Summaries))
	if latest != "" {
		fmt.Fprintf(w.ioEnv.Out, "latest: %s\n", latest)
	}
	return 0
}

func (w *willowCLI) cmdMCP(args []string) int {
	if hasWillowHelpFlag(args) {
		fmt.Fprint(w.ioEnv.Out, willowMCPUsage)
		return 0
	}
	p, err := parseWillowArgs(args, []willowOptSpec{
		{names: []string{"--room"}, value: true},
		{names: []string{"--root"}, value: true},
	}, 0)
	if err != nil {
		return w.usageErr("willow mcp", err)
	}
	if p.help {
		fmt.Fprint(w.ioEnv.Out, willowMCPUsage)
		return 0
	}
	var defaultRoom string
	if p.has("--room") {
		valid, verr := willow.ValidateRoomName(p.str("--room", ""))
		if verr != nil {
			w.echoError(verr, false)
			return 2
		}
		defaultRoom = valid
	}
	srv, err := willow.NewMCPServer(defaultRoom, w.root(p.str("--root", "")), w.ioEnv.Getenv, w.ioEnv.Home)
	if err != nil {
		w.echoError(err, false)
		return 2
	}
	if err := srv.Serve(w.ioEnv.Stdin, w.ioEnv.Out, w.ioEnv.Err); err != nil {
		w.echoError(err, false)
		return 2
	}
	return 0
}
