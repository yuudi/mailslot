// Package webui serves the compiled, self-contained administration application.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed all:dist*
var files embed.FS

func Handler() http.Handler {
	root, _ := fs.Sub(files, "dist")
	return http.FileServerFS(root)
}
