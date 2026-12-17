package main

import (
	"os"
	"strings"
	"testing"
)

// TestReadmeNumbers checks that the README shows exactly the committed results.
func TestReadmeNumbers(t *testing.T) {
	want, err := table("results")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := strings.ReplaceAll(string(b), "\r\n", "\n")
	for _, part := range strings.Split(strings.TrimSpace(want), "\n\n") {
		if !strings.Contains(readme, part) {
			t.Errorf("the README lacks this table, as printed by go run ./bench -tables:\n%s", part)
		}
	}
}
