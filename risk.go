package main

// What needs the owner's approval, judged by what a tool call does:
//
//   - Reading, anywhere: no approval.
//   - Writing inside the session's folder (or a temporary folder): no approval.
//   - Writing outside it: asks once. Approving grants that folder to the
//     session until it closes, so the next writes there go straight through.
//   - A short list always asks, every time, and no grant covers it: rm -rf
//     outside the project, git push --force, sudo, anything under ~/.ssh or
//     another credentials store or file, curl or wget piped to a shell,
//     publishing a package, and anything that spends money or sends data out
//     (uploads, ssh, AppleScript, connectors that change things), along with
//     system settings, background services and the keychain.
//
// Shell commands are parsed (shell.go): the program, its subcommand, its
// arguments and the paths they resolve to, from the folder the command runs
// in, decide; text in quotes, here-documents or inline code doesn't.

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// verdict is the gate's decision about one tool call.
type verdict struct {
	Why    string   // why it needs the owner's approval; "" when it doesn't
	Always bool     // on the always-ask list: never auto-approved
	Grants []string // folders (or single files) outside the session's folder it writes to; approving grants them
}

// classify judges a tool call. dir is the session's folder; cwd is where the
// call runs (relative paths start there).
func classify(tool string, input map[string]any, dir, cwd string) verdict {
	if cwd == "" {
		cwd = dir
	}
	str := func(k string) string { v, _ := input[k].(string); return v }
	e := &shEval{dir: dir, cwd: cwd}
	switch tool {
	case "Bash":
		e.list(parseShell(str("command")))
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		p := str("file_path")
		if p == "" {
			p = str("notebook_path")
		}
		if p != "" {
			e.writePath(expandPath(p, cwd), false)
		}
	case "Read", "Grep", "Glob", "LS", "NotebookRead":
		for _, k := range []string{"file_path", "path", "notebook_path"} {
			if p := str(k); p != "" {
				e.readPath(expandPath(p, cwd))
			}
		}
	case "CronCreate", "RemoteTrigger", "ScheduleWakeup":
		e.always("it schedules work to run later, outside Baton")
	case "SendMessage":
		e.always("it sends instructions to another Claude session")
	default:
		if strings.HasPrefix(tool, "mcp__") {
			if why := mcpRisk(tool); why != "" {
				e.always(why)
			}
		}
	}
	return e.verdict()
}

var readOnlyVerb = regexp.MustCompile(`^(get|list|read|search|query|fetch|find|describe|lookup|look_up|view|show|count|check|whoami|guide|status|summar|explain|inspect|preview|validate|diff|resolve|tabs_context)`)

func mcpRisk(tool string) string {
	parts := strings.Split(tool, "__")
	if len(parts) < 3 {
		return ""
	}
	name := strings.ToLower(parts[len(parts)-1])
	if readOnlyVerb.MatchString(name) {
		return ""
	}
	return fmt.Sprintf("it uses the %s connector's %s tool, which can send things or spend money outside this Mac", parts[1], parts[len(parts)-1])
}

// ---- private data ----------------------------------------------------------------

// secretRoots are folders and files under home with credentials or private
// data, Baton's own settings among them.
var secretRoots = []string{".ssh", ".aws", ".gnupg", ".netrc", ".config/gh", ".docker", ".kube", ".npmrc", ".pypirc",
	".password-store", ".git-credentials", ".baton", "Library/Keychains", "Library/Messages", "Library/Cookies", "Library/Mail"}

// credentialNames are credentials files wherever they are.
var credentialNames = map[string]bool{"id_rsa": true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
	".netrc": true, ".git-credentials": true, ".pgpass": true, "credentials": true, "credentials.json": true}

func secretPath(p string) bool {
	h := homeDir()
	for _, r := range secretRoots {
		if within(p, filepath.Join(h, r)) {
			return true
		}
	}
	return credentialNames[filepath.Base(p)]
}

// ---- paths -----------------------------------------------------------------------

