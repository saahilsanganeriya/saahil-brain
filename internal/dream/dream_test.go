package dream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/testsuite"

	"saahil.local/brain/internal/llm"
)

// newBrain builds a synthetic brain with one session, one memory capture and every dream skill, wired to a fake LLM
// that writes one note per call (so every later step has input).
func newBrain(t *testing.T, costPerCall float64) (*Activities, *llm.Fake) {
	t.Helper()
	brain, skills := t.TempDir(), t.TempDir()
	write(t, filepath.Join(brain, "sessions/devbox/2026/10/2026-10-08-0000abcd-sample.md"), "---\ntype: session\n---\nran tests\n")
	write(t, filepath.Join(brain, "memory/feedback-sample.md"), "prefer table-driven tests\n")
	for _, s := range []string{"distil", "file", "link", "hubs", "summarise", "verify"} {
		write(t, filepath.Join(skills, s+".md"), "# skill "+s+"\n")
	}
	fake := &llm.Fake{CostUSD: costPerCall, Respond: func(c llm.Call) llm.Result {
		name := strings.TrimPrefix(strings.SplitN(c.Skill, "\n", 2)[0], "# skill ")
		out, _ := json.Marshal(map[string]any{"edits": []Edit{{Path: "notes/finding-from-" + name + ".md",
			Action: "write", Content: "---\nid: finding-from-" + name + "\n---\nsynthetic\n"}}})
		return llm.Result{JSON: out}
	}}
	ledger, err := llm.OpenLedger(filepath.Join(brain, ".index", "brain.db"), filepath.Join(brain, ".data", "llm"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ledger.Close() })
	cfg := Config{BrainRoot: brain, SkillsDir: skills, BrainBin: filepath.Join(brain, "no-brain-cli")}
	return &Activities{Cfg: cfg, LLM: fake, Ledger: ledger}, fake
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := writeFile(path, []byte(content)); err != nil {
		t.Fatal(err)
	}
}

func runDream(t *testing.T, acts *Activities, in Input, start time.Time) Report {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(start)
	env.RegisterWorkflow(DreamWorkflow)
	env.RegisterWorkflow(LearnSessionWorkflow)
	env.RegisterActivity(acts)
	env.ExecuteWorkflow(DreamWorkflow, in)
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil {
		t.Fatalf("workflow: completed=%v err=%v", env.IsWorkflowCompleted(), env.GetWorkflowError())
	}
	var rep Report
	if err := env.GetWorkflowResult(&rep); err != nil {
		t.Fatal(err)
	}
	return rep
}

// runDreamDeployed runs a forced dream with SkillStep under the LLMStep activity name, as brain-worker registers it.
func runDreamDeployed(t *testing.T, acts *Activities) Report {
	t.Helper()
	return runDreamDeployedAt(t, acts, time.Now().UTC())
}

func runDreamDeployedAt(t *testing.T, acts *Activities, start time.Time) Report {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(start)
	env.RegisterWorkflow(DreamWorkflow)
	env.RegisterActivity(acts)
	env.OnActivity(acts.LLMStep, mock.Anything, mock.Anything).Return(
		func(ctx context.Context, in LLMStepInput) (LLMStepResult, error) { return acts.SkillStep(ctx, in) })
	env.ExecuteWorkflow(DreamWorkflow, Input{Force: true})
	var rep Report
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if err := env.GetWorkflowResult(&rep); err != nil {
		t.Fatal(err)
	}
	return rep
}

func step(rep Report, name string) StepRecord {
	for _, s := range rep.Steps {
		if s.Name == name {
			return s
		}
	}
	return StepRecord{}
}

// TestDreamSkipsWhenNothingNew catches a dream that runs (and pays) every hour with nothing new — in particular one
// whose own writes to notes/ count as new material and wake the next dream.
func TestDreamSkipsWhenNothingNew(t *testing.T) {
	acts, fake := newBrain(t, 0.01)
	t0 := time.Now().UTC()
	first := runDream(t, acts, Input{}, t0)
	if first.Status != "completed" || first.Edits == 0 {
		t.Fatalf("first dream should run and write: %+v", first)
	}
	calls := fake.Calls()

	second := runDream(t, acts, Input{}, t0.Add(13*time.Hour))
	if second.Status != "skipped" || !strings.Contains(second.Skipped, "nothing new") || fake.Calls() != calls {
		t.Fatalf("second dream: status=%s skipped=%q calls %d→%d", second.Status, second.Skipped, calls, fake.Calls())
	}
	if _, err := os.Stat(filepath.Join(acts.Cfg.BrainRoot, ".brain", "dream-runs", second.RunID+".json")); err == nil {
		t.Fatal("a skipped dream wrote a run report")
	}
}

