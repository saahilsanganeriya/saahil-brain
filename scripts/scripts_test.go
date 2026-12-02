// Package scripts holds tests for the setup kit's shell scripts, run with fake aws, ssh and brain commands.
package scripts

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeExec(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/bash\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, env []string, name string, args ...string) (string, int) {
	t.Helper()
	// go test's cache sees only files the test process touches, not what bash reads: stat the script into the key
	if _, err := os.Stat(name); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(name, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); ok {
		return string(out), exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), 0
}

// devboxEnv is a laptop HOME with identity.json, a fake brain, and fake aws/ssh that log every call to log.
func devboxEnv(t *testing.T, state, busy string) (env []string, log string) {
	t.Helper()
	home := t.TempDir()
	log = filepath.Join(home, "calls.log")
	fake := filepath.Join(home, "fakebin")
	writeExec(t, filepath.Join(fake, "aws"), `echo "aws $*" >>"$LOG"
case "$*" in
  *describe-instances*State*) if [ "$STATE" = fail ]; then echo "token expired" >&2; exit 255; fi; echo "$STATE" ;;
  *describe-instances*) echo m7i.large ;;
  *describe-instance-attribute*) echo False ;;
esac`)
	writeExec(t, filepath.Join(fake, "ssh"), `echo "ssh $*" >>"$LOG"
case "$*" in *pgrep*) printf '%b\n' "$BUSY" ;; esac`)
	writeExec(t, filepath.Join(home, ".local", "bin", "brain"), `echo "brain $*" >>"$LOG"`)
	if err := os.MkdirAll(filepath.Join(home, ".config", "brain"), 0o700); err != nil {
		t.Fatal(err)
	}
	identity := `{"devbox_instance_id": "i-0test", "devbox_host": "test-devbox"}`
	if err := os.WriteFile(filepath.Join(home, ".config", "brain", "identity.json"), []byte(identity), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{"HOME=" + home, "PATH=" + fake + ":/usr/bin:/bin:/opt/homebrew/bin", "LOG=" + log, "STATE=" + state, "BUSY=" + busy}, log
}

func calls(t *testing.T, log string) string {
	raw, _ := os.ReadFile(log)
	return string(raw)
}

// The laptop's old devbox script read the state inside `[ "$(state)" = running ] || echo "already $(state)"`, so an
// expired AWS sign-in printed "already" and exited 0 with the instance still running.
func TestDevboxDownFailsWhenStateUnreadable(t *testing.T) {
	env, log := devboxEnv(t, "fail", "0\n0\n0.1")
	out, code := run(t, env, "./devbox", "down")
	if code == 0 || strings.Contains(out, "already") {
		t.Fatalf("down with an unreadable state: exit %d, output %q; want a failure that never says already", code, out)
	}
	if strings.Contains(calls(t, log), "stop-instances") {
		t.Fatalf("stopped the instance without knowing its state:\n%s", calls(t, log))
	}
}

// A stop ends every process on the devbox: down must refuse while Claude sessions run, and stop only with --force.
func TestDevboxDownRefusesWhileClaudeSessionsRun(t *testing.T) {
	env, log := devboxEnv(t, "running", "0\n2\n0.4")
	out, code := run(t, env, "./devbox", "down")
	if code == 0 || !strings.Contains(out, "devbox down --force") || strings.Contains(calls(t, log), "stop-instances") {
		t.Fatalf("down with 2 Claude sessions: exit %d, output %q, calls:\n%s", code, out, calls(t, log))
	}
	if out, code := run(t, env, "./devbox", "down", "--force"); code != 0 || !strings.Contains(calls(t, log), "stop-instances") {
		t.Fatalf("down --force did not stop: exit %d, output %q", code, out)
	}
}

// A dry run that creates a file (a mkdir outside act, a token written early) changes a colleague's machine while it
// claims to change nothing.
func TestSetupDevboxDryRunWritesNothing(t *testing.T) {
	kit := t.TempDir()
	for _, dir := range []string{"bin", "scripts", "deploy/systemd"} {
		if err := os.MkdirAll(filepath.Join(kit, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var sums strings.Builder
	for _, name := range []string{"bin/brain-linux-amd64", "bin/brain-worker-linux-amd64", "bin/brain-darwin-arm64"} {
		body := "binary " + name
		writeExec(t, filepath.Join(kit, name), body)
		sum := sha256.Sum256([]byte("#!/bin/bash\n" + body))
		sums.WriteString(hex.EncodeToString(sum[:]) + "  " + name + "\n")
	}
	if err := os.WriteFile(filepath.Join(kit, "SHA256SUMS"), []byte(sums.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"setup-devbox.sh", "setup-laptop.sh", "devbox", "brain-care", "brain-unit-failed"} {
		raw, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		writeExec(t, filepath.Join(kit, "scripts", script), strings.TrimPrefix(string(raw), "#!/bin/bash\n"))
	}
	units, _ := filepath.Glob("../deploy/systemd/*")
	for _, unit := range units {
		raw, _ := os.ReadFile(unit)
		if err := os.WriteFile(filepath.Join(kit, "deploy", "systemd", filepath.Base(unit)), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin:/opt/homebrew/bin"}
	out, code := run(t, env, filepath.Join(kit, "scripts", "setup-devbox.sh"), "--dry-run", "--laptop-home", filepath.Join(home, "laptop"))
	if code != 0 {
		t.Fatalf("dry run exit %d:\n%s", code, out)
	}
	for _, step := range []string{"bind mount", "binaries", "settings", "brain skeleton", "Temporal CLI", "systemd --user",
		"dream schedule", "bridge token", "agent hosts", "laptop files", "daily care", "next, on the laptop"} {
		if !strings.Contains(out, "== "+step) {
			t.Errorf("dry run never printed the step %q", step)
		}
	}
	entries, _ := os.ReadDir(home)
	if len(entries) != 0 {
		t.Fatalf("dry run wrote into HOME: %v\n%s", entries, out)
	}
}

// buildKit writes a complete synthetic release (repo files, bin/, SHA256SUMS); plant edits files first, so the sums
// cover the edit.
func buildKit(t *testing.T, plant func(kit string)) string {
	t.Helper()
	for _, tool := range []string{"zip", "unzip"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	kit := filepath.Join(dir, "brain-setup-v1")
	files := []string{"README.md", "SETUP.md", "identity.example.json", "go.mod", "Makefile", "internal/config/config.go",
		"docs/ARCHITECTURE.md", "docs/DEVBOX-AND-ORCA.md", "docs/BACKFILL.md", "docs/OPERATIONS.md", "docs/LESSONS.md",
		"docs/CONFIG.md", "deploy/systemd/brain-temporal.service", "deploy/systemd/brain-worker.service",
		"deploy/systemd/brain-care.service", "deploy/systemd/brain-care.timer", "deploy/systemd/orca-serve.service",
		"deploy/systemd/brain-failed@.service",
		"templates/brain-care-goal.md", "templates/brain-care-playbook.md"}
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(kit, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(kit, f), []byte("text of "+f+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"bin/brain-darwin-arm64", "bin/brain-linux-amd64", "bin/brain-worker-linux-amd64",
		"scripts/setup-devbox.sh", "scripts/setup-laptop.sh", "scripts/devbox", "scripts/brain-care", "scripts/brain-unit-failed"} {
		writeExec(t, filepath.Join(kit, f), "echo "+f+"\n")
	}
	if plant != nil {
		plant(kit)
	}
	sums := exec.Command("bash", "-c", `find . -type f | sed 's|^\./||' | LC_ALL=C sort | xargs shasum -a 256`)
	sums.Dir = kit
	listing, err := sums.Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kit, "SHA256SUMS"), listing, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func zipKit(t *testing.T, dir string) string {
	t.Helper()
	zip := filepath.Join(dir, "kit.zip")
	cmd := exec.Command("zip", "-qr", zip, "brain-setup-v1")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("zip: %v %s", err, out)
	}
	return zip
}

// The release is the whole repo: check-kit must find an owner path in any file deep in the tree, the owner's name in
// any file but the LICENSE copyright line, and a binary swapped after the checksums were written; a clean release
// passes, so a failure means the planted defect.
func TestCheckKitCatchesOwnerPathInTreeAndTamperedBinary(t *testing.T) {
	env := []string{"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin:/opt/homebrew/bin"}
	owner := "/Users/saahilsangan" + "eriya/brain"
	name := "Saa" + "hil Sangan" + "eriya"
	for _, tc := range []struct {
		name, want string
		before     func(kit string)
		after      func(kit string)
	}{
		{name: "clean", want: "PASS"},
		{name: "owner path deep in the tree", want: "FAIL  owner laptop home in internal/config/config.go",
			before: func(kit string) {
				_ = os.WriteFile(filepath.Join(kit, "internal", "config", "config.go"), []byte("package config\nconst root = \""+owner+"\"\n"), 0o644)
			}},
		{name: "copyright line in LICENSE", want: "PASS",
			before: func(kit string) {
				_ = os.WriteFile(filepath.Join(kit, "LICENSE"), []byte("MIT License\n\nCopyright (c) 2026 "+name+"\n"), 0o644)
			}},
		{name: "owner name outside LICENSE", want: "FAIL  owner surname in README.md",
			before: func(kit string) { _ = os.WriteFile(filepath.Join(kit, "README.md"), []byte("by "+name+"\n"), 0o644) }},
		{name: "binary swapped after the sums", want: "FAIL  checksum: bin/brain-linux-amd64",
			after: func(kit string) { writeExec(t, filepath.Join(kit, "bin", "brain-linux-amd64"), "echo swapped\n") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := buildKit(t, tc.before)
			if tc.after != nil {
				tc.after(filepath.Join(dir, "brain-setup-v1"))
			}
			out, code := run(t, env, "./check-kit.sh", zipKit(t, dir))
			if !strings.Contains(out, tc.want) || (tc.want == "PASS") != (code == 0) {
				t.Fatalf("exit %d, want %q in:\n%s", code, tc.want, out)
			}
		})
	}
}

// TestEveryServiceTellsTheOwnerWhenItFails catches a brain unit that can fail with nobody told: the daily care
// launcher exited 1 four days running and only the journal knew.
func TestEveryServiceTellsTheOwnerWhenItFails(t *testing.T) {
	services, _ := filepath.Glob("../deploy/systemd/*.service")
	for _, path := range services {
		name := filepath.Base(path)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		unit := string(raw)
		if strings.Contains(name, "@") {
			if !strings.Contains(unit, "/brain-unit-failed %i") {
				t.Errorf("%s does not run brain-unit-failed on the failed unit", name)
			}
			continue
		}
		if !strings.Contains(unit, "\nOnFailure=brain-failed@%n.service\n") {
			t.Errorf("%s can fail with nobody told: no OnFailure=brain-failed@%%n.service", name)
		}
	}
	if _, err := os.Stat("../deploy/systemd/brain-failed@.service"); err != nil {
		t.Fatal("the OnFailure= target is not deployed:", err)
	}
}

// TestUnitFailedPushesOneLineAnHour catches a failure line without the unit's own reason, and a restart loop that
// pushes on every restart.
func TestUnitFailedPushesOneLineAnHour(t *testing.T) {
	home := t.TempDir()
	log := filepath.Join(home, "pushes.log")
	fake := filepath.Join(home, "fakebin")
	writeExec(t, filepath.Join(fake, "systemctl"), `echo exit-code`)
	writeExec(t, filepath.Join(fake, "journalctl"), `case "$*" in *_SYSTEMD_USER_UNIT=example.service*) echo "example: the step it could not do" ;; esac`)
	writeExec(t, filepath.Join(fake, "happier"), `echo "$*" >>"$LOG"`)
	env := []string{"HOME=" + home, "LOG=" + log, "PATH=" + fake + ":/usr/bin:/bin"}
	pushes := func() []string {
		raw, _ := os.ReadFile(log)
		return strings.FieldsFunc(string(raw), func(r rune) bool { return r == '\n' })
	}

	if out, code := run(t, env, "./brain-unit-failed", "example.service"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	got := pushes()
	want := "notify -t brain -p example.service failed (exit-code): example: the step it could not do · journalctl --user -u example.service"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("pushes %q, want one %q", got, want)
	}

	run(t, env, "./brain-unit-failed", "example.service")
	if n := len(pushes()); n != 1 {
		t.Fatalf("a second failure within the hour pushed again (%d pushes)", n)
	}

	stamp := filepath.Join(home, ".local", "state", "brain", "unit-failed", "example.service")
	old := time.Now().Add(-61 * time.Minute)
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatal(err)
	}
	run(t, env, "./brain-unit-failed", "example.service")
	if n := len(pushes()); n != 2 {
		t.Fatalf("a failure an hour later was not pushed (%d pushes)", n)
	}

	bare := []string{"HOME=" + t.TempDir(), "PATH=" + fake + ":/usr/bin:/bin"}
	_ = os.Remove(filepath.Join(fake, "happier"))
	if out, code := run(t, bare, "./brain-unit-failed", "example.service"); code != 0 || !strings.Contains(out, "example.service failed") {
		t.Fatalf("without a notifier: exit %d, want 0 with the line on stderr:\n%s", code, out)
	}
}

// careEnv is a devbox HOME whose identity points brain-care at a fake brain, happier, git and systemd-run that log
// every call to log; out is a fresh run folder holding only its GOAL.md.
func careEnv(t *testing.T) (env []string, log, out string) {
	t.Helper()
	home := t.TempDir()
	log = filepath.Join(home, "calls.log")
	fake := filepath.Join(home, "fakebin")
	writeExec(t, filepath.Join(home, ".local", "bin", "brain"), `echo "brain $*" >>"$LOG"
case "$*" in
  "agents screen"*) echo "API Error: Connection refused" ;;
  "agents stop"*) [ "$STOP" = fail ] && { echo "orca terminal list: " >&2; exit 1; } ;;
  "agents new"*) [ "$NEW" = fail ] && exit 1 ;;
esac
exit 0`)
	writeExec(t, filepath.Join(fake, "happier"), `echo "happier $*" >>"$LOG"`)
	writeExec(t, filepath.Join(fake, "git"), `echo "git $*" >>"$LOG"`)
	writeExec(t, filepath.Join(fake, "systemd-run"), `echo "systemd-run $*" >>"$LOG"`)
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "templates", "brain-care-goal.md"), []byte("GOAL {{NAME}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".config", "brain"), 0o700); err != nil {
		t.Fatal(err)
	}
	identity := `{"laptop_home": "` + home + `", "brain_repo": "` + repo + `"}`
	if err := os.WriteFile(filepath.Join(home, ".config", "brain", "identity.json"), []byte(identity), 0o600); err != nil {
		t.Fatal(err)
	}
	out = filepath.Join(home, "brain", "work", "brain-care", "runs", "2026-01-02")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "GOAL.md"), []byte("GOAL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return []string{"HOME=" + home, "PATH=" + fake + ":/usr/bin:/bin", "LOG=" + log}, log, out
}

// TestCareBackstopTellsTheOwnerWhenARunLeftNoReport catches a care run that ends with no report and nobody told:
// ten runs left only GOAL.md (the agent lost the model and paused), each found one to four days later by the next
// run, while the backstop's stop failed every day and its unit was the only trace.
func TestCareBackstopTellsTheOwnerWhenARunLeftNoReport(t *testing.T) {
	env, log, out := careEnv(t)
	if got, code := run(t, append(env, "STOP=fail"), "./brain-care", "--backstop", "brain-care-2026-01-02", out); code != 0 {
		t.Fatalf("a backstop whose stop failed exited %d (its unit fails, nobody reads it):\n%s", code, got)
	}
	pushes := strings.Count(calls(t, log), "happier notify")
	want := "happier notify -t brain-care -p brain-care 2026-01-02 left no report within 2.5 h; its last screen: work/brain-care/runs/2026-01-02/backstop-screen.txt"
	if pushes != 1 || !strings.Contains(calls(t, log), want) {
		t.Fatalf("no-report run: %d pushes, want one %q:\n%s", pushes, want, calls(t, log))
	}
	screen, _ := os.ReadFile(filepath.Join(out, "backstop-screen.txt"))
	record, _ := os.ReadFile(filepath.Join(out, "BACKSTOP.txt"))
	if !strings.Contains(string(screen), "API Error") || !strings.Contains(string(record), "report no") {
		t.Fatalf("the run's own record is missing: screen %q, BACKSTOP.txt %q", screen, record)
	}

	if err := os.WriteFile(filepath.Join(out, "REPORT.md"), []byte("# report\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, env, "./brain-care", "--backstop", "brain-care-2026-01-02", out)
	if n := strings.Count(calls(t, log), "happier notify"); n != 1 {
		t.Fatalf("a run with its report pushed too (%d pushes)", n)
	}
	if n := strings.Count(calls(t, log), "brain agents stop brain-care-2026-01-02"); n != 2 {
		t.Fatalf("the backstop stopped the agent %d times in 2 runs", n)
	}
}

// TestCareLauncherSchedulesABackstopThatReachesOrca catches the backstop started with systemd's own PATH, which has
// no ~/.local/bin, so brain could not find orca-ide and every stop failed; and a launch that fails before the
// backstop exists, which leaves its run folder with no one to look at it.
func TestCareLauncherSchedulesABackstopThatReachesOrca(t *testing.T) {
	env, log, _ := careEnv(t)
	if got, code := run(t, append(env, "NEW=fail"), "./brain-care"); code == 0 {
		t.Fatalf("a failed launch exited 0:\n%s", got)
	}
	var schedule string
	for _, line := range strings.Split(calls(t, log), "\n") {
		if strings.HasPrefix(line, "systemd-run ") {
			schedule = line
		}
	}
	path := strings.TrimPrefix(env[1], "PATH=")
	if !strings.Contains(schedule, "--setenv=PATH="+path) || !strings.Contains(schedule, "/brain-care --backstop brain-care-") {
		t.Fatalf("backstop %q: want --setenv=PATH=%s and brain-care --backstop", schedule, path)
	}
}
