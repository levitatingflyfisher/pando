package pando

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeAgyTranscript(t *testing.T, brainDir, convID string, lines ...string) string {
	t.Helper()
	p := filepath.Join(brainDir, convID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	var body strings.Builder
	for _, ln := range lines {
		body.WriteString(ln)
		if !strings.HasSuffix(ln, "\n") {
			body.WriteByte('\n')
		}
	}
	if err := os.WriteFile(p, []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func appendAgyRaw(t *testing.T, path, raw string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(raw); err != nil {
		t.Fatal(err)
	}
}

func agyJSONLine(t *testing.T, obj map[string]any) string {
	t.Helper()
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAgySourceParsesUserAndPlannerAndSkipsNoise(t *testing.T) {
	brain := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "pando", "work")
	ts0 := "2026-11-01T00:00:01Z"
	ts1 := "2026-11-01T00:00:02Z"
	ts2 := "2026-11-01T00:00:03Z"
	ts3 := "2026-11-01T00:00:04Z"
	ts4 := "2026-11-01T00:00:05Z"
	ts5 := "2026-11-01T00:00:06Z"

	convID := "54989cb6-da8e-4b45-bd1d-ab80b5353078"
	writeAgyTranscript(t, brain, convID,
		// Step 0: real USER_INPUT with all wrapper/noise blocks
		agyJSONLine(t, map[string]any{
			"step_index": 0, "source": "USER_EXPLICIT", "type": "USER_INPUT", "status": "DONE", "created_at": ts0,
			"content": "<CONTEXT_SUMMARY>\nOld summary noise.\n</CONTEXT_SUMMARY>\n" +
				"<USER_REQUEST>\nCheck why the build failed.\n</USER_REQUEST>\n" +
				"<ADDITIONAL_METADATA>\nThe current local time is: 2026-11-22T22:47:57-07:00.\n</ADDITIONAL_METADATA>\n" +
				"<USER_SETTINGS_CHANGE>\nModel changed.\n</USER_SETTINGS_CHANGE>",
		}),
		// Step 1: PLANNER_RESPONSE with thinking only and empty content (tool call turn) -> skipped
		agyJSONLine(t, map[string]any{
			"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": ts1,
			"thinking": "Internal chain of thought that must never be logged.",
			"content":  "",
		}),
		// Step 2: GENERIC tool output -> skipped
		agyJSONLine(t, map[string]any{
			"step_index": 2, "source": "MODEL", "type": "GENERIC", "status": "DONE", "created_at": ts2,
			"content": "Command exited with code 0.\nnoisy tool output",
		}),
		// Step 3: SYSTEM_MESSAGE -> skipped by default
		agyJSONLine(t, map[string]any{
			"step_index": 3, "source": "SYSTEM", "type": "SYSTEM_MESSAGE", "status": "DONE", "created_at": ts3,
			"content": "Reminder: work efficiently.",
		}),
		// Step 4: PLANNER_RESPONSE with real content + thinking + pando-line -> logged, thinking ignored
		agyJSONLine(t, map[string]any{
			"step_index": 4, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": ts4,
			"model":    "gemini-4-carbon-medium",
			"thinking": "Secret internal thoughts.",
			"content":  "The build failed due to a missing import.\n<pando-line>Found missing import causing build failure.</pando-line>",
		}),
		// Step 5: USER_INPUT without <USER_REQUEST> wrapper, only metadata tags
		agyJSONLine(t, map[string]any{
			"step_index": 5, "source": "USER_EXPLICIT", "type": "USER_INPUT", "status": "DONE", "created_at": ts5,
			"content": "Fix it now.\n<ADDITIONAL_METADATA>\ntime: now\n</ADDITIONAL_METADATA>\n<CONTEXT_SUMMARY>\ndrop me\n</CONTEXT_SUMMARY>",
		}),
	)

	ctx := context.Background()
	c, err := Open(ctx, Config{Dir: storeDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	src := &AgySource{Root: brain}
	n, err := src.Poll(ctx, c, time.Time{})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if n != 3 || c.Count() != 3 {
		t.Fatalf("got added=%d count=%d, want 3", n, c.Count())
	}

	m0, err := c.Message(0)
	if err != nil {
		t.Fatal(err)
	}
	if m0.Kind != KindUser || m0.Src != AgySrc || m0.Chat != "agy:"+convID || m0.Who != "owner" ||
		m0.Act != "agy:"+convID+":0" || m0.Date != ts0 || m0.Text != "agy user: Check why the build failed." {
		t.Fatalf("unexpected m0: %+v", m0)
	}

	m1, err := c.Message(1)
	if err != nil {
		t.Fatal(err)
	}
	if m1.Kind != KindSteward || m1.Src != AgySrc || m1.Chat != "agy:"+convID || m1.Who != AgySrc ||
		m1.Act != "agy:"+convID+":4" || m1.Date != ts4 ||
		!strings.HasPrefix(m1.Text, "agy assistant: The build failed due to a missing import.") ||
		strings.Contains(m1.Text, "Secret internal thoughts") ||
		m1.Line != "Found missing import causing build failure." {
		t.Fatalf("unexpected m1: %+v", m1)
	}

	m2, err := c.Message(2)
	if err != nil {
		t.Fatal(err)
	}
	if m2.Kind != KindUser || m2.Act != "agy:"+convID+":5" || m2.Text != "agy user: Fix it now." {
		t.Fatalf("unexpected m2: %+v", m2)
	}

	// Verify cursor recorded the highest step_index (5).
	if got := src.Cursors()[convID]; got != 5 {
		t.Fatalf("cursor = %d, want 5", got)
	}
}

func TestAgySourceIncludeSystemOptional(t *testing.T) {
	brain := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "pando", "work")
	writeAgyTranscript(t, brain, "conv-sys",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "source": "SYSTEM", "type": "SYSTEM_MESSAGE", "status": "DONE",
			"created_at": "2026-11-01T06:00:00Z", "content": "System notice.",
		}),
	)
	ctx := context.Background()
	c, err := Open(ctx, Config{Dir: storeDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	src := &AgySource{Root: brain, IncludeSystem: true}
	n, err := src.Poll(ctx, c, time.Time{})
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	m, _ := c.Message(0)
	if m.Kind != KindNote || m.Text != "agy system: System notice." {
		t.Fatalf("unexpected system msg: %+v", m)
	}
}

func TestAgySourceIdempotentOnRepeatedPolls(t *testing.T) {
	brain := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "pando", "work")
	writeAgyTranscript(t, brain, "conv-idem",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-01T07:00:00Z",
			"content": "<USER_REQUEST>\nHello once.\n</USER_REQUEST>",
		}),
		agyJSONLine(t, map[string]any{
			"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": "2026-11-01T07:00:02Z",
			"content": "Hi there.",
		}),
	)

	ctx := context.Background()
	c, err := Open(ctx, Config{Dir: storeDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	src := &AgySource{Root: brain}
	if n, err := src.Poll(ctx, c, time.Time{}); err != nil || n != 2 {
		t.Fatalf("first poll: n=%d err=%v", n, err)
	}
	// Repeat poll on same instance -> 0 new.
	if n, err := src.Poll(ctx, c, time.Time{}); err != nil || n != 0 {
		t.Fatalf("second poll same src: n=%d err=%v", n, err)
	}
	// Repeat poll on a brand new instance with no cursors -> still 0 new (act id dedup).
	freshSrc := &AgySource{Root: brain}
	if n, err := freshSrc.Poll(ctx, c, time.Time{}); err != nil || n != 0 {
		t.Fatalf("poll fresh src: n=%d err=%v", n, err)
	}
	if c.Count() != 2 {
		t.Fatalf("count = %d, want 2", c.Count())
	}
}

func TestAgySourceStatefulCursorResumptionAndFollowJSON(t *testing.T) {
	brain := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "pando", "work")
	now := time.Now().UTC().Truncate(time.Second)

	// Start with only step_index 0 to verify 0-valued cursor works cleanly.
	p1 := writeAgyTranscript(t, brain, "conv-a",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": now.Format(DateLayout),
			"content": "<USER_REQUEST>\nFirst message.\n</USER_REQUEST>",
		}),
	)
	writeAgyTranscript(t, brain, "conv-b",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": now.Format(DateLayout),
			"content": "<USER_REQUEST>\nOther conv.\n</USER_REQUEST>",
		}),
	)

	ctx := context.Background()
	o1 := &FollowOpts{
		Dir:     storeDir,
		Now:     func() time.Time { return now },
		Sources: []Source{&AgySource{Root: brain}},
	}
	added, _, _, err := FollowOnce(ctx, o1)
	if err != nil || added != 2 {
		t.Fatalf("first FollowOnce: added=%d err=%v", added, err)
	}

	st := readFollowState(storeDir)
	if cur, ok := st.Sources[AgySrc].Cursors["conv-a"]; !ok || cur != 0 {
		t.Fatalf("expected persisted cursor 0 for conv-a, got %v (ok=%v)", cur, ok)
	}
	if cur, ok := st.Sources[AgySrc].Cursors["conv-b"]; !ok || cur != 0 {
		t.Fatalf("expected persisted cursor 0 for conv-b, got %v (ok=%v)", cur, ok)
	}

	// Append step 1 and step 2 to conv-a, then run a brand new FollowOnce
	// (simulating a process restart that reloads cursors from follow.json).
	appendAgyRaw(t, p1,
		agyJSONLine(t, map[string]any{
			"step_index": 1, "type": "GENERIC", "created_at": now.Add(time.Second).Format(DateLayout),
			"content": "tool noise",
		})+"\n"+
			agyJSONLine(t, map[string]any{
				"step_index": 2, "type": "PLANNER_RESPONSE", "created_at": now.Add(2 * time.Second).Format(DateLayout),
				"content": "Second reply.",
			})+"\n",
	)

	o2 := &FollowOpts{
		Dir:     storeDir,
		Now:     func() time.Time { return now.Add(5 * time.Second) },
		Sources: []Source{&AgySource{Root: brain}},
	}
	added, _, _, err = FollowOnce(ctx, o2)
	if err != nil || added != 1 {
		t.Fatalf("second FollowOnce: added=%d err=%v", added, err)
	}

	st = readFollowState(storeDir)
	if cur := st.Sources[AgySrc].Cursors["conv-a"]; cur != 2 {
		t.Fatalf("conv-a cursor = %d, want 2", cur)
	}
	if cur := st.Sources[AgySrc].Cursors["conv-b"]; cur != 0 {
		t.Fatalf("conv-b cursor = %d, want 0", cur)
	}

	// Append step 3 on the same live AgySource instance (tests in-memory byte offset fast-forward).
	appendAgyRaw(t, p1,
		agyJSONLine(t, map[string]any{
			"step_index": 3, "type": "USER_INPUT", "created_at": now.Add(6 * time.Second).Format(DateLayout),
			"content": "<USER_REQUEST>\nThird turn.\n</USER_REQUEST>",
		})+"\n",
	)
	added, _, _, err = FollowOnce(ctx, o2)
	if err != nil || added != 1 {
		t.Fatalf("third FollowOnce: added=%d err=%v", added, err)
	}

	c, err := OpenReadOnly(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Count() != 4 {
		t.Fatalf("count = %d, want 4", c.Count())
	}
}