// TestDreamIsIdempotent catches a retry or rerun that pays twice or rewrites files: the same material must map to the
// same idempotency keys (answered from the ledger for $0) and the same content must be a no-op, not an edit.
func TestDreamIsIdempotent(t *testing.T) {
	acts, fake := newBrain(t, 0.01)
	t0 := time.Now().UTC()
	first := runDream(t, acts, Input{Force: true}, t0)
	if first.LLMCalls == 0 || first.Edits == 0 {
		t.Fatalf("first dream did nothing: %+v", first)
	}
	calls := fake.Calls()

	// Same inputs: forget the dream happened, so the gate offers exactly the same material again.
	if err := os.Remove(filepath.Join(acts.Cfg.BrainRoot, ".brain", "dream-state.json")); err != nil {
		t.Fatal(err)
	}
	second := runDream(t, acts, Input{Force: true}, t0.Add(time.Hour))
	if fake.Calls() != calls || second.LLMCalls != 0 || second.LLMCached != first.LLMCalls {
		t.Fatalf("replay made new LLM calls: fake %d→%d, report calls=%d cached=%d", calls, fake.Calls(),
			second.LLMCalls, second.LLMCached)
	}
	if second.Edits != 0 || second.CostUSD != 0 {
		t.Fatalf("replay edited %d files for $%.2f", second.Edits, second.CostUSD)
	}
}

// TestCostCapStopsLLMSteps catches a run that keeps calling the model past $8: a step whose spent + budget
// would pass the cap is skipped with the reason, and the deterministic steps still finish.
func TestCostCapStopsLLMSteps(t *testing.T) {
	// learn has nothing to judge in the sample session; file (haiku) → $3, link (opus) → $6, hubs would need $8.50
	acts, fake := newBrain(t, 3.0)
	rep := runDream(t, acts, Input{Force: true}, time.Now().UTC())
	if fake.Calls() != 2 || rep.CostUSD > RunCapUSD {
		t.Fatalf("calls=%d cost=$%.2f", fake.Calls(), rep.CostUSD)
	}
	for _, name := range []string{"curate.hubs", "verify"} {
		if s := step(rep, name); s.Status != "skipped" || !strings.Contains(s.Reason, "run cap") {
			t.Fatalf("%s: %+v", name, s)
		}
	}
	if rep.Status != "completed" || step(rep, "commit").Status != "ok" {
		t.Fatalf("deterministic steps did not finish: %+v", rep)
	}
}

// pricedFake charges each skill its own price, so a test can place the run's spend exactly against the cap.
type pricedFake struct {
	llm.Fake
	price map[string]float64
}

func (f *pricedFake) Run(ctx context.Context, c llm.Call) (llm.Result, error) {
	res, err := f.Fake.Run(ctx, c)
	res.CostUSD = f.price[strings.TrimPrefix(strings.SplitN(c.Skill, "\n", 2)[0], "# skill ")]
	return res, err
}

// TestCapRefusalSkipsOnlyStepsThatCannotFit catches one step's refusal at the $8 cap skipping every later model step:
// curate.merge's $2.50 budget did not fit $2.07 left, and verify, whose batches need $1.00, was skipped with it, so a
// dream's 50 learn edits went unverified. A later step still runs when its smallest call fits what the run has left.
func TestCapRefusalSkipsOnlyStepsThatCannotFit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		filePrice   float64 // file and link each cost this; hubs ($2.50) never fits after them
		verifyRuns  bool
		wantCostUSD string
	}{
		{"$2.00 left fits a verify batch", 3.00, true, "6.40"},
		{"$0.80 left fits no verify batch", 3.60, false, "7.20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			brain, skills := t.TempDir(), t.TempDir()
			write(t, filepath.Join(brain, "memory/feedback-rebase.md"), "rebase before push\n")
			write(t, filepath.Join(brain, "hubs/index.md"), "---\nid: index\ntype: hub\nstatus: current\nsummary: home\n---\n")
			write(t, filepath.Join(brain, "hubs/git.md"), "---\nid: git\ntype: hub\nstatus: current\nsummary: git\nbroader: [index]\n---\n")
			for _, s := range []string{"distil", "file", "link", "hubs", "summarise", "verify"} {
				write(t, filepath.Join(skills, s+".md"), "# skill "+s+"\n")
			}
			fake := &pricedFake{price: map[string]float64{"file": tc.filePrice, "link": tc.filePrice, "verify": 0.40}}
			fake.Respond = func(c llm.Call) llm.Result {
				switch {
				case strings.HasPrefix(c.Skill, "# skill file"):
					return llm.Result{JSON: json.RawMessage(`{"ops":[{"op":"add_note","note":{"id":"lesson-rebase-before-push",
 "type":"lesson","status":"current","summary":"rebase before push","scope":"global","hubs":["git"],
 "evidence":["memory/feedback-rebase.md"],"body":"When pushing → rebase first, because CI ran on a stale base."}}]}`)}
				case strings.HasPrefix(c.Skill, "# skill verify"):
					return llm.Result{JSON: json.RawMessage(`{"ops":[],"verdicts":[{"id":"lesson-rebase-before-push","verdict":"keep"}]}`)}
				}
				return llm.Result{JSON: json.RawMessage(`{"ops":[]}`)}
			}
			ledger, err := llm.OpenLedger(filepath.Join(brain, ".index", "brain.db"), filepath.Join(brain, ".data", "llm"))
			if err != nil {
				t.Fatal(err)
			}
			defer ledger.Close()
			acts := &Activities{Cfg: Config{BrainRoot: brain, SkillsDir: skills, BrainBin: filepath.Join(brain, "none")},
				LLM: fake, Ledger: ledger}

			rep := runDreamDeployed(t, acts)

			if s := step(rep, "curate.hubs"); s.Status != "skipped" || !strings.Contains(s.Reason, "run cap") {
				t.Fatalf("curate.hubs should be refused at the cap: %+v", s)
			}
			v := step(rep, "verify")
			if ran := v.Status == "ok" && v.Called; ran != tc.verifyRuns {
				t.Fatalf("verify ran=%v, want %v: %+v", ran, tc.verifyRuns, v)
			}
			if !tc.verifyRuns && !strings.Contains(v.Reason, "run cap") {
				t.Fatalf("verify skipped without naming the cap: %+v", v)
			}
			if got := fmt.Sprintf("%.2f", rep.CostUSD); got != tc.wantCostUSD || rep.CostUSD > RunCapUSD {
				t.Fatalf("run cost $%s, want $%s (never over $%.2f)", got, tc.wantCostUSD, RunCapUSD)
			}
		})
	}
}

