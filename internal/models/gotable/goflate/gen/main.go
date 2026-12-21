// Command gen vendors compress/flate's encoders from a Go toolchain's
// source into the package it runs in, as a profile says: fast (go1.27's
// encoders, in goflate) or classic (go1.8-1.26's levels 2-9, in
// goflateclassic). Each package's go:generate line pins its toolchain,
// which the go command fetches if need be:
//
//	go generate ./internal/models/gotable/...
//
// Files are copied whole, or declarations taken from them by name, as
// written; only the package clause changes. -check compares instead of
// writing, for a test: the vendored files must be what the toolchain
// generates.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

var (
	profile   = flag.String("profile", "fast", "what to vendor: fast (go1.27's encoders) or classic (go1.8-1.26's levels 2-9)")
	toolchain = flag.String("toolchain", "", "the toolchain whose compress/flate to vendor, fetched if need be (GOTOOLCHAIN); default the running one")
	goroot    = flag.String("goroot", "", "a GOROOT to vendor from instead of -toolchain's")
	check     = flag.Bool("check", false, "compare with the files in place instead of writing")
)

// A source is the declarations taken from one of compress/flate's files
// into a generated one.
type source struct {
	file, out string
	names     []string
}

// A recipe says what a profile vendors.
type recipe struct {
	whole  []string            // files copied as they are
	drop   map[string][]string // files copied less these declarations
	consts []string            // deflate.go's constants, into consts.go
	decls  []source
}

var recipes = map[string]recipe{
	"fast": {
		whole: []string{
			"deflatefast.go", "level1.go", "level2.go", "level3.go", "level4.go", "level5.go", "level6.go",
			"load_store.go", "regmask_amd64.go", "regmask_other.go", "huffman_code.go",
		},
		// token.go's declarations only the Huffman writer uses.
		drop: map[string][]string{"token.go": {"mFastLog2", "tokens.EstimatedBits", "tokens.AddEOB"}},
		consts: []string{
			"logWindowSize", "windowSize", "windowMask", "minMatchLength", "maxMatchLength", "minOffsetSize",
			"maxFlateBlockTokens", "maxStoreBlockSize", "hashBits", "hashSize", "hashMask", "maxHashOffset",
		},
		// Levels 7-9 (deflateLazy).
		decls: []source{
			{"deflate.go", "lazy.go", []string{"compressionLevel", "levels", "advancedState",
				"compressor.fillDeflate", "compressor.findMatch", "hash4", "hash4u", "bulkHash4",
				"compressor.initDeflate", "compressor.tryBetterMatchAtEnd", "compressor.skipLiterals", "compressor.deflateLazy"}},
			{"huffman_bit_writer.go", "lazy.go", []string{"lengthExtraBits", "offsetExtraBits"}},
		},
	},
	"classic": {
		whole: []string{"token.go"},
		consts: []string{
			"logWindowSize", "windowSize", "windowMask", "baseMatchLength", "minMatchLength", "maxMatchLength",
			"baseMatchOffset", "maxMatchOffset", "maxFlateBlockTokens", "maxStoreBlockSize", "hashBits", "hashSize",
			"hashMask", "maxHashOffset", "skipNever", "hashmul",
		},
		// Levels 2-9 (deflate).
		decls: []source{
			{"deflate.go", "classic.go", []string{"compressionLevel", "levels",
				"compressor.fillDeflate", "compressor.findMatch", "hash4", "bulkHash4", "matchLen",
				"compressor.initDeflate", "compressor.deflate"}},
		},
	},
}

const copyright = "// Copyright 2009 The Go Authors. All rights reserved.\n// Use of this source code is governed by a BSD-style\n// license that can be found in the LICENSE file.\n\npackage flate\n"

