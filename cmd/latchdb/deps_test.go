package main

import (
	"os/exec"
	"strings"
	"testing"
)

// TestOnlyStandardLibrary makes sure that the program itself has no outside
// dependencies; only tests do.
func TestOnlyStandardLibrary(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range strings.Fields(string(out)) {
		if !strings.HasPrefix(p, "github.com/HemangDulange/latchdb/") {
			t.Errorf("the program depends on %s", p)
		}
	}
}
