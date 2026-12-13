package main

// A small reader for the shell commands Claude Code runs, so the approval
// gate can judge a command by what it does (which program, which
// subcommand, which arguments, which files) instead of matching patterns
// against the whole text. It knows quoting, escapes, here-documents,
// redirections, pipes and lists, and command and process substitutions
// (read as commands of their own). Text inside quotes, here-documents and
// `node -e` code is data, never mistaken for a redirection or a command.

import "strings"

// shWord is one word of a command, with its quotes removed.
type shWord struct {
	text   string // $HOME, ${HOME}, $TMPDIR and $PWD stay as written; other expansions too, but they set dyn
	dyn    bool   // has a part only known when it runs: $(…), `…`, $VAR
	quoted bool   // had quotes or escapes
}

type shRedir struct {
	op     string // >, >>, >|, &>, &>>, <>, <, <<, <<-, <<<, >&, <&
	target shWord
}

// shCmd is one simple command.
type shCmd struct {
	words  []shWord
	redirs []shRedir
	subs   [][]*shCmd // command substitutions, process substitutions and unquoted here-documents' substitutions
	sep    string     // the operator after it: ; && || | |& & or a newline; "" at the end
}

// tooDeep stands in for substitutions nested too deeply to read.
const tooDeep = "\x00too-deep"

const maxShellDepth = 12

func parseShell(src string) []*shCmd { return parseShellAt(src, 0) }

func parseShellAt(src string, depth int) []*shCmd {
	if depth > maxShellDepth {
		return []*shCmd{{words: []shWord{{text: tooDeep}}}}
	}
	p := &shParser{s: []rune(src), depth: depth}
	return p.parse()
}

type shParser struct {
	s     []rune
	i     int
	depth int
	docs  []pendingDoc
}

type pendingDoc struct {
	delim  string
	strip  bool // <<- strips leading tabs
	quoted bool // a quoted delimiter: the body is plain text
	cmd    *shCmd
}

func (p *shParser) at(k int) rune {
	if k >= 0 && k < len(p.s) {
		return p.s[k]
	}
	return 0
}

func isBlank(r rune) bool { return r == ' ' || r == '\t' || r == '\r' }

func isOpChar(r rune) bool { return strings.ContainsRune(";&|()<>", r) }

func (p *shParser) parse() []*shCmd {
	var cmds []*shCmd
	cur := &shCmd{}
	redir := "" // a redirection waiting for its target
	finish := func(sep string) {
		if len(cur.words) > 0 || len(cur.redirs) > 0 || len(cur.subs) > 0 {
			cur.sep = sep
			cmds = append(cmds, cur)
		}
		cur = &shCmd{}
	}
	for {
		for p.i < len(p.s) && (isBlank(p.s[p.i]) || (p.s[p.i] == '\\' && p.at(p.i+1) == '\n')) {
			if p.s[p.i] == '\\' {
				p.i++
			}
			p.i++
		}
		if p.i >= len(p.s) {
			finish("")
			return cmds
		}
		c := p.s[p.i]
		switch {
		case c == '#' && redir == "":
			for p.i < len(p.s) && p.s[p.i] != '\n' {
				p.i++
			}
			continue
		case c == '\n':
			p.i++
			redir = ""
			finish("\n")
			p.readDocs()
			continue
		case (c == '<' || c == '>') && p.at(p.i+1) == '(':
			end := p.matchParen(p.i + 1)
			cur.subs = append(cur.subs, parseShellAt(p.slice(p.i+2, end), p.depth+1))
			p.i = end + 1
			w := shWord{text: "/dev/fd/63", dyn: true}
			if redir != "" {
				cur.redirs = append(cur.redirs, shRedir{op: redir, target: w})
				redir = ""
			} else {
				cur.words = append(cur.words, w)
			}
			continue
		case p.redirStart():
			redir = p.readRedir()
			continue
		case isOpChar(c):
			redir = ""
			finish(p.readOp())
			continue
		}
		w := p.readWord(cur)
		if redir != "" {
			if redir == "<<" || redir == "<<-" {
				p.docs = append(p.docs, pendingDoc{delim: w.text, strip: redir == "<<-", quoted: w.quoted, cmd: cur})
			}
			cur.redirs = append(cur.redirs, shRedir{op: redir, target: w})
			redir = ""
			continue
		}
		cur.words = append(cur.words, w)
	}
}

