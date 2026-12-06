package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/ownermedia"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	questionKey     = "owner-question:"
	maxQuestion     = 3000
	maxPollQuestion = 248
	maxPollOption   = 100
	pollTTL         = 24 * time.Hour
	askKeyPrefix    = outbox.AlertPrefix + "ask:"
)

var ownerReply = regexp.MustCompile(`(?s)^\s*#\s*(\d{4})\b[\s:,.-]*(\S.*)$`)

func checkOptions(question string, options []string) error {
	if len(options) < 2 || len(options) > 12 {
		return errors.New("a poll needs 2 to 12 options")
	}
	if utf8.RuneCountInString(question) > maxPollQuestion {
		return fmt.Errorf("a poll question has at most %d characters", maxPollQuestion)
	}
	seen := map[string]bool{}
	for _, o := range options {
		if o == "" || utf8.RuneCountInString(o) > maxPollOption || seen[o] {
			return fmt.Errorf("options must be unique and have 1 to %d characters", maxPollOption)
		}
		seen[o] = true
	}
	return nil
}

// AskOwner queues a question for the operator alert destination through
// PreOutbound and returns its 4-digit code.
func (e *Engine) AskOwner(ctx context.Context, tenant core.TenantID, question string, options ...string) (string, error) {
	question = strings.TrimSpace(question)
	if question == "" || len(question) > maxQuestion {
		return "", fmt.Errorf("the question must have 1 to %d bytes", maxQuestion)
	}
	for i := range options {
		options[i] = strings.TrimSpace(options[i])
	}
	if len(options) > 0 {
		if err := checkOptions(question, options); err != nil {
			return "", err
		}
	}
	rt, release, err := e.acquireRuntime(ctx, tenant)
	if err != nil {
		return "", err
	}
	defer release()
	if rt.rtCfg.Alerts == nil || len(rt.rtCfg.Alerts.Destinations) == 0 {
		return "", errors.New("owner alerts are not configured")
	}
	n, err := rand.Int(rand.Reader, big.NewInt(9000))
	if err != nil {
		return "", err
	}
	code := strconv.FormatInt(1000+n.Int64(), 10)
	if _, err := rt.db.ExecContext(ctx, `INSERT INTO agent_state (key, value) VALUES (?, '')`, questionKey+code); err != nil {
		return "", err
	}
	finish := func(sendErr error) (string, error) {
		if sendErr == nil {
			return code, nil
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, err := rt.db.ExecContext(cleanup, `DELETE FROM agent_state WHERE key IN (?, ?)`,
			questionKey+code, pollStatePrefix+askKeyPrefix+code)
		return "", errors.Join(sendErr, err)
	}
	d := rt.rtCfg.Alerts.Destinations[0]
	key := askKeyPrefix + code
	id := rt.systemIdentity()
	if len(options) > 0 && pollChannel(d.Channel) {
		qText := fmt.Sprintf("[%s] %s", code, question)
		return finish(rt.askOwnerPoll(ctx, id, d.Channel, d.Account, d.Chat, key, qText, options, rt.now().Add(pollTTL)))
	}
	text := fmt.Sprintf("Pregunta [%s]\n\n%s\n\nResponda: #%s su respuesta", code, question, code)
	if len(options) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "Pregunta [%s]\n\n%s\n\n", code, question)
		for i, o := range options {
			fmt.Fprintf(&b, "%d. %s\n", i+1, o)
		}
		fmt.Fprintf(&b, "\nResponda: #%s su respuesta", code)
		text = b.String()
	}
	return finish(rt.send(ctx, id, core.OutboundMessage{
		TenantID:       tenant,
		IdempotencyKey: key,
		Channel:        d.Channel,
		Account:        d.Account,
		ChatID:         d.Chat,
		Text:           text,
	}))
}

// OwnerSendSpool is the confined directory under agents/<tenant>/owner-send.
func OwnerSendSpool(home config.Home, id core.TenantID) (string, error) {
	dir, err := home.TenantDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "owner-send"), nil
}

