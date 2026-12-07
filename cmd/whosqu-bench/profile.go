//go:build bench

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
)

func profilePhase(dir, phase string) (func(), error) {
	if dir == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	open := func(name string) (*os.File, error) {
		return os.OpenFile(filepath.Join(dir, phase+"-"+name+".pprof"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	}
	f, err := open("cpu")
	if err != nil {
		return nil, err
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		f.Close()
		return nil, err
	}
	runtime.SetBlockProfileRate(1_000_000)
	runtime.SetMutexProfileFraction(5)
	return func() {
		pprof.StopCPUProfile()
		f.Close()
		for _, name := range []string{"block", "mutex", "heap"} {
			if err := func() error {
				f, err := open(name)
				if err != nil {
					return err
				}
				defer f.Close()
				return pprof.Lookup(name).WriteTo(f, 0)
			}(); err != nil {
				fmt.Fprintf(os.Stderr, "whosqu-bench: %s %s profile: %v\n", phase, name, err)
			}
		}
	}, nil
}
