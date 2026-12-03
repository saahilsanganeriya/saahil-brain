package dream

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"saahil.local/brain/internal/config"
	"saahil.local/brain/internal/delta"
	"saahil.local/brain/internal/llm"
)

var mergeT0 = time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)

// mergeModel is the fake model's side of curate.merge: what the find stage saw and how often each stage was asked.
type mergeModel struct {
	mu        sync.Mutex
	finds     int
	bodies    int
	findInput string
}

func (m *mergeModel) counts() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.finds, m.bodies
}

const mergePlanAnswer = `{"duplicates": [
  {"keep": "anti-pattern-probe-old", "supersede": ["anti-pattern-probe-new"], "why": "same rule"},
  {"keep": "lesson-cap-b", "supersede": ["lesson-cap-a"], "why": "same rule"},
  {"keep": "anti-pattern-noisy-new", "supersede": ["anti-pattern-noisy-old"], "why": "same rule"}],
 "conflicts": [
  {"newer": "decision-flakes-only-rerun", "older": "lesson-rerun-on-depot", "resolution": "narrow", "why": "reruns are for flakes only"},
  {"newer": "decision-p", "older": "decision-q", "resolution": "supersede", "why": "opposite rules"}],
 "stale": [{"id": "lesson-use-old-tool", "replaced_by": "decision-new-tool", "why": "the old tool was replaced"}]}`

// newMergeBrain adds to newBrain current global notes holding one case of each kind curate.merge handles, plus a
// hub-scoped note it must not see. The fake's find answer keeps the OLDER probe note and calls a same-date pair a
// supersede; its bodies answers merge each group, over the 300-char lesson cap for lesson-cap-b, and are not JSON for
// anti-pattern-noisy-new.
func newMergeBrain(t *testing.T) (*Activities, *mergeModel) {
	t.Helper()
	acts, _ := newBrain(t, 0.01)
	acts.Cfg.SkillsDir = ""
	brain := acts.Cfg.BrainRoot
	write(t, filepath.Join(brain, "hubs", "ci-depot.md"),
		"---\nid: ci-depot\ntype: hub\nstatus: current\nsummary: CI on Depot\nbroader: [index]\n---\n")
	slug := strings.ReplaceAll(filepath.Join(config.LaptopHome(), "Documents", "work-repo"), "/", "-")
	importSource := ".import/devbox/" + slug + "/probe.md"
	write(t, filepath.Join(brain, importSource), "a probe memory\n")
	note := func(id, typ, scope, asOf, summary, body, source string) {
		src := ""
		if source != "" {
			src = "sources: [" + source + "]\n"
		}
		write(t, filepath.Join(brain, "notes", id+".md"), "---\nid: "+id+"\ntype: "+typ+"\nstatus: current\nsummary: "+
			summary+"\nscope: "+scope+"\nhubs: [ci-depot]\nevidence: [hubs/ci-depot.md]\n"+src+"as_of: "+asOf+"\n---\n"+body+"\n")
	}
	note("anti-pattern-probe-old", "anti-pattern", "global", "2026-09-30", "A write probe leaves litter in a prod bucket",
		"Wrong move: put a test object to check write access.", importSource)
	note("anti-pattern-probe-new", "anti-pattern", "global", "2026-10-02", "A write probe you cannot delete stays there",
		"Wrong move: write _probe.txt where DeleteObject is denied.", "")
	note("lesson-cap-a", "lesson", "global", "2026-10-01", "When a run fails, read its logs first", "Read the logs first.", "")
	note("lesson-cap-b", "lesson", "global", "2026-10-04", "When a run fails, open its log before rerunning",
		"Open the log before a rerun.", "")
	note("lesson-rerun-on-depot", "lesson", "global", "2026-09-01", "When CI is red, rerun the lane on Depot",
		"Rerun the lane on Depot.", "")
	note("decision-flakes-only-rerun", "decision", "global", "2026-10-07", "Rerun a Depot lane only for a known flake",
		"Owner: rerun only a known flake.", "")
	note("decision-p", "decision", "global", "2026-10-03", "Agents ask the owner and wait", "Ask and wait.", "")
	note("decision-q", "decision", "global", "2026-10-03", "The driver settles design gaps alone", "Settle alone.", "")
	note("lesson-use-old-tool", "lesson", "global", "2026-09-10", "When stacking PRs, use the old stack tool",
		"Use the old tool.", "")
	note("decision-new-tool", "decision", "global", "2026-10-01", "Stacked PRs use gh stack; the old tool was replaced",
		"gh stack replaced the old tool.", "")
	note("anti-pattern-noisy-old", "anti-pattern", "global", "2026-09-01", "Polling a log in a loop floods the context",
		"Wrong move: tail the log every second.", "")
	note("anti-pattern-noisy-new", "anti-pattern", "global", "2026-09-02", "A tight log-polling loop floods the context",
		"Wrong move: poll the log in a loop.", "")
	note("finding-hub-only", "finding", "hub", "2026-10-05", "A hub-scoped finding", "Not global.", "")

	m := &mergeModel{}
	fake := acts.LLM.(*llm.Fake)
	fake.Respond = func(c llm.Call) llm.Result {
		if !strings.HasPrefix(c.Skill, "# Skill: merge") {
			return llm.Result{JSON: json.RawMessage(`{"edits":[]}`)}
		}
		var in struct {
			Stage  string
			Groups []struct{ Keep string }
		}
		_ = json.Unmarshal([]byte(c.Input), &in)
		m.mu.Lock()
		defer m.mu.Unlock()
		if in.Stage == "find" {
			m.finds++
			m.findInput = c.Input
			return llm.Result{JSON: json.RawMessage(mergePlanAnswer)}
		}
		m.bodies++
		if len(in.Groups) == 1 && in.Groups[0].Keep == "anti-pattern-noisy-new" {
			return llm.Result{Text: "not json"}
		}
		var bodies []MergeBody
		for _, g := range in.Groups {
			body := "MERGED " + g.Keep + ": check put and delete rights before any write probe."
			if g.Keep == "lesson-cap-b" {
				body = strings.Repeat("x", config.LessonMaxChars+100)
			}
			bodies = append(bodies, MergeBody{Keep: g.Keep, Body: body})
		}
		out, _ := json.Marshal(map[string]any{"bodies": bodies})
		return llm.Result{JSON: out}
	}
	return acts, m
}