func TestAgySourceHandlesPartialAndCorruptJSONLGracefully(t *testing.T) {
	brain := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "pando", "work")

	p := writeAgyTranscript(t, brain, "conv-partial",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-01T08:00:00Z",
			"content": "<USER_REQUEST>\nStart task.\n</USER_REQUEST>",
		}),
		// Corrupt line in the middle should be skipped without aborting the file.
		"{corrupt mid-file json",
		agyJSONLine(t, map[string]any{
			"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": "2026-11-01T08:00:05Z",
			"content": "Working on it.",
		}),
	)
	// Simulate an in-flight partial write at EOF (no newline, incomplete JSON).
	partialPrefix := `{"step_index":2,"type":"PLANNER_RESPO`
	appendAgyRaw(t, p, partialPrefix)

	ctx := context.Background()
	c, err := Open(ctx, Config{Dir: storeDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	src := &AgySource{Root: brain}
	n, err := src.Poll(ctx, c, time.Time{})
	if err != nil {
		t.Fatalf("poll with partial EOF failed: %v", err)
	}
	if n != 2 {
		t.Fatalf("got n=%d, want 2", n)
	}
	if cur := src.Cursors()["conv-partial"]; cur != 1 {
		t.Fatalf("cursor = %d, want 1", cur)
	}

	// Finish writing the partial 3rd line.
	appendAgyRaw(t, p, `NSE","created_at":"2026-11-01T08:00:10Z","content":"Completed cleanly."}`+"\n")

	n, err = src.Poll(ctx, c, time.Time{})
	if err != nil {
		t.Fatalf("poll after completion failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("got n=%d after completion, want 1", n)
	}
	if cur := src.Cursors()["conv-partial"]; cur != 2 {
		t.Fatalf("cursor = %d, want 2", cur)
	}
	m2, err := c.Message(2)
	if err != nil {
		t.Fatal(err)
	}
	if m2.Text != "agy assistant: Completed cleanly." || m2.Act != "agy:conv-partial:2" {
		t.Fatalf("unexpected m2: %+v", m2)
	}
}

func TestAgySourceHonorsSkipSessionsCompactorMarkerAndMissingDir(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	storeDir := filepath.Join(dataDir, "pando", "work")

	// Missing brain dir is a clean no-op.
	c, err := Open(ctx, Config{Dir: storeDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	missingSrc := &AgySource{Root: filepath.Join(t.TempDir(), "does-not-exist")}
	if n, err := missingSrc.Poll(ctx, c, time.Time{}); err != nil || n != 0 {
		t.Fatalf("missing dir: n=%d err=%v", n, err)
	}

	brain := t.TempDir()
	pSkipPath := writeAgyTranscript(t, brain, "conv-skip-path",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-01T09:00:00Z",
			"content": "<USER_REQUEST>\nSkip by path.\n</USER_REQUEST>",
		}),
	)
	writeAgyTranscript(t, brain, "conv-skip-id",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-01T09:00:01Z",
			"content": "<USER_REQUEST>\nSkip by id.\n</USER_REQUEST>",
		}),
	)
	writeAgyTranscript(t, brain, "conv-skip-prefixed",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-01T09:00:02Z",
			"content": "<USER_REQUEST>\nSkip by prefixed id.\n</USER_REQUEST>",
		}),
	)
	writeAgyTranscript(t, brain, "conv-compactor",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-01T09:00:03Z",
			"content": "<USER_REQUEST>\n" + CompactorMarker + "\n<message>hello</message>\n</USER_REQUEST>",
		}),
		agyJSONLine(t, map[string]any{
			"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": "2026-11-01T09:00:04Z",
			"content": "Compactor summary.",
		}),
	)
	writeAgyTranscript(t, brain, "conv-keep",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-01T09:00:05Z",
			"content": "<USER_REQUEST>\nKeep this one.\n</USER_REQUEST>",
		}),
	)

	if err := AppendSkip(SkipListPath(storeDir), "conv-skip-id", "agy:conv-skip-prefixed", pSkipPath); err != nil {
		t.Fatal(err)
	}

	src := &AgySource{Root: brain}
	n, err := src.Poll(ctx, c, time.Time{})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if n != 1 || c.Count() != 1 {
		t.Fatalf("got n=%d count=%d, want 1", n, c.Count())
	}
	m, _ := c.Message(0)
	if m.Chat != "agy:conv-keep" || m.Text != "agy user: Keep this one." {
		t.Fatalf("unexpected kept msg: %+v", m)
	}
}