// SendOwnerFile queues a file strictly confined inside allowedRoot (via
// os.OpenRoot, rejecting symlinks and ".." traversal), prepares it into the
// tenant's 0700 owner-send spool with 0600 mode, signs its attachment handle
// token via channels.OutboundGuard, and enqueues it through PreOutbound.
func (e *Engine) SendOwnerFile(ctx context.Context, tenant core.TenantID, allowedRoot, relPath, caption string) (string, error) {
	caption = strings.TrimSpace(caption)
	if len(caption) > maxQuestion {
		return "", fmt.Errorf("the caption must have at most %d bytes", maxQuestion)
	}
	cleanRel, err := config.CleanRel(relPath)
	if err != nil {
		return "", fmt.Errorf("engine: send owner file: %w", err)
	}
	if allowedRoot == "" {
		return "", errors.New("engine: allowedRoot is required for SendOwnerFile")
	}
	root, err := os.OpenRoot(allowedRoot)
	if err != nil {
		return "", fmt.Errorf("engine: open root: %w", err)
	}
	defer root.Close()

	// Verify regular file strictly inside allowedRoot (no symlink escape).
	info, err := root.Lstat(cleanRel)
	if err != nil {
		return "", fmt.Errorf("engine: file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", errors.New("engine: file must be a regular file (symlinks are refused)")
	}
	if info.Size() == 0 || info.Size() > channels.MaxOutboundAttachment {
		return "", fmt.Errorf("engine: file must have 1 to %d bytes", channels.MaxOutboundAttachment)
	}

	rt, release, err := e.acquireRuntime(ctx, tenant)
	if err != nil {
		return "", err
	}
	defer release()
	if rt.rtCfg.Alerts == nil || len(rt.rtCfg.Alerts.Destinations) == 0 {
		return "", errors.New("owner alerts are not configured")
	}
	spool, err := OwnerSendSpool(e.opts.Home, tenant)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(spool, 0o700); err != nil {
		return "", err
	}

	// Copy from the root-confined FD into a private staging file in spool first,
	// so ownermedia.Prepare never touches paths outside the spool.
	inFile, err := root.Open(cleanRel)
	if err != nil {
		return "", fmt.Errorf("engine: open file: %w", err)
	}
	staged := filepath.Join(spool, "stage-"+rand.Text()+filepath.Ext(cleanRel))
	copyErr := copyPrivate(staged, inFile)
	inFile.Close()
	if copyErr != nil {
		return "", fmt.Errorf("engine: stage file: %w", copyErr)
	}
	defer os.Remove(staged)

	prep, err := ownermedia.Prepare(ctx, staged, spool)
	if err != nil {
		return "", refuseType(err)
	}
	spooled := prep.Path
	if !prep.Transcoded {
		spooled = filepath.Join(spool, rand.Text())
		if err := copyFile(spooled, prep.Path); err != nil {
			return "", fmt.Errorf("engine: spool: %w", err)
		}
	} else {
		_ = os.Chmod(spooled, 0o600)
	}
	sInfo, err := os.Stat(spooled)
	if err != nil {
		return "", err
	}
	key := outbox.AlertPrefix + "send:" + rand.Text()
	att := core.Attachment{
		Name:    "file-" + fmt.Sprintf("%x", sha256.Sum256([]byte(key)))[:8],
		MIME:    prep.MIME,
		Size:    sInfo.Size(),
		Path:    spooled,
		Seconds: prep.Seconds,
		Width:   prep.Width,
		Height:  prep.Height,
	}
	att, err = outbound.Seal(rt.outGuard, att)
	if err != nil {
		_ = os.Remove(spooled)
		return "", fmt.Errorf("engine: seal attachment: %w", err)
	}
	if prep.MIME == "video/mp4" {
		att.Caption, caption = caption, ""
	}
	d := rt.rtCfg.Alerts.Destinations[0]
	msg := core.OutboundMessage{
		TenantID:       tenant,
		IdempotencyKey: key,
		Channel:        d.Channel,
		Account:        d.Account,
		ChatID:         d.Chat,
		Text:           caption,
		Attachments:    []core.Attachment{att},
	}
	if err := rt.send(ctx, rt.systemIdentity(), msg); err != nil {
		_ = os.Remove(spooled)
		return "", err
	}
	return key, nil
}

func refuseType(err error) error {
	if errors.Is(err, ownermedia.ErrUnsupported) {
		return fmt.Errorf("the file type is not allowed; use %s",
			strings.Join(append(slices.Clone(channels.OutboundMIME), channels.OwnerMIME...), ", "))
	}
	return err
}

func copyFile(dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return copyPrivate(dst, in)
}

func copyPrivate(path string, src io.Reader) error {
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, io.LimitReader(src, channels.MaxOutboundAttachment+1))
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

// OwnerAnswer reads the stored answer to an operator question code.
func OwnerAnswer(ctx context.Context, db *sql.DB, code string) (string, error) {
	var ans string
	err := db.QueryRowContext(ctx, `SELECT value FROM agent_state WHERE key = ?`, questionKey+code).Scan(&ans)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("no question has that code")
	}
	return ans, err
}

func (rt *runtime) ownerAnswer(ctx context.Context, id core.Identity, msg core.InboundMessage) (bool, error) {
	found := ownerReply.FindStringSubmatch(msg.Text)
	if found == nil || msg.GroupID != "" || !rt.rtCfg.IsAlertDestination(msg.Channel, msg.Account, msg.ChatID) {
		return false, nil
	}
	code, text := found[1], strings.TrimSpace(found[2])
	res, err := rt.db.ExecContext(ctx, `UPDATE agent_state SET value = ? WHERE key = ? AND value = ''`, text, questionKey+code)
	if err != nil {
		return true, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	_ = rt.send(ctx, id, core.OutboundMessage{
		TenantID:       rt.tenant,
		IdempotencyKey: "owner-answer-ack:" + code,
		Channel:        msg.Channel,
		Account:        msg.Account,
		ChatID:         msg.ChatID,
		Text:           fmt.Sprintf("Respuesta #%s registrada.", code),
	})
	return true, nil
}
