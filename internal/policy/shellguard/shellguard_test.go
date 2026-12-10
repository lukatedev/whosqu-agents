package shellguard

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func requireDenied(t *testing.T, command string, rules Rules, want string) {
	t.Helper()
	argv, code, err := Check(command, rules)
	if argv != nil || code != want || err == nil {
		t.Fatalf("Check(%q) = %q, %q, %v; want denial %s", command, argv, code, err, want)
	}
}

func TestShellGuard_RejectsCommandSubstitution(t *testing.T) {
	for _, command := range []string{"ls `id`", "ls $(id)", `ls "$(id)"`, "ls <(id)", "ls >(id)"} {
		t.Run(command, func(t *testing.T) {
			requireDenied(t, command, Rules{"ls": {}}, "exec.expansion")
		})
	}
}

func TestShellGuard_RejectsConstructsAndExpansions(t *testing.T) {
	for code, commands := range map[string][]string{
		"exec.parse": {"ls '", "ls\x00"},
		"exec.construct": {
			"", "# comment", "ls > out", "ls >> out", "ls 2>&1", "ls < in",
			"ls; ls", "ls;", "ls && ls", "ls || ls", "ls | ls", "ls &", "! ls",
			"ls\nls", "NAME=value ls", "(ls)", "{ ls; }", "f() { ls; }",
			"ls <<EOF\ntext\nEOF", "coproc ls", "ls <<< string",
		},
		"exec.expansion": {
			"ls $VAR", "ls ${x}", "ls $((1+1))", "ls *", "ls f?", "ls [ab]",
			"ls ~", "ls ~/file", "ls @(a|b)", "ls {a,b}", "ls {1..4}",
			`ls $"localized"`,
		},
		"exec.argv0": {"/bin/ls", "./ls", "unknown", "''"},
	} {
		for _, command := range commands {
			t.Run(command, func(t *testing.T) {
				requireDenied(t, command, Rules{"ls": {}, "/bin/ls": {}, "./ls": {}, "": {}}, code)
			})
		}
	}
	requireDenied(t, "ls", nil, "exec.argv0")
}

func TestShellGuard_RejectsAlwaysDeniedInterpreter(t *testing.T) {
	for _, name := range strings.Fields("sh bash zsh dash fish env xargs sudo su doas nohup timeout nice ionice stdbuf chroot unshare nsenter setsid busybox vi vim less more man awk gawk perl python python3 ruby node lua php ssh scp eval exec sed") {
		t.Run(name, func(t *testing.T) {
			requireDenied(t, name, Rules{name: {}}, "exec.argv0")
		})
	}
}

func TestShellGuard_RejectsGTFOBinsFindExec(t *testing.T) {
	for _, flag := range strings.Fields("-exec -execdir -ok -okdir -delete -fprint -fprintf -fls") {
		t.Run(flag, func(t *testing.T) {
			requireDenied(t, "find . "+flag, Rules{"find": {}}, "exec.flag")
		})
	}
}

func TestShellGuard_RejectsBuiltInAndConfiguredFlags(t *testing.T) {
	for name, flags := range map[string][]string{
		"tar":   {"--to-command=x", "--checkpoint-action", "--use-compress-program", "-I", "-xI", "-Iprog", "--info-script", "--new-volume-script", "-xF"},
		"git":   {"-c", "--config-env", "--upload-pack", "--receive-pack", "--exec", "--exec-path", "-C", "-C/tmp", "core.sshCommand=x", "core.pager", "CORE.PAGER=x"},
		"rsync": {"-ave", "--rsh=x", "--rsync-path"},
		"zip":   {"-qT", "--unzip-command", "-TT"},
		"ls":    {"--custom", "--custom=value", "-xZ"},
	} {
		for _, flag := range flags {
			t.Run(name+" "+flag, func(t *testing.T) {
				requireDenied(t, name+" "+flag, Rules{name: {DenyFlags: []string{"--custom", "-Z"}}}, "exec.flag")
			})
		}
	}
	requireDenied(t, `tar -x'I'`, Rules{"tar": {}}, "exec.flag")
	requireDenied(t, `tar $'\x2dI'`, Rules{"tar": {}}, "exec.flag")
}

func TestShellGuard_AllowsPlainAllowlistedCommand(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    []string
	}{
		{"ls -l", []string{"ls", "-l"}},
		{`l"s" pre'joined'" suffix" '' '[*?~]' "a\$b" a\ b \* "a\qb"`, []string{"ls", "prejoined suffix", "", "[*?~]", "a$b", "a b", "*", `a\qb`}},
		{"ls a\\\nb", []string{"ls", "ab"}},
		{`ls $'line\nnext' \~ "~"`, []string{"ls", "line\nnext", "~", "~"}},
		{"find . -name '*.go'", []string{"find", ".", "-name", "*.go"}},
		{"git --exec-pathology", []string{"git", "--exec-pathology"}},
	} {
		t.Run(tc.command, func(t *testing.T) {
			argv, code, err := Check(tc.command, Rules{"ls": {}, "find": {}, "git": {}})
			if err != nil || code != "" || !slices.Equal(argv, tc.want) {
				t.Fatalf("Check = %q, %q, %v; want %q", argv, code, err, tc.want)
			}
		})
	}
}

func TestShellGuard_BwrapArgvHardened(t *testing.T) {
	work := t.TempDir()
	if argv, err := BwrapArgv([]string{"ls"}, work, true); argv != nil || err == nil {
		t.Fatalf("allowNet must fail closed, got %q, %v", argv, err)
	}
	for _, allowNet := range []bool{false} {
		argv, err := BwrapArgv([]string{"ls", "-l"}, work, allowNet)
		if err != nil {
			t.Fatal(err)
		}
		if argv[0] != "/usr/bin/bwrap" || slices.Contains(argv, "--share-net") {
			t.Fatalf("unexpected launcher or network settings: %q", argv)
		}
		joined := "\x00" + strings.Join(argv, "\x00") + "\x00"
		for _, want := range [][]string{
			{"--unshare-all"}, {"--die-with-parent"}, {"--new-session"}, {"--clearenv"}, {"--cap-drop", "ALL"},
			{"--ro-bind", "/usr", "/usr"}, {"--proc", "/proc"}, {"--dev", "/dev"}, {"--tmpfs", "/tmp"},
			{"--bind", work, "/work"}, {"--chdir", "/work", "--", "ls", "-l"},
		} {
			if !strings.Contains(joined, "\x00"+strings.Join(want, "\x00")+"\x00") {
				t.Errorf("missing %q in %q", want, argv)
			}
		}
		for _, path := range []string{"/bin", "/lib", "/lib64", "/etc/ld.so.cache"} {
			if _, err := os.Stat(path); err == nil && !strings.Contains(joined, "\x00--ro-bind\x00"+path+"\x00"+path+"\x00") {
				t.Errorf("missing read-only bind for %s", path)
			}
		}
	}
}

func TestShellGuard_BwrapRejectsUnsafeWorkDir(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, work := range []string{"relative", "/", link, filepath.Join(link, "child"), filepath.Join(dir, "missing"), dir + "/.."} {
		t.Run(work, func(t *testing.T) {
			if argv, err := BwrapArgv([]string{"ls"}, work, false); argv != nil || err == nil {
				t.Fatalf("BwrapArgv = %q, %v; want error", argv, err)
			}
		})
	}
}