func TestAgySourceTagsSubagentConversationsWithParent(t *testing.T) {
	brain := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "pando", "work")
	convID := "ed84376a-e078-417c-b4a5-d34490604f02"
	parentID := "54989cb6-da8e-4b45-bd1d-ab80b5353078"

	writeAgyTranscript(t, brain, convID,
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "PLANNER_RESPONSE", "created_at": "2026-11-01T10:00:00Z",
			"content": "Subagent report ready.",
		}),
	)
	msgDir := filepath.Join(brain, convID, ".system_generated", "messages")
	if err := os.MkdirAll(msgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	parentMsg := `{"sender":"` + parentID + `","renderDetails":{"messageTitle":"Message from Parent Agent"},"sourceMetadata":{"tool":{"conversationId":"` + parentID + `","toolCall":{"name":"invoke_subagent"}}}}`
	if err := os.WriteFile(filepath.Join(msgDir, "init.json"), []byte(parentMsg), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	c, err := Open(ctx, Config{Dir: storeDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	src := &AgySource{Root: brain}
	n, err := src.Poll(ctx, c, time.Time{})
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	m, _ := c.Message(0)
	if m.Src != AgySrc || m.Chat != "agy:"+convID || m.Who != "agy subagent" ||
		m.Text != "agy subagent assistant (parent 54989cb6): Subagent report ready." {
		t.Fatalf("unexpected subagent msg: %+v", m)
	}
}

func TestAgyCLIFollowAndImportIntegration(t *testing.T) {
	home := t.TempDir()
	data := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	oldTS := now.Add(-48 * time.Hour).Format(DateLayout)
	nowTS := now.Format(DateLayout)

	// Place brain under default ~/.gemini/antigravity-cli/brain to test default auto-enable.
	brain := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	writeAgyTranscript(t, brain, "conv-live",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": oldTS,
			"content": "<USER_REQUEST>\nHistorical turn.\n</USER_REQUEST>",
		}),
		agyJSONLine(t, map[string]any{
			"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": nowTS,
			"content": "Live reply.",
		}),
	)

	runCLI := func(envMap map[string]string, args ...string) (int, string, string) {
		var out, errw bytes.Buffer
		env := CLIEnv{
			Out:      &out,
			Err:      &errw,
			Home:     home,
			DataHome: data,
			Now:      func() time.Time { return now },
			Getenv: func(k string) string {
				if envMap != nil {
					return envMap[k]
				}
				return ""
			},
		}
		return Run(args, env), out.String(), errw.String()
	}

	// 1. Dry-run import --source agy reports 1 chat, 2 new messages without touching store.
	code, out, errs := runCLI(nil, "import", "--source", "agy", "--dry-run", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "agy: 1 chat (2 new messages)") || !strings.Contains(out, "nothing was changed") {
		t.Fatalf("dry-run import: code=%d out=%q err=%q", code, out, errs)
	}

	// 2. Real import --source agy logs both historical and current turns.
	code, out, errs = runCLI(nil, "import", "--source", "agy", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "agy: 2 messages logged") {
		t.Fatalf("import agy: code=%d out=%q err=%q", code, out, errs)
	}

	// 3. Re-running import --from agy logs 0 (idempotent).
	code, out, errs = runCLI(nil, "import", "--from", "agy", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "agy: 0 messages logged") {
		t.Fatalf("re-import agy: code=%d out=%q err=%q", code, out, errs)
	}

	// 4. Default follow --once auto-enables agy when ~/.gemini/antigravity-cli/brain exists.
	data2 := t.TempDir()
	code, out, errs = runCLI(nil, "follow", "--once", "--data-dir", data2)
	if code != 0 || !strings.Contains(out, "logged: 1,") {
		t.Fatalf("default follow --once: code=%d out=%q err=%q", code, out, errs)
	}

	// 5. Explicit --source agy + AGY_BRAIN_DIR override works.
	altBrain := t.TempDir()
	writeAgyTranscript(t, altBrain, "conv-alt",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": nowTS,
			"content": "<USER_REQUEST>\nFrom AGY_BRAIN_DIR.\n</USER_REQUEST>",
		}),
	)
	data3 := t.TempDir()
	code, out, errs = runCLI(map[string]string{AgyBrainEnv: altBrain}, "follow", "--once", "--source", "agy", "--data-dir", data3)
	if code != 0 || !strings.Contains(out, "logged: 1,") {
		t.Fatalf("env follow --once: code=%d out=%q err=%q", code, out, errs)
	}

	// 6. --sources claude,agy selects both; invalid --source returns exit 2.
	code, out, errs = runCLI(nil, "follow", "--once", "--sources", "claude,agy", "--agy-dir", altBrain, "--data-dir", t.TempDir())
	if code != 0 || !strings.Contains(out, "logged: 1,") {
		t.Fatalf("--sources claude,agy: code=%d out=%q err=%q", code, out, errs)
	}
	code, _, errs = runCLI(nil, "follow", "--once", "--source", "bogus", "--data-dir", data3)
	if code != 2 || !strings.Contains(errs, "--source needs") {
		t.Fatalf("invalid --source: code=%d err=%q", code, errs)
	}

	// 7. RunImport (importcli.go) supports --from agy via AGY_BRAIN_DIR.
	t.Setenv(AgyBrainEnv, altBrain)
	var impOut, impErr bytes.Buffer
	impDir := filepath.Join(t.TempDir(), "pando", "work")
	if c := RunImport(impDir, nil, ImportFlags{From: SrcAgy}, false, &impOut, &impErr); c != 0 || !strings.Contains(impOut.String(), "agy: 1 messages logged") {
		t.Fatalf("RunImport agy: code=%d out=%q err=%q", c, impOut.String(), impErr.String())
	}
}