// TestApplyEditsStaysInsideTheBrain catches the dream deleting a file or writing outside the brain's knowledge
// folders — above all into saahil-docs through a linked work/ folder — and checks each refusal is counted.
func TestApplyEditsStaysInsideTheBrain(t *testing.T) {
	acts, _ := newBrain(t, 0)
	shadow := t.TempDir()
	acts.Cfg.Forbidden = []string{shadow}
	if err := os.Symlink(shadow, filepath.Join(acts.Cfg.BrainRoot, "work")); err != nil {
		t.Fatal(err)
	}
	edits := []Edit{
		{Path: "memory/feedback-sample.md", Action: "delete"},
		{Path: "../outside.md", Action: "write", Content: "x"},
		{Path: "work/box/STATE.md", Action: "write", Content: "x"},
		{Path: ".index/brain.md", Action: "write", Content: "x"},
		{Path: "notes/finding-ok.md", Action: "write", Content: "ok"},
	}
	res, err := acts.ApplyEdits(t.Context(), ApplyInput{RunID: "r", Step: "file", Edits: edits, Remaining: MaxEdits})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != 1 || res.Applied[0].Path != "notes/finding-ok.md" || len(res.Rejected) != 4 {
		t.Fatalf("applied=%+v rejected=%+v", res.Applied, res.Rejected)
	}
	if _, err := os.Stat(filepath.Join(acts.Cfg.BrainRoot, "memory/feedback-sample.md")); err != nil {
		t.Fatal("the delete went through")
	}
	if entries, _ := os.ReadDir(shadow); len(entries) != 0 {
		t.Fatal("wrote into the read-only root")
	}
}

