package shellguard

import "testing"

var hardenRules = Rules{"tar": {}, "git": {}, "find": {}, "ls": {}}

func TestShellGuard_RejectsAbbreviatedLongFlags(t *testing.T) {
	for _, c := range []string{
		"tar --to-com=sh -xf a.tar", "tar --checkpoint-a=exec=sh -cf a.tar f", "tar --use-compress-p=sh -cf a.tar f",
		"git --upload-p=x ls-remote u", "tar --to-command sh -xf a", "git --exec-p=/x status",
	} {
		t.Run(c, func(t *testing.T) { requireDenied(t, c, hardenRules, "exec.flag") })
	}
	if _, code, err := Check("tar --create -f a.tar f", hardenRules); err != nil {
		t.Fatalf("benign long flag denied: %s %v", code, err)
	}
}

func TestShellGuard_RejectsTarOldStyleBundle(t *testing.T) {
	for _, c := range []string{"tar cIf 'sh -c x' a.tar f", "tar xFf 'sh -c x' a.tar", "tar cIf sh a.tar f"} {
		t.Run(c, func(t *testing.T) { requireDenied(t, c, hardenRules, "exec.flag") })
	}
	if _, code, err := Check("tar cf a.tar f", hardenRules); err != nil {
		t.Fatalf("plain old-style tar denied: %s %v", code, err)
	}
}

func TestShellGuard_RejectsGitConfigCodeExec(t *testing.T) {
	for _, c := range []string{
		"git config core.pager x", "git submodule foreach id", "git log --core.fsmonitor=x",
		"git status core.editor=x", "git x CORE.HOOKSPATH=/t", "git x core.askpass=y", "git x core.gitproxy=y",
		"git x alias.st=y", "git x diff.external=y", "git x filter.a.clean=y", "git x credential.helper=y",
		"git x protocol.ext.allow=always", "git x uploadpack.packObjectsHook=y", "git x receivepack.x=y",
		"git x sequence.editor=y", "git x gpg.program=y",
	} {
		t.Run(c, func(t *testing.T) { requireDenied(t, c, hardenRules, "exec.flag") })
	}
	if _, code, err := Check("git log --oneline", hardenRules); err != nil {
		t.Fatalf("benign git denied: %s %v", code, err)
	}
}

func TestShellGuard_RejectsFindFprint0(t *testing.T) {
	requireDenied(t, "find . -fprint0 out", hardenRules, "exec.flag")
	requireDenied(t, "find . -fls out", hardenRules, "exec.flag")
}
