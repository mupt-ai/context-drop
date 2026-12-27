// Package web holds the files the server serves: the console and the public home page.
package web

import "embed"

// Files are the pages, scripts, styles, fonts and logos, by their path in this folder.
//
//go:embed *.html *.js *.css *.svg *.md fonts logos
var Files embed.FS
