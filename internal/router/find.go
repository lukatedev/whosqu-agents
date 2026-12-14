package router

import (
	"context"
	"fmt"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Find returns the contact known by a sender id of a channel, without creating
// one. An unknown channel, empty id, or ambiguous id returns ErrUnknownContact.
func (r *DB) Find(ctx context.Context, channel, raw string) (core.PrincipalID, error) {
	return r.FindPlatform(ctx, platformOf(channel), raw)
}

// FindPlatform is Find for an identity platform ("whatsapp", "webrelay", "fake")
// instead of a channel type. It never creates a contact.
func (r *DB) FindPlatform(ctx context.Context, platform, raw string) (core.PrincipalID, error) {
	ids := normalize(platform, raw)
	if platform == "" || len(ids) == 0 {
		return "", ErrUnknownContact
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("router: find: %w", err)
	}
	defer tx.Rollback()
	contacts, _, err := lookup(ctx, tx, platform, ids)
	if err != nil {
		return "", fmt.Errorf("router: find: %w", err)
	}
	if len(contacts) != 1 {
		return "", ErrUnknownContact
	}
	return core.PrincipalID(contacts[0]), nil
}