func (p *shParser) slice(from, to int) string {
	from, to = min(max(from, 0), len(p.s)), min(max(to, 0), len(p.s))
	if from >= to {
		return ""
	}
	return string(p.s[from:to])
}

// redirStart reports whether a redirection starts here: [n]< [n]> &>.
func (p *shParser) redirStart() bool {
	k := p.i
	for k < len(p.s) && p.s[k] >= '0' && p.s[k] <= '9' {
		k++
	}
	if r := p.at(k); r == '<' || r == '>' {
		return true
	}
	return k == p.i && p.at(k) == '&' && p.at(k+1) == '>'
}

func (p *shParser) readRedir() string {
	for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
		p.i++
	}
	for _, op := range []string{"&>>", "&>", "<<<", "<<-", "<<", "<>", "<&", "<", ">>", ">|", ">&", ">"} {
		if p.hasPrefix(op) {
			p.i += len([]rune(op))
			return op
		}
	}
	p.i++
	return ">"
}

func (p *shParser) readOp() string {
	for _, op := range []string{"&&", "||", "|&", ";;", "|", "&", ";", "(", ")"} {
		if p.hasPrefix(op) {
			p.i += len(op)
			if op == ";;" {
				return ";"
			}
			return op
		}
	}
	p.i++
	return ";"
}

func (p *shParser) hasPrefix(s string) bool {
	k := p.i
	for _, r := range s {
		if p.at(k) != r {
			return false
		}
		k++
	}
	return true
}

// readWord reads one word; substitutions in it are added to cmd.
func (p *shParser) readWord(cmd *shCmd) shWord {
	var w shWord
	var b strings.Builder
	for p.i < len(p.s) {
		c := p.s[p.i]
		if isBlank(c) || c == '\n' || isOpChar(c) {
			break
		}
		switch c {
		case '\\':
			w.quoted = true
			if p.at(p.i+1) != '\n' && p.i+1 < len(p.s) {
				b.WriteRune(p.s[p.i+1])
			}
			p.i += 2
		case '\'':
			w.quoted = true
			end := p.skipSingle(p.i + 1)
			b.WriteString(p.slice(p.i+1, end))
			p.i = end + 1
		case '"':
			w.quoted = true
			p.i++
			for p.i < len(p.s) && p.s[p.i] != '"' {
				switch d := p.s[p.i]; {
				case d == '\\' && strings.ContainsRune("$`\"\\\n", p.at(p.i+1)):
					if p.at(p.i+1) != '\n' {
						b.WriteRune(p.s[p.i+1])
					}
					p.i += 2
				case d == '$' || d == '`':
					p.expansion(&w, &b, cmd)
				default:
					b.WriteRune(d)
					p.i++
				}
			}
			p.i++
		case '$', '`':
			p.expansion(&w, &b, cmd)
		default:
			b.WriteRune(c)
			p.i++
		}
	}
	w.text = b.String()
	return w
}

// knownVars are the variables Baton resolves itself (see expandPath).
var knownVars = map[string]bool{"HOME": true, "TMPDIR": true, "PWD": true}

