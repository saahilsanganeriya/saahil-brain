package filing

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"saahil.local/brain/internal/config"
	"saahil.local/brain/internal/parse"
)

func sessionNote(machine, day, slug, ended string, works ...string) (string, string) {
	rel := fmt.Sprintf("sessions/%s/%s/%s/%s-%s.md", machine, day[:4], day[5:7], day, slug)
	return rel, "---\nid: session-" + day + "-" + slug + "\ntype: session\nmachine: " + machine +
		"\nstarted: " + day + "T01:00:00Z\nended: " + ended + "\nworks: [" + strings.Join(works, ", ") + "]\n---\n## Owner prompts\n"
}

func hotNote(id, typ, scope, asOf string) string {
	return "---\nid: " + id + "\ntype: " + typ + "\nstatus: current\nsummary: the " + id + " fact\nscope: " + scope +
		"\nhubs: [git]\nevidence: [work/a/STATE.md]\nas_of: " + asOf + "\n---\nbody\n"
}

// TestHotIsThisWeeksWorkAndNotesAsOfItsTime catches hot.md never being written (brain render wrote only MEMORY.md,
// so the start hook gave a new session nothing) and a replay's hot.md naming what did not exist at its time: work
// boxes come from the session notes that ended in the 7 days before now, most sessions first; notes from the current
// notes whose as_of falls in that week, newest first, minus those MEMORY.md already links; keep hides the rest.
func TestHotIsThisWeeksWorkAndNotesAsOfItsTime(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for _, box := range []string{"busy", "a-quiet", "old", "later"} {
		put(t, root, "work/"+box+"/STATE.md", "---\ntype: state\nsummary: "+box+" stands here\n---\nbody\n")
	}
	put(t, root, "work/busy/CARD.md", "---\ntype: card\nstatus: current\nsummary: the busy box's card\n---\n")
	sessions := [][]string{
		{"devbox", "2026-12-09", "s1", "2026-12-09T02:00:00Z", "busy"},
		{"laptop", "2026-12-08", "s2", "2026-12-08T02:00:00Z", "busy", "a-quiet"},
		{"devbox", "2026-12-07", "s3", "2026-12-07T02:00:00Z", "busy"},
		{"devbox", "2026-12-01", "s4", "2026-12-01T02:00:00Z", "old"},   // ended 9 days before now
		{"devbox", "2026-12-10", "s5", "2026-12-10T13:00:00Z", "later"}, // ends after now
		{"devbox", "2026-12-10", "s6", "2026-12-10T11:00:00Z", "gone"},  // its box has no folder
	}
	for _, s := range sessions {
		rel, text := sessionNote(s[0], s[1], s[2], s[3], s[4:]...)
		put(t, root, rel, text)
	}
	put(t, root, "notes/decision-new.md", hotNote("decision-new", "decision", "hub", "2026-12-09"))
	put(t, root, "notes/lesson-newer.md", hotNote("lesson-newer", "lesson", "hub", "2026-12-10"))
	put(t, root, "notes/finding-in-memory.md", hotNote("finding-in-memory", "finding", "global", "2026-12-09"))
	put(t, root, "notes/finding-stale.md", hotNote("finding-stale", "finding", "hub", "2026-11-20"))
	put(t, root, "notes/finding-hidden.md", hotNote("finding-hidden", "finding", "hub", "2026-12-08"))
	memoryText := "- the finding-in-memory fact — [finding-in-memory](../notes/finding-in-memory.md)\n"

	rec, err := LoadHotRecords(root)
	if err != nil {
		t.Fatal(err)
	}
	text := rec.Text(now, func(p string) bool { return p != "notes/finding-hidden.md" }, memoryText)
	var links []string
	for _, l := range parse.Markdown([]byte(text)).Links {
		links = append(links, l.Target)
	}
	want := []string{"work/busy/STATE.md", "work/a-quiet/STATE.md", "notes/lesson-newer.md", "notes/decision-new.md"}
	if strings.Join(links, " ") != strings.Join(want, " ") {
		t.Fatalf("hot.md links %v, want %v (most sessions first, then the week's notes newest first)\n%s", links, want, text)
	}
	if !strings.Contains(text, "the busy box's card") || !strings.Contains(text, "3 sessions") {
		t.Fatalf("a box line carries its CARD summary and its session count:\n%s", text)
	}

	if err := RenderHot(root, now); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "hot.md")); err != nil || !strings.Contains(string(b), "work/busy/STATE.md") {
		t.Fatalf("RenderHot did not write hot.md with this week's work: %v\n%s", err, b)
	}

	for i := range 80 {
		id := fmt.Sprintf("finding-many-%02d-%s", i, strings.Repeat("x", 40))
		put(t, root, "notes/"+id+".md", hotNote(id, "finding", "hub", "2026-12-10"))
	}
	rec, err = LoadHotRecords(root)
	if err != nil {
		t.Fatal(err)
	}
	full := rec.Text(now, nil, "")
	body := parse.Markdown([]byte(full)).Body
	if n := len(strings.Fields(body)); n > config.HotMaxWords || utf8.RuneCountInString(body) > hotMaxChars {
		t.Fatalf("hot.md over its caps: %d words, %d chars", n, utf8.RuneCountInString(body))
	}
	if !strings.HasSuffix(strings.TrimSpace(body), ".md)") {
		t.Fatalf("hot.md cut inside a line:\n%s", body)
	}
}
