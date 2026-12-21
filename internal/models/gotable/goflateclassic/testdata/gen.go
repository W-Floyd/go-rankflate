//go:build ignore

// Gen writes the streams TestMatchesGo126 compares against: in.txt at
// levels 2-9, by the toolchain running it. Its own module, so an older
// toolchain runs it:
//
//	cd testdata && GOTOOLCHAIN=go1.26.0 GOWORK=off go run gen.go
package main

import (
	"bytes"
	"compress/flate"
	"fmt"
	"log"
	"os"
)

func main() {
	in, err := os.ReadFile("in.txt")
	if err != nil {
		log.Fatal(err)
	}
	for l := 2; l <= 9; l++ {
		var b bytes.Buffer
		w, _ := flate.NewWriter(&b, l)
		w.Write(in)
		w.Close()
		if err := os.WriteFile(fmt.Sprintf("l%d.deflate", l), b.Bytes(), 0o644); err != nil {
			log.Fatal(err)
		}
	}
}
