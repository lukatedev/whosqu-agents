package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lukatedev/whosqu-agents/internal/secrets"
)

const maxSecretInput = 64 << 10

// cmdSecret manages operator-level secrets (built-in provider keys). Values come from stdin
// only and are never printed.
func (c *cliApp) cmdSecret(ctx context.Context, args []string) error {
	if len(args) < 1 {
		return errUsage
	}
	mkPath := secrets.MasterKeyPath()
	if mkPath == "" {
		return errors.New("WHOSQU_MASTER_KEY_FILE is required for vault operations")
	}
	switch args[0] {
	case "set-operator":
		if len(args) != 2 {
			return errUsage
		}
	case "list-operator":
		if len(args) != 1 {
			return errUsage
		}
	default:
		return errUsage
	}
	mk, err := secrets.LoadMasterKey(mkPath, c.home)
	if err != nil {
		return err
	}
	v, err := secrets.New(c.home, mk)
	if err != nil {
		return err
	}
	if args[0] == "list-operator" {
		refs, err := v.OperatorRefs(ctx)
		if err != nil {
			return err
		}
		for _, r := range refs {
			fmt.Fprintln(c.out, r)
		}
		return nil
	}
	value, err := c.readSecretValue()
	if err != nil {
		return err
	}
	if err := v.SetOperator(ctx, args[1], value); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "stored operator secret %s\n", args[1])
	return nil
}

// readSecretValue reads one value from stdin, switching terminal echo off when stdin is a
// terminal. A trailing newline is removed.
func (c *cliApp) readSecretValue() (string, error) {
	if f, ok := c.in.(*os.File); ok {
		if old, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS); err == nil {
			quiet := *old
			quiet.Lflag &^= unix.ECHO
			if err := unix.IoctlSetTermios(int(f.Fd()), unix.TCSETS, &quiet); err != nil {
				return "", errors.New("cannot disable terminal echo")
			}
			defer func() {
				_ = unix.IoctlSetTermios(int(f.Fd()), unix.TCSETS, old)
				fmt.Fprintln(c.out)
			}()
			fmt.Fprint(c.out, "value (hidden): ")
		}
	}
	if c.in == nil {
		return "", errors.New("no input")
	}
	b, err := io.ReadAll(io.LimitReader(c.in, maxSecretInput+1))
	if err != nil {
		return "", errors.New("cannot read the value from stdin")
	}
	if len(b) > maxSecretInput {
		return "", errors.New("value is larger than 64 KiB")
	}
	value := strings.TrimRight(string(b), "\r\n")
	if value == "" {
		return "", errors.New("empty value on stdin")
	}
	return value, nil
}
