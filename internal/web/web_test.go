package web

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestPageLogicSmoke executes the real app.js against a fake DOM
// (testdata/check.mjs) and asserts the table rows, detail panel and error
// box paint correctly. It exists because Go tests never touch the page
// logic, and a silent render crash once made the job list invisible in
// the browser while every Go test stayed green. Skipped where node is not
// installed (the VPS, for example) — the check is a developer-side net.
func TestPageLogicSmoke(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping page-logic smoke")
	}
	script, err := filepath.Abs(filepath.Join("testdata", "check.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, script).CombinedOutput()
	t.Log(string(out))
	if err != nil {
		t.Fatalf("page logic smoke failed: %v", err)
	}
}