// expandPath resolves a path Claude wrote, relative to base.
func expandPath(p, base string) string {
	p = strings.Trim(p, `'"`)
	for _, v := range []struct{ name, value string }{{"$HOME", homeDir()}, {"${HOME}", homeDir()}, {"$TMPDIR", os.TempDir()}, {"${TMPDIR}", os.TempDir()}, {"$PWD", base}, {"${PWD}", base}} {
		if rest, ok := strings.CutPrefix(p, v.name); ok && (rest == "" || rest[0] == '/') {
			p = v.value + rest
			break
		}
	}
	if strings.HasPrefix(p, "~") {
		p = expandHome(p)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	return filepath.Clean(p)
}

func within(p, root string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(p))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func isTemp(p string) bool {
	if p == "/dev/null" || strings.HasPrefix(p, "/dev/fd/") || p == "/dev/stdout" || p == "/dev/stderr" || p == "/dev/tty" {
		return true
	}
	for _, t := range []string{"/tmp", "/private/tmp", "/var/folders", "/private/var/folders", os.TempDir()} {
		if t = filepath.Clean(t); within(p, t) && p != t {
			return true
		}
	}
	return false
}

func outsideFolder(p, dir string) bool { return !within(p, dir) && !isTemp(p) }

// grantScope is what approving a write to p outside dir grants: the git
// repository p is in, or else the folder it's in (p itself when p is a
// folder being made or written into). A broad folder (/, a top-level folder,
// home or above, or one holding the session's folder) is never granted
// whole: then only the file p is, or nothing ("") when p is such a folder.
func grantScope(p string, isDir bool, dir string) string {
	folder := p
	if info, err := os.Stat(p); !isDir && (err != nil || !info.IsDir()) {
		folder = filepath.Dir(p)
	}
	if root := repoRoot(folder); root != "" && !broadFolder(root, dir) {
		return root
	}
	if !broadFolder(folder, dir) {
		return folder
	}
	if folder == p {
		return ""
	}
	return p
}

func broadFolder(folder, dir string) bool {
	return folder == "/" || filepath.Dir(folder) == "/" || within(homeDir(), folder) || within(dir, folder)
}

// repoRoot is the git repository holding p (or a folder above it that
// exists), or "".
func repoRoot(p string) string {
	for d := p; d != "/" && d != "."; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
	}
	return ""
}

// ---- judging a shell command ---------------------------------------------------------

type writeTarget struct {
	path  string
	isDir bool
}

type shEval struct {
	dir, cwd string
	why      string        // the first always-ask reason
	outside  []writeTarget // writes outside the folder
}

func (e *shEval) always(why string) {
	if e.why == "" {
		e.why = why
	}
}

func (e *shEval) verdict() verdict {
	if e.why != "" {
		return verdict{Why: e.why, Always: true}
	}
	if len(e.outside) == 0 {
		return verdict{}
	}
	var v verdict
	seen, paths := map[string]bool{}, map[string]bool{}
	grantable := true
	for _, t := range e.outside {
		paths[t.path] = true
		g := grantScope(t.path, t.isDir, e.dir)
		if g == "" {
			grantable = false // nothing safe to grant: it asks each time
		} else if !seen[g] {
			seen[g] = true
			v.Grants = append(v.Grants, g)
		}
	}
	if !grantable {
		v.Grants = nil
	}
	v.Why = "it writes to " + tildePath(e.outside[0].path) + ", outside the session's folder"
	if n := len(paths) - 1; n > 0 {
		v.Why += fmt.Sprintf(" (and %d more place(s) outside it)", n)
	}
	return v
}

func (e *shEval) path(w shWord) (string, bool) {
	if w.dyn || w.text == "" {
		return "", false // only known when it runs
	}
	return expandPath(w.text, e.cwd), true
}

func (e *shEval) read(w shWord) {
	if p, ok := e.path(w); ok {
		e.readPath(p)
	}
}

func (e *shEval) readPath(p string) {
	if secretPath(p) {
		e.always("it reads private data (" + tildePath(p) + ")")
	}
}

