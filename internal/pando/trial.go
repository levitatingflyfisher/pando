package pando

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A trial (`tend --profile NAME --trial N --report FILE`) asks the profile's
// own summarizer, built the way tend builds it, for up to N pending nodes
// (leaves first, then a few parents) and
// keeps every line in memory. It writes nothing to the store; it writes
// the report, and with --pairs the lines of the first five nodes. It
// prints numbers only. The first node is a preflight: an empty reply, a
// reply cut at the token limit, a call past the wall time or a failed call
// stops the trial at once, so a setup error costs one call, not N.

// trialPairs is how many lines --pairs writes.
const trialPairs = 5

// Kept counts: the ids, dates and numbers of a source that a line keeps.
var (
	cmdIDRe   = regexp.MustCompile(`\bcmd-[0-9a-f]{4,}\b`)
	boardIDRe = regexp.MustCompile(`\bboard-\d{4}\b`)
	// Commit hex: 7 to 40 hex characters with a digit and a letter, not
	// after a word character or a dash (the hex of a cmd- id is not a
	// commit). The first group is the character before.
	hexRe     = regexp.MustCompile(`(^|[^\w-])([0-9a-f]{7,40})\b`)
	isoDateRe = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`)
	dayMonRe  = regexp.MustCompile(`(?i)\b(\d{1,2}) (jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*`)
	numberRe  = regexp.MustCompile(`\d+(\.\d+)?`)
)

func wordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func hexIDs(text string) []string {
	var out []string
	for _, m := range hexRe.FindAllStringSubmatch(text, -1) {
		h := m[2]
		if strings.ContainsAny(h, "0123456789") && strings.ContainsAny(h, "abcdef") {
			out = append(out, h)
		}
	}
	return out
}

func idsOf(text string) map[string]bool {
	out := map[string]bool{}
	for _, s := range cmdIDRe.FindAllString(text, -1) {
		out[s] = true
	}
	for _, s := range boardIDRe.FindAllString(text, -1) {
		out[s] = true
	}
	for _, s := range hexIDs(text) {
		out[s] = true
	}
	return out
}

func datesOf(text string) map[string]bool {
	out := map[string]bool{}
	for _, s := range isoDateRe.FindAllString(text, -1) {
		out[s] = true
	}
	for _, m := range dayMonRe.FindAllStringSubmatch(text, -1) {
		day := strings.TrimLeft(m[1], "0")
		out[day+" "+strings.ToLower(m[2])] = true
	}
	return out
}

// numbersOf is the numbers that are not part of an id or a date: digits,
// with a decimal part, not after a word character or a dot and not before
// a word character.
func numbersOf(text string) map[string]bool {
	for _, re := range []*regexp.Regexp{cmdIDRe, boardIDRe, isoDateRe, dayMonRe} {
		text = re.ReplaceAllString(text, " ")
	}
	for _, h := range hexIDs(text) {
		text = strings.ReplaceAll(text, h, " ")
	}
	out := map[string]bool{}
	for _, ix := range numberRe.FindAllStringSubmatchIndex(text, -1) {
		a, b := ix[0], ix[1]
		if a > 0 && (wordByte(text[a-1]) || text[a-1] == '.') {
			continue
		}
		if b < len(text) && wordByte(text[b]) {
			if ix[2] < 0 {
				continue
			}
			b = ix[2] // "1.5x": the whole part alone, before the dot
		}
		out[text[a:b]] = true
	}
	return out
}

// kept is [in the source, of those in the line] for ids, dates, numbers.
type kept struct {
	IDs, Dates, Numbers [2]int
}

func keptOf(source, line string) kept {
	pair := func(src, got map[string]bool) [2]int {
		n := 0
		for s := range src {
			if got[s] {
				n++
			}
		}
		return [2]int{len(src), n}
	}
	return kept{pair(idsOf(source), idsOf(line)), pair(datesOf(source), datesOf(line)), pair(numbersOf(source), numbersOf(line))}
}

// trialNode is one node of the report: counts only, never text.
type trialNode struct {
	ID      string  `json:"id"`
	Level   int     `json:"level"`
	Op      string  `json:"op"`
	Seconds float64 `json:"seconds"`
	Calls   int     `json:"calls"`
	// Reasks is how many of the calls were the short re-ask for a line
	// that was too long; ReaskSeconds is their share of Seconds.
	Reasks       int     `json:"reasks"`
	ReaskSeconds float64 `json:"reask_seconds"`
	// Stop is the trial's reading: stop (a line came), length (cut at the
	// token limit), empty (no text), timeout (past the wall time), error
	// (the call failed), or a refusal stop the server named.
	Stop string `json:"stop"`
	// ServerStop is the stop reason the server gave on the node's last
	// call, as it gave it.
	ServerStop string `json:"server_stop"`
	Bytes      int    `json:"bytes"`
	Cap        int    `json:"cap"`
	Clipped    bool   `json:"clipped"`
	// IDs, Dates and Numbers are kept on the whole line, header and
	// content, as a reader sees it; the Content ones on the model's part
	// alone.
	IDs            [2]int `json:"ids"`
	Dates          [2]int `json:"dates"`
	Numbers        [2]int `json:"numbers"`
	ContentIDs     [2]int `json:"content_ids"`
	ContentDates   [2]int `json:"content_dates"`
	ContentNumbers [2]int `json:"content_numbers"`
	HeaderBytes    int    `json:"header_bytes"`
	// SourceBytes is the node's source; ModelBytes what the model read of
	// it after the code pre-pass (a merge reads its two lines whole).
	SourceBytes int `json:"source_bytes"`
	ModelBytes  int `json:"model_bytes"`
}

type trialTotals struct {
	Nodes        int            `json:"nodes"`
	OK           int            `json:"ok"`
	Clipped      int            `json:"clipped"`
	Stops        map[string]int `json:"stops"`
	Calls        int            `json:"calls"`
	Reasks       int            `json:"reasks"`
	ReaskSeconds float64        `json:"reask_seconds"`
	FitFirstTry  int            `json:"fit_first_try"`
	SecondsTotal float64        `json:"seconds_total"`
	SecondsMean  float64        `json:"seconds_per_node_mean"`
	SecondsMed   float64        `json:"seconds_per_node_median"`
	BytesPerCap  float64        `json:"bytes_per_cap_mean"`
	IDs          [2]int         `json:"ids"`
	Dates        [2]int         `json:"dates"`
	Numbers      [2]int         `json:"numbers"`
	ContentIDs   [2]int         `json:"content_ids"`
	ContentDates [2]int         `json:"content_dates"`
	ContentNums  [2]int         `json:"content_numbers"`
	SourceBytes  int            `json:"source_bytes"`
	ModelBytes   int            `json:"model_bytes"`
}

type trialReport struct {
	Format     int    `json:"format"`
	Setup      string `json:"setup"`
	Stratified bool   `json:"stratified,omitempty"`
	// Stopped says why the trial stopped before N nodes; "" when it ran.
	Stopped string       `json:"stopped"`
	Asked   int          `json:"asked"`
	Pending int          `json:"pending"`
	Nodes   []trialNode  `json:"nodes"`
	Totals  *trialTotals `json:"totals"`
}

type trialPair struct {
	ID   string `json:"id"`
	Cap  int    `json:"cap"`
	Line string `json:"line"`
}

func round3(f float64) float64 { return float64(int64(f*1000+0.5)) / 1000 }

func totalsOf(nodes []trialNode) *trialTotals {
	t := &trialTotals{Nodes: len(nodes), Stops: map[string]int{}}
	var secs []float64
	var ratio float64
	for _, n := range nodes {
		t.Stops[n.Stop]++
		t.Calls += n.Calls
		t.Reasks += n.Reasks
		t.ReaskSeconds += n.ReaskSeconds
		t.SourceBytes += n.SourceBytes
		t.ModelBytes += n.ModelBytes
		t.SecondsTotal += n.Seconds
		if n.Clipped {
			t.Clipped++
		}
		if n.Stop != "stop" || n.Clipped {
			continue
		}
		t.OK++
		if n.Calls == 1 && n.Bytes <= n.Cap {
			t.FitFirstTry++
		}
		secs = append(secs, n.Seconds)
		ratio += float64(n.Bytes) / float64(n.Cap)
		for i := range 2 {
			t.IDs[i] += n.IDs[i]
			t.Dates[i] += n.Dates[i]
			t.Numbers[i] += n.Numbers[i]
			t.ContentIDs[i] += n.ContentIDs[i]
			t.ContentDates[i] += n.ContentDates[i]
			t.ContentNums[i] += n.ContentNumbers[i]
		}
	}
	t.SecondsTotal = round3(t.SecondsTotal)
	t.ReaskSeconds = round3(t.ReaskSeconds)
	if len(secs) > 0 {
		slices.Sort(secs)
		sum := 0.0
		for _, s := range secs {
			sum += s
		}
		t.SecondsMean = round3(sum / float64(len(secs)))
		mid := len(secs) / 2
		t.SecondsMed = secs[mid]
		if len(secs)%2 == 0 {
			t.SecondsMed = round3((secs[mid-1] + secs[mid]) / 2)
		}
		t.BytesPerCap = round3(ratio / float64(len(secs)))
	}
	return t
}

// callRecord is what the trial sees of a node's calls: how many, how many
// were re-asks and their seconds, and the last one's stop reason and
// emptiness.
type callRecord struct {
	calls     int
	reasks    int
	reaskSecs float64
	stop      string
	empty     bool
}

// readStop is the trial's stop reason for a node.
func readStop(rec callRecord, line string, err error) string {
	switch {
	case errors.Is(err, ErrTimedOut):
		return "timeout"
	case err != nil:
		return "error"
	case rec.stop == "length" || rec.stop == "max_tokens":
		return "length"
	case refusalStops[rec.stop]:
		return rec.stop
	case rec.empty || strings.HasPrefix(line, ClipMarker):
		return "empty"
	}
	return "stop"
}

// cliShowProfile prints the resolved settings of the profile's summarizer,
// with no key. It calls no model.
func cliShowProfile(env CLIEnv, f cliFlags) int {
	if env.NewSummarizer == nil {
		fmt.Fprintln(env.Err, "no model is set up for tend")
		return 1
	}
	s, err := env.NewSummarizer(f.profile)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	ms, ok := s.(*ModelSummarizer)
	if !ok || ms.Setup == "" {
		fmt.Fprintln(env.Err, "this summarizer has no setup to show")
		return 1
	}
	fmt.Fprintln(env.Out, ms.Setup)
	return 0
}

// outsideData checks that a file the trial writes is outside the data
// home, where the stores live.
func outsideData(env CLIEnv, data, path string) bool {
	out, err := realPath(path)
	if err == nil {
		var home string
		if home, err = realPath(data); err == nil && within(out, home) {
			fmt.Fprintf(env.Err, "%s is inside the data home %s: pick a file outside it\n", path, data)
			return false
		}
	}
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return false
	}
	return true
}

// cliTrial is `tend --profile NAME --trial N --report FILE [--pairs FILE]`.
func cliTrial(env CLIEnv, data, dir string, f cliFlags) int {
	if !outsideData(env, data, f.report) || (f.pairs != "" && !outsideData(env, data, f.pairs)) {
		return 1
	}
	leaves, parents, counts, err := readyNodes(dir)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	pending := 0
	for _, c := range counts {
		pending += c.pending
	}
	var picked []readyNode
	if f.hasTrialStratified {
		picked = pickTrialStratified(leaves, parents, f.trial)
	} else {
		picked = pickTrial(leaves, parents, f.trial)
	}
	if env.NewSummarizer == nil {
		fmt.Fprintln(env.Err, "no model is set up for tend")
		return 1
	}
	s, err := env.NewSummarizer(f.profile)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	ms, ok := s.(*ModelSummarizer)
	if !ok {
		fmt.Fprintln(env.Err, "a trial needs a model summarizer")
		return 1
	}
	// The trial's own summarizer: no usage file (that lives in the store),
	// no budget; each call is recorded for the report.
	ms.UsageDir = ""
	ms.SetBudget(0)
	applyStoreMode(ms, dir, f.mode)
	shortenSys := ms.prompts().Shorten
	var rec callRecord
	inner := ms.Call
	ms.Call = func(ctx context.Context, system, prompt string) (string, CallUsage, error) {
		start := time.Now()
		text, u, err := inner(ctx, system, prompt)
		rec.calls++
		if system == shortenSys || system == promptShorten || system == promptCorpusShorten {
			rec.reasks++
			rec.reaskSecs += time.Since(start).Seconds()
		}
		rec.stop, rec.empty = u.Stop, err == nil && oneLine(text) == ""
		return text, u, err
	}
	setup := ms.Setup
	if setup == "" {
		setup = "profile " + f.profile
	}
	fmt.Fprintln(env.Out, setup)
	rep := trialReport{Format: 2, Setup: setup, Stratified: f.hasTrialStratified, Asked: f.trial, Pending: pending, Nodes: []trialNode{}}
	var pairs []trialPair
	ctx := context.Background()
	timeout := ms.Timeout
	if timeout <= 0 {
		timeout = CompactTimeout
	}
	for k, p := range picked {
		if !ms.ProceedWait(ctx, CardWait) {
			rep.Stopped = fmt.Sprintf("the card stayed busy for %s", CardWait)
			if k == 0 {
				fmt.Fprintf(env.Err, "%s; no node was asked. Run the trial again later.\n", rep.Stopped)
			} else {
				fmt.Fprintf(env.Err, "%s; %d of %d nodes were asked. Run the trial again later.\n", rep.Stopped, k, len(picked))
			}
			break
		}
		rec = callRecord{}
		start := time.Now()
		var line, source, op string
		modelBytes := 0
		if p.job.ID.L == 0 {
			op, source = "compress", p.job.Msg.Text
			modelBytes = len(prePass(source))
			line, err = ms.Compress(ctx, p.job.Msg, p.job.Limit)
		} else {
			op = "merge"
			source = unclip(p.job.Left) + "\n" + unclip(p.job.Right)
			modelBytes = len(source)
			line, err = ms.Merge(ctx, p.job.ID, p.job.Left, p.job.Right, p.job.Limit)
		}
		n := trialNode{ID: p.id(), Level: p.job.ID.L, Op: op, Seconds: round3(time.Since(start).Seconds()),
			Calls: rec.calls, Reasks: rec.reasks, ReaskSeconds: round3(rec.reaskSecs), Stop: readStop(rec, line, err), ServerStop: rec.stop,
			Bytes: len(line), Cap: p.job.Limit, Clipped: strings.HasPrefix(line, ClipMarker),
			SourceBytes: len(source), ModelBytes: modelBytes}
		if err == nil && !n.Clipped {
			whole := line
			if p.h != "" {
				whole = p.h + " " + line
				n.HeaderBytes = len(p.h) + 1
			}
			k := keptOf(source, whole)
			n.IDs, n.Dates, n.Numbers = k.IDs, k.Dates, k.Numbers
			ck := keptOf(source, line)
			n.ContentIDs, n.ContentDates, n.ContentNumbers = ck.IDs, ck.Dates, ck.Numbers
			if len(pairs) < trialPairs {
				pairs = append(pairs, trialPair{ID: n.ID, Cap: n.Cap, Line: line})
			}
		}
		rep.Nodes = append(rep.Nodes, n)
		if k == 0 && (n.Stop != "stop" || n.Clipped) {
			rep.Stopped = fmt.Sprintf("preflight: the first node's stop reason is %s", n.Stop)
			fmt.Fprintf(env.Err, "preflight failed on node %s: stop reason %s, after %d call(s) in %.1fs.\n%s\n",
				n.ID, n.Stop, n.Calls, n.Seconds, setup)
			fmt.Fprintln(env.Err, preflightHint(n.Stop, timeout, err))
			break
		}
	}
	rep.Totals = totalsOf(rep.Nodes)
	if err := writeJSONFile(f.report, rep); err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	if f.pairs != "" {
		if pairs == nil {
			pairs = []trialPair{}
		}
		if err := writeJSONFile(f.pairs, struct {
			Setup string      `json:"setup"`
			Pairs []trialPair `json:"pairs"`
		}{setup, pairs}); err != nil {
			fmt.Fprintln(env.Err, err)
			return 1
		}
	}
	t := rep.Totals
	fmt.Fprintf(env.Out, "trial: %d of %d nodes asked, ok %d, clipped %d, stops %s, calls %d (re-asks %d, %.3f s), fit first try %d, seconds mean %.3f median %.3f, bytes/cap %.3f, kept ids %d/%d dates %d/%d numbers %d/%d, content ids %d/%d dates %d/%d numbers %d/%d, source bytes %d, after the pre-pass %d\n",
		t.Nodes, f.trial, t.OK, t.Clipped, stopsLine(t.Stops), t.Calls, t.Reasks, t.ReaskSeconds, t.FitFirstTry, t.SecondsMean, t.SecondsMed, t.BytesPerCap,
		t.IDs[1], t.IDs[0], t.Dates[1], t.Dates[0], t.Numbers[1], t.Numbers[0],
		t.ContentIDs[1], t.ContentIDs[0], t.ContentDates[1], t.ContentDates[0], t.ContentNums[1], t.ContentNums[0],
		t.SourceBytes, t.ModelBytes)
	fmt.Fprintf(env.Out, "report: %s\n", f.report)
	if rep.Stopped != "" {
		return 1
	}
	return 0
}

func stopsLine(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}

// preflightHint is one plain line on what a stop reason means. An error's
// own text is cut short: it is the server's or the runner's text.
func preflightHint(stop string, timeout time.Duration, err error) string {
	switch stop {
	case "length":
		return "The reply was cut at the token limit. A thinking model spent max_tokens on its reasoning: remove max_tokens from the profile or raise it."
	case "empty":
		return "The model gave no text. If it is a thinking model, check max_tokens and thinking in the profile."
	case "timeout":
		return fmt.Sprintf("The call ran past its wall time of %s. Check the server, or raise timeout_s in the profile.", timeout)
	case "error":
		msg := ""
		if err != nil {
			msg = clip(oneLine(err.Error()), 160)
		}
		return "The call failed: " + msg
	}
	return "The model declined the question (" + stop + ")."
}

// trialFlagsErr checks the trial's flags; "" when they fit.
func trialFlagsErr(verb string, f cliFlags) string {
	if f.hasTrial && f.hasTrialStratified {
		return "give --trial or --trial-stratified, not both"
	}
	has := f.hasTrial || f.hasTrialStratified
	flagName := "--trial"
	if f.hasTrialStratified {
		flagName = "--trial-stratified"
	}
	if has && f.trial == 0 {
		return flagName + " needs a number above 0"
	}
	if (has || f.showProfile) && verb != "tend" {
		if has {
			return flagName + " goes with tend"
		}
		return "--show-profile goes with tend"
	}
	if (f.report != "" || f.pairs != "") && !has {
		return "--report and --pairs go with tend --trial"
	}
	if !has {
		return ""
	}
	switch {
	case f.report == "":
		return flagName + " needs --report FILE"
	case f.profile == "":
		return flagName + " needs --profile NAME"
	case f.dry:
		return flagName + " excludes --dry-run"
	case f.redo || f.hasLevel:
		return flagName + " excludes --redo-clipped and --redo-level"
	case f.max > 0:
		return flagName + " excludes --max: it makes at most 5 calls a node"
	case f.showProfile:
		return flagName + " excludes --show-profile"
	}
	if filepath.Clean(f.report) == filepath.Clean(f.pairs) {
		return "--report and --pairs need two files"
	}
	return ""
}

// pickTrial takes up to n nodes: leaves first, then a few parents (a
// fifth of n, at least one). When the leaves run short, parents fill the
// rest.
func pickTrial(leaves, parents []readyNode, n int) []readyNode {
	np := min(len(parents), max(1, n/5))
	nl := min(len(leaves), n-np)
	np = min(len(parents), n-nl)
	out := append([]readyNode(nil), leaves[:nl]...)
	return append(out, parents[:np]...)
}

// pickTrialStratified deterministically selects up to n pending nodes across
// independent strata: root and every branch (SubStores), level-0 leaves and
// higher-level merges, with evenly spaced indices inside each bucket so
// different models are evaluated on the exact same representative sample.
func pickTrialStratified(leaves, parents []readyNode, n int) []readyNode {
	if n <= 0 || (len(leaves) == 0 && len(parents) == 0) {
		return nil
	}
	var nl, np int
	switch {
	case len(leaves) == 0:
		np = min(len(parents), n)
	case len(parents) == 0:
		nl = min(len(leaves), n)
	case n == 1:
		nl = 1
	default:
		np = min(len(parents), max(1, n/3))
		nl = min(len(leaves), n-np)
		np = min(len(parents), n-nl)
	}

	pl := stratifiedByStore(leaves, nl)
	pp := stratifiedParents(parents, np)

	// Interleave leaves and parents (starting with a leaf for preflight) so
	// both the full trial and --pairs sample across ops, stores and levels.
	out := make([]readyNode, 0, len(pl)+len(pp))
	li, pi := 0, 0
	for li < len(pl) || pi < len(pp) {
		for k := 0; k < 2 && li < len(pl); k++ {
			out = append(out, pl[li])
			li++
		}
		if pi < len(pp) {
			out = append(out, pp[pi])
			pi++
		}
	}
	return out
}

// spacedPick returns k deterministically spaced items across items.
func spacedPick(items []readyNode, k int) []readyNode {
	if k <= 0 || len(items) == 0 {
		return nil
	}
	if k >= len(items) {
		return append([]readyNode(nil), items...)
	}
	if k == 1 {
		return []readyNode{items[0]}
	}
	out := make([]readyNode, 0, k)
	for j := 0; j < k; j++ {
		idx := j * (len(items) - 1) / (k - 1)
		out = append(out, items[idx])
	}
	return out
}

// roundRobinSpaced distributes target picks round-robin across buckets,
// takes evenly spaced items from each bucket, and interleaves the picks.
func roundRobinSpaced(buckets [][]readyNode, target int) []readyNode {
	if target <= 0 || len(buckets) == 0 {
		return nil
	}
	alloc := make([]int, len(buckets))
	assigned := 0
	for assigned < target {
		progressed := false
		for i, b := range buckets {
			if assigned >= target {
				break
			}
			if alloc[i] < len(b) {
				alloc[i]++
				assigned++
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	picked := make([][]readyNode, len(buckets))
	maxLen := 0
	for i, b := range buckets {
		picked[i] = spacedPick(b, alloc[i])
		if len(picked[i]) > maxLen {
			maxLen = len(picked[i])
		}
	}
	out := make([]readyNode, 0, assigned)
	for round := 0; round < maxLen; round++ {
		for _, p := range picked {
			if round < len(p) {
				out = append(out, p[round])
			}
		}
	}
	return out
}

// stratifiedByStore groups nodes by SubStore rel in deterministic order and
// draws target spaced items round-robin across stores.
func stratifiedByStore(nodes []readyNode, target int) []readyNode {
	if target <= 0 || len(nodes) == 0 {
		return nil
	}
	var order []string
	byRel := map[string][]readyNode{}
	for _, nd := range nodes {
		if _, seen := byRel[nd.rel]; !seen {
			order = append(order, nd.rel)
		}
		byRel[nd.rel] = append(byRel[nd.rel], nd)
	}
	buckets := make([][]readyNode, 0, len(order))
	for _, rel := range order {
		buckets = append(buckets, byRel[rel])
	}
	return roundRobinSpaced(buckets, target)
}

// stratifiedParents groups merge nodes by (SubStore, level), interleaves
// stores first and levels second, and draws target spaced items.
func stratifiedParents(parents []readyNode, target int) []readyNode {
	if target <= 0 || len(parents) == 0 {
		return nil
	}
	type storeLevels struct {
		levels []int
		byLvl  map[int][]readyNode
	}
	var storeOrder []string
	byStore := map[string]*storeLevels{}
	for _, nd := range parents {
		sl, ok := byStore[nd.rel]
		if !ok {
			sl = &storeLevels{byLvl: map[int][]readyNode{}}
			byStore[nd.rel] = sl
			storeOrder = append(storeOrder, nd.rel)
		}
		lvl := nd.job.ID.L
		if _, seen := sl.byLvl[lvl]; !seen {
			sl.levels = append(sl.levels, lvl)
		}
		sl.byLvl[lvl] = append(sl.byLvl[lvl], nd)
	}
	maxLvls := 0
	for _, rel := range storeOrder {
		sl := byStore[rel]
		slices.Sort(sl.levels)
		if len(sl.levels) > maxLvls {
			maxLvls = len(sl.levels)
		}
	}
	var buckets [][]readyNode
	for li := 0; li < maxLvls; li++ {
		for _, rel := range storeOrder {
			sl := byStore[rel]
			if li < len(sl.levels) {
				buckets = append(buckets, sl.byLvl[sl.levels[li]])
			}
		}
	}
	return roundRobinSpaced(buckets, target)
}
