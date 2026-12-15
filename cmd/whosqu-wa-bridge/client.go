package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	wm "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	_ "modernc.org/sqlite" // the "sqlite" database driver
)

// openSession opens the session database, readable by the owner only. It holds
// the account keys and the list of chats that may be replied to.
func openSession(ctx context.Context, path string) (*sql.DB, error) {
	// SQLite gives its journal files the mode of the database file.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("bridge: session: %w", err)
	}
	if err := errors.Join(f.Chmod(0o600), f.Close()); err != nil {
		return nil, fmt.Errorf("bridge: session: %w", err)
	}
	dsn := (&url.URL{Scheme: "file", Path: path,
		RawQuery: "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("bridge: session: %w", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS whosqu_known_chats (jid TEXT PRIMARY KEY, first_seen INTEGER NOT NULL)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("bridge: session: %w", err)
	}
	return db, nil
}

func remember(ctx context.Context, db *sql.DB, chats ...string) error {
	for _, c := range chats {
		if _, err := db.ExecContext(ctx, "INSERT OR IGNORE INTO whosqu_known_chats (jid, first_seen) VALUES (?, ?)", c, time.Now().Unix()); err != nil {
			return fmt.Errorf("bridge: session: %w", err)
		}
	}
	return nil
}

func knows(ctx context.Context, db *sql.DB, chat string) (bool, error) {
	if db == nil {
		return false, errors.New("whatsmeow: not connected")
	}
	var ok bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM whosqu_known_chats WHERE jid = ?)", chat).Scan(&ok); err != nil {
		return false, fmt.Errorf("bridge: session: %w", err)
	}
	return ok, nil
}

type real struct{ c *wm.Client }

// openClient builds the client of the stored session. The library log would
// carry phone numbers, so it is discarded.
func openClient(ctx context.Context, db *sql.DB) (client, error) {
	container := sqlstore.NewWithDB(db, "sqlite", waLog.Noop)
	if err := container.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("bridge: session: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("bridge: session: %w", err)
	}
	c := wm.NewClient(device, waLog.Noop)
	// Acknowledge a message only once the engine stored it, and keep its
	// decrypted form until then so that a redelivery can be read.
	c.SynchronousAck = true
	c.EnableDecryptedEventBuffer = true
	// Past chats are not downloaded: the agent answers what is written to it.
	c.ManualHistorySyncDownload = true
	return &real{c}, nil
}

func (r *real) Paired() bool { return r.c.Store.ID != nil }

func (r *real) Self() (types.JID, types.JID) { return r.c.Store.GetJID(), r.c.Store.GetLID() }

func (r *real) Handle(f func(any) bool) { r.c.AddEventHandlerWithSuccessStatus(f) }

func (r *real) QR(ctx context.Context) (<-chan wm.QRChannelItem, error) { return r.c.GetQRChannel(ctx) }

func (r *real) Connect(ctx context.Context) error { return r.c.ConnectContext(ctx) }

func (r *real) Disconnect() { r.c.Disconnect() }

func (r *real) Connected() bool { return r.c.IsConnected() && r.c.IsLoggedIn() }

func (r *real) GenerateMessageID() types.MessageID { return r.c.GenerateMessageID() }

func (r *real) Send(ctx context.Context, to types.JID, msg *waE2E.Message, id types.MessageID) error {
	_, err := r.c.SendMessage(ctx, to, msg, wm.SendRequestExtra{ID: id, Timeout: 25 * time.Second})
	return err
}

func (r *real) Upload(ctx context.Context, data []byte, kind wm.MediaType) (wm.UploadResponse, error) {
	return r.c.Upload(ctx, data, kind)
}

func (r *real) Presence(ctx context.Context, available bool) error {
	state := types.PresenceUnavailable
	if available {
		state = types.PresenceAvailable
	}
	return r.c.SendPresence(ctx, state)
}

func (r *real) Typing(ctx context.Context, to types.JID, composing bool) error {
	state := types.ChatPresencePaused
	if composing {
		state = types.ChatPresenceComposing
	}
	return r.c.SendChatPresence(ctx, to, state, types.ChatPresenceMediaText)
}

func (r *real) Download(ctx context.Context, msg wm.DownloadableMessage, file wm.File) error {
	return r.c.DownloadToFile(ctx, msg, file)
}

func (r *real) buildPoll(question string, options []string, selectable int) *waE2E.Message {
	return r.c.BuildPollCreation(question, options, selectable)
}

func (r *real) pollVote(ctx context.Context, event *events.Message) (*waE2E.PollVoteMessage, error) {
	return r.c.DecryptPollVote(ctx, event)
}
