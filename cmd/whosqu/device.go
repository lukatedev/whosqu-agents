package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

func (c *cliApp) cmdDevice(ctx context.Context, args []string) error {
	const usage = "device pair --role studio|client [--tenant ID] [--scopes a,b] | device list [--tenant ID] [--all] | device revoke ID"
	usageError := func() error { return fmt.Errorf("%w: %s", errUsage, usage) }
	if len(args) == 0 {
		return usageError()
	}
	if err := c.home.Init(); err != nil {
		return err
	}
	db, err := store.Open(ctx, c.home.EngineDB(), migrations.KindEngine)
	if err != nil {
		return err
	}
	defer db.Close()
	ds, err := devices.New(db, devices.Options{})
	if err != nil {
		return err
	}
	switch args[0] {
	case "pair":
		fs := flag.NewFlagSet("device pair", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		role := fs.String("role", "", "")
		tenant := fs.String("tenant", "", "")
		scopeFlag := fs.String("scopes", "", "")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
			return usageError()
		}
		if *role != string(devices.RoleStudio) && *role != string(devices.RoleClient) {
			return fmt.Errorf("invalid device role: must be studio or client")
		}
		if *role == string(devices.RoleClient) && *tenant == "" {
			return errors.New("client device requires a tenant")
		}
		var scopes []string
		if *scopeFlag != "" {
			scopes = strings.Split(*scopeFlag, ",")
		}
		before := time.Now()
		code, err := ds.CreateCode(ctx, devices.Role(*role), *tenant, scopes)
		if errors.Is(err, devices.ErrInvalid) {
			return errors.New("invalid device scopes or unknown tenant")
		}
		if err != nil {
			return err
		}
		if len(scopes) == 0 {
			scopes = []string{devices.ScopeEvents, devices.ScopeRead, devices.ScopeHandoff, devices.ScopePush}
		} else {
			slices.Sort(scopes)
			scopes = slices.Compact(scopes)
		}
		fmt.Fprintf(c.out, "code=%s\nexpires=%s\nrole=%s\ntenant=%s\nscopes=%s\n", code, before.Add(devices.CodeTTL).UTC().Format(time.RFC3339), *role, *tenant, strings.Join(scopes, ","))
		return nil
	case "list":
		fs := flag.NewFlagSet("device list", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		tenant := fs.String("tenant", "", "")
		all := fs.Bool("all", false, "")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
			return usageError()
		}
		list, err := ds.List(ctx, devices.Filter{TenantID: *tenant, IncludeRevoked: *all})
		if err != nil {
			return err
		}
		for _, d := range list {
			seen, revoked := "-", "no"
			if !d.LastSeen.IsZero() {
				seen = d.LastSeen.UTC().Format(time.RFC3339)
			}
			if !d.RevokedAt.IsZero() {
				revoked = "yes"
			}
			fmt.Fprintf(c.out, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", d.ID, d.Name, d.Role, d.TenantID, strings.Join(d.Scopes, ","), d.CreatedAt.UTC().Format(time.RFC3339), seen, revoked)
		}
		return nil
	case "revoke":
		if len(args) != 2 || strings.HasPrefix(args[1], "-") {
			return usageError()
		}
		err := ds.Revoke(ctx, args[1])
		if errors.Is(err, devices.ErrNotFound) {
			return errors.New("device not found")
		}
		return err
	default:
		return usageError()
	}
}
