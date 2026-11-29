package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Mesa must see vblank_mode=0, but programs foonmail starts must not inherit
// it, or a browser opened from a link would run without vsync.
func TestVblankModeOnlyInCEnvironment(t *testing.T) {
	if _, set := os.LookupEnv("vblank_mode"); set {
		t.Skip("vblank_mode is set in the test's environment")
	}
	if v, ok := cVblankMode(); !ok || v != "0" {
		t.Fatalf("C getenv(vblank_mode) = %q, %v; want \"0\", true", v, ok)
	}
	out, err := exec.Command("env").Output()
	if err != nil {
		t.Skip("can't run env:", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "vblank_mode=") {
			t.Fatalf("a child process inherited %s", line)
		}
	}
}
