package pando

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func claudeRoot(env CLIEnv, f cliFlags) string {
	if f.claudeDir != "" {
		return f.claudeDir
	}
	return filepath.Join(env.Home, ".claude", "projects")
}

func agyRoot(env CLIEnv, f cliFlags) string {
	if f.agyDir != "" {
		return f.agyDir
	}
	if f.dir != "" {
		return f.dir
	}
	return AgyBrainDir(env.Home, env.Getenv)
}

func agyDefaultEnabled(env CLIEnv, f cliFlags) bool {
	if f.agyDir != "" {
		return true
	}
	if env.Getenv != nil && strings.TrimSpace(env.Getenv(AgyBrainEnv)) != "" {
		return true
	}
	root := AgyBrainDir(env.Home, env.Getenv)
	if root == "" {
		return false
	}
	st, err := os.Stat(root)
	return err == nil && st.IsDir()
}

// parseFollowSources parses --source / --sources flags for follow.
// Returns nil map when no filter was given (meaning use defaults).
func parseFollowSources(raw []string) (map[string]bool, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	sel := map[string]bool{}
	for _, item := range raw {
		for _, tok := range strings.Split(item, ",") {
			name := strings.ToLower(strings.TrimSpace(tok))
			if name == "" {
				continue
			}
			switch name {
			case "claude", "claude-code":
				sel["claude"] = true
			case "hermes":
				sel["hermes"] = true
			case "agy":
				sel["agy"] = true
			case "all":
				sel["claude"] = true
				sel["hermes"] = true
				sel["agy"] = true
			default:
				return nil, fmt.Errorf("--source needs claude, hermes, agy or all, not %q", tok)
			}
		}
	}
	if len(sel) == 0 {
		return nil, fmt.Errorf("--source needs claude, hermes, agy or all")
	}
	return sel, nil
}

func hermesSourceOf(env CLIEnv, f cliFlags) (Source, error) {
	if env.HermesSource == nil {
		return nil, fmt.Errorf("this build cannot read Hermes chats")
	}
	return env.HermesSource(f.hermesProfile)
}

// cliImportAgy is import --from agy / import --source agy: log every
// Antigravity CLI conversation under the agy brain dir now. The act id keeps
// each message once, so it can run again safely.
func cliImportAgy(env CLIEnv, dir string, f cliFlags) int {
	var since time.Time
	if f.since != "" {
		t, err := time.Parse("2006-01-02", f.since)
		if err != nil {
			return usageErr(env, "--since needs a date like 2026-03-01, not %q", f.since)
		}
		since = t.UTC()
	}
	src := &AgySource{Root: agyRoot(env, f), SubagentMode: f.agySubagents}
	if f.dry {
		chats, msgs, err := src.ScanDry(context.Background(), since, LoadSkip(SkipListPath(dir)), hasActOf(dir))
		if err != nil {
			fmt.Fprintln(env.Err, err)
			return 1
		}
		fmt.Fprintf(env.Out, "agy: %s (%s)\n", plural(chats, "chat"), plural(msgs, "new message"))
		fmt.Fprintln(env.Out, "nothing was changed")
		return 0
	}
	ctx := context.Background()
	c, err := OpenWait(ctx, Config{Dir: dir, Now: env.Now}, 20*time.Second)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	defer c.Close()
	n, err := src.Poll(ctx, c, since)
	fmt.Fprintf(env.Out, "agy: %d messages logged\n", n)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	return 0
}

// cliImportHermes is import --from hermes: log every Hermes chat of the
// chosen profiles now. The act id keeps a message once, so it can run again.
func cliImportHermes(env CLIEnv, dir string, f cliFlags) int {
	src, err := hermesSourceOf(env, f)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	if f.dry {
		fmt.Fprintln(env.Out, "hermes: would read the chats of", src.Name())
		fmt.Fprintln(env.Out, "nothing was changed")
		return 0
	}
	ctx := context.Background()
	c, err := OpenWait(ctx, Config{Dir: dir, Now: env.Now}, 20*time.Second)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	defer c.Close()
	n, err := src.Poll(ctx, c, time.Time{})
	fmt.Fprintf(env.Out, "hermes: %d messages logged\n", n)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	return 0
}