// TestMaterialWaitsWhenItsStepDidNotRun catches a dream that advances a watermark past material its step never
// processed (skill missing, cost cap, failure): that material would be dropped instead of waiting for the next dream.
func TestMaterialWaitsWhenItsStepDidNotRun(t *testing.T) {
	acts, _ := newBrain(t, 0.01)
	skill := filepath.Join(acts.Cfg.SkillsDir, "file.md")
	if err := os.Rename(skill, skill+".off"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().UTC()
	first := runDream(t, acts, Input{Force: true}, t0)
	if s := step(first, "file"); s.Status != "skipped" || !strings.Contains(s.Reason, "skill missing") {
		t.Fatalf("file step: %+v", s)
	}
	if err := os.Rename(skill+".off", skill); err != nil {
		t.Fatal(err)
	}
	second := runDream(t, acts, Input{Force: true}, t0.Add(time.Hour))
	if second.Material.Captures != 1 || !step(second, "file").Called {
		t.Fatalf("the capture did not wait: material=%+v file=%+v", second.Material, step(second, "file"))
	}
}

// deadRoute is a model route that never answers: its probe gets nothing back, and so would any call made after it.
type deadRoute struct{ runs, probes atomic.Int32 }

func (d *deadRoute) Run(context.Context, llm.Call) (llm.Result, error) {
	d.runs.Add(1)
	return llm.Result{}, errors.New("claude: signal: killed (stderr 0 bytes)")
}

func (d *deadRoute) Probe(context.Context) (llm.Result, error) {
	d.probes.Add(1)
	return llm.Result{}, errors.New("no answer in 2m0s")
}

// TestADeadModelRouteCostsOneProbeAndLeavesTheNextHourFree catches the outage shape of 11-07 and 11-27: with a route
// that never answered, every model step waited out its 20-minute limit twice (285 min a dream), and the finished
// dream then held the next one off for 12 h, so the brain stayed behind for hours after the route came back.
func TestADeadModelRouteCostsOneProbeAndLeavesTheNextHourFree(t *testing.T) {
	acts, _ := newBrain(t, 0.01)
	route := &deadRoute{}
	acts.LLM = route
	t0 := time.Now().UTC()
	first := runDream(t, acts, Input{}, t0)
	if p := step(first, "probe"); p.Status != "failed" || !strings.Contains(p.Reason, "no answer in 2m0s") {
		t.Fatalf("probe step: %+v", p)
	}
	if route.runs.Load() != 0 || route.probes.Load() != 1 {
		t.Fatalf("model asked %d times after %d probes; a dead route must be asked once", route.runs.Load(), route.probes.Load())
	}
	next := runDream(t, acts, Input{}, t0.Add(time.Hour))
	if next.Status == "skipped" || next.Material.Sessions != 1 {
		t.Fatalf("an hour later: status=%s skipped=%q sessions=%d; the gate held the retry or the session did not wait",
			next.Status, next.Skipped, next.Material.Sessions)
	}
}

// TestShadowDreamNeverWritesWork catches a shadow-mode dream writing a CARD or STATE into work/, which would make the
// cut-over's one-rename swap of saahil-docs into an empty work/ fail.
func TestShadowDreamNeverWritesWork(t *testing.T) {
	acts, _ := newBrain(t, 0)
	if err := os.MkdirAll(filepath.Join(acts.Cfg.BrainRoot, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	edit := []Edit{{Path: "work/box/CARD.md", Action: "write", Content: "card"}}
	res, err := acts.ApplyEdits(t.Context(), ApplyInput{RunID: "r", Step: "render", Edits: edit, Remaining: MaxEdits})
	if err != nil || len(res.Applied) != 0 {
		t.Fatalf("shadow dream wrote work/: applied=%+v err=%v", res.Applied, err)
	}
	if err := os.WriteFile(filepath.Join(acts.Cfg.BrainRoot, ".brain", "live"), nil, 0o644); err != nil {
		if err := os.MkdirAll(filepath.Join(acts.Cfg.BrainRoot, ".brain"), 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(acts.Cfg.BrainRoot, ".brain", "live"), nil, 0o644)
	}
	res, err = acts.ApplyEdits(t.Context(), ApplyInput{RunID: "r2", Step: "render", Edits: edit, Remaining: MaxEdits})
	if err != nil || len(res.Applied) != 1 {
		t.Fatalf("live dream could not write work/: applied=%+v rejected=%+v err=%v", res.Applied, res.Rejected, err)
	}
}

// Catches the run's edit cap going first come, first served: on 2026-10-12 learn, file and curate.link filled the 50
// edits in all three dreams, so curate.hubs, curate.merge, curate.cards and verify landed nothing, run after run.
func TestCurationStepsShareTheEditCap(t *testing.T) {
	proposed := []struct {
		step string
		n    int
	}{{"learn", 10}, {"file", 19}, {"curate.link", 22}, {"curate.hubs", 7}, {"curate.merge", 5}, {"curate.cards", 3},
		{"verify", 5}}
	applied, landed := 0, map[string]int{}
	for _, p := range proposed {
		landed[p.step] = min(p.n, editBudget(p.step, applied))
		applied += landed[p.step]
	}
	if landed["learn"] != 10 || landed["file"] != 19 {
		t.Fatalf("learn and file consume their input and keep first claim: landed %v", landed)
	}
	for _, p := range proposed[2:] {
		if landed[p.step] == 0 {
			t.Errorf("%s landed 0 of %d edits: %v", p.step, p.n, landed)
		}
	}
	if applied > MaxEdits {
		t.Errorf("%d edits applied, cap %d", applied, MaxEdits)
	}
}

// Catches the run's edit cap counting a rewrite as a new edit: on 2026-10-14T23 and 2026-10-15T11 curate.link lost 15
// edits to its share, each a link on a note learn or file had written earlier in the same run, while those runs
// changed only 31 and 28 files of the 50 the cap allows.
func TestTheCapCountsFilesTheRunChanges(t *testing.T) {
	acts, _ := newBrain(t, 0)
	var applied []Applied
	for i := range 45 {
		applied = append(applied, Applied{Path: fmt.Sprintf("notes/finding-%02d.md", i%40), Created: true})
	}
	edits := []Edit{{Path: "notes/finding-00.md", Action: "write", Content: "linked"},
		{Path: "notes/finding-01.md", Action: "write", Content: "linked"},
		{Path: "notes/finding-new-1.md", Action: "write", Content: "n1"},
		{Path: "notes/finding-new-2.md", Action: "write", Content: "n2"},
		{Path: "notes/finding-new-3.md", Action: "write", Content: "n3"}}
	res, err := acts.ApplyEdits(t.Context(), applyInput("r", "curate.link", edits, applied))
	if err != nil {
		t.Fatal(err)
	}
	var landed []string
	for _, ap := range res.Applied {
		landed = append(landed, ap.Path)
	}
	// 40 files changed of 50: curate.link's share is ceil(10 / 5) = 2 new files, and the two rewrites cost nothing
	want := []string{"notes/finding-00.md", "notes/finding-01.md", "notes/finding-new-1.md", "notes/finding-new-2.md"}
	if !slices.Equal(landed, want) || len(res.Rejected) != 1 || res.Rejected[0].Path != "notes/finding-new-3.md" {
		t.Errorf("landed %v, rejected %+v; want %v and finding-new-3 held", landed, res.Rejected, want)
	}
}

// Catches an edit the run's cap holds back reading like any other rejection: brain metrics counts only edits marked
// held, and on 2026-10-12 every hub, merge, card and verify edit was held while every metric read clean.
func TestEditOverTheCapIsMarkedHeld(t *testing.T) {
	acts, _ := newBrain(t, 0)
	edits := []Edit{{Path: "notes/finding-a.md", Action: "write", Content: "a"},
		{Path: "notes/finding-b.md", Action: "write", Content: "b"}}
	res, err := acts.ApplyEdits(t.Context(), ApplyInput{RunID: "r", Step: "curate.hubs", Edits: edits, Remaining: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != 1 || len(res.Rejected) != 1 || !res.Rejected[0].Held {
		t.Fatalf("applied=%+v rejected=%+v, want the second edit held by the cap", res.Applied, res.Rejected)
	}
}

// Catches the cap splitting the files of one op: at 2026-10-28T10 curate.merge's share (1 new file) was spent, the kept
// note (written earlier that run) landed with supersedes: [old], and the old note was held, so it stayed current. A
// group that fits keeps its files' room, so an edit sorted between them cannot push the step past its share.
func TestTheCapLandsOrHoldsAGroupWhole(t *testing.T) {
	keep, old := "notes/lesson-x-do-not-reask.md", "notes/lesson-x-not-reask.md"
	group := func(first Edit) []Edit {
		return []Edit{first, {Path: keep, Action: "write", Content: "supersedes: [lesson-x-not-reask]", Group: keep},
			{Path: "notes/lesson-x-mid.md", Action: "write", Content: "m"},
			{Path: old, Action: "write", Content: "status: superseded", Group: keep}}
	}
	for _, c := range []struct {
		name          string
		in            ApplyInput
		applied, held []string
	}{
		{"share spent: held whole", ApplyInput{Edits: group(Edit{Path: "notes/finding-first.md", Action: "write",
			Content: "f"}), Remaining: 1, Changed: []string{keep}},
			[]string{"notes/finding-first.md"}, []string{keep, "notes/lesson-x-mid.md", old}},
		{"room for the group: lands whole", ApplyInput{Edits: group(Edit{Path: keep, Action: "write", Content: "v1"})[1:],
			Remaining: 2},
			[]string{keep, old}, []string{"notes/lesson-x-mid.md"}},
	} {
		acts, _ := newBrain(t, 0)
		c.in.RunID, c.in.Step = "r", "curate.merge"
		res, err := acts.ApplyEdits(t.Context(), c.in)
		if err != nil {
			t.Fatal(err)
		}
		var applied, held []string
		for _, ap := range res.Applied {
			applied = append(applied, ap.Path)
		}
		for _, rej := range res.Rejected {
			if rej.Held {
				held = append(held, rej.Path)
			}
		}
		if !slices.Equal(applied, c.applied) || !slices.Equal(held, c.held) {
			t.Errorf("%s: applied %v, held %v; want applied %v, held %v", c.name, applied, held, c.applied, c.held)
		}
	}
}

// Catches a held edit's record claiming it returns: on 2026-10-14 both dreams logged curate.link edits as "run edit
// cap 50 reached; waits for the next dream" while each run left 13-14 edits unused, and curate.link judges only its own
// run's proposals, so those edits never came back. curate.merge rebuilds from the whole brain, so its held edits do.
func TestHeldEditSaysWhetherItReturns(t *testing.T) {
	acts, _ := newBrain(t, 0)
	for _, c := range []struct {
		step string
		lost bool
		fate string
	}{{"curate.link", true, "lost"}, {"verify", true, "lost"}, {"curate.merge", false, "waits for the next dream"}} {
		edits := []Edit{{Path: "notes/finding-a-" + c.step + ".md", Action: "write", Content: "a"},
			{Path: "notes/finding-b-" + c.step + ".md", Action: "write", Content: "b"}}
		res, err := acts.ApplyEdits(t.Context(), ApplyInput{RunID: "r", Step: c.step, Edits: edits, Remaining: 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Rejected) != 1 {
			t.Fatalf("%s: rejected=%+v, want one held edit", c.step, res.Rejected)
		}
		rej := res.Rejected[0]
		if rej.Lost != c.lost || !strings.Contains(rej.Reason, c.fate) || !strings.Contains(rej.Reason, "share") {
			t.Errorf("%s: held edit recorded lost=%v %q, want lost=%v, its share and %q", c.step, rej.Lost, rej.Reason,
				c.lost, c.fate)
		}
	}
}

// Catches curate.hubs edits lost to the cap while the run ends far under it: 83 in the dreams of 2026-10-16..26, 10 at
// 10-26T10, whose run changed 31 files of 50. A held edit its step will never propose again lands after summarise
// (before check lints it) in an equal share with verify, when no later step wrote its file.
func TestHeldEditLandsWhenTheRunEndsWithRoom(t *testing.T) {
	acts, fake := newBrain(t, 0)
	fake.Respond = func(c llm.Call) llm.Result {
		name := strings.TrimPrefix(strings.SplitN(c.Skill, "\n", 2)[0], "# skill ")
		n := max(map[string]int{"file": 36, "hubs": 7}[name], 1)
		var edits []Edit
		for i := range n {
			id := fmt.Sprintf("finding-%s-%02d", name, i)
			edits = append(edits, Edit{Path: "notes/" + id + ".md", Action: "write", Content: "---\nid: " + id + "\n---\nx\n"})
		}
		out, _ := json.Marshal(map[string]any{"edits": edits})
		return llm.Result{JSON: out}
	}
	rep := runDream(t, acts, Input{Force: true}, time.Now().UTC())
	// 37 files changed before curate.hubs: its share is ceil(13 / 4) = 4 of its 7; at the end 9 are left, 5 for these
	var held, lost int
	for _, rej := range rep.Rejected {
		if rej.Held {
			held++
		}
		if rej.Lost {
			lost++
		}
	}
	if held != 3 || lost != 0 || step(rep, "held").Edits != 3 {
		t.Fatalf("held %d, lost %d, landed late %+v; want 3 held, 0 lost, 3 landed", held, lost, step(rep, "held"))
	}
	for i := range 7 {
		if p := fmt.Sprintf("notes/finding-hubs-%02d.md", i); !slices.Contains(rep.EditedPaths, p) {
			t.Errorf("%s never landed", p)
		}
	}
}

// Catches a late landing that overwrites a later step's write: the held edit was made against the file as it was, so
// once another step rewrote the file it is stale and stays lost.
func TestHeldEditStaysLostOnceALaterStepWroteItsFile(t *testing.T) {
	held := []heldEdit{{Step: "curate.hubs", Edit: Edit{Path: "hubs/a.md"}, After: 1},
		{Step: "curate.hubs", Edit: Edit{Path: "hubs/b.md"}, After: 1}}
	applied := []Applied{{Path: "notes/x.md"}, {Path: "hubs/b.md"}}
	if got := landable(held, applied); len(got) != 1 || got[0].Edit.Path != "hubs/a.md" {
		t.Fatalf("landable %+v, want only hubs/a.md", got)
	}
}

// Catches a unit larger than a whole run waiting for ever: held whole, a learn session that changes more files than
// the cap allows would stop learn at the same session in every dream, and no later session would be learned again.
func TestWholeUnitLargerThanTheCapAppliesWhatFits(t *testing.T) {
	acts, _ := newBrain(t, 0)
	var edits []Edit
	for i := range MaxEdits + 1 {
		edits = append(edits, Edit{Path: fmt.Sprintf("notes/finding-%02d.md", i), Action: "write", Content: "x"})
	}
	res, err := acts.ApplyEdits(t.Context(), ApplyInput{RunID: "r", Step: "learn", Edits: edits, Remaining: MaxEdits,
		Whole: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != MaxEdits || len(res.Rejected) != 1 || !res.Rejected[0].Lost {
		t.Fatalf("applied %d, rejected %+v; want %d applied and the last edit lost", len(res.Applied), res.Rejected, MaxEdits)
	}
}

// Catches the file step losing captures to a full cap: it applied its answer as one batch, the cap held the notes
// that did not fit as lost, and the captures watermark moved past every capture, so no later dream filed them (one
// dream lost 35 notes from 33 inbox captures that way, after learn had used 47 of the 50 files).
func TestFileHoldsACaptureWholeWhenTheCapIsFull(t *testing.T) {
	acts, fake := newBrain(t, 0)
	brain := acts.Cfg.BrainRoot
	t0 := time.Now().UTC()
	captures := []string{"memory/feedback-sample.md"}
	for i := range 30 {
		rel := fmt.Sprintf("inbox/capture-%02d.md", i)
		write(t, filepath.Join(brain, rel), fmt.Sprintf("a fact worth keeping, number %d\n", i))
		mtime := t0.Add(-time.Hour + time.Duration(i)*time.Second)
		if err := os.Chtimes(filepath.Join(brain, rel), mtime, mtime); err != nil {
			t.Fatal(err)
		}
		captures = append(captures, rel)
	}
	note := func(capture, part string) string {
		return "notes/finding-" + strings.TrimSuffix(filepath.Base(capture), ".md") + "-" + part + ".md"
	}
	respond := fake.Respond
	fake.Respond = func(c llm.Call) llm.Result {
		if !strings.HasPrefix(c.Skill, "# skill file\n") {
			return respond(c)
		}
		var in struct{ Material []struct{ Path string } }
		_ = json.Unmarshal([]byte(c.Input), &in)
		var edits []Edit
		for _, m := range in.Material {
			for _, part := range []string{"a", "b"} {
				p := note(m.Path, part)
				edits = append(edits, Edit{Path: p, Action: "write", Content: "---\nid: " +
					strings.TrimSuffix(filepath.Base(p), ".md") + "\nsources: [" + m.Path + "]\n---\nfiled\n"})
			}
		}
		out, _ := json.Marshal(map[string]any{"edits": edits})
		return llm.Result{JSON: out}
	}
	// 31 captures of 2 notes each: 62 files, more than the 50 the cap allows a whole run
	filed := func() (whole int) {
		t.Helper()
		for _, c := range captures {
			_, errA := os.Stat(filepath.Join(brain, note(c, "a")))
			_, errB := os.Stat(filepath.Join(brain, note(c, "b")))
			if (errA == nil) != (errB == nil) {
				t.Errorf("capture %s filed in part", c)
			}
			if errA == nil && errB == nil {
				whole++
			}
		}
		return whole
	}

	first := runDream(t, acts, Input{Force: true}, t0)
	for _, rej := range first.Rejected {
		if rej.Step == "file" && (!rej.Held || rej.Lost || !strings.Contains(rej.Reason, "waits for the next dream")) {
			t.Errorf("file's held edit is recorded as %+v, want held, not lost, waiting for the next dream", rej)
		}
	}
	landed := filed()
	if landed == 0 || landed == len(captures) || !strings.Contains(step(first, "file").Reason,
		fmt.Sprintf("%d captures wait for the next dream", len(captures)-landed)) {
		t.Fatalf("first dream filed %d of %d captures whole, reason %q; want some to wait, and the reason to say how many",
			landed, len(captures), step(first, "file").Reason)
	}

	second := runDream(t, acts, Input{Force: true}, t0.Add(13*time.Hour))
	if got := filed(); got != len(captures) || second.Material.Captures != len(captures)-landed {
		t.Fatalf("after the second dream %d of %d captures are filed (it read %d captures); want all, the %d that waited",
			got, len(captures), second.Material.Captures, len(captures)-landed)
	}
}

// Catches a held edit lost for good to a full cap: curate.hubs judges only its run's proposals, so a hub edit the cap
// held was never proposed again (one day lost 38 hub edits in 4 dreams, while 4 later dreams ended 9-20 files under
// the cap). It waits now and lands in the next dream with room, unless its file changed since or it waited a day.
func TestALostEditWaitsForTheNextDreamWithRoom(t *testing.T) {
	for _, tc := range []struct {
		name          string
		gap           time.Duration
		touch         string // a file changed between the dreams
		landed, lost  int
		lostReasonHas string
	}{
		{name: "lands", gap: time.Hour, landed: 5},
		{name: "file changed", gap: time.Hour, touch: "hubs/h-1.md", landed: 4, lost: 1, lostReasonHas: "the file changed since"},
		{name: "waited a day", gap: 25 * time.Hour, lost: 5, lostReasonHas: "waited more than 24h0m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acts, fake := newBrain(t, 0)
			round := 1
			fake.Respond = func(c llm.Call) llm.Result {
				name := strings.TrimPrefix(strings.SplitN(c.Skill, "\n", 2)[0], "# skill ")
				var edits []Edit
				add := func(path string) {
					edits = append(edits, Edit{Path: path, Action: "write", Content: "---\nid: x\n---\n" + path + "\n"})
				}
				switch {
				case round > 1:
				case name == "file": // the file step fills the cap before curation
					for i := range MaxEdits {
						add(fmt.Sprintf("notes/finding-file-%02d.md", i))
					}
				case name == "hubs":
					for i := range 3 {
						add(fmt.Sprintf("hubs/h-%d.md", i))
					}
				default:
					add("notes/finding-from-" + name + ".md")
				}
				out, _ := json.Marshal(map[string]any{"edits": edits})
				return llm.Result{JSON: out}
			}
			t0 := time.Now().UTC()
			first := runDream(t, acts, Input{Force: true}, t0)
			carried := 0
			for _, rej := range first.Rejected {
				if rej.Lost {
					t.Errorf("first dream: %s recorded lost: %s", rej.Path, rej.Reason)
				}
				if strings.Contains(rej.Reason, "carried to the next dream") {
					carried++
				}
			}
			if carried != 5 { // curate.link 1, curate.hubs 3, verify 1
				t.Fatalf("first dream carried %d held edits, want 5: %+v", carried, first.Rejected)
			}
			if tc.touch != "" {
				write(t, filepath.Join(acts.Cfg.BrainRoot, tc.touch), "changed by hand\n")
			}
			round = 2
			later := filepath.Join(acts.Cfg.BrainRoot, "memory/feedback-later.md")
			write(t, later, "new material for the next dream\n")
			if err := os.Chtimes(later, time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			second := runDream(t, acts, Input{Force: true}, t0.Add(tc.gap))
			var lost []string
			for _, rej := range second.Rejected {
				if rej.Lost {
					lost = append(lost, rej.Reason)
				}
			}
			if got := step(second, "carried").Edits + step(second, "held").Edits; got != tc.landed || len(lost) != tc.lost {
				t.Fatalf("second dream: %d carried edits landed, lost %q; want %d landed, %d lost", got, lost, tc.landed, tc.lost)
			}
			for _, reason := range lost {
				if !strings.Contains(reason, tc.lostReasonHas) {
					t.Errorf("lost reason %q, want it to say %q", reason, tc.lostReasonHas)
				}
			}
			if _, err := os.Stat(filepath.Join(acts.Cfg.BrainRoot, ".brain", "held-carry.json")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("carry list after the second dream: %v, want none left", err)
			}
		})
	}
}

// Catches carried edits that never land while every dream is full: the held step ran after learn and file had used the
// whole cap, so its share was 0 and the carried edits waited until they expired (2026-11-04: 4 dreams at 50 files, 0 of
// 28 carried edits landed). They land first now, before learn and file, in half the cap; file waits instead. Carried
// edits beyond that share stay held: the held step lands them or they wait again, none is dropped.
func TestCarriedEditsLandBeforeLearnAndFileFillTheCap(t *testing.T) {
	for _, tc := range []struct {
		name          string
		hubEdits      int
		carriedLanded int // carried = curate.link 1 + curate.hubs hubEdits + verify 1
	}{
		{name: "all fit", hubEdits: 3, carriedLanded: 5},
		{name: "more than half the cap", hubEdits: 30, carriedLanded: (MaxEdits + 1) / 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acts, fake := newBrain(t, 0)
			round := 1
			fake.Respond = func(c llm.Call) llm.Result {
				name := strings.TrimPrefix(strings.SplitN(c.Skill, "\n", 2)[0], "# skill ")
				var edits []Edit
				add := func(path string) {
					edits = append(edits, Edit{Path: path, Action: "write", Content: "---\nid: x\n---\n" + path + "\n"})
				}
				switch {
				case name == "file": // every round the file step alone could fill the cap
					for i := range MaxEdits {
						add(fmt.Sprintf("notes/finding-file-%d-%02d.md", round, i))
					}
				case round > 1:
				case name == "hubs":
					for i := range tc.hubEdits {
						add(fmt.Sprintf("hubs/h-%d.md", i))
					}
				default:
					add("notes/finding-from-" + name + ".md")
				}
				out, _ := json.Marshal(map[string]any{"edits": edits})
				return llm.Result{JSON: out}
			}
			t0 := time.Now().UTC()
			first := runDream(t, acts, Input{Force: true}, t0)
			round = 2
			later := filepath.Join(acts.Cfg.BrainRoot, "memory/feedback-later.md")
			write(t, later, "new material for the next dream\n")
			if err := os.Chtimes(later, time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			second := runDream(t, acts, Input{Force: true}, t0.Add(time.Hour))
			if got := step(second, "carried").Edits; got != tc.carriedLanded {
				t.Fatalf("second dream landed %d carried edits before learn and file (held: %q); want %d", got,
					step(second, "held").Reason, tc.carriedLanded)
			}
			hub, err := os.ReadFile(filepath.Join(acts.Cfg.BrainRoot, "hubs/h-0.md"))
			if err != nil || !strings.Contains(string(hub), "hubs/h-0.md") {
				t.Errorf("hubs/h-0.md after the second dream: %q, %v; want the carried hub edit", hub, err)
			}
			for _, rej := range second.Rejected {
				if rej.Lost {
					t.Errorf("second dream: %s recorded lost: %s", rej.Path, rej.Reason)
				}
			}
			var still []CarriedEdit
			if b, err := os.ReadFile(filepath.Join(acts.Cfg.BrainRoot, ".brain", "held-carry.json")); err == nil {
				if err := json.Unmarshal(b, &still); err != nil {
					t.Fatal(err)
				}
			}
			waiting := 0
			for _, c := range still {
				if c.Run == first.RunID {
					waiting++
				}
			}
			carried := tc.hubEdits + 2
			if landed := step(second, "carried").Edits + step(second, "held").Edits; landed+waiting != carried {
				t.Errorf("of %d carried edits %d landed and %d wait again; want every one to land or wait", carried,
					landed, waiting)
			}
			if r := step(second, "file").Reason; !strings.Contains(r, "wait for the next dream") {
				t.Errorf("file step reason %q; want the captures the cap had no room for to wait", r)
			}
		})
	}
}