func (e *shEval) write(w shWord, isDir bool) {
	if p, ok := e.path(w); ok {
		e.writePath(p, isDir)
	}
}

func (e *shEval) writePath(p string, isDir bool) {
	switch {
	case secretPath(p):
		e.always("it changes private data (" + tildePath(p) + ")")
	case outsideFolder(p, e.dir):
		e.outside = append(e.outside, writeTarget{p, isDir})
	}
}

// remove judges deleting w: free inside the folder, asks once for a file
// outside it, always asks for a folder outside it or the folder itself.
// contents: only things under w are deleted (find -delete), not w itself.
func (e *shEval) remove(w shWord, recursive bool, contents ...bool) {
	p, ok := e.path(w)
	if !ok {
		return
	}
	switch {
	case secretPath(p):
		e.always("it deletes private data (" + tildePath(p) + ")")
	case len(contents) > 0 && p == filepath.Clean(e.dir):
	case p == filepath.Clean(e.dir):
		e.always("it deletes the whole session folder")
	case within(e.dir, p):
		e.always("it deletes " + tildePath(p) + ", which holds the session's folder")
	case within(p, e.dir) || isTemp(p):
	case recursive:
		e.always("it deletes " + tildePath(p) + " and everything in it, outside the session's folder")
	default:
		e.outside = append(e.outside, writeTarget{p, false})
	}
}

func (e *shEval) list(cmds []*shCmd) {
	prevFetch := false
	for _, c := range cmds {
		name := e.cmd(c, prevFetch)
		prevFetch = (c.sep == "|" || c.sep == "|&") && fetchers[name]
	}
}

// sub judges a substitution: it runs in a subshell, so a cd there stays there.
func (e *shEval) sub(cmds []*shCmd) {
	s := &shEval{dir: e.dir, cwd: e.cwd}
	s.list(cmds)
	e.always(s.why)
	e.outside = append(e.outside, s.outside...)
}

var fetchers = map[string]bool{"curl": true, "wget": true}

func isInterpreter(name string) bool {
	switch name {
	case "sh", "bash", "zsh", "dash", "ksh", "fish", "node", "ruby", "perl", "php", "deno", "bun":
		return true
	}
	return strings.HasPrefix(name, "python")
}

func subsFetch(subs [][]*shCmd) bool {
	for _, l := range subs {
		for _, c := range l {
			for _, w := range c.words {
				if fetchers[filepath.Base(w.text)] {
					return true
				}
			}
			if subsFetch(c.subs) {
				return true
			}
		}
	}
	return false
}

