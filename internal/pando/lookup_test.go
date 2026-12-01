package pando

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serve --lookup is the steward's live call's server: it lists zoom and
// date only, and refuses recall and view, which the call's turn carries
// already (the view) or must not lean on (recall).
func TestServeLookupListsZoomAndDateOnly(t *testing.T) {
	data := t.TempDir()
	seedStore(t, data, "work", "the first message", "the second message")
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"date","arguments":{"id":0}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"recall","arguments":{"query":"first"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"view","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"zoom","arguments":{"id":1,"n":1}}}`,
	}, "\n") + "\n"
	var out, errw strings.Builder
	if code := Run([]string{"serve", "--lookup", "--data-dir", data}, CLIEnv{Stdin: strings.NewReader(in), Out: &out,
		Err: &errw}); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	replies := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(replies) != 5 {
		t.Fatalf("replies %q", replies)
	}
	var list struct {
		Result struct {
			Tools []struct{ Name string } `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(replies[0]), &list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range list.Result.Tools {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "zoom,date" {
		t.Fatalf("tools %v", names)
	}
	if strings.Contains(replies[1], `"error"`) || !strings.Contains(replies[4], "the second message") {
		t.Fatalf("date or zoom failed:\n%s\n%s", replies[1], replies[4])
	}
	for _, r := range replies[2:4] {
		if !strings.Contains(r, `"error"`) || !strings.Contains(r, "The tools are zoom, date.") {
			t.Fatalf("a lookup server answered %s", r)
		}
	}
	// --lookup goes with serve only.
	if code := Run([]string{"view", "--lookup", "--data-dir", data}, CLIEnv{Stdin: strings.NewReader(""), Out: &out,
		Err: &errw}); code != 2 {
		t.Fatalf("view --lookup: exit %d", code)
	}
}

// serve --lookup --zoom-log FILE writes one JSON line per tool call: the
// tool and its numbers and branch, never a message's text, so a shape run
// can say where the call looked.
func TestServeLookupLogsWhereItLooked(t *testing.T) {
	data := t.TempDir()
	seedStore(t, data, "work", "the first message", "the second message")
	logp := filepath.Join(t.TempDir(), "zoom.jsonl")
	os.WriteFile(logp, []byte(`{"tool":"zoom","id":9,"n":1}`+"\n"), 0o600) // a line from an earlier call stays
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"date","arguments":{"id":0}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"recall","arguments":{"query":"first"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"zoom","arguments":{"id":1,"n":1,"offset":0,"size":100}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"zoom","arguments":{"id":0,"n":2,"branch":"nope"}}}`,
	}, "\n") + "\n"
	var out, errw strings.Builder
	if code := Run([]string{"serve", "--lookup", "--zoom-log", logp, "--data-dir", data}, CLIEnv{Stdin: strings.NewReader(in),
		Out: &out, Err: &errw}); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	got, err := os.ReadFile(logp)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"tool":"zoom","id":9,"n":1}` + "\n" +
		`{"tool":"date","id":0,"ok":true}` + "\n" +
		`{"tool":"zoom","id":1,"n":1,"offset":0,"size":100,"ok":true}` + "\n" +
		`{"tool":"zoom","id":0,"n":2,"branch":"nope","ok":false}` + "\n"
	if string(got) != want {
		t.Fatalf("log:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(string(got), "message") {
		t.Fatal("the log holds message text")
	}
	// --zoom-log goes with serve --lookup only.
	for _, argv := range [][]string{{"serve", "--zoom-log", logp, "--data-dir", data}, {"view", "--zoom-log", logp, "--data-dir", data}} {
		if code := Run(argv, CLIEnv{Stdin: strings.NewReader(""), Out: &out, Err: &errw}); code != 2 {
			t.Fatalf("%v: exit %d", argv, code)
		}
	}
}

// serve --lookup --lookup-recall adds recall to the lookup server, for a
// shape run that measures the steward with recall as a tool. view stays
// refused: the call's turn carries the view already.
func TestServeLookupRecallAddsRecall(t *testing.T) {
	data := t.TempDir()
	seedStore(t, data, "work", "the first message", "the second message")
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"recall","arguments":{"query":"second"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"view","arguments":{}}}`,
	}, "\n") + "\n"
	var out, errw strings.Builder
	if code := Run([]string{"serve", "--lookup", "--lookup-recall", "--data-dir", data}, CLIEnv{Stdin: strings.NewReader(in),
		Out: &out, Err: &errw}); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	replies := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(replies) != 3 {
		t.Fatalf("replies %q", replies)
	}
	var list struct {
		Result struct {
			Tools []struct{ Name string } `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(replies[0]), &list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range list.Result.Tools {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "zoom,date,recall" {
		t.Fatalf("tools %v", names)
	}
	if strings.Contains(replies[1], `"error"`) || !strings.Contains(replies[1], "the second message") {
		t.Fatalf("recall failed: %s", replies[1])
	}
	if !strings.Contains(replies[2], `"error"`) || !strings.Contains(replies[2], "The tools are zoom, date, recall.") {
		t.Fatalf("a lookup server answered view: %s", replies[2])
	}
	// --lookup-recall goes with serve --lookup only.
	if code := Run([]string{"serve", "--lookup-recall", "--data-dir", data}, CLIEnv{Stdin: strings.NewReader(""), Out: &out,
		Err: &errw}); code != 2 {
		t.Fatalf("serve --lookup-recall without --lookup: exit %d", code)
	}
}
