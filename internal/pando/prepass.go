package pando

import (
	"fmt"
	"regexp"
	"strings"
)

// The pre-pass: code, not the model, takes out of a message what a summary
// never needs, before the model reads it. A long fenced block (tool output,
// a pasted file) and a long run of log lines keep their first and last
// PrePassKeep lines and a "[N lines cut]" line; a long line said again in
// the same message is cut, and a run of such cuts is one "[N repeated
// lines cut]" line. Prose is never cut. The model's fallback, a clipped
// copy of the source, still clips the whole source.

// PrePassLong is the most lines a block or a log run keeps whole.
const PrePassLong = 10

// PrePassKeep is how many lines a cut block keeps at each end.
const PrePassKeep = 3

// prePassRepeat is the shortest line that is cut when said again.
const prePassRepeat = 20

var logLineRe = regexp.MustCompile(`^\s*(\[?\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}|\[?\d{2}:\d{2}:\d{2}|(TRACE|DEBUG|INFO|WARN|WARNING|ERROR|FATAL)\b|at \S+\(|#\d+ )`)

// prePass is s with the long blocks, the log runs and the repeated lines
// cut.
func prePass(s string) string {
	in := strings.Split(s, "\n")
	var out []string
	for i := 0; i < len(in); {
		ln := in[i]
		if strings.HasPrefix(strings.TrimSpace(ln), "```") {
			end := i + 1
			for end < len(in) && !strings.HasPrefix(strings.TrimSpace(in[end]), "```") {
				end++
			}
			out = append(out, ln)
			out = append(out, cutRun(in[i+1:min(end, len(in))])...)
			if end < len(in) {
				out = append(out, in[end])
			}
			i = end + 1
			continue
		}
		if logLineRe.MatchString(ln) {
			end := i
			for end < len(in) && logLineRe.MatchString(in[end]) {
				end++
			}
			out = append(out, cutRun(in[i:end])...)
			i = end
			continue
		}
		out = append(out, ln)
		i++
	}
	return strings.Join(cutRepeats(out), "\n")
}

// cutRun is a run of lines, cut to its ends when it is long.
func cutRun(run []string) []string {
	if len(run) <= PrePassLong {
		return run
	}
	out := append([]string(nil), run[:PrePassKeep]...)
	out = append(out, fmt.Sprintf("[%d lines cut]", len(run)-2*PrePassKeep))
	return append(out, run[len(run)-PrePassKeep:]...)
}

// cutRepeats drops a long line said before in the same text.
func cutRepeats(lines []string) []string {
	seen := map[string]bool{}
	var out []string
	dropped := 0
	flush := func() {
		if dropped > 0 {
			out = append(out, fmt.Sprintf("[%d repeated lines cut]", dropped))
			dropped = 0
		}
	}
	for _, ln := range lines {
		key := strings.TrimSpace(ln)
		if len(key) >= prePassRepeat {
			if seen[key] {
				dropped++
				continue
			}
			seen[key] = true
		}
		flush()
		out = append(out, ln)
	}
	flush()
	return out
}
