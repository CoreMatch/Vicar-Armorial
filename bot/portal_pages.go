package bot

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/CoreMatch/Vicar/bridge"
)

const portalPagesSchema = `
CREATE TABLE IF NOT EXISTS portal_reply_pages (
	id TEXT PRIMARY KEY, group_id TEXT NOT NULL, locale TEXT NOT NULL,
	body BLOB NOT NULL, next_byte INTEGER NOT NULL DEFAULT 0,
	button_byte INTEGER NOT NULL DEFAULT 0, event_id TEXT NOT NULL DEFAULT '',
	lease_until INTEGER NOT NULL DEFAULT 0, expires INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS portal_reply_pages_expiry ON portal_reply_pages(expires);
CREATE TABLE IF NOT EXISTS portal_reply_clicks (
	event_id TEXT PRIMARY KEY, expires INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS portal_reply_clicks_expiry ON portal_reply_clicks(expires);
`

const (
	portalPageBytes   = 1800
	portalPageReplies = 5
	portalPageTexts   = portalPageReplies - 1
	portalPagePrefix  = "pybot-page:"
)

type portalPageAdapter interface {
	SetPortalPageHandler(func(context.Context, string, string, string) (int, func(context.Context)))
	SendPortalPage(context.Context, string, string, bool, int, string, string, string) (bridge.Delivery, string)
}

// Cut between UTF-8 characters. The remainder stays in byte order so it can
// be addressed directly in SQLite and reassembled without rewriting the text.
func portalPageCut(text string) int {
	size := min(len(text), portalPageBytes)
	for size < len(text) && !utf8.RuneStart(text[size]) {
		size--
	}
	return size
}

func portalPageParts(text string, limit int) []string {
	var parts []string
	for text != "" && len(parts) < limit {
		size := portalPageCut(text)
		parts = append(parts, text[:size])
		text = text[size:]
	}
	return parts
}

func portalPageToken(id string, offset int) string {
	return portalPagePrefix + id + ":" + strconv.Itoa(offset)
}

func sendPortalPagePart(ctx context.Context, adapter portalPageAdapter, group, id string, interaction bool, sequence int, text, button, locale string) (string, error) {
	for retries := 0; ; retries++ {
		result, reference := adapter.SendPortalPage(ctx, group, id, interaction, sequence, text, button, locale)
		if result.Status == "delivered" {
			return reference, nil
		}
		if result.Status != "retry" || retries == 2 {
			return "", fmt.Errorf("QQ Portal page part %d: %s", sequence, result.Code)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(max(time.Second, result.RetryAfter)):
		}
	}
}

func (p *portalChat) openPortalPages(ctx context.Context, adapter portalPageAdapter, event bridge.Event, sequence int, text, locale string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 48*time.Second)
	defer cancel()
	var reference string
	available := portalPageReplies + 1 - sequence
	parts := portalPageParts(text, available)
	planned := 0
	for _, part := range parts {
		planned += len(part)
	}
	var id string
	if planned < len(text) {
		parts = parts[:available-1]
		id = rand.Text()
		now := time.Now()
		_, err := p.db.ExecContext(ctx, `INSERT INTO portal_reply_pages
			(id,group_id,locale,body,lease_until,expires) VALUES (?,?,?,?,?,?)`,
			id, event.Group, locale, []byte(text), now.Add(time.Minute).UnixMilli(), now.Add(portalTopicLifetime).UnixMilli())
		if err != nil {
			return "", err
		}
		defer func() {
			release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			if _, err := p.db.ExecContext(release, "UPDATE portal_reply_pages SET lease_until=0 WHERE id=? AND event_id=''", id); err != nil {
				slog.Warn("Could not release first QQ Portal page", "error", err)
			}
		}()
	}
	offset := 0
	var sendErr error
	for _, part := range parts {
		ref, err := sendPortalPagePart(ctx, adapter, event.Group, event.ID, false, sequence, part, "", locale)
		if err != nil {
			sendErr = err
			break
		}
		if ref != "" {
			reference = ref
		}
		sequence++
		if id != "" {
			offset += len(part)
			if _, err := p.db.ExecContext(ctx, "UPDATE portal_reply_pages SET next_byte=? WHERE id=?", offset, id); err != nil {
				return reference, err
			}
		}
	}
	if id != "" {
		// Reserve the fifth slot even if a text send failed. The button then
		// resumes from the last confirmed byte of the preserved transcript.
		ref, err := sendPortalPagePart(ctx, adapter, event.Group, event.ID, false, portalPageReplies, "", portalPageToken(id, 0), locale)
		if err != nil {
			return reference, errors.Join(sendErr, err)
		}
		if sendErr != nil {
			slog.Warn("QQ Portal first page can be resumed", "error", sendErr)
		}
		if ref != "" {
			reference = ref
		}
		return reference, nil
	}
	return reference, sendErr
}

