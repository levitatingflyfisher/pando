package pando

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// readyNode is a pending node that the model would be asked for now: its
// job, and where it lives.
type readyNode struct {
	rel string // the branch path from the store, "" for the store
	job Job
	h   string // the header the node will carry (headerOf)
}

func (n readyNode) id() string { return n.rel + n.job.ID.Name() }

// exportNode is one file of an export: the question the summarizer would
// ask for the node, word for word, and how it asks.
// storeCounts is what one store (or branch) has pending.
type storeCounts struct {
	rel                     string
	pending, leaves, parent int
}

// readyNodes reads the store and its branches read-only and returns the
// pending nodes the model would be asked for now: leaves, and parents whose
// two children are built. A node that needs no model, or one whose input is
// not built yet, is left out.
func readyNodes(dir string) (leaves, parents []readyNode, counts []storeCounts, err error) {
	stores := append([]SubStore{{Rel: "", Dir: dir}}, SubStores(dir)...)
	for _, ss := range stores {
		c, err := OpenReadOnly(ss.Dir)
		if err != nil {
			return nil, nil, nil, err
		}
		sc := storeCounts{rel: ss.Rel, pending: c.Pending()}
		for _, id := range c.PendingIDs() {
			job, _, needs, perr := c.prepare(id)
			if perr != nil || !needs {
				continue
			}
			n := readyNode{rel: ss.Rel, job: job, h: c.headerOf(id)}
			if id.L == 0 {
				leaves = append(leaves, n)
				sc.leaves++
			} else {
				parents = append(parents, n)
				sc.parent++
			}
		}
		counts = append(counts, sc)
	}
	return leaves, parents, counts, nil
}

// realPath is p made absolute with the links of its deepest existing
// part resolved, so two names of one dir compare equal.
func realPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	rest := ""
	cur := abs
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// within says whether p is dir or below it.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}

// cliPending is `daisugi pando pending`: the counts of the nodes that
// wait, in the store and each branch, and of those the model would be
// asked for now. It reads the store only and prints counts, never text.
func cliPending(env CLIEnv, dir string, f cliFlags) int {
	leaves, parents, counts, err := readyNodes(dir)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	total := 0
	for _, c := range counts {
		name := c.rel
		if name == "" {
			name = f.store
		}
		total += c.pending
		fmt.Fprintf(env.Out, "%s: %d pending, %d leaves and %d parents ready for the model\n", name, c.pending, c.leaves, c.parent)
	}
	fmt.Fprintf(env.Out, "total: %d pending, %d leaves and %d parents ready for the model\n", total, len(leaves), len(parents))
	return 0
}

// writeJSONFile writes v as indented JSON, readable by the owner only.
func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}
