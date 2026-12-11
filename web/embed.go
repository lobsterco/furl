// Package web embeds the furl.sh HTML templates and static assets into the
// furl-web binary.
package web

import "embed"

//go:embed templates/*.html templates/partials/*.html
var TemplatesFS embed.FS

//go:embed static/*
var StaticFS embed.FS
