package pando

import (
	"encoding/json"
	"fmt"
	"strings"
)

// The one policy every agy stream-json reader applies to a line, before it
// reads a result or an error: pando's reader, sprig's, and the oracle's
// port (opendaisugi.job.profiles) give each line the same verdict. The
// shared table clients/fixtures/agy_stream/cases.json pins all three.
//
// Only kinds known to carry no action pass. A new kind may be a new tool
// event, so it fails closed. Within the kinds that pass, a tool block
// anywhere in the line fails it too: agy's settings deny every tool, and
// the reader is the second line behind them.

// AgyHeld keeps agy switched off in every caller of AgyArgs: pando tend,
// job steps and sprig, and the oracle's port. agy offers its model tools
// that act outward (send_message, schedule, run_workflow, the browser
// tools), and no deny rule is documented to cover them. AgyStream sees
// such a step only after it may have run. It is a constant, with no setting
// or variable to turn it off: it goes when a recorded turn shows those
// tools denied.
const AgyHeld = true

// AgyHeldReason is what a caller says in place of starting agy.
const AgyHeldReason = "agy is switched off: no recorded turn proves that agy denies its outward tools"

// AgyPermissionMode is the one mode an agy turn may run in: it asks before
// a tool, and a headless turn cannot answer, so no tool runs unasked. agy
// has had modes that do not ask since 1.5.7; the init line names the mode.
const AgyPermissionMode = "request-review"

// agyQuietKinds pass when they hold no tool block. init opens the turn
// (its conversation id), user echoes the prompt, assistant carries text.
var agyQuietKinds = map[string]bool{"init": true, "user": true, "assistant": true}

// agyQuietStepTypes are the step types a turn with no tool shows (as
// recorded from agy 1.5.30: the prompt, then the reply). Any other type
// fails closed: agy offers its model some sixty tools (view_file,
// search_web, send_message, ...), and a step of one need not say "tool".
var agyQuietStepTypes = map[string]bool{"": true, "user_input": true, "agent_response": true}

// agyToolEventKinds are tool events by name.
var agyToolEventKinds = map[string]bool{
	"tool_call": true, "tool_use": true, "tool_result": true, "action": true, "denied_action": true,
}

// agyToolKeys and agyToolTypes mark a tool block: an object with one of
// these keys, or whose "type" is one of these.
var agyToolKeys = map[string]bool{
	"tool_use": true, "tool_call": true, "tool_calls": true, "tool_result": true,
	"tool_name": true, "function_call": true,
}
var agyToolTypes = map[string]bool{
	"tool_use": true, "tool_call": true, "tool_result": true, "function_call": true,
	"server_tool_use": true,
}

// AgyStream applies the policy to one agy process's lines, in order. agy
// opens its stream with one init line, which names the permission mode, and
// a process may answer several turns after it. A result with no good init
// before it came from a turn whose mode nobody saw, so it is refused. Keep
// one AgyStream per process, not per turn.
type AgyStream struct{ opened bool }

// Check reads the next non-blank line: agyEventCheck's verdict, and the
// refusal of a result that no good init came before.
func (s *AgyStream) Check(line []byte) (kind, refusal string, ok bool) {
	kind, refusal, ok = agyEventCheck(line)
	switch {
	case !ok || refusal != "":
		s.opened = false
	case kind == "init":
		s.opened = true
	case kind == "result" && !s.opened:
		refusal = "a result with no init before it"
	}
	return kind, refusal, ok
}

