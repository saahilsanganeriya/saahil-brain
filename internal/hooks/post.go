package hooks

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"saahil.local/brain/internal/config"
	"saahil.local/brain/internal/shell"
)

// Post runs PostToolUse: when a tool call reads (opened) or edits (followed) a node this session was pointed at,
// count it once per session; when it pulls from the brain (search, show, sections, neighbors), mark the session once.
// Live bumps node_stats; both modes log a lookups row, which the dream's learn step and the doctor read. It reads one
// small state file and touches the index only on a hit.
func Post(env Env, in Input) error {
	use := classify(in)
	if use.field == "" && use.pull == "" {
		return nil
	}
	session := in.session()
	st, ok := env.loadState(session)
	var hits []string
	if ok {
		hits = use.hits(env, st)
	}
	// every pull is logged, with its channel: the pull rate counts sessions, the volume counts calls
	pull := use.pull != ""
	if len(hits) == 0 && !pull {
		return nil
	}
	ix, err := env.openIndex()
	if err != nil || ix == nil {
		return err
	}
	defer ix.Close()
	tx, err := ix.DB().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	live := env.Live()
	for _, id := range hits {
		if live {
			if _, err := tx.Exec(`INSERT INTO node_stats(id, `+use.field+`) VALUES (?, 1) ON CONFLICT(id) DO UPDATE SET `+
				use.field+` = `+use.field+` + 1`, id); err != nil {
				return err
			}
		}
		if err := logLookup(tx, env.Now(), session, "post", []string{use.field}, []string{id}, false, 0, ""); err != nil {
			return err
		}
	}
	if pull {
		channel := "cli"
		if strings.HasPrefix(in.ToolName, "mcp__") {
			channel = "mcp"
		}
		if err := logLookup(tx, env.Now(), session, "pull", []string{use.pull, channel}, []string{}, false, 0, ""); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !ok || len(hits) == 0 {
		return nil
	}
	if st.Counted == nil {
		st.Counted = map[string]bool{}
	}
	for _, id := range hits {
		st.Counted[use.field+":"+id] = true
	}
	return env.saveState(session, st)
}

// toolUse is what one tool call read or edited, as far as the funnel cares.
type toolUse struct {
	field string   // opened | followed | ""
	files []string // canonical absolute paths
	dirs  []string // a Grep/Glob search root: every shown file under it
	refs  []string // ids or paths handed to brain show / sections
	pull  string   // the brain verb when the call pulled from the brain, e.g. brain_search
}

var (
	fileReaders = map[string]bool{"Read": true, "Grep": true, "Glob": true, "NotebookRead": true}
	fileEditors = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true}
	brainPulls  = map[string]bool{"search": true, "show": true, "sections": true, "neighbors": true}
	brainOpens  = map[string]bool{"show": true, "sections": true}
)

// classify reads a PostToolUse payload: the file tools, the brain's MCP tools (mcp__<server>__brain_<verb>) and Bash.
func classify(in Input) toolUse {
	var ti struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
		Path         string `json:"path"`
		ID           string `json:"id"`
		Command      string `json:"command"`
	}
	if json.Unmarshal(in.ToolInput, &ti) != nil {
		return toolUse{}
	}
	name := in.ToolName
	if i := strings.LastIndex(name, "__"); i >= 0 {
		name = name[i+2:]
	}
	switch {
	case fileReaders[name] || fileEditors[name]:
		u := toolUse{field: "opened"}
		if fileEditors[name] {
			u.field = "followed"
		}
		switch {
		case ti.FilePath != "":
			u.files = []string{config.Canonical(ti.FilePath)}
		case ti.NotebookPath != "":
			u.files = []string{config.Canonical(ti.NotebookPath)}
		case ti.Path != "":
			u.dirs = []string{config.Canonical(ti.Path)}
		}
		return u
	case strings.HasPrefix(name, "brain_") && brainPulls[strings.TrimPrefix(name, "brain_")]:
		u := toolUse{pull: name}
		if brainOpens[strings.TrimPrefix(name, "brain_")] && ti.ID != "" {
			u.field, u.refs = "opened", []string{ti.ID}
		}
		return u
	case name == "Bash" && ti.Command != "":
		return bashUse(ti.Command, in.cwd())
	}
	return toolUse{}
}

func (u toolUse) hits(env Env, st state) []string {
	var hits []string
	for id, abs := range st.Shown {
		if st.Counted[u.field+":"+id] {
			continue
		}
		hit := slices.Contains(u.files, abs)
		for _, dir := range u.dirs {
			hit = hit || abs == dir || strings.HasPrefix(abs, dir+"/")
		}
		for _, ref := range u.refs {
			ref, _, _ = strings.Cut(ref, "#")
			hit = hit || ref == id || (filepath.IsAbs(ref) && config.Canonical(ref) == abs) || env.absPath(ref) == abs
		}
		if hit {
			hits = append(hits, id)
		}
	}
	sort.Strings(hits)
	return hits
}

// ---- what a Bash command reads ----

// shellReaders print or search the files they are given; a path to one of them is a read of that file.
var shellReaders = map[string]bool{"cat": true, "head": true, "tail": true, "less": true, "more": true, "sed": true,
	"grep": true, "egrep": true, "rg": true}

// bashUse sees which files a command line reads (cat, sed without -i, head, tail, less, rg, grep) and whether it runs
// the brain CLI.
func bashUse(command, cwd string) toolUse {
	var u toolUse
	for _, c := range shell.Walk(command, cwd) {
		switch {
		case shellReaders[c.Verb]:
			if c.Verb == "sed" && slices.ContainsFunc(c.Args, shell.InPlace) {
				continue
			}
			for _, a := range c.Args {
				if a != "" && !strings.HasPrefix(a, "-") {
					u.files = append(u.files, shell.Resolve(c.Cwd, a))
				}
			}
		case c.Verb == "brain" && len(c.Args) > 0 && brainPulls[c.Args[0]]:
			u.pull = "brain_" + c.Args[0]
			if brainOpens[c.Args[0]] {
				for _, a := range c.Args[1:] {
					if !strings.HasPrefix(a, "-") {
						u.refs = append(u.refs, a)
						break
					}
				}
			}
		}
	}
	if len(u.files) > 0 || len(u.refs) > 0 {
		u.field = "opened"
	}
	return u
}
