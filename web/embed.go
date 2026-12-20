// Package web holds the dashboard, embedded in the fleetd binary.
package web

import (
	"embed"
	"io/fs"
)

//go:embed static
var files embed.FS

// Dashboard returns the dashboard's files rooted at static/.
func Dashboard() fs.FS {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err)
	}
	return sub
}