func (p *portalChat) preparePortalPage(adapter portalPageAdapter, ctx context.Context, group, event, token string) (int, func(context.Context)) {
	value, ok := strings.CutPrefix(token, portalPagePrefix)
	id, cursor, split := strings.Cut(value, ":")
	button, err := strconv.Atoi(cursor)
	if !ok || !split || len(id) != 26 || button < 0 || err != nil || event == "" || group == "" {
		return 4, nil
	}
	now := time.Now()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return 1, nil
	}
	defer tx.Rollback()
	var offset, total int
	var text, locale string
	var expires int64
	err = tx.QueryRowContext(ctx, `UPDATE portal_reply_pages SET event_id=?,lease_until=?
		WHERE id=? AND group_id=? AND button_byte=? AND NOT EXISTS (SELECT 1 FROM portal_reply_clicks WHERE event_id=?) AND expires>? AND lease_until<?
		RETURNING next_byte,length(body),substr(body,next_byte+1,?),locale,expires`,
		event, now.Add(time.Minute).UnixMilli(), id, group, button, event, now.UnixMilli(), now.UnixMilli(), portalPageTexts*portalPageBytes+utf8.UTFMax).Scan(&offset, &total, &text, &locale, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return 3, nil
	}
	if err != nil {
		slog.Warn("Could not claim QQ Portal page", "error", err)
		return 1, nil
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO portal_reply_clicks(event_id,expires) VALUES (?,?)", event, expires); err != nil {
		return 1, nil
	}
	if err := tx.Commit(); err != nil {
		return 1, nil
	}
	return 0, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 48*time.Second)
		defer cancel()
		// A new click on the old button can resume at the last confirmed byte
		// if the QQ request fails partway through. A replayed event is ignored.
		defer func() {
			release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			if _, err := p.db.ExecContext(release, "UPDATE portal_reply_pages SET lease_until=0 WHERE id=? AND event_id=?", id, event); err != nil {
				slog.Warn("Could not release QQ Portal page", "error", err)
			}
		}()
		sequence := 1
		for _, part := range portalPageParts(text, portalPageTexts) {
			if _, err := sendPortalPagePart(ctx, adapter, group, event, true, sequence, part, "", locale); err != nil {
				slog.Warn("QQ Portal page delivery failed", "error", err)
				return
			}
			offset += len(part)
			sequence++
			if _, err := p.db.ExecContext(ctx, "UPDATE portal_reply_pages SET next_byte=? WHERE id=? AND event_id=?", offset, id, event); err != nil {
				slog.Warn("Could not record QQ Portal page progress", "error", err)
				return
			}
		}
		if offset == total {
			if _, err := p.db.ExecContext(ctx, "DELETE FROM portal_reply_pages WHERE id=? AND event_id=?", id, event); err != nil {
				slog.Warn("Could not clear delivered QQ Portal reply", "error", err)
			}
			return
		}
		if _, err := sendPortalPagePart(ctx, adapter, group, event, true, sequence, "", portalPageToken(id, offset), locale); err != nil {
			slog.Warn("QQ Portal continuation button delivery failed", "error", err)
			return
		}
		if _, err := p.db.ExecContext(ctx, "UPDATE portal_reply_pages SET button_byte=? WHERE id=? AND event_id=?", offset, id, event); err != nil {
			slog.Warn("Could not advance QQ Portal continuation button", "error", err)
		}
	}
}
