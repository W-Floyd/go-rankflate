package goflate

import (
	"os/exec"
	"runtime"
	"testing"
)

// TestVendored requires the generated files to be what gen makes from
// the toolchain they came from; with another toolchain it says how to
// update them, and checks nothing.
func TestVendored(t *testing.T) {
	if runtime.Version() != vendoredFrom {
		t.Skipf("vendored from %s, running %s: go generate to update, then check the models' tests", vendoredFrom, runtime.Version())
	}
	out, err := exec.Command("go", "run", "./gen", "-check").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
