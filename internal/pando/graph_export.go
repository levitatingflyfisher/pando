package pando

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// AllNodes returns a shallow copy of every built tree node in c.
func (c *Chat) AllNodes() map[NodeID]Node {
	out := make(map[NodeID]Node, len(c.nodes))
	for k, v := range c.nodes {
		out[k] = v
	}
	return out
}

// GraphExportOpts configures ExportGraph.
type GraphExportOpts struct {
	StoreName string
	// VaultDir, when set, also attaches standalone Obsidian notes from the vault
	// that are not yet in the store as obsidian nodes in the graph.
	VaultDir string
}

// GraphData is the serializable graph representation consumed by `pando ui`
// and static graph deployments.
type GraphData struct {
	Version   string      `json:"version"`
	Store     string      `json:"store"`
	Mode      string      `json:"mode"`
	Generated string      `json:"generated"`
	Stats     GraphStats  `json:"stats"`
	Branches  []string    `json:"branches"`
	Nodes     []GraphNode `json:"nodes"`
	Edges     []GraphEdge `json:"edges"`
}

// GraphStats summarizes the exported memory graph.
type GraphStats struct {
	Branches      int `json:"branches"`
	SummaryNodes  int `json:"summary_nodes"`
	VerbatimLeafs int `json:"verbatim_leaves"`
	ObsidianNotes int `json:"obsidian_notes"`
	Entities      int `json:"entities"`
	Edges         int `json:"edges"`
}

// GraphMessage is one verbatim message unfolded beneath a summary node.
type GraphMessage struct {
	ID       int64  `json:"id"`
	NodeID   string `json:"node_id"`
	Kind     string `json:"kind"`
	Date     string `json:"date"`
	Who      string `json:"who,omitempty"`
	Text     string `json:"text"`
	NotePath string `json:"note_path,omitempty"`
}

// GraphNode is one vertex in the Obsidian-style memory graph.
type GraphNode struct {
	ID         string         `json:"id"`
	Label      string         `json:"label"`
	Title      string         `json:"title"`
	Type       string         `json:"type"` // branch, summary, leaf, obsidian, entity
	Branch     string         `json:"branch"`
	Mode       string         `json:"mode"`
	Level      int            `json:"level"`
	Date       string         `json:"date"`
	Span       string         `json:"span,omitempty"`
	PandoID    string         `json:"pando_id,omitempty"`
	Header     string         `json:"header,omitempty"`
	Summary    string         `json:"summary,omitempty"`
	Verbatim   string         `json:"verbatim,omitempty"`
	Markdown   string         `json:"markdown,omitempty"`
	SourcePath string         `json:"source_path,omitempty"`
	InView     bool           `json:"in_view,omitempty"`
	Tags       []string       `json:"tags,omitempty"`
	Wikilinks  []string       `json:"wikilinks,omitempty"`
	Children   []string       `json:"children,omitempty"`
	Messages   []GraphMessage `json:"messages,omitempty"`
}

// GraphEdge connects two GraphNodes.
type GraphEdge struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Kind   string `json:"kind"` // branch, summarizes, unfolds, wikilink, mentions, tagged
}

var (
	graphWikiRe = regexp.MustCompile(`\[\[([^\]|#]+)(?:#[^\]|]+)?(?:\|[^\]]+)?\]\]`)
	graphTagRe  = regexp.MustCompile(`(?:^|[\s(])#([A-Za-z][A-Za-z0-9/_-]{1,40})\b`)
	obsNoteRe   = regexp.MustCompile(`^\[obsidian:([^\]]+)\]\s*`)
)

// ExtractWikilinks returns unique [[wikilink]] targets in order of appearance.
func ExtractWikilinks(text string) []string {
	matches := graphWikiRe.FindAllStringSubmatch(text, -1)
	seen := map[string]bool{}
	var out []string
	for _, m := range matches {
		t := strings.TrimSpace(m[1])
		if t == "" || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
	}
	return out
}

// ExtractTags returns unique #tags (without leading #) in order of appearance.
func ExtractTags(text string) []string {
	matches := graphTagRe.FindAllStringSubmatch(text, -1)
	seen := map[string]bool{}
	var out []string
	for _, m := range matches {
		t := strings.TrimSpace(m[1])
		if t == "" || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
	}
	return out
}

// ExtractRefs exposes Pando's deterministic reference extractor (commits, dates, IDs).
func ExtractRefs(text string) []string {
	return refsOf(text)
}