func readNote(t *testing.T, acts *Activities, id string) delta.Note {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(acts.Cfg.BrainRoot, "notes", id+".md"))
	if err != nil {
		t.Fatalf("%s is gone: %v", id, err)
	}
	n, err := delta.Parse(b)
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return n
}

// TestCurateMergeMergesNarrowsAndAsks catches curate.merge losing or misplacing facts: a duplicate kept on the older
// note, a superseded note whose facts never reached the kept body (a merged body the applier refused, or no usable
// body, must leave its whole group alone), one group's bad bodies answer costing the other groups their merge, a
// narrow not written, a refused unit missing from the step record, a same-date pair settled by the model's guess instead of going to the owner, a stale note left
// current, a delete, and a merge whose own writes wake the next dream's merge.
func TestCurateMergeMergesNarrowsAndAsks(t *testing.T) {
	acts, model := newMergeBrain(t)
	rep := runDream(t, acts, Input{Force: true}, mergeT0)
	if s := step(rep, "curate.merge"); s.Status != "ok" || s.Edits != 5 || s.Refused != 1 {
		t.Fatalf("curate.merge: %+v", s)
	} else if !strings.Contains(s.Reason, "1 bodies wait, first: anti-pattern-noisy-new") {
		t.Fatalf("the group with no usable body is not reported as waiting: %s", s.Reason)
	}
	if !strings.Contains(model.findInput, `"project":"work-repo"`) || strings.Contains(model.findInput, "finding-hub-only") {
		t.Fatalf("find input is not the current global notes with their project: %s", model.findInput)
	}

	kept, gone := readNote(t, acts, "anti-pattern-probe-new"), readNote(t, acts, "anti-pattern-probe-old")
	if !strings.HasPrefix(kept.Body, "MERGED anti-pattern-probe-new") || !slices.Contains(kept.Supersedes, gone.ID) ||
		kept.Status != "current" || gone.Status != "superseded" {
		t.Fatalf("duplicate group not merged into the newest note: kept=%+v gone=%+v", kept, gone)
	}
	for _, id := range []string{"lesson-cap-a", "lesson-cap-b", "anti-pattern-noisy-old", "anti-pattern-noisy-new"} {
		if n := readNote(t, acts, id); n.Status != "current" || len(n.Supersedes) > 0 || strings.Contains(n.Body, "xxx") {
			t.Fatalf("a group whose merged body was refused was still changed: %+v", n)
		}
	}
	older := readNote(t, acts, "lesson-rerun-on-depot")
	if !strings.Contains(older.Body, "Narrowed 2026-10-08 by decision-flakes-only-rerun: reruns are for flakes only") ||
		len(older.Related) != 1 || older.Related[0].ID != "decision-flakes-only-rerun" || older.Status != "current" {
		t.Fatalf("narrow not written: %+v", older)
	}
	if readNote(t, acts, "decision-p").Status != "current" || readNote(t, acts, "decision-q").Status != "current" {
		t.Fatal("a same-date pair was settled without the owner")
	}
	queued, err := os.ReadFile(filepath.Join(acts.Cfg.BrainRoot, ".brain", "owner-questions.jsonl"))
	if err != nil || strings.Count(string(queued), "\n") != 1 || !strings.Contains(string(queued), `"ids":["decision-p","decision-q"]`) {
		t.Fatalf("owner question not queued once: %q %v", queued, err)
	}
	if n := readNote(t, acts, "lesson-use-old-tool"); n.Status != "superseded" ||
		!slices.Contains(readNote(t, acts, "decision-new-tool").Supersedes, n.ID) {
		t.Fatalf("stale note not superseded by its replacement: %+v", n)
	}
	if rep.Deletions != 0 || rep.DeletionsRejected != 0 {
		t.Fatalf("deletions=%d rejected=%d", rep.Deletions, rep.DeletionsRejected)
	}

	finds, bodies := model.counts()
	write(t, filepath.Join(acts.Cfg.BrainRoot, "memory", "feedback-later.md"), "a later capture\n")
	second := runDream(t, acts, Input{Force: true}, mergeT0.Add(time.Hour))
	if s := step(second, "curate.merge"); s.Status != "skipped" || !strings.Contains(s.Reason, "no global note changed") {
		t.Fatalf("the merge's own writes woke the next merge: %+v", s)
	}
	if f, b := model.counts(); f != finds || b != bodies {
		t.Fatalf("model asked again: finds %d→%d bodies %d→%d", finds, f, bodies, b)
	}
}

