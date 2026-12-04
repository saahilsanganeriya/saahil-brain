// Package shell reads a Bash command line for the files it names: what each simple command runs, in which folder, and
// which files its redirections, tee, sed -i, cp and mv write. It follows `cd`, NAME=value and $NAME / ${NAME} / ~ in
// order and skips heredoc bodies: a reader's approximation of sh, never a shell, and it runs nothing.
package shell

import (
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"saahil.local/brain/internal/config"
)

// Command is one simple command: its verb (the program's base name), its expanded arguments, the folder it runs in
// and the files it writes.
type Command struct {
	Verb   string
	Args   []string
	Cwd    string
	Writes []Write
}

// Write is a file a command writes: Append when it can only grow the file (>>, tee -a).
type Write struct {
	Path   string // canonical absolute path
	Append bool
}

var (
	heredocRE = regexp.MustCompile(`<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?`)
	assignRE  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	varRE     = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
)

// Walk splits command into simple commands, in order, as they would run from cwd.
func Walk(command, cwd string) []Command {
	var out []Command
	vars := map[string]string{"HOME": config.Home()}
	for _, s := range split(DropHeredocs(command)) {
		args := make([]string, 0, len(s.words))
		for _, w := range s.words {
			args = append(args, w.expand(vars))
		}
		if len(args) > 0 && args[0] == "export" {
			args = args[1:]
		}
		// NAME=value alone sets a shell variable; before a command it is only that command's environment
		if len(args) > 0 && !slices.ContainsFunc(args, func(a string) bool { return !assignRE.MatchString(a) }) {
			for _, a := range args {
				name, value, _ := strings.Cut(a, "=")
				vars[name] = value
			}
			args = nil
		}
		for len(args) > 0 && assignRE.MatchString(args[0]) {
			args = args[1:]
		}
		c := Command{Cwd: cwd}
		if len(args) > 0 {
			c.Verb, c.Args = path.Base(args[0]), args[1:]
		}
		for _, r := range s.redirs {
			if target := r.target.expand(vars); target != "" && r.writes() {
				c.Writes = append(c.Writes, Write{Path: Resolve(cwd, target), Append: r.op == ">>"})
			}
		}
		c.Writes = append(c.Writes, c.fileWrites()...)
		if c.Verb == "cd" && len(c.Args) > 0 {
			cwd = Resolve(cwd, c.Args[0])
		}
		if c.Verb != "" || len(c.Writes) > 0 {
			out = append(out, c)
		}
	}
	return out
}

// fileWrites are the files a command writes through its arguments: tee's files, sed -i's and perl -i's files (the
// script among them resolves to no file), and the destination of cp, mv and install.
func (c Command) fileWrites() []Write {
	var files []string
	for _, a := range c.Args {
		if a != "" && !strings.HasPrefix(a, "-") {
			files = append(files, a)
		}
	}
	var out []Write
	switch {
	case c.Verb == "tee":
		appends := slices.ContainsFunc(c.Args, func(a string) bool {
			return a == "--append" || (len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsRune(a, 'a'))
		})
		for _, f := range files {
			out = append(out, Write{Path: Resolve(c.Cwd, f), Append: appends})
		}
	case (c.Verb == "sed" || c.Verb == "perl") && slices.ContainsFunc(c.Args, InPlace):
		for _, f := range files {
			out = append(out, Write{Path: Resolve(c.Cwd, f)})
		}
	case (c.Verb == "cp" || c.Verb == "mv" || c.Verb == "install") && len(files) >= 2:
		out = append(out, Write{Path: Resolve(c.Cwd, files[len(files)-1])})
	}
	return out
}

// InPlace is sed's or perl's -i, alone, with a suffix (-i.bak), in a flag cluster (-Ei, -0pi) or spelled out: an
// edit, not a read.
func InPlace(arg string) bool {
	return strings.HasPrefix(arg, "--in-place") || (len(arg) > 1 && arg[0] == '-' && arg[1] != '-' && strings.ContainsRune(arg, 'i'))
}

// Resolve makes p absolute against cwd, in the canonical home spelling.
func Resolve(cwd, p string) string {
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return config.Canonical(p)
}

