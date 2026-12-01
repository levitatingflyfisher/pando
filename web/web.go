package web

import "embed"

// GraphFS embeds the zero-CDN interactive Obsidian-style memory graph UI.
//
//go:embed graph/*
var GraphFS embed.FS