var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\[[^]]*\])?\+?=`)

// shKeywords start a command without being one.
var shKeywords = map[string]bool{"!": true, "{": true, "}": true, "if": true, "then": true, "else": true, "elif": true,
	"fi": true, "while": true, "until": true, "do": true, "done": true, "esac": true, "time": true, "coproc": true}

// cmd judges one simple command and returns the program it runs ("" when
// that can't be told). afterFetch: its input is piped from curl or wget.
func (e *shEval) cmd(c *shCmd, afterFetch bool) string {
	for _, s := range c.subs {
		e.sub(s)
	}
	for _, r := range c.redirs {
		switch r.op {
		case ">", ">>", ">|", "&>", "&>>", "<>":
			e.write(r.target, false)
		case ">&":
			if t := r.target.text; t != "-" && strings.Trim(t, "0123456789") != "" {
				e.write(r.target, false)
			}
		case "<":
			e.read(r.target)
		}
	}
	words := c.words
	for len(words) > 0 && !words[0].quoted && (assignment.MatchString(words[0].text) || shKeywords[words[0].text]) {
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	switch words[0].text {
	case tooDeep:
		e.always("Baton couldn't read this command (substitutions nested too deeply)")
		return ""
	case "for", "case", "select", "function", "[[", "[", "test":
		return ""
	}
	// Wrappers that run the rest of the line.
wrappers:
	for len(words) > 0 {
		if words[0].dyn {
			return ""
		}
		switch filepath.Base(words[0].text) {
		case "sudo", "doas":
			e.always("it runs a command as administrator (sudo)")
			return "sudo"
		case "command", "builtin", "nohup", "exec", "caffeinate", "noglob":
			words = skipFlags(words[1:], "")
		case "nice":
			words = skipFlags(words[1:], "n")
		case "env":
			words = skipFlags(words[1:], "uSCP")
			for len(words) > 0 && assignment.MatchString(words[0].text) {
				words = words[1:]
			}
		case "timeout", "gtimeout":
			words = skipFlags(words[1:], "sk")
			if len(words) > 0 {
				words = words[1:] // the duration
			}
		case "xargs":
			words = skipFlags(words[1:], "IJLnPsdEa")
		case "stdbuf":
			words = skipFlags(words[1:], "ioe")
		default:
			break wrappers
		}
	}
	if len(words) == 0 {
		return ""
	}
	name := filepath.Base(words[0].text)
	args := words[1:]
	e.program(name, args, c, afterFetch)
	return name
}

// skipFlags drops the leading flags (and the values of those in short) from
// a wrapper's arguments.
func skipFlags(words []shWord, short string) []shWord {
	for len(words) > 0 && strings.HasPrefix(words[0].text, "-") && len(words[0].text) > 1 {
		t := words[0].text
		words = words[1:]
		if t == "--" {
			break
		}
		if len(t) == 2 && strings.ContainsRune(short, rune(t[1])) && len(words) > 0 {
			words = words[1:]
		}
	}
	return words
}

// readAll treats every operand (and every flag value that looks like a
// path) as a file read: only private data matters for reads.
func (e *shEval) readAll(a *argv) {
	for _, w := range a.operands {
		e.read(w)
	}
	for _, vs := range a.values {
		for _, w := range vs {
			if strings.ContainsAny(w.text, "/~") {
				e.read(w)
			}
		}
	}
}

// program judges a program run with args.
func (e *shEval) program(name string, args []shWord, c *shCmd, afterFetch bool) {
	if isInterpreter(name) && (afterFetch || subsFetch(c.subs)) {
		e.always("it runs a script downloaded from the internet")
		return
	}
	switch name {
	case "cd", "pushd":
		a := parseArgs(args, "")
		if len(a.operands) == 0 {
			e.cwd = homeDir()
		} else if p, ok := e.path(a.operands[0]); ok && a.operands[0].text != "-" {
			e.cwd = p
		}
		return
	case "echo", "printf", "true", "false", ":", "sleep", "which", "type", "export", "set", "unset", "local", "declare",
		"readonly", "return", "exit", "shift", "wait", "read", "popd", "alias", "hash", "date", "pwd", "whoami", "id", "uname":
		return
	case "sh", "bash", "zsh", "dash", "ksh", "fish":
		for i, w := range args {
			if t := w.text; len(t) > 1 && t[0] == '-' && t[1] != '-' && strings.ContainsRune(t, 'c') && i+1 < len(args) {
				e.list(parseShellAt(args[i+1].text, 1))
				return
			}
		}
		e.readAll(parseArgs(args, "o"))
		return
	case "eval":
		var parts []string
		for _, w := range args {
			parts = append(parts, w.text)
		}
		e.list(parseShellAt(strings.Join(parts, " "), 1))
		return
	case "osascript":
		e.always("it controls other apps through AppleScript, so it could send messages")
		return
	case "ssh", "mosh", "sftp", "ftp", "telnet":
		e.always("it connects to another machine")
		return
	case "scp":
		e.always("it copies files to or from another machine")
		return
	case "rm", "rmdir", "unlink", "shred", "srm", "trash":
		a := parseArgs(args, "")
		recursive := name != "rmdir" && name != "unlink" && a.has("rR", "recursive")
		for _, w := range a.operands {
			e.remove(w, recursive)
		}
		return
	case "find":
		e.find(args)
		return
	case "mv":
		a := parseArgs(args, "tS", "target-directory", "suffix")
		for _, w := range a.operands {
			e.write(w, false)
		}
		if t, ok := a.value("t", "target-directory"); ok {
			e.write(t, true)
		}
		return
	case "cp", "install", "ditto", "ln", "gcp":
		a := parseArgs(args, "tSmogb", "target-directory", "suffix", "mode", "owner", "group")
		e.copyLike(a)
		return
	case "rsync":
		a := parseArgs(args, "eTfB", "rsh", "temp-dir", "filter", "exclude", "include", "exclude-from", "include-from", "files-from", "rsync-path", "log-file", "password-file", "backup-dir", "partial-dir", "chmod", "chown")
		for _, w := range a.operands {
			if isRemote(w.text) {
				e.always("it copies files to or from another machine")
				return
			}
		}
		e.copyLike(a)
		return
	case "tee", "touch", "truncate", "mkfifo":
		a := parseArgs(args, "srdAt", "size", "reference")
		for _, w := range a.operands {
			e.write(w, false)
		}
		return
	case "mkdir":
		a := parseArgs(args, "m", "mode")
		for _, w := range a.operands {
			e.write(w, true)
		}
		return
	case "chmod", "chown", "chgrp", "chflags":
		a := parseArgs(args, "")
		ops := a.operands
		if len(ops) > 0 && !a.has("", "reference") {
			ops = ops[1:] // the mode or owner
		}
		for _, w := range ops {
			e.write(w, false)
		}
		return
	case "sed", "gsed":
		a := parseArgs(args, "ef", "expression", "file", "regexp-extended")
		ops := a.operands
		inPlace := a.has("iI", "in-place")
		if inPlace && a.short['i'] && len(ops) > 0 && (ops[0].text == "" || strings.HasPrefix(ops[0].text, ".")) {
			ops = ops[1:] // BSD sed: -i '' or -i .bak
		}
		if _, ok := a.value("e", "f", "expression", "file"); !ok && len(ops) > 0 {
			ops = ops[1:] // the script
		}
		for _, w := range ops {
			if inPlace {
				e.write(w, false)
			} else {
				e.read(w)
			}
		}
		return
	case "perl":
		a := parseArgs(args, "eElIMmx")
		ops := a.operands
		if _, ok := a.value("e", "E"); !ok && len(ops) > 0 {
			ops = ops[1:] // the script
		}
		for _, w := range ops {
			if a.short['i'] {
				e.write(w, false)
			} else {
				e.read(w)
			}
		}
		return
	case "grep", "egrep", "fgrep", "ggrep", "rg", "ag", "ack", "zgrep":
		short := "efmABCdD"
		if name == "rg" {
			short = "efgtTmABCMjE"
		}
		a := parseArgs(args, short, "regexp", "file", "glob", "type", "max-count", "context", "after-context", "before-context", "include", "exclude", "exclude-dir")
		ops := a.operands
		if _, ok := a.value("e", "f", "regexp", "file"); !ok && len(ops) > 0 {
			ops = ops[1:] // the pattern
		}
		for _, w := range ops {
			e.read(w)
		}
		if f, ok := a.value("f", "file"); ok {
			e.read(f)
		}
		return
	case "awk", "gawk", "nawk", "jq", "yq":
		a := parseArgs(args, "fvF", "arg", "argjson", "slurpfile", "rawfile", "from-file")
		ops := a.operands
		if _, ok := a.value("f", "from-file"); !ok && len(ops) > 0 {
			ops = ops[1:] // the program
		}
		for _, w := range ops {
			e.read(w)
		}
		return
	case "dd":
		for _, w := range args {
			k, v, _ := strings.Cut(w.text, "=")
			target := shWord{text: v, dyn: w.dyn}
			switch k {
			case "of":
				if strings.HasPrefix(v, "/dev/") && !isTemp(v) {
					e.always("it writes directly to a disk")
				} else {
					e.write(target, false)
				}
			case "if":
				e.read(target)
			}
		}
		return
	case "git":
		e.git(args)
		return
	case "gh":
		a := parseArgs(args, "XRHfFqtp", "method", "repo", "header", "field", "raw-field", "jq", "template", "hostname", "input")
		m, _ := a.value("X", "method")
		if (len(a.operands) > 1 && a.operands[1].text == "delete") || strings.EqualFold(m.text, "DELETE") {
			e.always("it deletes something on GitHub")
		}
		return
	case "npm", "pnpm", "yarn", "bun", "npx":
		for _, w := range parseArgs(args, "").operands {
			if w.text == "publish" || w.text == "unpublish" {
				e.always("it publishes a package")
				return
			}
		}
		return
	case "cargo", "poetry", "vsce", "ovsx":
		if a := parseArgs(args, ""); len(a.operands) > 0 && a.operands[0].text == "publish" {
			e.always("it publishes a package")
		}
		return
	case "twine", "gem":
		if a := parseArgs(args, ""); len(a.operands) > 0 && (a.operands[0].text == "upload" || a.operands[0].text == "push") {
			e.always("it publishes a package")
		}
		return
	case "curl":
		e.curl(args)
		return
	case "wget":
		e.wget(args)
		return
	case "security":
		if a := parseArgs(args, ""); len(a.operands) > 0 {
			for _, p := range []string{"find-", "dump-", "export", "delete-", "add-", "unlock", "set-", "import"} {
				if strings.HasPrefix(a.operands[0].text, p) {
					e.always("it uses the keychain")
					return
				}
			}
		}
		return
	case "shutdown", "reboot", "halt", "nvram", "csrutil", "spctl", "tccutil", "systemsetup":
		e.always("it changes system settings or restarts the Mac")
		return
	case "pmset":
		if a := parseArgs(args, ""); !a.has("g") {
			e.always("it changes system settings or restarts the Mac")
		}
		return
	case "diskutil":
		if a := parseArgs(args, ""); len(a.operands) > 0 {
			sub := strings.ToLower(a.operands[0].text)
			for _, p := range []string{"erase", "partition", "reformat", "zero", "secureerase", "randomdisk"} {
				if strings.HasPrefix(sub, p) {
					e.always("it erases a disk")
					return
				}
			}
			if sub == "apfs" && len(a.operands) > 1 && strings.Contains(strings.ToLower(a.operands[1].text), "delete") {
				e.always("it erases a disk")
			}
		}
		return
	case "launchctl":
		if a := parseArgs(args, ""); len(a.operands) > 0 && contains([]string{"load", "unload", "bootstrap", "bootout", "remove", "enable", "disable", "submit"}, a.operands[0].text) {
			e.always("it changes background services")
		}
		return
	case "crontab":
		if a := parseArgs(args, "u"); !(a.has("l") && len(a.operands) == 0) {
			e.always("it changes scheduled jobs")
		}
		return
	case "defaults":
		if a := parseArgs(args, ""); len(a.operands) > 0 && contains([]string{"write", "delete", "import", "rename"}, a.operands[0].text) {
			e.always("it changes app settings (defaults write)")
		}
		return
	}
	if strings.HasPrefix(name, "mkfs") || strings.HasPrefix(name, "newfs") {
		e.always("it erases a disk")
		return
	}
	// Inline code is data, not paths.
	codeFlags := map[string]string{"node": "ep", "bun": "e", "deno": "", "ruby": "eIr", "php": "rdB", "python": "cmWX"}
	key := name
	if strings.HasPrefix(name, "python") {
		key = "python"
	}
	if f, ok := codeFlags[key]; ok {
		e.readAll(parseArgs(args, f, "eval", "print", "require", "import"))
		return
	}
	e.readAll(parseArgs(args, ""))
}

// copyLike judges cp-style arguments: the last operand (or -t) is written;
// the others are read.
func (e *shEval) copyLike(a *argv) {
	ops := a.operands
	if t, ok := a.value("t", "target-directory"); ok {
		e.write(t, true)
	} else if len(ops) > 1 {
		dest := ops[len(ops)-1]
		e.write(dest, strings.HasSuffix(dest.text, "/") || len(ops) > 2)
		ops = ops[:len(ops)-1]
	}
	for _, w := range ops {
		e.read(w)
	}
}

func isRemote(s string) bool {
	if strings.HasPrefix(s, "rsync://") {
		return true
	}
	host, _, ok := strings.Cut(s, ":")
	return ok && host != "" && !strings.Contains(host, "/")
}

// find deletes only with -delete or -exec rm: deleting under a start path is
// judged like rm -r of it.
func (e *shEval) find(args []shWord) {
	var starts []shWord
	i := 0
	for ; i < len(args); i++ {
		t := args[i].text
		if t == "-H" || t == "-L" || t == "-P" || t == "-E" || t == "-X" || t == "-x" || t == "-s" || t == "-d" {
			continue
		}
		if strings.HasPrefix(t, "-") || t == "(" || t == "!" {
			break
		}
		starts = append(starts, args[i])
	}
	if len(starts) == 0 {
		starts = []shWord{{text: "."}}
	}
	deletes := false
	for k := i; k < len(args); k++ {
		switch args[k].text {
		case "-delete":
			deletes = true
		case "-exec", "-execdir", "-ok", "-okdir":
			if k+1 < len(args) {
				switch filepath.Base(args[k+1].text) {
				case "rm", "rmdir", "unlink", "shred", "srm", "trash":
					deletes = true
				}
			}
		case "-fprint", "-fprint0", "-fprintf", "-fls":
			if k+1 < len(args) {
				e.write(args[k+1], false)
			}
		}
	}
	for _, s := range starts {
		if deletes {
			e.remove(s, true, true)
		} else {
			e.read(s)
		}
	}
}

var gitReadOnly = map[string]bool{"status": true, "log": true, "diff": true, "show": true, "rev-parse": true, "ls-files": true,
	"ls-tree": true, "ls-remote": true, "blame": true, "grep": true, "describe": true, "shortlog": true, "cat-file": true,
	"reflog": true, "show-ref": true, "for-each-ref": true, "rev-list": true, "name-rev": true, "merge-base": true,
	"count-objects": true, "check-ignore": true, "var": true, "help": true, "version": true, "whatchanged": true, "fsck": true}

// git: a force push always asks; changing a repository outside the folder
// (git -C, or after cd) is a write there.
func (e *shEval) git(args []shWord) {
	repo := e.cwd
	i := 0
	for ; i < len(args); i++ {
		t := args[i].text
		if t == "-C" && i+1 < len(args) {
			i++
			if !args[i].dyn {
				repo = expandPath(args[i].text, repo)
			}
		} else if (t == "-c" || t == "--git-dir" || t == "--work-tree" || t == "--namespace") && i+1 < len(args) {
			i++
		} else if !strings.HasPrefix(t, "-") {
			break
		}
	}
	if i >= len(args) {
		return
	}
	subcmd, rest := args[i].text, args[i+1:]
	a := parseArgs(rest, "oCcmFSuB", "repo", "receive-pack", "exec", "push-option", "message", "file", "reuse-message", "template", "branch", "origin", "depth", "reference", "separate-git-dir", "config")
	switch {
	case subcmd == "push":
		force := a.has("f", "force", "force-with-lease", "force-if-includes", "mirror")
		for _, w := range a.operands {
			if strings.HasPrefix(w.text, "+") {
				force = true
			}
		}
		if force {
			e.always("it force-pushes with git, which can overwrite history on the remote")
		}
		return
	case gitReadOnly[subcmd]:
		return
	case subcmd == "branch" || subcmd == "tag" || subcmd == "remote" || subcmd == "stash" || subcmd == "worktree":
		if subcmd == "branch" && len(a.operands) == 0 && !a.has("dDmMcC", "delete", "move", "copy", "set-upstream-to", "unset-upstream", "edit-description") {
			return
		}
		if subcmd == "tag" && len(a.operands) == 0 && !a.has("d", "delete") {
			return
		}
		if (subcmd == "remote" || subcmd == "stash" || subcmd == "worktree") && (len(a.operands) == 0 || contains([]string{"show", "list", "get-url", "-v"}, a.operands[0].text)) {
			return
		}
	case subcmd == "config":
		if a.has("l", "list", "get", "get-all", "get-regexp", "get-urlmatch", "show-origin") || len(a.operands) < 2 {
			return
		}
		if a.has("", "global") {
			e.writePath(filepath.Join(homeDir(), ".gitconfig"), false)
			return
		}
	case subcmd == "clone":
		if len(a.operands) > 1 {
			if !a.operands[1].dyn {
				e.writePath(expandPath(a.operands[1].text, repo), true)
			}
			return
		}
	}
	e.writePath(repo, true)
}

var localHost = regexp.MustCompile(`^(localhost|127\.\d+\.\d+\.\d+|0\.0\.0\.0|\[::1\]|::1|[^.]+\.localhost)$`)

// sendsOut reports whether any of these URLs goes to another machine (or
// none could be read).
func sendsOut(urls []shWord) (bool, string) {
	any := false
	for _, w := range urls {
		t := w.text
		if !strings.Contains(t, "://") {
			t = "http://" + t
		}
		u, err := url.Parse(t)
		if err != nil || u.Hostname() == "" {
			continue
		}
		any = true
		if !localHost.MatchString(u.Hostname()) {
			return true, u.Hostname()
		}
	}
	return !any, ""
}

func (e *shEval) curl(args []shWord) {
	a := parseArgs(args, "oDcdFTHAeuxXwmbKrCEUYyzQt",
		"output", "dump-header", "cookie-jar", "data", "data-raw", "data-binary", "data-urlencode", "data-ascii", "json", "form",
		"form-string", "upload-file", "header", "user-agent", "referer", "user", "proxy", "request", "write-out", "max-time",
		"cookie", "config", "range", "continue-at", "cert", "url", "output-dir", "connect-timeout", "retry", "resolve", "cacert", "key")
	method, _ := a.value("X", "request")
	sending := false
	for _, f := range []string{"d", "F", "T", "data", "data-raw", "data-binary", "data-urlencode", "data-ascii", "json", "form", "form-string", "upload-file"} {
		if len(a.values[f]) > 0 {
			sending = true
		}
	}
	switch strings.ToUpper(method.text) {
	case "POST", "PUT", "PATCH", "DELETE":
		sending = true
	}
	urls := append(append([]shWord(nil), a.operands...), a.values["url"]...)
	if out, host := sendsOut(urls); sending && out {
		if host == "" {
			host = "another machine"
		}
		e.always("it sends data to " + host + " (curl)")
		return
	}
	for _, f := range []string{"o", "D", "c", "output", "dump-header", "cookie-jar"} {
		for _, w := range a.values[f] {
			if w.text != "-" {
				e.write(w, false)
			}
		}
	}
	if d, ok := a.value("output-dir"); ok {
		e.write(d, true)
	}
	for _, f := range []string{"T", "K", "upload-file", "config", "cert", "key"} {
		for _, w := range a.values[f] {
			e.read(w)
		}
	}
}

func (e *shEval) wget(args []shWord) {
	a := parseArgs(args, "OoaPiUe", "output-document", "output-file", "append-output", "directory-prefix", "input-file",
		"user-agent", "post-data", "post-file", "method", "body-data", "body-file", "header")
	m, _ := a.value("method")
	sending := len(a.values["post-data"]) > 0 || len(a.values["post-file"]) > 0 || len(a.values["body-data"]) > 0 || len(a.values["body-file"]) > 0
	switch strings.ToUpper(m.text) {
	case "POST", "PUT", "PATCH", "DELETE":
		sending = true
	}
	if out, host := sendsOut(a.operands); sending && out {
		if host == "" {
			host = "another machine"
		}
		e.always("it sends data to " + host + " (wget)")
		return
	}
	for _, f := range []string{"O", "o", "a", "output-document", "output-file", "append-output"} {
		for _, w := range a.values[f] {
			if w.text != "-" {
				e.write(w, false)
			}
		}
	}
	if d, ok := a.value("P", "directory-prefix"); ok {
		e.write(d, true)
	}
}