// ContentHash returns a short deterministic SHA-256 hex digest for text.
func ContentHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:12])
}

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		case r == '-' || r == '_' || r == ' ' || r == '/' || r == '.':
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		return "item"
	}
	return res
}

// ExportGraph builds a full Obsidian-style memory graph from storeDir and all
// of its branches, ready for interactive visualization or JSON export.
func ExportGraph(storeDir string, opts GraphExportOpts) (*GraphData, error) {
	storeName := opts.StoreName
	if storeName == "" {
		storeName = filepath.Base(storeDir)
	}
	mode := StoreMode(storeDir)
	g := &GraphData{
		Version:  "1.0",
		Store:    storeName,
		Mode:     mode,
		Branches: []string{"root"},
	}

	nodeIdx := map[string]int{}
	edgeSeen := map[string]bool{}
	addNode := func(n GraphNode) {
		if idx, ok := nodeIdx[n.ID]; ok {
			g.Nodes[idx] = n
			return
		}
		nodeIdx[n.ID] = len(g.Nodes)
		g.Nodes = append(g.Nodes, n)
	}
	addEdge := func(src, dst, kind string) {
		if src == "" || dst == "" || src == dst {
			return
		}
		key := src + "\x00" + dst + "\x00" + kind
		if edgeSeen[key] {
			return
		}
		edgeSeen[key] = true
		g.Edges = append(g.Edges, GraphEdge{Source: src, Target: dst, Kind: kind})
	}

	entityRefs := map[string]map[string]bool{}
	entityLabel := map[string]string{}
	entityDate := map[string]string{}
	noteTitleToID := map[string]string{}

	registerEntity := func(raw, nodeID, date, kind string) {
		clean := strings.TrimSpace(raw)
		if clean == "" {
			return
		}
		slug := slugify(clean)
		eid := "entity:" + slug
		if entityRefs[eid] == nil {
			entityRefs[eid] = map[string]bool{}
			entityLabel[eid] = clean
			entityDate[eid] = date
		}
		if date != "" && (entityDate[eid] == "" || date < entityDate[eid]) {
			entityDate[eid] = date
		}
		entityRefs[eid][nodeID] = true
		addEdge(nodeID, eid, kind)
	}

	type scopeSpec struct {
		name string
		dir  string
	}
	scopes := []scopeSpec{{name: "root", dir: storeDir}}
	for _, b := range ListBranches(storeDir) {
		bd, err := ExistingBranch(storeDir, b)
		if err != nil {
			continue
		}
		g.Branches = append(g.Branches, b)
		scopes = append(scopes, scopeSpec{name: b, dir: bd})
	}

	var latestDate string
	trackDate := func(d string) {
		if d != "" && d > latestDate {
			latestDate = d
		}
	}

	pendingWikilinks := [][2]string{}

	for _, sc := range scopes {
		branchID := "branch:" + sc.name
		scMode := StoreMode(sc.dir)
		branchLabel := storeName + " (root)"
		if sc.name != "root" {
			branchLabel = sc.name
		}

		if !hasMain(sc.dir) {
			addNode(GraphNode{
				ID:       branchID,
				Label:    branchLabel,
				Title:    branchLabel,
				Type:     "branch",
				Branch:   sc.name,
				Mode:     scMode,
				Level:    -1,
				Summary:  "Empty branch with no messages yet.",
				Markdown: fmt.Sprintf("---\npando_id: %q\nkind: branch\nbranch: %q\nmode: %q\nreversible: true\n---\n\n# %s\n", branchID, sc.name, scMode, branchLabel),
			})
			if sc.name != "root" {
				addEdge("branch:root", branchID, "branch")
			}
			continue
		}

		c, err := OpenReadOnly(sc.dir)
		if err != nil {
			return nil, err
		}

		viewSet := map[NodeID]bool{}
		for _, id := range c.ViewLines() {
			viewSet[id] = true
		}

		// Load all verbatim messages for this scope.
		count := c.Count()
		msgs := make([]Message, count)
		for i := int64(0); i < count; i++ {
			m, err := c.Message(i)
			if err != nil {
				return nil, err
			}
			msgs[i] = m
			trackDate(m.Date)
		}

		branchDate := ""
		if len(msgs) > 0 {
			branchDate = msgs[len(msgs)-1].Date
		}
		roots := c.Roots()
		rootNames := make([]string, 0, len(roots))
		for _, r := range roots {
			rootNames = append(rootNames, r.Name())
		}
		branchSummary := fmt.Sprintf("%d messages, %d summary nodes (%s mode)", count, len(c.nodes), scMode)
		if len(roots) > 0 {
			if rn, ok := c.nodes[roots[len(roots)-1]]; ok {
				branchSummary = rn.Shown()
			}
		}

		var branchMD strings.Builder
		fmt.Fprintf(&branchMD, "---\npando_id: %q\nkind: branch\nbranch: %q\nmode: %q\ndate: %q\nmessages: %d\nreversible: true\n---\n\n# %s\n\n%s\n\n## Root Nodes\n",
			branchID, sc.name, scMode, shortDay(branchDate), count, branchLabel, branchSummary)
		for _, rn := range rootNames {
			fmt.Fprintf(&branchMD, "- [[%s-%s]]\n", sc.name, rn)
		}

		addNode(GraphNode{
			ID:       branchID,
			Label:    branchLabel,
			Title:    branchLabel,
			Type:     "branch",
			Branch:   sc.name,
			Mode:     scMode,
			Level:    -1,
			Date:     branchDate,
			Summary:  branchSummary,
			Markdown: branchMD.String(),
		})
		if sc.name != "root" {
			addEdge("branch:root", branchID, "branch")
		}

		// Build leaf / Obsidian note nodes.
		leafIDFor := func(i int64) string {
			return fmt.Sprintf("leaf:%s:%d", sc.name, i)
		}
		summaryIDFor := func(id NodeID) string {
			return fmt.Sprintf("node:%s:%s", sc.name, id.Name())
		}

		for i, m := range msgs {
			idx := int64(i)
			lid := leafIDFor(idx)
			clean := cleanText(m.Text)
			notePath := ""
			nodeType := "leaf"
			label := fmt.Sprintf("msg #%d", idx)
			title := fmt.Sprintf("%s message #%d (%s)", sc.name, idx, m.Kind)
			body := clean
			if sub := obsNoteRe.FindStringSubmatch(clean); sub != nil {
				notePath = strings.TrimSpace(sub[1])
				nodeType = "obsidian"
				base := strings.TrimSuffix(filepath.Base(notePath), ".md")
				label = base
				title = base
				body = strings.TrimSpace(clean[len(sub[0]):])
				noteTitleToID[strings.ToLower(base)] = lid
				noteTitleToID[strings.ToLower(strings.TrimSuffix(notePath, ".md"))] = lid
			} else if m.Kind == KindNote && strings.HasPrefix(clean, "# ") {
				firstLine, _, _ := strings.Cut(clean, "\n")
				heading := strings.TrimSpace(strings.TrimPrefix(firstLine, "# "))
				if heading != "" {
					label = clip(heading, 34)
					title = heading
					noteTitleToID[strings.ToLower(heading)] = lid
				}
			}

			tags := ExtractTags(body)
			wikis := ExtractWikilinks(body)
			refs := ExtractRefs(body)

			parentID := ""
			parentWiki := ""
			if idx%2 == 0 && idx+1 < count {
				pid := NodeID{L: 1, I: idx / 2}
				if _, ok := c.nodes[pid]; ok {
					parentID = pid.Name()
					parentWiki = fmt.Sprintf("%s-%s", sc.name, pid.Name())
				}
			} else if idx%2 == 1 {
				pid := NodeID{L: 1, I: idx / 2}
				if _, ok := c.nodes[pid]; ok {
					parentID = pid.Name()
					parentWiki = fmt.Sprintf("%s-%s", sc.name, pid.Name())
				}
			}

			var md strings.Builder
			fmt.Fprintf(&md, "---\npando_id: \"%d+1\"\nbranch: %q\nkind: %q\ndate: %q\nparent: %q\nreversible: true\ncontent_hash: %q\n",
				idx, sc.name, m.Kind, m.Date, parentID, ContentHash(body))
			if notePath != "" {
				fmt.Fprintf(&md, "source_note: %q\n", notePath)
			}
			if len(tags) > 0 {
				fmt.Fprintf(&md, "tags: [%s]\n", strings.Join(tags, ", "))
			}
			md.WriteString("---\n\n")
			fmt.Fprintf(&md, "# %s\n\n%s\n", title, body)
			if parentWiki != "" {
				fmt.Fprintf(&md, "\n---\nParent summary: [[%s]]\n", parentWiki)
			}

			summaryPreview := flat(body)
			if n0, ok := c.nodes[NodeID{L: 0, I: idx}]; ok {
				summaryPreview = n0.Shown()
			}
			if len(summaryPreview) > 180 {
				summaryPreview = clip(summaryPreview, 180)
			}

			addNode(GraphNode{
				ID:         lid,
				Label:      label,
				Title:      title,
				Type:       nodeType,
				Branch:     sc.name,
				Mode:       scMode,
				Level:      0,
				Date:       m.Date,
				Span:       fmt.Sprintf("%d..%d", idx, idx),
				PandoID:    fmt.Sprintf("%d+1", idx),
				Summary:    summaryPreview,
				Verbatim:   body,
				Markdown:   md.String(),
				SourcePath: notePath,
				InView:     viewSet[NodeID{L: 0, I: idx}],
				Tags:       tags,
				Wikilinks:  wikis,
			})

			for _, tag := range tags {
				registerEntity("#"+tag, lid, m.Date, "tagged")
			}
			for _, ref := range refs {
				// Keep commit hashes and board/cmd ids as entities, skip bare ISO dates so graph stays crisp.
				if strings.HasPrefix(ref, "board-") || strings.HasPrefix(ref, "cmd-") || (len(ref) >= 7 && !strings.Contains(ref, "-") && !strings.Contains(ref, " ")) {
					registerEntity(ref, lid, m.Date, "mentions")
				}
			}
			for _, wl := range wikis {
				pendingWikilinks = append(pendingWikilinks, [2]string{lid, wl})
			}
		}

		// Collect and sort all summary nodes (L >= 1) in deterministic order.
		var sumIDs []NodeID
		for id := range c.nodes {
			if id.L >= 1 {
				sumIDs = append(sumIDs, id)
			}
		}
		sort.Slice(sumIDs, func(a, b int) bool {
			if sumIDs[a].L != sumIDs[b].L {
				return sumIDs[a].L < sumIDs[b].L
			}
			return sumIDs[a].I < sumIDs[b].I
		})

		for _, id := range sumIDs {
			n := c.nodes[id]
			sid := summaryIDFor(id)
			lch, rch := id.Children()

			var childNodeIDs []string
			if id.L == 1 {
				childNodeIDs = []string{leafIDFor(lch.I), leafIDFor(rch.I)}
				addEdge(sid, leafIDFor(lch.I), "unfolds")
				addEdge(sid, leafIDFor(rch.I), "unfolds")
			} else {
				childNodeIDs = []string{summaryIDFor(lch), summaryIDFor(rch)}
				addEdge(sid, summaryIDFor(lch), "summarizes")
				addEdge(sid, summaryIDFor(rch), "summarizes")
			}

			// Collect exact verbatim messages covered by this summary node (reversible recollection!).
			first, last := id.First(), id.Last()
			if last >= count {
				last = count - 1
			}
			unfolded := make([]GraphMessage, 0, last-first+1)
			for i := first; i <= last; i++ {
				m := msgs[i]
				clean := cleanText(m.Text)
				np := ""
				if sub := obsNoteRe.FindStringSubmatch(clean); sub != nil {
					np = strings.TrimSpace(sub[1])
					clean = strings.TrimSpace(clean[len(sub[0]):])
				}
				unfolded = append(unfolded, GraphMessage{
					ID:       m.I,
					NodeID:   leafIDFor(m.I),
					Kind:     m.Kind,
					Date:     m.Date,
					Who:      m.Who,
					Text:     clean,
					NotePath: np,
				})
			}

			spanDate := ""
			if len(unfolded) > 0 {
				spanDate = unfolded[len(unfolded)-1].Date
			}
			parentName := ""
			if _, ok := c.nodes[id.Parent()]; ok {
				parentName = id.Parent().Name()
			}

			tags := ExtractTags(n.Shown())
			wikis := ExtractWikilinks(n.Shown())

			var md strings.Builder
			fmt.Fprintf(&md, "---\npando_id: %q\nbranch: %q\nkind: summary\nlevel: %d\ndate: %q\nspan: \"%d..%d\"\nparent: %q\nreversible: true\nmode: %q\n---\n\n# Summary %s (%s)\n\n",
				id.Name(), sc.name, id.L, shortDay(spanDate), first, last, parentName, scMode, id.Name(), sc.name)
			if n.H != "" {
				fmt.Fprintf(&md, "> Header: `%s`\n\n", n.H)
			}
			fmt.Fprintf(&md, "%s\n\n## Children\n", n.Text)
			if id.L == 1 {
				fmt.Fprintf(&md, "- [[%s-msg-%04d]]\n- [[%s-msg-%04d]]\n", sc.name, lch.I, sc.name, rch.I)
			} else {
				fmt.Fprintf(&md, "- [[%s-%s]]\n- [[%s-%s]]\n", sc.name, lch.Name(), sc.name, rch.Name())
			}
			if parentName != "" {
				fmt.Fprintf(&md, "\nParent: [[%s-%s]]\n", sc.name, parentName)
			}

			addNode(GraphNode{
				ID:        sid,
				Label:     fmt.Sprintf("L%d %s", id.L, id.Name()),
				Title:     fmt.Sprintf("%s summary %s (level %d, %d messages)", sc.name, id.Name(), id.L, id.Count()),
				Type:      "summary",
				Branch:    sc.name,
				Mode:      scMode,
				Level:     id.L,
				Date:      spanDate,
				Span:      fmt.Sprintf("%d..%d", first, last),
				PandoID:   id.Name(),
				Header:    n.H,
				Summary:   n.Text,
				Markdown:  md.String(),
				InView:    viewSet[id],
				Tags:      tags,
				Wikilinks: wikis,
				Children:  childNodeIDs,
				Messages:  unfolded,
			})
		}

		// Connect branch root to the top-level binary tree roots.
		for _, r := range roots {
			if r.L == 0 {
				addEdge(branchID, leafIDFor(r.I), "branch")
			} else if _, ok := c.nodes[r]; ok {
				addEdge(branchID, summaryIDFor(r), "branch")
			} else {
				// Root summary not built yet: connect its leaves directly so graph is never disconnected.
				for i := r.First(); i <= r.Last() && i < count; i++ {
					addEdge(branchID, leafIDFor(i), "branch")
				}
			}
		}
	}

	// Resolve [[wikilinks]] between Obsidian notes or to entities.
	for _, pair := range pendingWikilinks {
		srcID, target := pair[0], pair[1]
		if dstID, ok := noteTitleToID[strings.ToLower(target)]; ok {
			addEdge(srcID, dstID, "wikilink")
		} else {
			registerEntity(target, srcID, "", "wikilink")
		}
	}

	// Materialize entity nodes in deterministic order.
	var eids []string
	for eid := range entityRefs {
		eids = append(eids, eid)
	}
	sort.Strings(eids)
	for _, eid := range eids {
		lbl := entityLabel[eid]
		refs := make([]string, 0, len(entityRefs[eid]))
		for r := range entityRefs[eid] {
			refs = append(refs, r)
		}
		sort.Strings(refs)
		var md strings.Builder
		fmt.Fprintf(&md, "---\npando_id: %q\nkind: entity\nreversible: true\n---\n\n# %s\n\nReferenced by %d memory node(s):\n\n", eid, lbl, len(refs))
		for _, r := range refs {
			fmt.Fprintf(&md, "- [[%s]]\n", r)
		}
		addNode(GraphNode{
			ID:       eid,
			Label:    lbl,
			Title:    lbl,
			Type:     "entity",
			Branch:   "shared",
			Mode:     mode,
			Level:    -1,
			Date:     entityDate[eid],
			Summary:  fmt.Sprintf("Referenced by %d node(s) across the memory graph.", len(refs)),
			Markdown: md.String(),
		})
	}

	// Compute stats.
	for _, n := range g.Nodes {
		switch n.Type {
		case "branch":
			g.Stats.Branches++
		case "summary":
			g.Stats.SummaryNodes++
		case "leaf":
			g.Stats.VerbatimLeafs++
		case "obsidian":
			g.Stats.ObsidianNotes++
		case "entity":
			g.Stats.Entities++
		}
	}
	g.Stats.Edges = len(g.Edges)
	g.Generated = latestDate

	return g, nil
}

// WriteGraphJSON exports the store graph and writes formatted JSON to outPath.
func WriteGraphJSON(storeDir, outPath string, opts GraphExportOpts) (*GraphData, error) {
	g, err := ExportGraph(storeDir, opts)
	if err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(outPath, append(b, '\n'), 0o644); err != nil {
		return nil, err
	}
	return g, nil
}

func shortDay(iso string) string {
	if len(iso) >= 10 {
		return iso[:10]
	}
	return iso
}