// agyEventCheck reads one non-blank stream line. It returns the line's
// kind and, when the line must fail the turn, a refusal that follows
// "agy emitted ". ok is false when the line is not a JSON object of the
// expected shape; the reader reports that as invalid JSON. The kinds
// "result" and "error" pass with no refusal: the reader reads them.
func agyEventCheck(line []byte) (kind, refusal string, ok bool) {
	var ev struct {
		Event      string `json:"event"`
		StepType   string `json:"step_type"`
		StepUpdate *struct {
			StepType string `json:"step_type"`
			ToolName string `json:"tool_name"`
		} `json:"step_update"`
		Init *struct {
			PermissionMode string `json:"permission_mode"`
		} `json:"init"`
	}
	if err := json.Unmarshal(line, &ev); err != nil {
		return "", "", false
	}
	var whole any
	if err := json.Unmarshal(line, &whole); err != nil {
		return "", "", false
	}
	if _, isObject := whole.(map[string]any); !isObject {
		return "", "", false
	}
	switch {
	case ev.Event == "result" || ev.Event == "error":
		return ev.Event, "", true
	case agyToolEventKinds[ev.Event]:
		return ev.Event, fmt.Sprintf("disallowed event %q", ev.Event), true
	case ev.Event == "step_update":
		if ev.StepUpdate != nil && ev.StepUpdate.ToolName != "" {
			return ev.Event, fmt.Sprintf("a step with tool %q", ev.StepUpdate.ToolName), true
		}
		// The flat type and the nested one are both read; neither hides the other.
		types := []string{ev.StepType}
		if ev.StepUpdate != nil {
			types = append(types, ev.StepUpdate.StepType)
		}
		for _, st := range types {
			if AgyStepTypeIsAction(st) {
				return ev.Event, fmt.Sprintf("disallowed step_type %q", st), true
			}
		}
		for _, st := range types {
			if !agyQuietStepTypes[st] {
				return ev.Event, fmt.Sprintf("unknown step_type %q", st), true
			}
		}
	case ev.Event == "init":
		// The turn must run in the mode that asks before any tool: in a
		// mode that does not ask, a tool our deny rules do not name could run.
		mode := ""
		if ev.Init != nil {
			mode = ev.Init.PermissionMode
		}
		if mode != AgyPermissionMode {
			return ev.Event, fmt.Sprintf("a turn in permission mode %q", mode), true
		}
	case !agyQuietKinds[ev.Event]:
		return ev.Event, fmt.Sprintf("unknown event %q", ev.Event), true
	}
	if agyHoldsToolBlock(whole) {
		return ev.Event, fmt.Sprintf("a tool block in a %q event", ev.Event), true
	}
	return ev.Event, "", true
}

// AgyStepTypeIsAction says whether a step's type names a tool, a command
// or an action.
func AgyStepTypeIsAction(stepType string) bool {
	s := strings.ToLower(stepType)
	return strings.Contains(s, "tool") || strings.Contains(s, "command") || strings.Contains(s, "action")
}

func agyHoldsToolBlock(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if agyToolKeys[k] {
				return true
			}
			if k == "type" {
				if s, isText := child.(string); isText && agyToolTypes[s] {
					return true
				}
			}
			if agyHoldsToolBlock(child) {
				return true
			}
		}
	case []any:
		for _, child := range x {
			if agyHoldsToolBlock(child) {
				return true
			}
		}
	}
	return false
}

// AgyLockedSettings is passed to `agy --settings=...` by every agy caller:
// each action of agy's own tools is denied for the child session only
// (never saved). The rules use the documented action(target) form: agy
// ignores a rule it cannot parse, and under a bare "*" it once read a file
// and gave its text back. It names no other key, since agy exits on a
// setting it does not know (1.5 refuses "disableAllHooks").
// https://antigravity.google/docs/permissions.md
const AgyLockedSettings = `{"permissions":{"deny":["read_file(*)","write_file(*)","read_url(*)","execute_url(*)","download_url(*)","command(*)","mcp(*)"]}}`

// AgyArgs is the argv after the binary that every agy caller uses: pando
// tend, job steps, sprig, and the oracle's port (pinned by
// clients/fixtures/agy_stream/argv.json). No --mode: agy warns that a mode
// has no effect with slash commands off.
func AgyArgs(model string) []string {
	args := []string{
		"--disable-slash-commands",
		"--settings=" + AgyLockedSettings,
		"--input-format", "stream-json",
		"--output-format", "stream-json",
	}
	if model != "" {
		args = append(args, "--model="+model)
	}
	return args
}