// cliFollow is `daisugi pando follow`.
func cliFollow(env CLIEnv, dir string, f cliFlags) int {
	sel, err := parseFollowSources(f.sources)
	if err != nil {
		return usageErr(env, "%v", err)
	}
	want := func(name string, def bool) bool {
		if sel == nil {
			return def
		}
		return sel[name]
	}
	profile := f.profile
	if profile == "" {
		profile = ReadProfile(dataOf(env, f), env.Getenv)
	}
	o := &FollowOpts{Dir: dir, Now: env.Now, Log: env.Err, Interval: time.Duration(f.interval) * time.Second}
	if want("claude", true) {
		o.Sources = append(o.Sources, &ClaudeSource{Root: claudeRoot(env, f), Skip: SkipDirs(dir, env.Home, env.Getenv)})
	}
	if want("hermes", env.HermesSource != nil) {
		if env.HermesSource == nil {
			if sel != nil {
				fmt.Fprintln(env.Err, "follow: hermes: this build cannot read Hermes chats")
			}
		} else {
			src, err := env.HermesSource(f.hermesProfile)
			if err != nil {
				fmt.Fprintln(env.Err, "follow: hermes:", err)
			} else {
				o.Sources = append(o.Sources, src)
			}
		}
	}
	if want("agy", agyDefaultEnabled(env, f)) {
		o.Sources = append(o.Sources, &AgySource{Root: agyRoot(env, f), SubagentMode: f.agySubagents})
	}
	// The merges run once a night, in the auto tend, so the local model
	// loads once a day and not during work. Follow logs only;
	// --tend builds the nodes as it goes, as before.
	if profile != "" && profile != "default" && env.NewSummarizer != nil {
		if !f.tend {
			o.Night = true
			fmt.Fprintln(env.Err, "follow: logs only; summary nodes are built at night by the auto tend (pass --tend to build them now)")
		} else {
			s, err := env.NewSummarizer(profile)
			if err != nil {
				fmt.Fprintln(env.Err, err)
				return 1
			}
			o.Summarizer = s
		}
	}
	if f.once {
		added, built, more, err := FollowOnce(context.Background(), o)
		if err != nil {
			fmt.Fprintln(env.Err, err)
			return 1
		}
		fmt.Fprintf(env.Out, "logged: %d, built a node: %v, more due: %v\n", added, built, more)
		return 0
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	lease, lerr := AcquireWriterLease(dir, "pando follow")
	if lerr != nil {
		fmt.Fprintln(env.Err, lerr)
		return 1
	}
	defer lease.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(env.Err, "follow: store %s, %d sources\n", dir, len(o.Sources))
	if err := Follow(ctx, o); err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	return 0
}

// ProfileFile is where the background profile is kept, under <data>/pando.
const ProfileFile = "profile"

// ReadProfile is the agent profile that builds nodes in the background: the
// DAISUGI_PANDO_PROFILE variable (getenv), else the profile file. "" means
// none.
func ReadProfile(dataDir string, getenv func(string) string) string {
	if getenv != nil {
		if v := strings.TrimSpace(getenv("DAISUGI_PANDO_PROFILE")); v != "" {
			return v
		}
	}
	b, err := os.ReadFile(filepath.Join(dataDir, "pando", ProfileFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func cliProfile(env CLIEnv, data string, args []string) int {
	path := filepath.Join(data, "pando", ProfileFile)
	if len(args) == 0 {
		if p := ReadProfile(data, nil); p != "" {
			fmt.Fprintln(env.Out, p)
		} else {
			fmt.Fprintln(env.Out, "none: nodes wait for a profile")
		}
		return 0
	}
	if args[0] == "none" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(env.Err, err)
			return 1
		}
		fmt.Fprintln(env.Out, "no profile: nodes wait")
		return 0
	}
	if strings.ContainsAny(args[0], " \t\n/\\") {
		return usageErr(env, "a profile name has no spaces or slashes, not %q", args[0])
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	if err := os.WriteFile(path, []byte(args[0]+"\n"), 0o600); err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	fmt.Fprintln(env.Out, "profile:", args[0])
	return 0
}

func dataOf(env CLIEnv, f cliFlags) string {
	if f.dataDir != "" {
		return f.dataDir
	}
	return env.DataHome
}
