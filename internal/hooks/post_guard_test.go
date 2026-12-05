package hooks

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// TestPostToldABashWriteThatLeftABaselineOverItsCap catches the Bash guard reaching only sessions started after an
// install (2026-12-05: a coordinator that started before the 12-04 install appended to its STATE.md 82 times, unjudged,
// 10.9 KB -> 100 KB): the mod loads its own hooks once, at a session's start, but every mod since 10-08 runs `brain
// hook post` after each tool call. So the post hook tells a Bash write that left a baseline over its cap or invalid,
// once, with a guard row, and stays quiet on a write within the cap, a read, and a doc (Write judges its header).
func TestPostToldABashWriteThatLeftABaselineOverItsCap(t *testing.T) {
	f := newFixture(t, true, map[string]string{
		"work/ocr-census/STATE.md":  "# State\n\n" + strings.Repeat("- logged a line\n", 600),
		"work/small/STATE.md":       "# State\n\nsmall.\n",
		"work/ocr-census/REPORT.md": "# Report\n\ndraft\n",
	})
	box := filepath.Join(f.env.Root, "work", "ocr-census")
	post := func(command, cwd string) string {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"command": command})
		out, err := Post(f.env, Input{SessionID: "s1", Cwd: cwd, ToolName: "Bash", ToolInput: raw})
		if err != nil {
			t.Fatal(err)
		}
		return contextOf(t, out)
	}
	told := post(`printf -- "- one more\n" >> `+filepath.Join(box, "STATE.md"), f.cwd)
	if !strings.HasPrefix(told, "brain guard: work/ocr-census/STATE.md: STATE.md is ") || !strings.Contains(told, "(> 8192)") {
		t.Fatalf("an append that left STATE.md over its cap was not told: %q", told)
	}
	if got := post("echo x >> STATE.md", box); !strings.Contains(got, "work/ocr-census/STATE.md") {
		t.Fatalf("a relative write after the session's cwd was not told: %q", got)
	}
	for _, quiet := range []struct{ why, command string }{
		{"a write within the cap", "echo more >> " + filepath.Join(f.env.Root, "work", "small", "STATE.md")},
		{"a read", "cat " + filepath.Join(box, "STATE.md") + " | tail -3"},
		{"a doc without the brain-ready header", "echo draft > " + filepath.Join(box, "REPORT.md")},
		{"a write outside the brain", "echo x >> /tmp/STATE.md"},
	} {
		if got := post(quiet.command, f.cwd); got != "" {
			t.Fatalf("%s was told: %q", quiet.why, got)
		}
	}
	if n := f.rows(t, "s1", "guard", `["warn"]`, `["work/ocr-census/STATE.md"]`); n != 2 {
		t.Fatalf("%d guard rows for the 2 verdicts, want 2", n)
	}
}
