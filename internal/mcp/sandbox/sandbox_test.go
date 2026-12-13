package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestBuildArgs_IsolatesNetworkEnvironmentAndHostRoot(t *testing.T) {
	args, err := buildArgs(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent", "--new-session", "--clearenv"} {
		if !slices.Contains(args, want) {
			t.Errorf("sandbox arguments lack %s: %v", want, args)
		}
	}
	if slices.Contains(args, "--share-net") {
		t.Error("the sandbox must have no network")
	}
	for i, a := range args {
		switch a {
		case "--ro-bind", "--bind", "--ro-bind-try", "--bind-try":
			if args[i+1] == "/" || args[i+2] == "/" {
				t.Fatalf("the host root is bound into the sandbox: %v", args[i:i+3])
			}
		case "--cap-drop":
			if args[i+1] != "ALL" {
				t.Errorf("capabilities are not all dropped: %v", args[i:i+2])
			}
		}
	}
	// The environment is cleared first; only these variables are set afterwards.
	clear := slices.Index(args, "--clearenv")
	for i, a := range args {
		if a == "--setenv" && i < clear {
			t.Errorf("a variable is set before --clearenv: %v", args[i:i+3])
		}
	}
}

func TestCommand_RefusesRelativeRootAndUncleanPaths(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "tool")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Probe(context.Background()); err != nil {
		t.Skipf("bubblewrap is not usable here: %v", err)
	}
	for _, path := range []string{"relative/tool", "/", dir + "/../" + filepath.Base(dir) + "/tool"} {
		if _, err := Command(t.Context(), path, nil, Options{}); err == nil {
			t.Errorf("Command accepted the path %q", path)
		}
	}
	cmd, err := Command(t.Context(), binary, []string{"arg"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Env) != 0 {
		t.Errorf("the launcher inherits the environment: %v", cmd.Env)
	}
	if i := slices.Index(cmd.Args, "--"); i < 0 || cmd.Args[i+1] != binary || cmd.Args[len(cmd.Args)-1] != "arg" {
		t.Errorf("executable and arguments are not after --: %v", cmd.Args)
	}
}

func TestProbe_IsCachedAndWrapsErrUnavailable(t *testing.T) {
	first := Probe(context.Background())
	if first != nil && !errors.Is(first, ErrUnavailable) {
		t.Fatalf("a failed probe must wrap ErrUnavailable: %v", first)
	}
	if second := Probe(context.Background()); (first == nil) != (second == nil) {
		t.Fatal("the probe result is not cached")
	}
}

func TestPinnedCommand_MismatchAndMissingPin(t *testing.T) {
	if err := Probe(context.Background()); err != nil {
		t.Skipf("bubblewrap is not usable here: %v", err)
	}
	binary := filepath.Join(t.TempDir(), "server")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := PinnedCommand(binary, nil, map[string]string{}, nil); !errors.Is(err, ErrPinMismatch) {
		t.Fatalf("an unpinned executable was accepted: %v", err)
	}
	wrong := map[string]string{binary: "0000000000000000000000000000000000000000000000000000000000000000"}
	if _, _, err := PinnedCommand(binary, nil, wrong, nil); !errors.Is(err, ErrPinMismatch) {
		t.Fatalf("a changed binary was accepted: %v", err)
	}
	sum, err := HashFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	cmd, release, err := PinnedCommand(binary, nil, map[string]string{binary: sum}, map[string]string{"TOKEN": "synthetic-secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if slices.Contains(cmd.Args, "synthetic-secret") {
		t.Fatalf("a secret appears in the launcher arguments: %v", cmd.Args)
	}
}

func TestMCPSandbox_DefaultHasNoNetwork(t *testing.T) {
	args, err := buildArgs(false)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(args, "--share-net") {
		t.Fatalf("the default sandbox shares the network: %v", args)
	}
	for _, p := range networkFiles {
		for i, a := range args {
			if a == "--ro-bind" && args[i+2] == p {
				t.Errorf("default sandbox binds network file %s", p)
			}
		}
	}
}

func TestMCPSandbox_NetworkOptInSharesNetOnly(t *testing.T) {
	plain, err := buildArgs(false)
	if err != nil {
		t.Fatal(err)
	}
	args, err := buildArgs(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent", "--new-session", "--clearenv", "--share-net"} {
		if !slices.Contains(args, want) {
			t.Errorf("network sandbox lacks %s: %v", want, args)
		}
	}
	if share, unshare := slices.Index(args, "--share-net"), slices.Index(args, "--unshare-all"); share < unshare {
		t.Error("--share-net must come after --unshare-all")
	}
	// Everything before the network block is identical to the default.
	if !slices.Equal(args[:len(plain)], plain) {
		t.Errorf("network opt-in changed the base arguments:\n%v\n%v", plain, args)
	}
	extra := args[len(plain):]
	if extra[0] != "--share-net" {
		t.Fatalf("unexpected first extra argument: %v", extra)
	}
	allowed := map[string]bool{}
	for _, p := range networkFiles {
		allowed[p] = true
	}
	for i := 1; i < len(extra); i += 3 {
		if extra[i] != "--ro-bind" || !allowed[extra[i+2]] {
			t.Errorf("unexpected extra mount: %v", extra[i:min(i+3, len(extra))])
		}
		if extra[i+1] == "/" || extra[i+2] == "/" {
			t.Errorf("host root bound: %v", extra[i:i+3])
		}
	}
	for i, a := range args {
		if a == "--setenv" && args[i+1] != "PATH" && args[i+1] != "HOME" && args[i+1] != "TMPDIR" {
			t.Errorf("host variable set: %v", args[i:i+3])
		}
	}
}

func TestMCPSandbox_NetworkSkipsSymlinkLeavingRoots(t *testing.T) {
	if underAny("/home/x/resolv.conf", networkRoots) || underAny("/etcetera", networkRoots) {
		t.Fatal("underAny accepts a path outside the roots")
	}
	if !underAny("/etc/ssl/certs", networkRoots) || !underAny("/run/systemd/resolve/stub-resolv.conf", networkRoots) {
		t.Fatal("underAny rejects a legitimate target")
	}
}

func TestMCPSandbox_CommandNetworkOption(t *testing.T) {
	if err := Probe(context.Background()); err != nil {
		t.Skipf("bubblewrap is not usable here: %v", err)
	}
	binary := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	off, err := Command(t.Context(), binary, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	on, err := Command(t.Context(), binary, nil, Options{Network: true})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(off.Args, "--share-net") || !slices.Contains(on.Args, "--share-net") {
		t.Fatalf("network option not honoured: off=%v on=%v", off.Args, on.Args)
	}
}
