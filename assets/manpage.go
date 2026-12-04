//go:build manpage

// Command manpage generates the compressed manual shipped with release packages.
package main

import (
	"compress/gzip"
	"log"
	"os"

	"github.com/spf13/cobra/doc"

	"github.com/bpineau/katafygio/cmd"
)

func main() {
	header := &doc.GenManHeader{
		Title:   "KATAFYGIO",
		Section: "8",
		Source:  "Katafygio",
	}

	f, err := os.Create("katafygio.8.gz")
	if err != nil {
		log.Fatal(err)
	}

	zw := gzip.NewWriter(f)

	if err = doc.GenMan(cmd.New(), header, zw); err != nil {
		log.Fatal(err)
	}

	if err = zw.Close(); err != nil {
		log.Fatal(err)
	}

	if err = f.Close(); err != nil {
		log.Fatal(err)
	}
}
