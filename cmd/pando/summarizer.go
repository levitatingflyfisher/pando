package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/levitatingflyfisher/pando/internal/pando"
)

// extractiveSummarizer is a deterministic, zero-network summarizer enabled only
// when the user explicitly selects --profile extractive (useful for offline
// tests, benchmarks, and demos).
type extractiveSummarizer struct{}

func (extractiveSummarizer) Compress(_ context.Context, m pando.Message, limit int) (string, error) {
	clean := strings.TrimSpace(pando.Flat(m.Text))
	if len(clean) <= limit {
		return clean, nil
	}
	return pando.Clip(clean, limit), nil
}

func (extractiveSummarizer) Merge(_ context.Context, _ pando.NodeID, left, right string, limit int) (string, error) {
	joined := strings.TrimSpace(pando.Flat(left)) + " | " + strings.TrimSpace(pando.Flat(right))
	if len(joined) <= limit {
		return joined, nil
	}
	half := (limit - 3) / 2
	if half < 16 {
		return pando.Clip(joined, limit), nil
	}
	return pando.Clip(pando.Flat(left), half) + " | " + pando.Clip(pando.Flat(right), half), nil
}

// newStandaloneSummarizer builds a model-agnostic OpenAI-compatible HTTP
// summarizer from environment variables (PANDO_API_BASE, PANDO_MODEL,
// PANDO_API_KEY) or returns the offline extractive summarizer when profile is
// "extractive".
func newStandaloneSummarizer(getenv func(string) string) func(profile string) (pando.Summarizer, error) {
	return func(profile string) (pando.Summarizer, error) {
		if strings.EqualFold(strings.TrimSpace(profile), "extractive") {
			return extractiveSummarizer{}, nil
		}
		base := strings.TrimSpace(getenv("PANDO_API_BASE"))
		model := strings.TrimSpace(getenv("PANDO_MODEL"))
		apiKey := strings.TrimSpace(getenv("PANDO_API_KEY"))
		if profile != "" && profile != "default" && model == "" {
			model = profile
		}
		if base == "" {
			return nil, errors.New("pando tend needs PANDO_API_BASE and PANDO_MODEL (any OpenAI-compatible endpoint), or --profile extractive for offline testing")
		}
		if model == "" {
			return nil, errors.New("pando tend needs PANDO_MODEL (or --profile MODEL_NAME) alongside PANDO_API_BASE")
		}
		endpoint := strings.TrimRight(base, "/")
		if !strings.HasSuffix(endpoint, "/chat/completions") {
			endpoint += "/chat/completions"
		}
		client := &http.Client{Timeout: pando.CompactTimeout + 5*time.Second}
		ms := &pando.ModelSummarizer{
			Timeout: pando.CompactTimeout,
			Setup:   fmt.Sprintf("openai-compat endpoint %s, model %s, wall time %s", endpoint, model, pando.CompactTimeout),
			Call: func(ctx context.Context, system, prompt string) (string, pando.CallUsage, error) {
				return callOpenAICompat(ctx, client, endpoint, apiKey, model, system, prompt)
			},
		}
		return ms, nil
	}
}

func callOpenAICompat(ctx context.Context, client *http.Client, endpoint, apiKey, model, system, prompt string) (string, pando.CallUsage, error) {
	payload := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": prompt},
		},
		"temperature": 0.1,
		"max_tokens":  pando.DefaultMaxTokens,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", pando.CallUsage{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return "", pando.CallUsage{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", pando.CallUsage{}, &pando.CallError{Msg: fmt.Sprintf("model request failed: %v", err), Stderr: err.Error(), Ran: true}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", pando.CallUsage{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return "", pando.CallUsage{}, &pando.CallError{
			Msg:    fmt.Sprintf("HTTP %d from %s: %s", resp.StatusCode, endpoint, msg),
			Detail: msg,
			Stderr: fmt.Sprintf("status %d: %s", resp.StatusCode, msg),
			Ran:    true,
		}
	}
	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", pando.CallUsage{}, fmt.Errorf("invalid JSON from %s: %w", endpoint, err)
	}
	if len(parsed.Choices) == 0 {
		return "", pando.CallUsage{Stop: "empty"}, nil
	}
	u := pando.CallUsage{
		Input:  parsed.Usage.PromptTokens,
		Output: parsed.Usage.CompletionTokens,
		Stop:   parsed.Choices[0].FinishReason,
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), u, nil
}
