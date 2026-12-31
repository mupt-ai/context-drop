// Package web holds the files the server serves: the console and the public home page.
package web

import "embed"

// Files are the pages, scripts, styles, fonts and logos, by their path in this folder.
//
//go:embed console home shared
var Files embed.FS