// expansion reads a $… or `…` at p.i.
func (p *shParser) expansion(w *shWord, b *strings.Builder, cmd *shCmd) {
	if p.s[p.i] == '`' {
		end := p.skipBacktick(p.i + 1)
		inner := strings.NewReplacer("\\`", "`", "\\$", "$", "\\\\", "\\").Replace(p.slice(p.i+1, end))
		cmd.subs = append(cmd.subs, parseShellAt(inner, p.depth+1))
		b.WriteString("$(…)")
		w.dyn = true
		p.i = end + 1
		return
	}
	next := p.at(p.i + 1)
	switch {
	case next == '(' && p.at(p.i+2) == '(': // $(( arithmetic ))
		end := p.matchParen(p.i + 1)
		b.WriteString("0")
		w.dyn = true
		p.i = end + 1
	case next == '(':
		end := p.matchParen(p.i + 1)
		cmd.subs = append(cmd.subs, parseShellAt(p.slice(p.i+2, end), p.depth+1))
		b.WriteString("$(…)")
		w.dyn = true
		p.i = end + 1
	case next == '{':
		depth, k := 0, p.i+1
		for ; k < len(p.s); k++ {
			if p.s[k] == '{' {
				depth++
			} else if p.s[k] == '}' {
				if depth--; depth == 0 {
					break
				}
			}
		}
		inner := p.slice(p.i+2, k)
		if !knownVars[inner] {
			w.dyn = true
		}
		b.WriteString("${" + inner + "}")
		p.i = k + 1
	case next == '_' || (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z'):
		k := p.i + 1
		for k < len(p.s) && (p.s[k] == '_' || (p.s[k] >= 'a' && p.s[k] <= 'z') || (p.s[k] >= 'A' && p.s[k] <= 'Z') || (p.s[k] >= '0' && p.s[k] <= '9')) {
			k++
		}
		name := p.slice(p.i+1, k)
		if !knownVars[name] {
			w.dyn = true
		}
		b.WriteString("$" + name)
		p.i = k
	case next != 0 && strings.ContainsRune("?#@*$!-0123456789", next):
		b.WriteString("$" + string(next))
		w.dyn = true
		p.i += 2
	case next == '\'': // $'…' ANSI-C quoting
		k := p.i + 2
		for k < len(p.s) && p.s[k] != '\'' {
			if p.s[k] == '\\' {
				k++
			}
			k++
		}
		w.quoted = true
		b.WriteString(p.slice(p.i+2, k))
		p.i = k + 1
	default:
		b.WriteRune('$')
		p.i++
	}
}

// skipSingle returns the index of the ' closing a single-quoted string that
// starts at k.
func (p *shParser) skipSingle(k int) int {
	for k < len(p.s) && p.s[k] != '\'' {
		k++
	}
	return k
}

// skipDouble returns the index of the " closing a double-quoted string that
// starts at k.
func (p *shParser) skipDouble(k int) int {
	for k < len(p.s) {
		switch p.s[k] {
		case '\\':
			k++
		case '"':
			return k
		case '`':
			k = p.skipBacktick(k + 1)
		case '$':
			if p.at(k+1) == '(' {
				k = p.matchParen(k + 1)
			}
		}
		k++
	}
	return k
}

func (p *shParser) skipBacktick(k int) int {
	for k < len(p.s) && p.s[k] != '`' {
		if p.s[k] == '\\' {
			k++
		}
		k++
	}
	return k
}

// matchParen returns the index of the ) that closes the ( at open, skipping
// quoted text, nested substitutions, comments and here-documents.
func (p *shParser) matchParen(open int) int {
	depth := 0
	var docs []pendingDoc
	for k := open; k < len(p.s); k++ {
		switch c := p.s[k]; c {
		case '\\':
			k++
		case '\'':
			k = p.skipSingle(k + 1)
		case '"':
			k = p.skipDouble(k + 1)
		case '`':
			k = p.skipBacktick(k + 1)
		case '#':
			if prev := p.at(k - 1); isBlank(prev) || prev == '\n' || prev == ';' || prev == '(' {
				for k+1 < len(p.s) && p.s[k+1] != '\n' {
					k++
				}
			}
		case '<':
			if p.at(k+1) == '<' && p.at(k+2) != '<' {
				j := k + 2
				d := pendingDoc{}
				if p.at(j) == '-' {
					d.strip = true
					j++
				}
				for isBlank(p.at(j)) {
					j++
				}
				var b strings.Builder
				for j < len(p.s) && !isBlank(p.s[j]) && p.s[j] != '\n' && !isOpChar(p.s[j]) {
					if c := p.s[j]; c != '\'' && c != '"' && c != '\\' {
						b.WriteRune(c)
					}
					j++
				}
				if d.delim = b.String(); d.delim != "" {
					docs = append(docs, d)
				}
				k = j - 1
			}
		case '\n':
			for _, d := range docs {
				k = p.skipDoc(k+1, d) - 1
			}
			docs = nil
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return k
			}
		}
	}
	return len(p.s)
}