// DropHeredocs removes the bodies of here-documents: a script fed to python is not a command line.
func DropHeredocs(command string) string {
	lines := strings.Split(command, "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		out = append(out, lines[i])
		for _, m := range heredocRE.FindAllStringSubmatch(lines[i], -1) {
			for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != m[1] {
				i++
			}
			i++ // the delimiter line
		}
	}
	return strings.Join(out, "\n")
}

// word is one shell word as pieces; a single-quoted piece is never expanded.
type word []piece

type piece struct {
	text    string
	literal bool
}

func (w word) expand(vars map[string]string) string {
	var b strings.Builder
	for i, p := range w {
		text := p.text
		if !p.literal {
			if i == 0 && (text == "~" || strings.HasPrefix(text, "~/")) {
				text = vars["HOME"] + text[1:]
			}
			text = varRE.ReplaceAllStringFunc(text, func(m string) string {
				name := strings.Trim(m, "${}")
				if v, ok := vars[name]; ok {
					return v
				}
				return m
			})
		}
		b.WriteString(text)
	}
	return b.String()
}

// redirect is one redirection: its operator (>, >>, >|, >&, <, <<, <<<, …) and its target word.
type redirect struct {
	op     string
	target word
}

// writes: > >> >| open a file for writing; >& and &> with a number duplicate a descriptor; < reads.
func (r redirect) writes() bool {
	return r.op == ">" || r.op == ">>" || r.op == ">|"
}

type simple struct {
	words  []word
	redirs []redirect
}

// split cuts a command line into simple commands at | & ; ( ) ` and newlines, with quotes removed, comments dropped
// and each redirection's target kept apart from the arguments.
func split(line string) []simple {
	var (
		cmds        []simple
		cmd         simple
		cur         word
		buf         strings.Builder
		inWord      bool
		quote       rune // ' or " while inside one
		redirOp     string
		literalPart bool
	)
	flushPiece := func() {
		if buf.Len() > 0 || quote != 0 {
			cur = append(cur, piece{text: buf.String(), literal: literalPart})
		}
		buf.Reset()
	}
	endWord := func() {
		flushPiece()
		if inWord {
			if redirOp != "" {
				cmd.redirs = append(cmd.redirs, redirect{op: redirOp, target: cur})
			} else {
				cmd.words = append(cmd.words, cur)
			}
			redirOp = ""
		}
		cur, inWord = nil, false
	}
	endCmd := func() {
		endWord()
		if len(cmd.words) > 0 || len(cmd.redirs) > 0 {
			cmds = append(cmds, cmd)
		}
		cmd, redirOp = simple{}, ""
	}
	rs := []rune(line)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote == '\'':
			if r == '\'' {
				flushPiece()
				quote, literalPart = 0, false
			} else {
				buf.WriteRune(r)
			}
		case quote == '"':
			switch {
			case r == '"':
				flushPiece()
				quote = 0
			case r == '\\' && i+1 < len(rs):
				i++
				buf.WriteRune(rs[i])
			default:
				buf.WriteRune(r)
			}
		case r == '\'' || r == '"':
			flushPiece()
			quote, inWord, literalPart = r, true, r == '\''
		case r == '\\' && i+1 < len(rs):
			i++
			if rs[i] != '\n' {
				buf.WriteRune(rs[i])
				inWord = true
			}
		case r == ' ' || r == '\t':
			endWord()
		case r == '#' && !inWord:
			for i+1 < len(rs) && rs[i+1] != '\n' {
				i++
			}
		case r == '>' || r == '<':
			// 2>&1, >>, &>, <<<: whatever follows the operator is its target, not an argument
			if digits := buf.String(); inWord && strings.Trim(digits, "0123456789") == "" {
				buf.Reset()
				cur, inWord = nil, false
			} else {
				endWord()
			}
			op := string(r)
			for i+1 < len(rs) && strings.ContainsRune("<>&|", rs[i+1]) {
				i++
				op += string(rs[i])
			}
			redirOp = op
		case strings.ContainsRune("|&;()`\n", r):
			endCmd()
		default:
			buf.WriteRune(r)
			inWord = true
		}
	}
	endCmd()
	return cmds
}
