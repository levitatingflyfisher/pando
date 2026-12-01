package pando

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

//go:embed prompt_corpus_compress.txt
var promptCorpusCompress string

//go:embed prompt_corpus_merge.txt
var promptCorpusMerge string

//go:embed prompt_corpus_shorten.txt
var promptCorpusShorten string

// Store modes. ModeChat is the default conversation memory mode. ModeCorpus
// hosts written corpora (essays, books, papers, notes) and preserves theses,
// named frameworks, definitions and distinctions during summarization.
const (
	ModeChat   = "chat"
	ModeCorpus = "corpus"
)

// StoreMetaFile holds optional store-level metadata such as mode.
const StoreMetaFile = "store.json"

// StoreMeta is the JSON structure stored in <store>/store.json.
type StoreMeta struct {
	Mode string `json:"mode,omitempty"`
}

// PromptSet holds system prompts for compress, merge and shorten calls. Any
// empty field falls back to the built-in prompt for the active store mode.
type PromptSet struct {
	Compress string
	Merge    string
	Shorten  string
}

// ValidMode reports whether mode is an accepted store mode name.
func ValidMode(mode string) bool {
	return mode == ModeChat || mode == ModeCorpus
}

// PromptsForMode returns the built-in prompt set for mode. An empty or
// unknown mode falls back to ModeChat.
func PromptsForMode(mode string) PromptSet {
	if mode == ModeCorpus {
		return PromptSet{
			Compress: promptCorpusCompress,
			Merge:    promptCorpusMerge,
			Shorten:  promptCorpusShorten,
		}
	}
	return PromptSet{
		Compress: promptCompress,
		Merge:    promptMerge,
		Shorten:  promptShorten,
	}
}

// StoreMode returns the mode recorded in <dir>/store.json, or ModeChat when
// the file is absent, empty or names no recognized mode.
func StoreMode(dir string) string {
	if dir == "" || noLink(dir, StoreMetaFile) != nil {
		return ModeChat
	}
	b, err := readFile(filepath.Join(dir, StoreMetaFile))
	if err != nil {
		return ModeChat
	}
	var meta StoreMeta
	if err := json.Unmarshal(b, &meta); err != nil {
		return ModeChat
	}
	m := strings.TrimSpace(meta.Mode)
	if ValidMode(m) {
		return m
	}
	return ModeChat
}

// SetStoreMode writes mode ("chat" or "corpus") to <dir>/store.json
// atomically, refusing symbolic links.
func SetStoreMode(dir, mode string) error {
	mode = strings.TrimSpace(mode)
	if !ValidMode(mode) {
		return fmt.Errorf("pando: unknown mode %q: use %s or %s", mode, ModeChat, ModeCorpus)
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	if err := noLink(dir, StoreMetaFile); err != nil {
		return err
	}
	b, err := encodeLine(StoreMeta{Mode: mode})
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, StoreMetaFile), b)
}

// resolveMode returns override when non-empty, else StoreMode(dir).
func resolveMode(dir, override string) string {
	if override != "" {
		return override
	}
	return StoreMode(dir)
}

// applyStoreMode configures s with the resolved store mode when s supports
// SetMode.
func applyStoreMode(s Summarizer, dir, override string) {
	if sm, ok := s.(interface{ SetMode(string) }); ok {
		sm.SetMode(resolveMode(dir, override))
	}
}