func main() {
	log.SetFlags(0)
	log.SetPrefix("gen: ")
	flag.Parse()
	r, ok := recipes[*profile]
	if !ok {
		log.Fatalf("no profile %q", *profile)
	}
	root := *goroot
	switch {
	case root != "":
	case *toolchain != "":
		cmd := exec.Command("go", "env", "GOROOT")
		cmd.Env = append(os.Environ(), "GOTOOLCHAIN="+*toolchain)
		b, err := cmd.Output()
		if err != nil {
			log.Fatalf("GOTOOLCHAIN=%s go env GOROOT: %v", *toolchain, err)
		}
		root = strings.TrimSpace(string(b))
	default:
		root = runtime.GOROOT()
	}
	src := filepath.Join(root, "src", "compress", "flate")
	version := goVersion(root)
	if *toolchain != "" && version != *toolchain {
		log.Fatalf("GOROOT %s is %s, not %s", root, version, *toolchain)
	}
	out := map[string][]byte{}

	for _, f := range r.whole {
		out[f] = generated(version, f, read(src, f))
	}
	for f, names := range r.drop {
		out[f] = generated(version, f, drop(read(src, f), names))
	}
	if len(r.consts) > 0 {
		out["consts.go"] = generated(version, "deflate.go", withImports(copyright+"\nconst (\n"+constSpecs(read(src, "deflate.go"), r.consts)+")\n"))
	}
	bodies, from := map[string]string{}, map[string][]string{}
	var outs []string
	for _, d := range r.decls {
		if _, ok := bodies[d.out]; !ok {
			outs = append(outs, d.out)
		}
		bodies[d.out] += "\n" + strings.Join(decls(read(src, d.file), d.names), "\n\n") + "\n"
		from[d.out] = append(from[d.out], d.file)
	}
	for _, o := range outs {
		out[o] = generated(version, strings.Join(from[o], ", "), withImports(copyright+bodies[o]))
	}
	out["version.go"] = []byte(fmt.Sprintf("// Code generated by gen; DO NOT EDIT.\n\npackage goflate\n\n// vendoredFrom is the toolchain the generated files came from.\nconst vendoredFrom = %q\n", version))

	names := slices.Sorted(func(yield func(string) bool) {
		for n := range out {
			if !yield(n) {
				return
			}
		}
	})
	pkg := filepath.Base(mustGetwd())
	stale := 0
	for _, n := range names {
		b := bytes.ReplaceAll(out[n], []byte("package goflate\n"), []byte("package "+pkg+"\n"))
		b, err := format.Source(b)
		if err != nil {
			log.Fatalf("%s: %v", n, err)
		}
		if *check {
			if old, _ := os.ReadFile(n); !bytes.Equal(old, b) {
				fmt.Printf("%s differs from %s's\n", n, version)
				stale++
			}
			continue
		}
		if err := os.WriteFile(n, b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	if stale > 0 {
		log.Fatalf("%d files are not what %s generates: go generate", stale, version)
	}
}

func mustGetwd() string {
	d, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}
	return d
}

// withImports adds the imports a generated file's declarations use.
func withImports(src string) []byte {
	if strings.Contains(src, "math.") {
		src = strings.Replace(src, "package flate\n", "package flate\n\nimport \"math\"\n", 1)
	}
	return []byte(src)
}

func goVersion(root string) string {
	b, err := os.ReadFile(filepath.Join(root, "VERSION"))
	if err != nil {
		log.Fatal(err)
	}
	return strings.SplitN(string(b), "\n", 2)[0]
}

func read(dir, f string) []byte {
	b, err := os.ReadFile(filepath.Join(dir, f))
	if err != nil {
		log.Fatal(err)
	}
	return b
}

// generated marks src as generated from file and renames its package.
func generated(version, file string, src []byte) []byte {
	head := fmt.Sprintf("// Code generated by gen from %s's compress/flate/%s; DO NOT EDIT.\n\n", version, file)
	re := regexp.MustCompile(`(?m)^package flate$`)
	return append([]byte(head), re.ReplaceAll(src, []byte("package goflate"))...)
}

// parse returns f's syntax and its declarations by name: a method as
// Recv.Name, its receiver's pointer dropped.
func parse(src []byte) (*token.FileSet, map[string]ast.Decl) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		log.Fatal(err)
	}
	m := map[string]ast.Decl{}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil {
				t := d.Recv.List[0].Type
				if s, ok := t.(*ast.StarExpr); ok {
					t = s.X
				}
				name = t.(*ast.Ident).Name + "." + name
			}
			m[name] = d
		case *ast.GenDecl:
			if len(d.Specs) != 1 {
				continue
			}
			switch s := d.Specs[0].(type) {
			case *ast.TypeSpec:
				m[s.Name.Name] = d
			case *ast.ValueSpec:
				m[s.Names[0].Name] = d
			}
		}
	}
	return fset, m
}

// span is d's text with its doc comment.
func span(fset *token.FileSet, src []byte, d ast.Decl) (int, int) {
	start := d.Pos()
	switch d := d.(type) {
	case *ast.FuncDecl:
		if d.Doc != nil {
			start = d.Doc.Pos()
		}
	case *ast.GenDecl:
		if d.Doc != nil {
			start = d.Doc.Pos()
		}
	}
	return fset.Position(start).Offset, fset.Position(d.End()).Offset
}

// decls are the named declarations, as written.
func decls(src []byte, names []string) []string {
	fset, m := parse(src)
	var out []string
	for _, n := range names {
		d, ok := m[n]
		if !ok {
			log.Fatalf("no declaration %s", n)
		}
		a, b := span(fset, src, d)
		out = append(out, string(src[a:b]))
	}
	return out
}

// drop removes the named declarations, and imports that leaves unused.
func drop(src []byte, names []string) []byte {
	fset, m := parse(src)
	type cut struct{ a, b int }
	var cuts []cut
	for _, n := range names {
		d, ok := m[n]
		if !ok {
			log.Fatalf("no declaration %s", n)
		}
		a, b := span(fset, src, d)
		cuts = append(cuts, cut{a, b})
	}
	slices.SortFunc(cuts, func(x, y cut) int { return y.a - x.a })
	for _, c := range cuts {
		src = append(src[:c.a:c.a], src[c.b:]...)
	}
	f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.ImportsOnly)
	if err != nil {
		log.Fatal(err)
	}
	for _, im := range f.Imports {
		path := strings.Trim(im.Path.Value, `"`)
		name := filepath.Base(path)
		if !regexp.MustCompile(`\b` + name + `\.`).Match(src) {
			src = regexp.MustCompile(`(?m)^\s*(import\s+)?"`+regexp.QuoteMeta(path)+`"\n`).ReplaceAll(src, nil)
		}
	}
	return src
}

// constSpecs are the named constants' specs, as written, wherever they
// are declared in src.
func constSpecs(src []byte, names []string) string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		log.Fatal(err)
	}
	specs := map[string]string{}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			v := s.(*ast.ValueSpec)
			if v.Values == nil {
				continue // iota's implicit repeats: not taken
			}
			start, end := v.Pos(), v.End()
			if v.Doc != nil {
				start = v.Doc.Pos()
			}
			if v.Comment != nil {
				end = v.Comment.End()
			}
			for _, n := range v.Names {
				specs[n.Name] = string(src[fset.Position(start).Offset:fset.Position(end).Offset])
			}
		}
	}
	var b strings.Builder
	for _, n := range names {
		s, ok := specs[n]
		if !ok {
			log.Fatalf("no constant %s", n)
		}
		b.WriteString("\t" + s + "\n")
	}
	return b.String()
}
