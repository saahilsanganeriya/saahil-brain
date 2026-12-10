package filing

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"saahil.local/brain/internal/config"
	"saahil.local/brain/internal/delta"
	"saahil.local/brain/internal/parse"
)

const (
	hotWindow   = 7 * 24 * time.Hour
	hotMaxBoxes = 8
	// the start digest cuts hot.md's body at 2,500 chars; a line cut there would lose its link
	hotMaxChars = 2400
	hotSummary  = 110
)

// HotRecords is what hot.md is rendered from: records that keep their dates, so a replay can render it as of a past
// time. Load once, render as often as needed.
type HotRecords struct {
	root     string
	sessions []hotSession
	notes    []delta.Note
	boxes    map[string]hotBox
}

type hotBox struct{ link, summary string } // link "" when the box has neither a STATE.md nor a CARD.md

type hotSession struct {
	path  string
	ended time.Time
	works []string
}

// LoadHotRecords reads the session notes (their end and work boxes) and the current notes.
func LoadHotRecords(root string) (*HotRecords, error) {
	r := &HotRecords{root: root, boxes: map[string]hotBox{}}
	paths, err := filepath.Glob(filepath.Join(root, "sessions", "*", "*", "*", "*.md"))
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var fm struct {
			Ended string   `yaml:"ended"`
			Works []string `yaml:"works"`
		}
		if yaml.Unmarshal(frontmatterOf(b), &fm) != nil || len(fm.Works) == 0 {
			continue
		}
		ended, err := time.Parse(time.RFC3339, fm.Ended)
		if err != nil {
			continue
		}
		rel, _ := filepath.Rel(root, p)
		r.sessions = append(r.sessions, hotSession{filepath.ToSlash(rel), ended, fm.Works})
	}
	notes, err := readNotes(filepath.Join(root, "notes"))
	for _, n := range notes {
		if n.Status == "current" && len(n.AsOf) >= 10 {
			r.notes = append(r.notes, n)
		}
	}
	return r, err
}

func frontmatterOf(b []byte) []byte {
	rest, ok := bytes.CutPrefix(b, []byte("---\n"))
	if !ok {
		return nil
	}
	fm, _, _ := bytes.Cut(rest, []byte("\n---"))
	return fm
}

// Text is hot.md as of now over what keep accepts by brain path (sessions/…, work/<box>, notes/<id>.md; nil keeps
// all): the work boxes of the sessions that ended in the 7 days before now, most sessions first, then the current
// notes whose as_of falls in that week, newest first, leaving out the notes memoryText (MEMORY.md) already links.
// The body stays within 500 words and hotMaxChars, whole lines only.
func (r *HotRecords) Text(now time.Time, keep func(brainPath string) bool, memoryText string) string {
	kept := func(p string) bool { return keep == nil || keep(p) }
	since := now.Add(-hotWindow)
	type boxUse struct {
		box      string
		sessions int
		last     time.Time
	}
	use := map[string]*boxUse{}
	for _, s := range r.sessions {
		if s.ended.Before(since) || !s.ended.Before(now) || !kept(s.path) {
			continue
		}
		for _, box := range s.works {
			if use[box] == nil {
				use[box] = &boxUse{box: box}
			}
			u := use[box]
			u.sessions++
			if s.ended.After(u.last) {
				u.last = s.ended
			}
		}
	}
	var boxes []*boxUse
	for _, u := range use {
		boxes = append(boxes, u)
	}
	slices.SortFunc(boxes, func(a, b *boxUse) int {
		return cmp.Or(b.sessions-a.sessions, b.last.Compare(a.last), strings.Compare(a.box, b.box))
	})
	var lines []string
	for _, u := range boxes {
		if len(lines) == hotMaxBoxes {
			break
		}
		if b := r.box(u.box, kept); b.link != "" {
			line := fmt.Sprintf("- [%s](%s) — %d session%s, last %s", u.box, b.link, u.sessions, plural(u.sessions),
				u.last.Format("01-02"))
			if b.summary != "" {
				line += ": " + b.summary
			}
			lines = append(lines, line)
		}
	}
	work := len(lines)

	inMemory := map[string]bool{}
	for _, l := range parse.Markdown([]byte(memoryText)).Links {
		inMemory[strings.TrimSuffix(filepath.Base(l.Target), ".md")] = true
	}
	from, to := since.Format(time.DateOnly), now.Format(time.DateOnly)
	var fresh []delta.Note
	for _, n := range r.notes {
		if d := n.AsOf[:10]; d >= from && d <= to && !inMemory[n.ID] && kept("notes/"+n.ID+".md") {
			fresh = append(fresh, n)
		}
	}
	slices.SortStableFunc(fresh, func(a, b delta.Note) int {
		return cmp.Or(strings.Compare(b.AsOf[:10], a.AsOf[:10]), rank(a.Type)-rank(b.Type), strings.Compare(a.ID, b.ID))
	})
	for _, n := range fresh {
		lines = append(lines, "- "+cutSummary(n.Summary)+" — ["+n.ID+"](notes/"+n.ID+".md)")
	}

	head := "# This week (" + from + " .. " + to + ")\n\nRendered by the dream from session notes and notes/; " +
		"edit those, never this file.\n"
	body := head
	words := len(strings.Fields(head))
	for i, line := range lines {
		section := ""
		switch i {
		case 0:
			if work > 0 {
				section = "\n## Work this week\n\n"
			} else {
				section = "\n## New this week\n\n"
			}
		case work:
			section = "\n## New this week\n\n"
		}
		add := section + line + "\n"
		w := len(strings.Fields(add))
		if words+w > config.HotMaxWords || utf8.RuneCountInString(body+add) > hotMaxChars {
			break
		}
		body, words = body+add, words+w
	}
	return "---\ntype: hot\nstatus: current\nsummary: this week's work boxes and new notes, rendered by the dream\nas_of: " +
		to + "\n---\n" + body
}

// box is what a work line links and says: its STATE.md (else its CARD.md) and the CARD's summary (else STATE's).
func (r *HotRecords) box(name string, kept func(string) bool) hotBox {
	if !kept("work/" + name) {
		return hotBox{}
	}
	b, ok := r.boxes[name]
	if !ok {
		for _, f := range []string{"STATE.md", "CARD.md"} {
			if data, err := os.ReadFile(filepath.Join(r.root, "work", name, f)); err == nil {
				if b.link == "" {
					b.link = "work/" + name + "/" + f
				}
				if s := parse.Markdown(data).Summary; s != "" {
					b.summary = cutSummary(s)
				}
			}
		}
		r.boxes[name] = b
	}
	return b
}

func cutSummary(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= hotSummary {
		return s
	}
	return string([]rune(s)[:hotSummary-1]) + "…"
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// RenderHot overwrites hot.md, the start digest's "this week", as of now.
func RenderHot(root string, now time.Time) error {
	rec, err := LoadHotRecords(root)
	if err != nil {
		return err
	}
	memory, err := MemoryIndexText(root, nil)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(root, "hot.md"), []byte(rec.Text(now, nil, memory)))
}
