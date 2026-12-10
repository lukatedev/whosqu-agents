// Package shellguard validates shell-form exec requests and produces argv for
// direct execution. Flag denials apply to every argument after argv[0], including
// after "--". Flags match exactly or before an attached "=value". A one-letter
// short flag also matches within any single-dash option or cluster, including
// attached values. Git's restricted config keys match case-insensitively,
// with or without an attached "=value".
package shellguard

import (
	"errors"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Rule lists additional denied flags for an allowed executable.
type Rule struct{ DenyFlags []string }

// Rules maps allowed bare executable names to their rules.
type Rules map[string]Rule

var alwaysDeny = strings.Fields(
	"sh bash zsh dash fish env xargs sudo su doas nohup timeout nice ionice " +
		"stdbuf chroot unshare nsenter setsid busybox vi vim less more man awk gawk " +
		"perl python python3 ruby node lua php ssh scp eval exec sed",
)

var builtInDenyFlags = map[string][]string{
	"find":  {"-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprintf", "-fprint0", "-fls"},
	"tar":   {"--to-command", "--checkpoint-action", "--use-compress-program", "-I", "--info-script", "--new-volume-script", "-F"},
	"git":   {"-c", "--config-env", "--upload-pack", "--receive-pack", "--exec", "--exec-path", "-C"},
	"rsync": {"-e", "--rsh", "--rsync-path"},
	"zip":   {"-T", "--unzip-command", "-TT"},
}

// Check returns argv on success or a reason code and error on denial.
func Check(command string, rules Rules) (argv []string, code string, err error) {
	if strings.ContainsRune(command, 0) {
		return nil, "exec.parse", errors.New("shell input contains a NUL byte")
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, "exec.parse", errors.New("invalid shell syntax")
	}
	if len(file.Stmts) != 1 {
		return nil, "exec.construct", errors.New("expected one simple command")
	}
	stmt := file.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 || len(call.Assigns) != 0 || len(stmt.Redirs) != 0 ||
		stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown || stmt.Semicolon.IsValid() {
		return nil, "exec.construct", errors.New("unsupported shell construct")
	}

	argv = make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		if !literalWord(word) {
			return nil, "exec.expansion", errors.New("unsupported shell word")
		}
		value, err := expand.Literal(nil, word)
		if err != nil || strings.ContainsRune(value, 0) {
			return nil, "exec.expansion", errors.New("invalid shell word")
		}
		argv = append(argv, value)
	}

	name := argv[0]
	rule, allowed := rules[name]
	if !allowed || !bareName(name) || slices.Contains(alwaysDeny, name) {
		return nil, "exec.argv0", errors.New("executable is not allowed")
	}
	denied := append(slices.Clone(builtInDenyFlags[name]), rule.DenyFlags...)
	if name == "tar" && len(argv) > 1 && !strings.HasPrefix(argv[1], "-") {
		// Old-style bundle without a dash: tar cIf PROG a.tar f.
		if matchesFlag("-"+argv[1], "-"+argv[1], denied) {
			return nil, "exec.flag", errors.New("argument is not allowed")
		}
	}
	for i, arg := range argv[1:] {
		flag, _, _ := strings.Cut(arg, "=")
		if matchesFlag(arg, flag, denied) || abbreviatesLongFlag(flag, denied) ||
			(name == "git" && gitCodeExec(arg, argv[1:], i)) {
			return nil, "exec.flag", errors.New("argument is not allowed")
		}
	}
	return argv, "", nil
}

// abbreviatesLongFlag reports a GNU getopt_long style unique-prefix spelling of a denied long flag.
func abbreviatesLongFlag(flag string, denied []string) bool {
	if len(flag) < 3 || !strings.HasPrefix(flag, "--") {
		return false
	}
	for _, deny := range denied {
		if strings.HasPrefix(deny, "--") && strings.HasPrefix(deny, flag) {
			return true
		}
	}
	return false
}

var gitConfigKeys = []string{
	"core.sshcommand", "core.pager", "core.fsmonitor", "core.editor", "core.hookspath", "core.askpass",
	"core.gitproxy", "alias.", "diff.external", "filter.", "credential.helper", "protocol.ext",
	"uploadpack.", "receivepack.", "sequence.editor", "gpg.program",
}

// gitCodeExec reports git arguments that can run programs: config-writing or hook-running
// subcommands and config keys that name a command.
func gitCodeExec(arg string, args []string, i int) bool {
	lower := strings.ToLower(arg)
	for _, key := range gitConfigKeys {
		if strings.Contains(lower, key) {
			return true
		}
	}
	if lower == "foreach" {
		return true
	}
	if lower == "config" || lower == "submodule" {
		// Global options are denied, so the first non-option argument is the subcommand.
		for _, prev := range args[:i] {
			if !strings.HasPrefix(prev, "-") {
				return false
			}
		}
		return lower == "config"
	}
	return false
}

func bareName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

func literalWord(word *syntax.Word) bool {
	if len(word.Parts) == 0 || syntax.SplitBraces(word) {
		return false
	}
	for i, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			if (i == 0 && strings.HasPrefix(part.Value, "~")) || hasGlob(part.Value) {
				return false
			}
		case *syntax.SglQuoted:
			// Ordinary and ANSI-C single quotes have no nested word parts.
		case *syntax.DblQuoted:
			if part.Dollar {
				return false
			}
			for _, inner := range part.Parts {
				if _, ok := inner.(*syntax.Lit); !ok {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

func hasGlob(literal string) bool {
	for i := 0; i < len(literal); i++ {
		switch literal[i] {
		case '\\':
			i++ // the next byte is escaped
		case '*', '?', '[':
			return true
		}
	}
	return false
}

func matchesFlag(arg, flag string, denied []string) bool {
	cluster := len(flag) > 2 && flag[0] == '-' && flag[1] != '-'
	for _, deny := range denied {
		if deny == arg || (strings.HasPrefix(deny, "-") && deny == flag) ||
			(cluster && len(deny) == 2 && deny[0] == '-' && strings.ContainsRune(flag[1:], rune(deny[1]))) {
			return true
		}
	}
	return false
}
