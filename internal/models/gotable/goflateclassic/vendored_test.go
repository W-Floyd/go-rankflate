package goflateclassic

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestVendored requires the generated files to be what this package's
// go:generate line makes, when the toolchain it pins is at hand (the go
// command keeps those it fetched in the module cache); otherwise it says
// how to check, and checks nothing.
func TestVendored(t *testing.T) {
	f, err := os.Open("api.go")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var args []string
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if rest, ok := strings.CutPrefix(sc.Text(), "//go:generate go "); ok {
			args = strings.Fields(rest)
		}
	}
	if len(args) == 0 {
		t.Fatal("no go:generate line in api.go")
	}
	tc := ""
	for i, a := range args {
		if a == "-toolchain" && i+1 < len(args) {
			tc = args[i+1]
		}
	}
	if tc != runtime.Version() {
		mod, _ := exec.Command("go", "env", "GOMODCACHE").Output()
		pat := filepath.Join(strings.TrimSpace(string(mod)), "golang.org", "toolchain@v0.0.1-"+tc+".*")
		if m, _ := filepath.Glob(pat); len(m) == 0 {
			t.Skipf("%s is not downloaded: go generate fetches it and checks by regenerating", tc)
		}
	}
	out, err := exec.Command("go", append(args, "-check")...).CombinedOutput()
	if err != nil {
		t.Fatalf("go %s -check: %v\n%s", strings.Join(args, " "), err, out)
	}
}