// skipDoc skips a here-document body starting at k and returns the index
// just past its delimiter line.
func (p *shParser) skipDoc(k int, d pendingDoc) int {
	for k < len(p.s) {
		end := k
		for end < len(p.s) && p.s[end] != '\n' {
			end++
		}
		line := p.slice(k, end)
		if d.strip {
			line = strings.TrimLeft(line, "\t")
		}
		if line == d.delim {
			return end
		}
		k = end + 1
	}
	return len(p.s)
}

// readDocs reads the bodies of the here-documents started on the line just
// ended. A body is data; only an unquoted one's substitutions run.
func (p *shParser) readDocs() {
	docs := p.docs
	p.docs = nil
	for _, d := range docs {
		start := p.i
		end := p.skipDoc(p.i, d)
		if !d.quoted && d.cmd != nil {
			p.docSubs(start, end, d.cmd)
		}
		p.i = min(end+1, len(p.s))
	}
}

// docSubs finds the $(…) and `…` in an unquoted here-document body.
func (p *shParser) docSubs(start, end int, cmd *shCmd) {
	for k := start; k < end; k++ {
		switch p.s[k] {
		case '\\':
			k++
		case '$':
			if p.at(k+1) == '(' && p.at(k+2) != '(' {
				e := min(p.matchParen(k+1), end)
				cmd.subs = append(cmd.subs, parseShellAt(p.slice(k+2, e), p.depth+1))
				k = e
			}
		case '`':
			e := min(p.skipBacktick(k+1), end)
			cmd.subs = append(cmd.subs, parseShellAt(p.slice(k+1, e), p.depth+1))
			k = e
		}
	}
}

// ---- arguments ----------------------------------------------------------------

// argv is a command's arguments split getopt-style into flags (with the
// values of those that take one) and operands.
type argv struct {
	operands []shWord
	short    map[rune]bool
	long     map[string]bool
	values   map[string][]shWord // by flag letter or long name
}

// parseArgs splits args. short lists the letters whose flags take a value;
// long, the long names that take one when it isn't given with "=".
func parseArgs(args []shWord, short string, long ...string) *argv {
	a := &argv{short: map[rune]bool{}, long: map[string]bool{}, values: map[string][]shWord{}}
	ended := false
	for i := 0; i < len(args); i++ {
		w := args[i]
		t := w.text
		if ended || len(t) < 2 || t[0] != '-' {
			a.operands = append(a.operands, w)
			continue
		}
		if t == "--" {
			ended = true
			continue
		}
		if strings.HasPrefix(t, "--") {
			name, val, hasVal := strings.Cut(t[2:], "=")
			a.long[name] = true
			if hasVal {
				a.values[name] = append(a.values[name], shWord{text: val, dyn: w.dyn})
			} else if contains(long, name) && i+1 < len(args) {
				i++
				a.values[name] = append(a.values[name], args[i])
			}
			continue
		}
		rs := []rune(t[1:])
		for k, r := range rs {
			a.short[r] = true
			if strings.ContainsRune(short, r) {
				if k+1 < len(rs) {
					a.values[string(r)] = append(a.values[string(r)], shWord{text: string(rs[k+1:]), dyn: w.dyn})
				} else if i+1 < len(args) {
					i++
					a.values[string(r)] = append(a.values[string(r)], args[i])
				}
				break
			}
		}
	}
	return a
}

func (a *argv) has(letters string, longs ...string) bool {
	for _, r := range letters {
		if a.short[r] {
			return true
		}
	}
	for _, l := range longs {
		if a.long[l] {
			return true
		}
	}
	return false
}

// value is the last value given to any of these flags.
func (a *argv) value(names ...string) (shWord, bool) {
	for _, n := range names {
		if v := a.values[n]; len(v) > 0 {
			return v[len(v)-1], true
		}
	}
	return shWord{}, false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
