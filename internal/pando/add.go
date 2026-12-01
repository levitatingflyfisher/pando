package pando

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// StewardSrc is the Src of a line the pure steward adds (Add).
const StewardSrc = "steward"

// Add is the doorway's write verb: the pure steward's one summary line for
// an event, logged into the store at dir as the steward's reply. The line
// is the message's own node line, so no model is needed to
// summarize it. act keeps it from being logged twice: the same act again
// is a no-op. Writes take the store's short lock, so Add
// shares the store with every other writer.
func Add(ctx context.Context, dir, act, line string) error {
	line = strings.TrimSpace(keepText(line))
	if line == "" {
		return errors.New("pando: add needs a line")
	}
	if act == "" {
		return errors.New("pando: add needs an act id")
	}
	c, err := Open(ctx, Config{Dir: dir})
	if err != nil {
		return fmt.Errorf("pando add: %w", err)
	}
	defer c.Close()
	_, err = c.AppendLive(ctx, Live{Kind: KindSteward, Text: StewardSrc + ": " + line, Act: act,
		Meta: Meta{Src: StewardSrc, Who: StewardSrc, Line: line, Tag: StewardSrc}})
	return err
}
