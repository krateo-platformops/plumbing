//go:build ignore

// check-envtest-gating verifies, structurally, that every root test file which calls
// internal/envtestutil (that is, every test that needs an apiserver) is EXCLUDED from a build without
// the envtest build tag and INCLUDED in one with it. It asks the go tool which files each build
// compiles (go list), and finds the files by parsing their imports, not by matching text.
//
// Why: envtestutil.RequireAssets t.Fatals without an apiserver. A file that uses it but is not gated
// would fail every plain `go test ./...`; a file that is gated by a tag other than envtest would never
// run under `make test-envtest`. Either is a defect, and neither shows in a grep of messages.
//
// It checks the module it is started in, and skips modules below it:
//
//	go run ./hack/check-envtest-gating.go
//	cd helm4 && go run ../hack/check-envtest-gating.go
package main

import (
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const helperImport = "github.com/krateo-platformops/plumbing/internal/envtestutil"

type pkg struct {
	Dir          string
	TestGoFiles  []string
	XTestGoFiles []string
}

func compiled(tags string) map[string]bool {
	args := []string{"list", "-json"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	args = append(args, "./...")
	out, err := exec.Command("go", args...).Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "go list:", err)
		os.Exit(2)
	}
	set := map[string]bool{}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for dec.More() {
		var p pkg
		if err := dec.Decode(&p); err != nil {
			fmt.Fprintln(os.Stderr, "decoding go list:", err)
			os.Exit(2)
		}
		for _, f := range append(append([]string{}, p.TestGoFiles...), p.XTestGoFiles...) {
			set[filepath.Join(p.Dir, f)] = true
		}
	}
	return set
}

func main() {
	root, _ := os.Getwd()
	var users []string
	fset := token.NewFileSet()
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			// A folder with its own go.mod is a module of its own: go list ./... doesn't go into it.
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if perr != nil {
			return nil
		}
		for _, im := range f.Imports {
			if p, _ := strconv.Unquote(im.Path.Value); p == helperImport {
				users = append(users, path)
			}
		}
		return nil
	})
	without, with := compiled(""), compiled("envtest")
	bad := 0
	for _, f := range users {
		if without[f] {
			fmt.Println("NOT GATED: compiled without the envtest tag:", f)
			bad++
		}
		if !with[f] {
			fmt.Println("NOT COMPILED with the envtest tag:", f)
			bad++
		}
	}
	fmt.Printf("envtest gating: %d files use envtestutil, %d violations\n", len(users), bad)
	if len(users) == 0 || bad > 0 {
		os.Exit(1)
	}
}
