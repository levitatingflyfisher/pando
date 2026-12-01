package pando

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func agyFixture(t *testing.T, name string, v any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "agy_stream", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

// Every agy caller passes one argv, and the oracle's port passes the same.
func TestAgyArgsMatchTheSharedArgv(t *testing.T) {
	var want struct {
		Model       string   `json:"model"`
		Argv        []string `json:"argv"`
		ArgvNoModel []string `json:"argv_no_model"`
		Held        bool     `json:"held"`
		HeldReason  string   `json:"held_reason"`
	}
	agyFixture(t, "argv.json", &want)
	if AgyHeld != want.Held || AgyHeldReason != want.HeldReason {
		t.Fatalf("held %v %q, want %v %q", AgyHeld, AgyHeldReason, want.Held, want.HeldReason)
	}
	if got := AgyArgs(want.Model); !reflect.DeepEqual(got, want.Argv) {
		t.Fatalf("got %q\nwant %q", got, want.Argv)
	}
	if got := AgyArgs(""); !reflect.DeepEqual(got, want.ArgvNoModel) {
		t.Fatalf("got %q\nwant %q", got, want.ArgvNoModel)
	}
}

// The settings name only permissions, deny each of agy's actions in the
// action(target) form, and hold no bare "*", a rule agy ignores.
func TestAgyLockedSettingsDenyEachActionInAForm(t *testing.T) {
	var set map[string]map[string][]string
	if err := json.Unmarshal([]byte(AgyLockedSettings), &set); err != nil || len(set) != 1 {
		t.Fatalf("%v %s", err, AgyLockedSettings)
	}
	deny := strings.Join(set["permissions"]["deny"], " ")
	for _, action := range []string{"read_file", "write_file", "read_url", "execute_url", "download_url", "command", "mcp"} {
		if !strings.Contains(deny, action+"(*)") {
			t.Errorf("%s(*) is not denied", action)
		}
	}
	for _, rule := range set["permissions"]["deny"] {
		if rule == "*" {
			t.Errorf("a bare * is a rule agy ignores")
		}
	}
}

// Each line of each shared case gets the verdict its stream expects: a
// stream whose expected error starts "agy emitted " is refused by the
// policy on some line, and no other stream is.
func TestAgyStreamOnTheSharedCases(t *testing.T) {
	var cases []struct{ Name, Stream, Error string }
	agyFixture(t, "cases.json", &cases)
	for _, c := range cases {
		refused := ""
		var stream AgyStream
		for _, line := range strings.Split(c.Stream, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			_, refusal, ok := stream.Check([]byte(line))
			if !ok {
				break
			}
			if refusal != "" {
				refused = "agy emitted " + refusal
				break
			}
		}
		if strings.HasPrefix(c.Error, "agy emitted ") != (refused != "") || (refused != "" && refused != c.Error) {
			t.Errorf("%s: policy said %q, case wants %q", c.Name, refused, c.Error)
		}
	}
}

// One init opens a process for every turn after it, and a refused line
// closes it again.
func TestAgyStreamRemembersItsInit(t *testing.T) {
	const opens = `{"event":"init","init":{"permission_mode":"request-review"}}`
	const auto = `{"event":"init","init":{"permission_mode":"auto"}}`
	const result = `{"event":"result","result":{"status":"SUCCESS","response":"x"}}`
	var s AgyStream
	for i, step := range []struct {
		line    string
		refused bool
	}{{result, true}, {opens, false}, {result, false}, {result, false}, {auto, true}, {result, true}, {opens, false}, {result, false}} {
		if _, refusal, ok := s.Check([]byte(step.line)); !ok || (refusal != "") != step.refused {
			t.Errorf("line %d: refusal %q, ok %v", i, refusal, ok)
		}
	}
}