// TestMergeFindSeesWhichPairsAreSettled catches a find that cannot see what earlier merges settled: it named the same
// narrowed and owner-queued pairs again in nearly every dream (one pair 106 times in 13 days), paying for edits that
// code then drops. The next find must see each settled pair on both of its notes (a narrow in a link or in a body line
// alone, an owner question still open), and nothing else as settled.
func TestMergeFindSeesWhichPairsAreSettled(t *testing.T) {
	acts, model := newMergeBrain(t)
	write(t, filepath.Join(acts.Cfg.BrainRoot, "notes", "lesson-links-full.md"), "---\nid: lesson-links-full\n"+
		"type: lesson\nstatus: current\nsummary: A rule narrowed in its body alone\nscope: global\nhubs: [ci-depot]\n"+
		"evidence: [hubs/ci-depot.md]\nas_of: 2026-09-01\n---\nOld rule.\n\nNarrowed 2026-10-01 by decision-p: only for CI\n")
	runDream(t, acts, Input{Force: true}, mergeT0)
	write(t, filepath.Join(acts.Cfg.BrainRoot, "notes", "decision-later.md"), "---\nid: decision-later\ntype: decision\n"+
		"status: current\nsummary: A later owner rule\nscope: global\nhubs: [ci-depot]\nevidence: [hubs/ci-depot.md]\n"+
		"as_of: 2026-10-09\n---\nLater.\n")
	write(t, filepath.Join(acts.Cfg.BrainRoot, "memory", "feedback-later.md"), "a later capture\n")
	answered, _ := json.Marshal(OwnerQuestion{IDs: [2]string{"lesson-cap-a", "decision-new-tool"}, Answered: "narrow"})
	f, err := os.OpenFile(ownerQuestionsPath(acts.Cfg.BrainRoot), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(append(answered, '\n'))
	f.Close()
	runDream(t, acts, Input{Force: true}, mergeT0.Add(time.Hour))
	if f, _ := model.counts(); f != 2 {
		t.Fatalf("the second merge did not run: %d finds", f)
	}
	var in struct{ Notes []MergeEntry }
	if err := json.Unmarshal([]byte(model.findInput), &in); err != nil {
		t.Fatal(err)
	}
	settled := map[string][]string{}
	for _, e := range in.Notes {
		if len(e.Settled) > 0 {
			settled[e.ID] = e.Settled
		}
	}
	want := map[string][]string{
		"lesson-rerun-on-depot": {"decision-flakes-only-rerun"}, "decision-flakes-only-rerun": {"lesson-rerun-on-depot"},
		"decision-p": {"decision-q", "lesson-links-full"}, "decision-q": {"decision-p"},
		"lesson-links-full": {"decision-p"},
	}
	if fmt.Sprint(settled) != fmt.Sprint(want) {
		t.Fatalf("the find does not see the settled pairs:\n got %v\nwant %v", settled, want)
	}
}

// TestASettledPairIsNotDecidedAgain catches a merge that judges a settled pair again: of 59 owner questions, 30 sat on
// pairs a dream also narrowed, 20 narrowed while the question still waited (the dream answered the owner's question)
// and 10 asked after the narrow (the owner asked about a settled pair). A later narrow or owner verdict on a settled
// pair writes and asks nothing; a supersede of a narrowed pair still lands.
func TestASettledPairIsNotDecidedAgain(t *testing.T) {
	acts, _ := newMergeBrain(t)
	brain := acts.Cfg.BrainRoot
	write(t, filepath.Join(brain, "notes", "lesson-links-full.md"), "---\nid: lesson-links-full\ntype: lesson\n"+
		"status: current\nsummary: A rule narrowed in its body alone\nscope: global\nhubs: [ci-depot]\n"+
		"evidence: [hubs/ci-depot.md]\nas_of: 2026-09-01\n---\nOld rule.\n\nNarrowed 2026-10-01 by decision-p: only for CI\n")
	runDream(t, acts, Input{Force: true}, mergeT0)
	open, _ := json.Marshal(OwnerQuestion{IDs: [2]string{"decision-flakes-only-rerun", "lesson-cap-b"}, Question: "which?"})
	f, err := os.OpenFile(ownerQuestionsPath(brain), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(append(open, '\n'))
	f.Close()
	acts.LLM.(*llm.Fake).Respond = func(c llm.Call) llm.Result {
		if !strings.HasPrefix(c.Skill, "# Skill: merge") {
			return llm.Result{JSON: json.RawMessage(`{"edits":[]}`)}
		}
		return llm.Result{JSON: json.RawMessage(`{"duplicates": [], "stale": [], "conflicts": [
  {"newer": "decision-p", "older": "lesson-links-full", "resolution": "owner", "why": "unclear"},
  {"newer": "decision-flakes-only-rerun", "older": "lesson-cap-b", "resolution": "narrow", "why": "flakes only"},
  {"newer": "decision-flakes-only-rerun", "older": "lesson-rerun-on-depot", "resolution": "supersede", "why": "replaced"}]}`)}
	}
	write(t, filepath.Join(brain, "notes", "decision-later.md"), "---\nid: decision-later\ntype: decision\n"+
		"status: current\nsummary: A later owner rule\nscope: global\nhubs: [ci-depot]\nevidence: [hubs/ci-depot.md]\n"+
		"as_of: 2026-10-09\n---\nLater.\n")
	write(t, filepath.Join(brain, "memory", "feedback-later.md"), "a later capture\n")
	runDream(t, acts, Input{Force: true}, mergeT0.Add(time.Hour))

	if n := readNote(t, acts, "lesson-cap-b"); narrowed(n, "decision-flakes-only-rerun") {
		t.Fatalf("the dream answered an open owner question by a narrow: %+v", n)
	}
	queued, _ := os.ReadFile(ownerQuestionsPath(brain))
	if strings.Contains(string(queued), "lesson-links-full") {
		t.Fatalf("the owner was asked about a pair already narrowed:\n%s", queued)
	}
	if n := readNote(t, acts, "lesson-rerun-on-depot"); n.Status != "superseded" {
		t.Fatalf("a supersede of a narrowed pair did not land: %+v", n)
	}
}

// TestNarrowOfAFullLessonGoesInItsLink catches a narrow that can never land: most lesson bodies sit near their
// 300-char cap, so the appended "Narrowed …" line was refused every dream (twelve dreams for one pair) and the older
// rule stayed live as written. A line the body cannot hold goes in the related link's why, and is not written twice.
func TestNarrowOfAFullLessonGoesInItsLink(t *testing.T) {
	acts, _ := newMergeBrain(t)
	brain := acts.Cfg.BrainRoot
	full := strings.TrimSpace(strings.Repeat("Run heavy builds on Depot. ", 10))
	write(t, filepath.Join(brain, "notes", "lesson-full.md"), "---\nid: lesson-full\ntype: lesson\nstatus: current\n"+
		"summary: Heavy builds run on Depot\nscope: global\nhubs: [ci-depot]\nevidence: [hubs/ci-depot.md]\n"+
		"as_of: 2026-09-19\n---\n"+full+"\n")
	plan := MergePlan{Conflicts: []Conflict{{Newer: "decision-flakes-only-rerun", Older: "lesson-full",
		Resolution: "narrow", Why: "package tests may run locally"}}}
	narrow := func(today string) ([]unit, []Edit, []string) {
		_, notes, err := globalCatalog(brain)
		if err != nil {
			t.Fatal(err)
		}
		units, _, _ := mergeUnits(plan, nil, nil, notes, today)
		_, edits, refused, err := acts.dryRunUnits(t.Context(), units)
		if err != nil {
			t.Fatal(err)
		}
		return units, edits, refused
	}
	_, edits, refused := narrow("2026-10-08")
	if len(refused) > 0 || len(edits) != 1 {
		t.Fatalf("the narrow of a full lesson did not land: refused %v, %d edits", refused, len(edits))
	}
	write(t, filepath.Join(brain, edits[0].Path), edits[0].Content)
	n := readNote(t, acts, "lesson-full")
	if strings.TrimSpace(n.Body) != full || len(n.Related) != 1 || n.Related[0].ID != "decision-flakes-only-rerun" ||
		n.Related[0].Why != "Narrowed 2026-10-08: package tests may run locally" {
		t.Fatalf("narrowing not in the link's why, body unchanged: body %q related %+v", n.Body, n.Related)
	}
	if units, _, _ := narrow("2026-10-09"); len(units) != 0 {
		t.Fatalf("a narrow already in the link is written again: %+v", units)
	}
}

// TestNarrowOfANoteWithFullRelatedWritesTheLineAlone catches a narrow refused every dream: the older note already
// holds the related links the applier allows, so the narrowing link made one too many and the applier refused the
// whole unit, line and all (one pair refused in 4 dreams of one day, another in 3 dreams), and the older rule stayed
// live as written. The line goes in without the link and is not written twice; a lesson that cannot hold the line
// either is named as waiting, not refused.
func TestNarrowOfANoteWithFullRelatedWritesTheLineAlone(t *testing.T) {
	acts, _ := newMergeBrain(t)
	brain := acts.Cfg.BrainRoot
	var related []string
	for i := 1; i <= config.LinksPerKindMax; i++ {
		id := fmt.Sprintf("decision-earlier-%d", i)
		write(t, filepath.Join(brain, "notes", id+".md"), "---\nid: "+id+"\ntype: decision\nstatus: superseded\n"+
			"summary: An earlier narrower rule\nscope: global\nhubs: [ci-depot]\nevidence: [hubs/ci-depot.md]\n"+
			"as_of: 2026-10-01\n---\nAn earlier rule.\n")
		related = append(related, "{id: "+id+", why: the newer owner rule that narrows this one}")
	}
	head := func(id, typ string) string {
		return "---\nid: " + id + "\ntype: " + typ + "\nstatus: current\nsummary: Detach a process that must outlive " +
			"the session\nscope: global\nhubs: [ci-depot]\nevidence: [hubs/ci-depot.md]\nrelated: [" +
			strings.Join(related, ", ") + "]\nas_of: 2026-09-19\n---\n"
	}
	write(t, filepath.Join(brain, "notes", "anti-pattern-full-links.md"), head("anti-pattern-full-links", "anti-pattern")+
		"Right move: launch a durable process detached and record its PID.\n")
	full := strings.TrimSpace(strings.Repeat("Detach durable runs and record the PID. ", 7))
	write(t, filepath.Join(brain, "notes", "lesson-full-links.md"), head("lesson-full-links", "lesson")+full+"\n")
	why := "watchers use run_in_background"
	bodiesCalls := 0
	acts.LLM.(*llm.Fake).Respond = func(c llm.Call) llm.Result {
		if !strings.Contains(c.Input, `"stage":"find"`) {
			bodiesCalls++
			return llm.Result{JSON: json.RawMessage(`{"bodies": []}`)}
		}
		conflict := `{"newer": "decision-flakes-only-rerun", "older": "%s", "resolution": "narrow", "why": "` + why + `"}`
		return llm.Result{JSON: json.RawMessage(`{"duplicates": [], "stale": [], "conflicts": [` +
			fmt.Sprintf(conflict, "anti-pattern-full-links") + `, ` + fmt.Sprintf(conflict, "lesson-full-links") + `]}`)}
	}
	merge := func(today string) MergeStepResult {
		res, err := acts.MergeStep(t.Context(), MergeStepInput{BudgetUSD: 1, CapUSD: 10, Today: today})
		if err != nil || res.Status != "ok" {
			t.Fatalf("merge: %+v %v", res, err)
		}
		return res
	}

	res := merge("2026-11-22")
	if len(res.Refused) > 0 || len(res.Edits) != 1 {
		t.Fatalf("the narrow of a note with full related links did not land: refused %v, %d edits", res.Refused, len(res.Edits))
	}
	write(t, filepath.Join(brain, res.Edits[0].Path), res.Edits[0].Content)
	n := readNote(t, acts, "anti-pattern-full-links")
	if !strings.HasSuffix(strings.TrimSpace(n.Body), "Narrowed 2026-11-22 by decision-flakes-only-rerun: "+why) ||
		len(n.Related) != config.LinksPerKindMax || n.Related[0].ID != "decision-earlier-1" {
		t.Fatalf("not the narrowing line alone, the related links kept: body %q related %+v", n.Body, n.Related)
	}
	if len(res.Waiting) != 1 || !strings.HasPrefix(res.Waiting[0], "lesson-full-links: ") || bodiesCalls != 0 {
		t.Fatalf("the lesson that holds neither the line nor a link is not named as waiting, or a shorter body was paid "+
			"for: waiting %q, %d bodies calls", res.Waiting, bodiesCalls)
	}
	if again := merge("2026-11-23"); len(again.Edits) != 0 || len(again.Refused) != 0 {
		t.Fatalf("a narrow already in the body is written again: %d edits, refused %v", len(again.Edits), again.Refused)
	}
}

// TestNarrowOfAFullNoteWritesItShorter catches a narrow refused every dream: a note a few bytes under the 4 KB cap
// holds neither the "Narrowed …" line nor the link with that line as its why (one pair refused in 12 of 39 dreams,
// 2026-10-22..27). The bodies stage writes that note shorter, every fact kept, code appends the line, and the next
// merge asks no model about it again.
func TestNarrowOfAFullNoteWritesItShorter(t *testing.T) {
	acts, _ := newMergeBrain(t)
	brain := acts.Cfg.BrainRoot
	fact := "Rung %d: settle the gap by the design's principles and log a driver ruling for veto."
	var long, short []string
	for i := 1; i <= 46; i++ {
		long = append(long, fmt.Sprintf(fact+" Keep going and do not wait on the owner for it.", i))
		short = append(short, fmt.Sprintf(fact, i))
	}
	head := "---\nid: playbook-full\ntype: playbook\nstatus: current\nsummary: The driver settles design gaps by a ladder\n" +
		"scope: global\nhubs: [ci-depot]\nevidence: [hubs/ci-depot.md]\nas_of: 2026-09-27\n---\n"
	for len(head+strings.Join(long, "\n")+"\n") > config.NoteMaxBytes-20 {
		long = long[:len(long)-1]
		short = short[:len(short)-1]
	}
	write(t, filepath.Join(brain, "notes", "playbook-full.md"), head+strings.Join(long, "\n")+"\n")
	why := "agents ask the owner and wait while questions are on; the ladder holds when they are off"

	var groups []MergeGroupInput
	fake := acts.LLM.(*llm.Fake)
	fake.Respond = func(c llm.Call) llm.Result {
		var in struct {
			Stage  string
			Groups []MergeGroupInput
		}
		_ = json.Unmarshal([]byte(c.Input), &in)
		if in.Stage == "find" {
			return llm.Result{JSON: json.RawMessage(`{"duplicates": [], "stale": [], "conflicts": [{"newer": ` +
				`"decision-flakes-only-rerun", "older": "playbook-full", "resolution": "narrow", "why": "` + why + `"}]}`)}
		}
		groups = append(groups, in.Groups...)
		out, _ := json.Marshal(map[string]any{"bodies": []MergeBody{{Keep: "playbook-full", Body: strings.Join(short, "\n")}}})
		return llm.Result{JSON: out}
	}
	merge := func(today string) MergeStepResult {
		res, err := acts.MergeStep(t.Context(), MergeStepInput{BudgetUSD: 1, CapUSD: 10, Today: today})
		if err != nil || res.Status != "ok" {
			t.Fatalf("merge: %+v %v", res, err)
		}
		return res
	}

	res := merge("2026-10-08")
	if len(res.Refused) > 0 || len(res.Edits) != 1 {
		t.Fatalf("the narrow of a full note did not land: refused %v, %d edits", res.Refused, len(res.Edits))
	}
	if len(groups) != 1 || groups[0].Keep != "playbook-full" || len(groups[0].Supersede) != 0 || groups[0].CapChars <= 0 ||
		groups[0].CapChars >= len(strings.Join(long, "\n")) {
		t.Fatalf("the full note was not asked to be written shorter, under a cap that leaves room: %+v", groups)
	}
	write(t, filepath.Join(brain, res.Edits[0].Path), res.Edits[0].Content)
	n := readNote(t, acts, "playbook-full")
	line := "Narrowed 2026-10-08 by decision-flakes-only-rerun: " + why
	if !strings.HasPrefix(n.Body, short[0]) || !strings.HasSuffix(strings.TrimSpace(n.Body), line) ||
		len(n.Related) != 1 || n.Related[0].ID != "decision-flakes-only-rerun" || len(res.Edits[0].Content) > config.NoteMaxBytes {
		t.Fatalf("not the shorter body with the narrowing line and its link, within the cap: %d bytes, related %+v, body %q",
			len(res.Edits[0].Content), n.Related, n.Body)
	}

	if again := merge("2026-10-09"); len(again.Edits) != 0 || len(again.Refused) != 0 || len(groups) != 1 {
		t.Fatalf("a narrow already written is asked or written again: %d edits, refused %v, %d bodies calls",
			len(again.Edits), again.Refused, len(groups))
	}
}

// TestMergeGateRunsOnChangeOrDaily catches a merge gate that never wakes for a changed global note, or that pays every
// dream when nothing changed: it runs on a change to the global set, and with no change only once 24 h have passed.
func TestMergeGateRunsOnChangeOrDaily(t *testing.T) {
	acts, _ := newMergeBrain(t)
	ctx := t.Context()
	if g, err := acts.MergeGate(ctx, mergeT0); err != nil || g.Skip != "" {
		t.Fatalf("first merge should run: %+v %v", g, err)
	}
	if _, err := acts.MergeDone(ctx, MergeDoneInput{RunID: "r1", Now: mergeT0}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		after  time.Duration
		change bool
		runs   bool
	}{{time.Hour, false, false}, {25 * time.Hour, false, true}, {2 * time.Hour, true, true}} {
		if c.change {
			write(t, filepath.Join(acts.Cfg.BrainRoot, "notes", "decision-p.md"), strings.Replace(
				string(must(os.ReadFile(filepath.Join(acts.Cfg.BrainRoot, "notes", "decision-p.md")))),
				"Agents ask the owner and wait", "Agents ask the owner and wait for the answer", 1))
		}
		g, err := acts.MergeGate(ctx, mergeT0.Add(c.after))
		if err != nil || (g.Skip == "") != c.runs {
			t.Fatalf("after %s (changed=%v): skip=%q err=%v, want runs=%v", c.after, c.change, g.Skip, err, c.runs)
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestDuplicateGroupKeepsANoteThatHoldsIt catches a merge that can never land: the group kept its newest note, a
// lesson (300 chars), though an older member's body was far over that cap, so the merged body was refused in every
// dream (5 of 10 on one day for one pair) or, when it fitted, lost the older note's facts. The kept note is the
// newest one whose cap holds the longest body of the group, and it takes the newest date; a group that fits its
// newest note keeps it as before.
func TestDuplicateGroupKeepsANoteThatHoldsIt(t *testing.T) {
	acts, _ := newMergeBrain(t)
	brain := acts.Cfg.BrainRoot
	note := func(id, typ, asOf, body string) {
		write(t, filepath.Join(brain, "notes", id+".md"), "---\nid: "+id+"\ntype: "+typ+"\nstatus: current\nsummary: Name "+
			"runs by their ids\nscope: global\nhubs: [ci-depot]\nevidence: [hubs/ci-depot.md]\nas_of: "+asOf+"\n---\n"+body+"\n")
	}
	long := strings.TrimSpace(strings.Repeat("Wrong move: a label the text never defines. ", 30))
	note("anti-pattern-long-old", "anti-pattern", "2026-10-01", long)
	note("lesson-short-new", "lesson", "2026-10-10", "Name runs by their ids.")
	note("anti-pattern-brief-old", "anti-pattern", "2026-10-01", "Wrong move: an undefined label.")
	note("lesson-brief-new", "lesson", "2026-10-10", "Define each label.")
	_, notes, err := globalCatalog(brain)
	if err != nil {
		t.Fatal(err)
	}
	plan := settlePlan(MergePlan{Duplicates: []DuplicateGroup{
		{Keep: "lesson-short-new", Supersede: []string{"anti-pattern-long-old"}},
		{Keep: "lesson-brief-new", Supersede: []string{"anti-pattern-brief-old"}}}}, notes, nil)
	if len(plan.Duplicates) != 2 {
		t.Fatalf("groups: %+v", plan.Duplicates)
	}
	if g := plan.Duplicates[0]; g.Keep != "anti-pattern-long-old" || !slices.Equal(g.Supersede, []string{"lesson-short-new"}) {
		t.Fatalf("the group keeps a note that cannot hold its longest body: %+v", g)
	}
	if g := plan.Duplicates[1]; g.Keep != "lesson-brief-new" {
		t.Fatalf("a group that fits its newest note no longer keeps it: %+v", g)
	}
	merged := long + " Right move: name the run by its id."
	units, _, _ := mergeUnits(plan, map[string]string{"anti-pattern-long-old": merged}, nil, notes, "2026-10-11")
	_, edits, refused, err := acts.dryRunUnits(t.Context(), units)
	if err != nil || len(refused) > 0 || len(edits) != 2 {
		t.Fatalf("the merge did not land: refused %v, %d edits, %v", refused, len(edits), err)
	}
	for _, e := range edits {
		write(t, filepath.Join(brain, e.Path), e.Content)
	}
	kept, gone := readNote(t, acts, "anti-pattern-long-old"), readNote(t, acts, "lesson-short-new")
	if strings.TrimSpace(kept.Body) != merged || kept.AsOf != "2026-10-10" || kept.Status != "current" ||
		!slices.Contains(kept.Supersedes, gone.ID) || gone.Status != "superseded" {
		t.Fatalf("kept=%+v gone=%+v", kept, gone)
	}
}

// stagePriced charges the find and bodies stages their own prices and records each call whose ceiling, as the CLI
// passes it on (--max-budget-usd, 2 decimals), is more than the run cap leaves.
type stagePriced struct {
	llm.Runner
	find, bodies float64
	spent        float64
	over         []string
	bodiesCalls  int
}

func (s *stagePriced) Run(ctx context.Context, c llm.Call) (llm.Result, error) {
	if passed, _ := strconv.ParseFloat(strconv.FormatFloat(c.MaxBudgetUSD, 'f', 2, 64), 64); passed > RunCapUSD-s.spent+1e-9 {
		s.over = append(s.over, fmt.Sprintf("--max-budget-usd %.2f with $%.4f spent", passed, s.spent))
	}
	res, err := s.Runner.Run(ctx, c)
	res.CostUSD = s.bodies
	if strings.Contains(c.Input, `"stage":"find"`) {
		res.CostUSD = s.find
	} else {
		s.bodiesCalls++
	}
	s.spent += res.CostUSD
	return res, err
}

// TestMergeBodiesFitWhatTheRunCapLeaves catches a bodies call that reserved the find's whole $2.50 step budget: in a
// dream that had spent $5.76 of its $8 run cap, every bodies call waited although one costs $0.13 on average ($1.23
// at most of 361), so its 4 duplicate groups wrote 0 files (2026-11-23 19Z; bodies waited on the cap in 68 of 252
// merges). A bodies call takes what the cap leaves, at most the step budget, and waits only below the floor a call
// needs; no ceiling ever passes the run cap. The find keeps its whole budget: it costs up to $2.28, so started on what
// the cap leaves it would overrun and lose the plan.
func TestMergeBodiesFitWhatTheRunCapLeaves(t *testing.T) {
	const find, bodies = 1.57, 0.13
	budget := stepBudgetUSD[config.ModelJudgment]
	for _, tc := range []struct {
		name       string
		spentFirst float64 // spent before the merge; the find adds its price
		lands      bool
	}{
		{"the cap leaves $2.2388 after the find", RunCapUSD - 2.2388 - find, true},
		{"the cap leaves less than a call's floor", RunCapUSD - minCallBudgetUSD + 0.06 - find, false},
		{"the cap leaves less than the find's budget", RunCapUSD - budget + 0.01, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acts, _ := newMergeBrain(t)
			priced := &stagePriced{Runner: acts.LLM, find: find, bodies: bodies, spent: tc.spentFirst}
			acts.LLM = priced
			res, err := acts.MergeStep(t.Context(), MergeStepInput{RunSpentUSD: tc.spentFirst,
				BudgetUSD: budget, CapUSD: RunCapUSD, Today: "2026-11-23"})
			if tc.spentFirst+budget > RunCapUSD {
				if err != nil || res.Status != "skipped" || res.Calls != 0 || !strings.Contains(res.Reason, "cost cap: $") {
					t.Fatalf("the find started on less than its budget: %+v %v", res, err)
				}
				return
			}
			if err != nil || res.Status != "ok" {
				t.Fatalf("merge: %+v %v", res, err)
			}
			if len(priced.over) > 0 {
				t.Fatalf("a call's ceiling passes what the run cap leaves: %v", priced.over)
			}
			if tc.spentFirst+res.CostUSD > RunCapUSD {
				t.Fatalf("the run spent $%.2f of its $%.2f cap", tc.spentFirst+res.CostUSD, RunCapUSD)
			}
			merged := false
			for _, e := range res.Edits {
				merged = merged || strings.Contains(e.Content, "MERGED anti-pattern-probe-new")
			}
			if !tc.lands {
				if priced.bodiesCalls != 0 || merged || len(res.Waiting) == 0 ||
					!strings.Contains(res.Waiting[0], "run cap: $") || !strings.Contains(res.Waiting[0], " leaves $0.94") {
					t.Fatalf("under the floor a bodies call was made or its wait does not say what the cap leaves: "+
						"%d calls, merged %v, waiting %q", priced.bodiesCalls, merged, res.Waiting)
				}
				return
			}
			for _, w := range res.Waiting {
				if strings.Contains(w, "cap") {
					t.Fatalf("a bodies call waits on the cap while it leaves $2.2388: %q", res.Waiting)
				}
			}
			if priced.bodiesCalls != 3 || !merged {
				t.Fatalf("the duplicate groups did not get their bodies: %d calls, merged %v, waiting %q",
					priced.bodiesCalls, merged, res.Waiting)
			}
		})
	}
}