func TestAgySourceConcurrentCursorReadsRaceSafe(t *testing.T) {
	brain := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "pando", "work")
	p := writeAgyTranscript(t, brain, "conv-race",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-01T11:00:00Z",
			"content": "<USER_REQUEST>\nRace check.\n</USER_REQUEST>",
		}),
	)

	ctx := context.Background()
	c, err := Open(ctx, Config{Dir: storeDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	src := &AgySource{Root: brain}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_ = src.Cursors()
		}
	}()
	for i := 0; i < 5; i++ {
		if _, err := src.Poll(ctx, c, time.Time{}); err != nil {
			t.Fatalf("Poll %d: %v", i, err)
		}
		appendAgyRaw(t, p, agyJSONLine(t, map[string]any{
			"step_index": i + 1, "type": "PLANNER_RESPONSE", "created_at": "2026-11-01T11:00:01Z",
			"content": "Reply",
		})+"\n")
	}
	wg.Wait()
}

func TestAgySourceSubagentSummaryModeExtractsSendMessageAndSkipsNoise(t *testing.T) {
	brain := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "pando", "work")
	convID := "7ae11d49-1149-4e38-a4eb-5e8194b7fed5"
	parentID := "54989cb6-da8e-4b45-bd1d-ab80b5353078"

	longReport := "Key findings:\n" + strings.Repeat("x", 300) + "\nDone."
	doubleEncodedMsg, err := json.Marshal(longReport)
	if err != nil {
		t.Fatal(err)
	}
	doubleEncodedParent, err := json.Marshal(parentID)
	if err != nil {
		t.Fatal(err)
	}

	writeAgyTranscript(t, brain, convID,
		// Step 0: SYSTEM_MESSAGE envelope identifying parent (no messages/*.json needed).
		agyJSONLine(t, map[string]any{
			"step_index": 0, "source": "SYSTEM", "type": "SYSTEM_MESSAGE", "status": "DONE",
			"created_at": "2026-12-05T23:04:14Z",
			"content":    "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-05T23:02:39Z sender=" + parentID + " priority=MESSAGE_PRIORITY_HIGH content=Do the audit.\n</SYSTEM_MESSAGE>",
		}),
		// Step 1: intermediate tool-use turn -> skipped in summary mode.
		agyJSONLine(t, map[string]any{
			"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE",
			"created_at": "2026-12-05T23:04:16Z",
			"content":    "Reading the files now.",
			"tool_calls": []map[string]any{
				{"name": "read_file", "args": map[string]any{"Path": `"/tmp/a.go"`}},
			},
		}),
		// Step 2: GENERIC tool output -> skipped.
		agyJSONLine(t, map[string]any{
			"step_index": 2, "source": "MODEL", "type": "GENERIC", "status": "DONE",
			"created_at": "2026-12-05T23:04:18Z",
			"content":    "raw stdout dump",
		}),
		// Step 3: waiting status chatter -> skipped.
		agyJSONLine(t, map[string]any{
			"step_index": 3, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE",
			"created_at": "2026-12-05T23:04:20Z",
			"content":    "Waiting for the Go test suite to finish.",
		}),
		// Step 4: send_message to a non-parent peer -> ignored in summary mode.
		agyJSONLine(t, map[string]any{
			"step_index": 4, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE",
			"created_at": "2026-12-05T23:04:22Z",
			"content":    "",
			"tool_calls": []map[string]any{
				{"name": "send_message", "args": map[string]any{
					"Recipient": `"other-peer-id"`,
					"Message":   `"Peer ping."`,
				}},
			},
		}),
		// Step 5: final send_message summary to parent (double-encoded agy args) + throwaway outer content.
		agyJSONLine(t, map[string]any{
			"step_index": 5, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE",
			"created_at": "2026-12-05T23:04:30Z",
			"content":    "Sent the report to parent.",
			"tool_calls": []map[string]any{
				{"name": "send_message", "args": map[string]any{
					"Recipient": string(doubleEncodedParent),
					"Message":   string(doubleEncodedMsg),
				}},
			},
		}),
		// Step 6: post-send acknowledgement chatter -> skipped.
		agyJSONLine(t, map[string]any{
			"step_index": 6, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE",
			"created_at": "2026-12-05T23:04:32Z",
			"content":    "Sent the report to the parent agent.",
		}),
	)

	ctx := context.Background()
	c, err := Open(ctx, Config{Dir: storeDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	src := &AgySource{Root: brain, SubagentMaxBytes: 120}
	n, err := src.Poll(ctx, c, time.Time{})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if n != 1 || c.Count() != 1 {
		t.Fatalf("got n=%d count=%d, want 1", n, c.Count())
	}
	m, err := c.Message(0)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := "agy subagent summary (parent 54989cb6): Key findings:\n"
	if !strings.HasPrefix(m.Text, wantPrefix) || !strings.HasSuffix(m.Text, "\n...[trimmed]") {
		t.Fatalf("unexpected subagent summary text: %q", m.Text)
	}
	if m.Who != "agy subagent" || m.Act != "agy:"+convID+":5:summary" {
		t.Fatalf("unexpected subagent metadata: %+v", m)
	}
	// Verify repeat poll is idempotent.
	if n2, err := src.Poll(ctx, c, time.Time{}); err != nil || n2 != 0 {
		t.Fatalf("repeat poll: n=%d err=%v", n2, err)
	}
}

func TestAgySourceSubagentSkipAndFullModesAndManyMessagesParentDetect(t *testing.T) {
	brain := t.TempDir()
	parentID := "54989cb6-da8e-4b45-bd1d-ab80b5353078"
	subID := "sub-many-msgs"

	// Write >20 alphabetical task notification JSONs ahead of the invoke_subagent message.
	msgDir := filepath.Join(brain, subID, ".system_generated", "messages")
	if err := os.MkdirAll(msgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 24; i++ {
		name := filepath.Join(msgDir, "00-task-"+string(rune('a'+i))+".json")
		body := `{"sender":"` + subID + `/task-1","renderDetails":{"messageTitle":"Task finished"}}`
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	parentMsg := `{"sender":"` + parentID + `","renderDetails":{"messageTitle":"Message from Parent Agent"},"sourceMetadata":{"tool":{"conversationId":"` + parentID + `","toolCall":{"name":"invoke_subagent"}}}}`
	if err := os.WriteFile(filepath.Join(msgDir, "zz-parent.json"), []byte(parentMsg), 0o600); err != nil {
		t.Fatal(err)
	}

	writeAgyTranscript(t, brain, subID,
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "PLANNER_RESPONSE", "created_at": "2026-12-05T10:00:00Z",
			"content": "Waiting for background task to finish.",
		}),
		agyJSONLine(t, map[string]any{
			"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": "2026-12-05T10:00:05Z",
			"content": "",
			"tool_calls": []map[string]any{
				{"name": "send_message", "args": map[string]any{
					"Recipient": parentID,
					"Message":   "All tests pass cleanly.",
				}},
			},
		}),
	)
	writeAgyTranscript(t, brain, "root-conv",
		agyJSONLine(t, map[string]any{
			"step_index": 0, "type": "USER_INPUT", "created_at": "2026-12-05T10:01:00Z",
			"content": "<USER_REQUEST>\nRoot question.\n</USER_REQUEST>",
		}),
	)

	// Confirm parent detection survives >16 alphabetical task notifications.
	if got := detectAgyParent(filepath.Join(brain, subID), subID); got != parentID {
		t.Fatalf("detectAgyParent = %q, want %q", got, parentID)
	}

	ctx := context.Background()

	// 1. Skip mode logs only the root conversation.
	cSkip, err := Open(ctx, Config{Dir: filepath.Join(t.TempDir(), "pando", "work")})
	if err != nil {
		t.Fatal(err)
	}
	defer cSkip.Close()
	srcSkip := &AgySource{Root: brain, SubagentMode: AgySubagentSkip}
	if n, err := srcSkip.Poll(ctx, cSkip, time.Time{}); err != nil || n != 1 {
		t.Fatalf("skip mode: n=%d err=%v", n, err)
	}
	if m, _ := cSkip.Message(0); m.Chat != "agy:root-conv" {
		t.Fatalf("skip mode kept unexpected chat: %+v", m)
	}

	// 2. Full mode keeps legacy waiting turn plus root conversation.
	cFull, err := Open(ctx, Config{Dir: filepath.Join(t.TempDir(), "pando", "work")})
	if err != nil {
		t.Fatal(err)
	}
	defer cFull.Close()
	srcFull := &AgySource{Root: brain, SubagentMode: AgySubagentFull}
	if n, err := srcFull.Poll(ctx, cFull, time.Time{}); err != nil || n != 2 {
		t.Fatalf("full mode: n=%d err=%v", n, err)
	}

	// 3. CLI flag --agy-subagents validates and applies skip mode cleanly.
	var out, errw bytes.Buffer
	cliEnv := CLIEnv{Out: &out, Err: &errw, Home: t.TempDir(), DataHome: t.TempDir(), Now: time.Now}
	if code := Run([]string{"import", "--source", "agy", "--agy-dir", brain, "--agy-subagents", "bogus"}, cliEnv); code != 2 {
		t.Fatalf("invalid --agy-subagents: code=%d err=%q", code, errw.String())
	}
	out.Reset()
	errw.Reset()
	if code := Run([]string{"import", "--source", "agy", "--agy-dir", brain, "--agy-subagents", "skip", "--dry-run"}, cliEnv); code != 0 || !strings.Contains(out.String(), "agy: 1 chat (1 new message)") {
		t.Fatalf("cli skip dry-run: code=%d out=%q err=%q", code, out.String(), errw.String())
	}
}
