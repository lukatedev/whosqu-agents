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
	args, err := buildArgs()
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
