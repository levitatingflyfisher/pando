package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/levitatingflyfisher/pando/internal/pando"
)

// ExportReport summarizes an ExportToVault run.
type ExportReport struct {
	VaultDir     string `json:"vault_dir"`
	Branches     int    `json:"branches"`
	SummaryNodes int    `json:"summary_nodes"`
	LeafNotes    int    `json:"leaf_notes"`
	Entities     int    `json:"entities"`
	IndexWritten bool   `json:"index_written"`
}

// ImportReport summarizes an ImportFromVault run.
type ImportReport struct {
	VaultDir string `json:"vault_dir"`
	StoreDir string `json:"store_dir"`
	Scanned  int    `json:"scanned"`
	Imported int    `json:"imported"`
	Skipped  int    `json:"skipped"`
	Links    int    `json:"links"`
	Tags     int    `json:"tags"`
}

// ParsedNote is one Obsidian Markdown note parsed from a vault.
type ParsedNote struct {
	RelPath     string
	Title       string
	Date        time.Time
	Branch      string
	Kind        string
	PandoID     string
	ContentHash string
	Generated   bool
	Tags        []string
	Wikilinks   []string
	Frontmatter map[string]string
	Body        string
}

// ExportToVault exports a Pando store (its root, all branches, reversible
// summary nodes, verbatim leaf spans, and extracted entities) into an Obsidian
// Markdown vault with YAML frontmatter, [[wikilinks]], and an auto-generated
// Index.md Map of Content.
func ExportToVault(storeDir, vaultDir string) (ExportReport, error) {
	var rep ExportReport
	rep.VaultDir = vaultDir

	for _, sub := range []string{"", "branches", "nodes", "leaves", "entities"} {
		if err := os.MkdirAll(filepath.Join(vaultDir, sub), 0o755); err != nil {
			return rep, err
		}
	}

	storeName := filepath.Base(storeDir)
	mode := pando.StoreMode(storeDir)

	type scopeSpec struct {
		name string
		dir  string
	}
	scopes := []scopeSpec{{name: "root", dir: storeDir}}
	for _, b := range pando.ListBranches(storeDir) {
		bd, err := pando.ExistingBranch(storeDir, b)
		if err != nil {
			continue
		}
		scopes = append(scopes, scopeSpec{name: b, dir: bd})
	}

	// Track entity backlinks: entity label -> sorted unique wikilink targets.
	entityLinks := map[string]map[string]bool{}
	entityDisplay := map[string]string{}
	addEntity := func(label, fromNote string) {
		label = strings.TrimSpace(label)
		if label == "" {
			return
		}
		slug := obsidianSlug(label)
		if entityLinks[slug] == nil {
			entityLinks[slug] = map[string]bool{}
			entityDisplay[slug] = label
		}
		entityLinks[slug][fromNote] = true
	}

	var indexBranches []string
	var indexViewLines []string

	for _, sc := range scopes {
		rep.Branches++
		branchSlug := "branch-" + obsidianSlug(sc.name)
		indexBranches = append(indexBranches, fmt.Sprintf("- [[%s|%s]]", branchSlug, sc.name))

		if !hasStoreMain(sc.dir) {
			md := fmt.Sprintf("---\npando_id: %q\nkind: branch\nbranch: %q\nmode: %q\nreversible: true\npando_generated: true\n---\n\n# Branch: %s\n\nNo messages logged yet.\n",
				"branch:"+sc.name, sc.name, pando.StoreMode(sc.dir), sc.name)
			if err := writeVaultFile(filepath.Join(vaultDir, "branches", branchSlug+".md"), md); err != nil {
				return rep, err
			}
			continue
		}

		c, err := pando.OpenReadOnly(sc.dir)
		if err != nil {
			return rep, err
		}
		nodes := c.AllNodes()
		count := c.Count()
		scMode := pando.StoreMode(sc.dir)

		// Load messages.
		msgs := make([]pando.Message, count)
		for i := int64(0); i < count; i++ {
			m, err := c.Message(i)
			if err != nil {
				return rep, err
			}
			msgs[i] = m
		}

		// Export verbatim leaf spans.
		for i, m := range msgs {
			idx := int64(i)
			leafName := fmt.Sprintf("%s-msg-%04d", obsidianSlug(sc.name), idx)
			parentID := ""
			parentLink := ""
			pid := pando.NodeID{L: 1, I: idx / 2}
			if _, ok := nodes[pid]; ok {
				parentID = pid.Name()
				parentLink = fmt.Sprintf("%s-%s", obsidianSlug(sc.name), pid.Name())
			}

			rawBody, sourceNote := stripObsidianPrefix(m.Text)
			hash := noteContentHash(rawBody)
			tags := pando.ExtractTags(rawBody)
			wikis := pando.ExtractWikilinks(rawBody)
			refs := pando.ExtractRefs(rawBody)

			var b strings.Builder
			b.WriteString("---\n")
			fmt.Fprintf(&b, "pando_id: \"%d+1\"\n", idx)
			fmt.Fprintf(&b, "kind: %s\n", yamlScalar(m.Kind))
			fmt.Fprintf(&b, "date: %s\n", yamlScalar(m.Date))
			fmt.Fprintf(&b, "branch: %s\n", yamlScalar(sc.name))
			fmt.Fprintf(&b, "parent: %s\n", yamlScalar(parentID))
			b.WriteString("reversible: true\n")
			fmt.Fprintf(&b, "content_hash: %s\n", yamlScalar(hash))
			if sourceNote != "" {
				fmt.Fprintf(&b, "source_note: %s\n", yamlScalar(sourceNote))
			}
			if len(tags) > 0 {
				fmt.Fprintf(&b, "tags: [%s]\n", strings.Join(tags, ", "))
			}
			b.WriteString("---\n\n")
			b.WriteString(strings.TrimRight(rawBody, "\n"))
			b.WriteString("\n")
			if parentLink != "" {
				fmt.Fprintf(&b, "\n<!-- pando:links -->\nParent: [[%s]]\n", parentLink)
			}

			if err := writeVaultFile(filepath.Join(vaultDir, "leaves", leafName+".md"), b.String()); err != nil {
				return rep, err
			}
			rep.LeafNotes++

			for _, tag := range tags {
				addEntity("#"+tag, leafName)
			}
			for _, wl := range wikis {
				addEntity(wl, leafName)
			}
			for _, ref := range refs {
				if strings.HasPrefix(ref, "board-") || strings.HasPrefix(ref, "cmd-") {
					addEntity(ref, leafName)
				}
			}
		}

		// Export summary nodes (L >= 1) in deterministic order.
		var sumIDs []pando.NodeID
		for id := range nodes {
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

		var branchSummaryLinks []string
		for _, id := range sumIDs {
			n := nodes[id]
			nodeName := fmt.Sprintf("%s-%s", obsidianSlug(sc.name), id.Name())
			lch, rch := id.Children()
			parentID := ""
			parentLink := ""
			if _, ok := nodes[id.Parent()]; ok {
				parentID = id.Parent().Name()
				parentLink = fmt.Sprintf("%s-%s", obsidianSlug(sc.name), parentID)
			}
			first, last := id.First(), id.Last()
			if last >= count {
				last = count - 1
			}
			dateStr := ""
			if last >= 0 && last < count {
				dateStr = msgs[last].Date
			}

			var b strings.Builder
			b.WriteString("---\n")
			fmt.Fprintf(&b, "pando_id: %s\n", yamlScalar(id.Name()))
			b.WriteString("kind: summary\n")
			fmt.Fprintf(&b, "level: %d\n", id.L)
			fmt.Fprintf(&b, "date: %s\n", yamlScalar(dateStr))
			fmt.Fprintf(&b, "branch: %s\n", yamlScalar(sc.name))
			fmt.Fprintf(&b, "parent: %s\n", yamlScalar(parentID))
			fmt.Fprintf(&b, "span: \"%d..%d\"\n", first, last)
			b.WriteString("reversible: true\n")
			b.WriteString("pando_generated: true\n")
			b.WriteString("---\n\n")
			fmt.Fprintf(&b, "# Summary %s (%s)\n\n", id.Name(), sc.name)
			if n.H != "" {
				fmt.Fprintf(&b, "> Header: `%s`\n\n", n.H)
			}
			fmt.Fprintf(&b, "%s\n\n## Unfold Children\n", n.Text)
			if id.L == 1 {
				fmt.Fprintf(&b, "- [[%s-msg-%04d]]\n- [[%s-msg-%04d]]\n", obsidianSlug(sc.name), lch.I, obsidianSlug(sc.name), rch.I)
			} else {
				fmt.Fprintf(&b, "- [[%s-%s]]\n- [[%s-%s]]\n", obsidianSlug(sc.name), lch.Name(), obsidianSlug(sc.name), rch.Name())
			}
			if parentLink != "" {
				fmt.Fprintf(&b, "\n## Parent\n- [[%s]]\n", parentLink)
			}

			if err := writeVaultFile(filepath.Join(vaultDir, "nodes", nodeName+".md"), b.String()); err != nil {
				return rep, err
			}
			rep.SummaryNodes++
			branchSummaryLinks = append(branchSummaryLinks, fmt.Sprintf("- [[%s]] (L%d): %s", nodeName, id.L, pando.Flat(n.Text)))
		}

		// Record active view entries for Index.md.
		for _, ve := range c.ViewEntries() {
			target := fmt.Sprintf("%s-msg-%04d", obsidianSlug(sc.name), ve.ID.I)
			if ve.ID.L >= 1 {
				target = fmt.Sprintf("%s-%s", obsidianSlug(sc.name), ve.ID.Name())
			}
			indexViewLines = append(indexViewLines, fmt.Sprintf("- **%s** [[%s]]: %s", sc.name, target, pando.Clip(ve.Text, 140)))
		}

		// Write branch overview note.
		var br strings.Builder
		br.WriteString("---\n")
		fmt.Fprintf(&br, "pando_id: %s\n", yamlScalar("branch:"+sc.name))
		br.WriteString("kind: branch\n")
		fmt.Fprintf(&br, "branch: %s\n", yamlScalar(sc.name))
		fmt.Fprintf(&br, "mode: %s\n", yamlScalar(scMode))
		fmt.Fprintf(&br, "messages: %d\n", count)
		br.WriteString("reversible: true\n")
		br.WriteString("pando_generated: true\n")
		br.WriteString("---\n\n")
		fmt.Fprintf(&br, "# Branch: %s\n\n", sc.name)
		fmt.Fprintf(&br, "Back to [[Index]]. Mode: `%s`. Messages: %d.\n\n", scMode, count)
		if len(branchSummaryLinks) > 0 {
			br.WriteString("## Summary Nodes\n")
			br.WriteString(strings.Join(branchSummaryLinks, "\n"))
			br.WriteString("\n\n")
		}
		br.WriteString("## Verbatim Leaves\n")
		for i := int64(0); i < count; i++ {
			fmt.Fprintf(&br, "- [[%s-msg-%04d]] (%s)\n", obsidianSlug(sc.name), i, msgs[i].Date)
		}
		if err := writeVaultFile(filepath.Join(vaultDir, "branches", branchSlug+".md"), br.String()); err != nil {
			return rep, err
		}
	}

	// Write entity notes.
	var slugs []string
	for slug := range entityLinks {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	var indexEntities []string
	for _, slug := range slugs {
		label := entityDisplay[slug]
		var backlinks []string
		for src := range entityLinks[slug] {
			backlinks = append(backlinks, src)
		}
		sort.Strings(backlinks)

		var eb strings.Builder
		eb.WriteString("---\n")
		fmt.Fprintf(&eb, "pando_id: %s\n", yamlScalar("entity:"+slug))
		eb.WriteString("kind: entity\n")
		eb.WriteString("reversible: true\n")
		eb.WriteString("pando_generated: true\n")
		eb.WriteString("---\n\n")
		fmt.Fprintf(&eb, "# %s\n\nBack to [[Index]].\n\n## Mentioned In\n", label)
		for _, bl := range backlinks {
			fmt.Fprintf(&eb, "- [[%s]]\n", bl)
		}
		if err := writeVaultFile(filepath.Join(vaultDir, "entities", slug+".md"), eb.String()); err != nil {
			return rep, err
		}
		rep.Entities++
		indexEntities = append(indexEntities, fmt.Sprintf("- [[%s|%s]] (%d)", slug, label, len(backlinks)))
	}

	// Write Index.md MOC.
	var idx strings.Builder
	idx.WriteString("---\n")
	idx.WriteString("pando_id: \"index\"\n")
	idx.WriteString("kind: moc\n")
	fmt.Fprintf(&idx, "store: %s\n", yamlScalar(storeName))
	fmt.Fprintf(&idx, "mode: %s\n", yamlScalar(mode))
	idx.WriteString("reversible: true\n")
	idx.WriteString("pando_generated: true\n")
	idx.WriteString("---\n\n")
	fmt.Fprintf(&idx, "# Pando Memory Index (%s)\n\n", storeName)
	fmt.Fprintf(&idx, "- Mode: `%s`\n- Branches: %d\n- Summary Nodes: %d\n- Verbatim Leaves: %d\n- Entities: %d\n\n",
		mode, rep.Branches, rep.SummaryNodes, rep.LeafNotes, rep.Entities)
	idx.WriteString("## Branches\n")
	idx.WriteString(strings.Join(indexBranches, "\n"))
	idx.WriteString("\n\n## Active View Frontier\n")
	if len(indexViewLines) == 0 {
		idx.WriteString("_No view lines yet._\n")
	} else {
		idx.WriteString(strings.Join(indexViewLines, "\n"))
		idx.WriteString("\n")
	}
	if len(indexEntities) > 0 {
		idx.WriteString("\n## Entities and Tags\n")
		idx.WriteString(strings.Join(indexEntities, "\n"))
		idx.WriteString("\n")
	}
	if err := writeVaultFile(filepath.Join(vaultDir, "Index.md"), idx.String()); err != nil {
		return rep, err
	}
	rep.IndexWritten = true
	return rep, nil
}

// ImportFromVault parses Obsidian Markdown notes (YAML frontmatter, #tags, and
// [[wikilinks]]) from vaultDir into a Pando corpus store at storeDir. Unchanged
// notes are idempotently skipped by content hash; edited notes are appended as
// new verbatim records so history stays reversible with zero data loss.
func ImportFromVault(vaultDir, storeDir string) (ImportReport, error) {
	var rep ImportReport
	rep.VaultDir = vaultDir
	rep.StoreDir = storeDir

	st, err := os.Stat(vaultDir)
	if err != nil || !st.IsDir() {
		return rep, fmt.Errorf("obsidian vault not found: %s", vaultDir)
	}

	// Ensure corpus mode on target store.
	if err := pando.SetStoreMode(storeDir, pando.ModeCorpus); err != nil {
		return rep, err
	}

	// Collect all markdown files deterministically.
	var paths []string
	err = filepath.WalkDir(vaultDir, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".") && path != vaultDir {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(name), ".md") {
			return nil
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil {
		return rep, err
	}
	sort.Strings(paths)

	// Parse candidate notes.
	var notes []ParsedNote
	for _, full := range paths {
		rel, err := filepath.Rel(vaultDir, full)
		if err != nil {
			return rep, err
		}
		relSlash := filepath.ToSlash(rel)
		if strings.EqualFold(relSlash, "Index.md") {
			continue
		}
		raw, err := os.ReadFile(full)
		if err != nil {
			return rep, err
		}
		info, _ := os.Stat(full)
		var fallbackTime time.Time
		if info != nil {
			fallbackTime = info.ModTime().UTC()
		} else {
			fallbackTime = time.Now().UTC()
		}
		note := ParseObsidianNote(relSlash, string(raw), fallbackTime)
		if note.Generated {
			continue
		}
		if strings.TrimSpace(note.Body) == "" {
			continue
		}
		notes = append(notes, note)
	}
	rep.Scanned = len(notes)

	// Sort chronologically by note date, then path, for stable append ordering.
	sort.SliceStable(notes, func(a, b int) bool {
		if !notes[a].Date.Equal(notes[b].Date) {
			return notes[a].Date.Before(notes[b].Date)
		}
		return notes[a].RelPath < notes[b].RelPath
	})

	// Build content-hash index of existing verbatim messages across root + branches
	// so unmodified re-imports of exported leaves are skipped cleanly.
	existingHashes := map[string]map[string]bool{}
	loadExisting := func(branchName, dir string) {
		if existingHashes[branchName] == nil {
			existingHashes[branchName] = map[string]bool{}
		}
		if !hasStoreMain(dir) {
			return
		}
		ro, err := pando.OpenReadOnly(dir)
		if err != nil {
			return
		}
		for i := int64(0); i < ro.Count(); i++ {
			m, err := ro.Message(i)
			if err != nil {
				continue
			}
			body, _ := stripObsidianPrefix(m.Text)
			existingHashes[branchName][noteContentHash(body)] = true
		}
	}
	loadExisting("root", storeDir)
	for _, b := range pando.ListBranches(storeDir) {
		if bd, err := pando.ExistingBranch(storeDir, b); err == nil {
			loadExisting(b, bd)
		}
	}

	ctx := context.Background()
	openChats := map[string]*pando.Chat{}
	defer func() {
		for _, c := range openChats {
			_ = c.Close()
		}
	}()
	getChat := func(branch string) (*pando.Chat, error) {
		key := branch
		if key == "" {
			key = "root"
		}
		if c, ok := openChats[key]; ok {
			return c, nil
		}
		targetDir := storeDir
		if key != "root" {
			d, err := pando.EnsureBranch(storeDir, key, nil)
			if err != nil {
				return nil, err
			}
			if err := pando.SetStoreMode(d, pando.ModeCorpus); err != nil {
				return nil, err
			}
			targetDir = d
		}
		c, err := pando.Open(ctx, pando.Config{Dir: targetDir})
		if err != nil {
			return nil, err
		}
		openChats[key] = c
		return c, nil
	}

	for _, n := range notes {
		branchKey := n.Branch
		if branchKey == "" || branchKey == "root" {
			branchKey = "root"
		} else if _, err := pando.ParseBranch(branchKey); err != nil {
			branchKey = "root"
		}
		c, err := getChat(branchKey)
		if err != nil {
			return rep, err
		}

		// Idempotency check 1: exact Act ID (path + content hash).
		actID := obsidianActID(n.RelPath, n.ContentHash)
		if c.HasAct(actID) {
			rep.Skipped++
			continue
		}
		// Idempotency check 2: unmodified leaf exported by ExportToVault whose
		// body hash already matches a stored message in this branch.
		if existingHashes[branchKey] != nil && existingHashes[branchKey][n.ContentHash] {
			rep.Skipped++
			continue
		}

		storedText := formatNoteForStore(n)
		_, err = c.AppendImported(ctx, pando.ImportMsg{
			Tag:  "[obsidian:" + n.RelPath + "]",
			Text: storedText,
			TS:   n.Date,
			Act:  actID,
		})
		if err != nil {
			return rep, err
		}
		if existingHashes[branchKey] == nil {
			existingHashes[branchKey] = map[string]bool{}
		}
		existingHashes[branchKey][n.ContentHash] = true
		rep.Imported++
		rep.Links += len(n.Wikilinks)
		rep.Tags += len(n.Tags)
	}

	return rep, nil
}

// ParseObsidianNote parses YAML frontmatter, #tags, [[wikilinks]], and body
// from a Markdown string.
func ParseObsidianNote(relPath, content string, fallbackTime time.Time) ParsedNote {
	note := ParsedNote{
		RelPath:     relPath,
		Title:       strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath)),
		Date:        fallbackTime.UTC().Truncate(time.Second),
		Frontmatter: map[string]string{},
	}

	body := strings.ReplaceAll(content, "\r\n", "\n")
	if strings.HasPrefix(body, "---\n") {
		if end := strings.Index(body[4:], "\n---"); end >= 0 {
			fmBlock := body[4 : 4+end]
			rest := body[4+end+4:]
			rest = strings.TrimPrefix(rest, "\n")
			body = rest
			parseYAMLFrontmatter(fmBlock, &note)
		}
	}

	// Strip auto-generated footer marker added by ExportToVault so unmodified
	// leaves hash identically to their original message text.
	if idx := strings.Index(body, "\n<!-- pando:links -->"); idx >= 0 {
		body = body[:idx]
	}
	body = strings.TrimSpace(body)
	note.Body = body

	// Extract title from first H1 heading if frontmatter did not supply one.
	if note.Frontmatter["title"] == "" {
		for _, ln := range strings.Split(body, "\n") {
			if strings.HasPrefix(ln, "# ") {
				h := strings.TrimSpace(strings.TrimPrefix(ln, "# "))
				if h != "" {
					note.Title = h
				}
				break
			}
		}
	}

	// Merge frontmatter tags + inline #tags uniquely.
	tagSet := map[string]bool{}
	var mergedTags []string
	addTag := func(t string) {
		t = strings.TrimPrefix(strings.TrimSpace(t), "#")
		if t == "" || tagSet[strings.ToLower(t)] {
			return
		}
		tagSet[strings.ToLower(t)] = true
		mergedTags = append(mergedTags, t)
	}
	for _, t := range note.Tags {
		addTag(t)
	}
	for _, t := range pando.ExtractTags(body) {
		addTag(t)
	}
	note.Tags = mergedTags
	note.Wikilinks = pando.ExtractWikilinks(body)
	note.ContentHash = noteContentHash(canonicalNotePayload(note))
	return note
}

func parseYAMLFrontmatter(block string, note *ParsedNote) {
	lines := strings.Split(block, "\n")
	inTagsList := false
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if inTagsList && strings.HasPrefix(trimmed, "- ") {
			val := unquoteYAML(strings.TrimSpace(strings.TrimPrefix(trimmed, "- ")))
			if val != "" {
				note.Tags = append(note.Tags, val)
			}
			continue
		}
		inTagsList = false
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		if key == "tags" {
			if val == "" {
				inTagsList = true
				continue
			}
			if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
				inner := strings.TrimSpace(val[1 : len(val)-1])
				for _, part := range strings.Split(inner, ",") {
					t := unquoteYAML(strings.TrimSpace(part))
					if t != "" {
						note.Tags = append(note.Tags, t)
					}
				}
				continue
			}
			note.Tags = append(note.Tags, unquoteYAML(val))
			continue
		}
		val = unquoteYAML(val)
		note.Frontmatter[key] = val
		switch key {
		case "title":
			if val != "" {
				note.Title = val
			}
		case "date":
			if ts, ok := parseNoteDate(val); ok {
				note.Date = ts
			}
		case "branch":
			note.Branch = val
		case "kind":
			note.Kind = val
		case "pando_id":
			note.PandoID = val
		case "pando_generated":
			note.Generated = strings.EqualFold(val, "true")
		}
	}
}

func parseNoteDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func unquoteYAML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func yamlScalar(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\"", "\\\"")
	s = strings.ReplaceAll(s, "\n", " ")
	return `"` + s + `"`
}

func canonicalNotePayload(n ParsedNote) string {
	return strings.TrimSpace(n.Body)
}

func noteContentHash(text string) string {
	norm := strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:12])
}

func obsidianActID(relPath, hash string) string {
	sum := sha256.Sum256([]byte(relPath + "\x00" + hash))
	return "imp:obsidian:" + hex.EncodeToString(sum[:12])
}

func stripObsidianPrefix(text string) (body, sourceNote string) {
	if strings.HasPrefix(text, "[obsidian:") {
		if end := strings.Index(text, "]"); end > len("[obsidian:") {
			sourceNote = strings.TrimSpace(text[len("[obsidian:"):end])
			body = strings.TrimSpace(text[end+1:])
			return body, sourceNote
		}
	}
	return strings.TrimSpace(text), ""
}

func formatNoteForStore(n ParsedNote) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[obsidian:%s] ", n.RelPath)
	b.WriteString(n.Body)
	// Preserve frontmatter-only tags inline if they were not already in the body.
	bodyTags := map[string]bool{}
	for _, t := range pando.ExtractTags(n.Body) {
		bodyTags[strings.ToLower(t)] = true
	}
	var extraTags []string
	for _, t := range n.Tags {
		if !bodyTags[strings.ToLower(t)] {
			extraTags = append(extraTags, "#"+t)
		}
	}
	if len(extraTags) > 0 {
		b.WriteString("\n\n")
		b.WriteString(strings.Join(extraTags, " "))
	}
	return b.String()
}

func obsidianSlug(s string) string {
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
		return "note"
	}
	return res
}

func hasStoreMain(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, "main"))
	return err == nil && st.IsDir()
}

func writeVaultFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
