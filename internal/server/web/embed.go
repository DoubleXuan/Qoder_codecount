package web

import "embed"

// StaticFS embeds the zero-CDN intranet dashboard assets.
//
//go:embed static/*
var StaticFS embed.FS
