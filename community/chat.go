package community

import (
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
	"github.com/google/uuid"
)

const chatSchema = `
CREATE TABLE IF NOT EXISTS chat_inbox (
	id TEXT PRIMARY KEY, destination TEXT NOT NULL, sender TEXT NOT NULL,
	target TEXT, text TEXT NOT NULL, expires INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS chat_inbox_expiry ON chat_inbox (destination,expires);
CREATE TABLE IF NOT EXISTS chat_whisper_ticket (
	id TEXT PRIMARY KEY, instance TEXT NOT NULL, sender TEXT NOT NULL, uid INTEGER NOT NULL,
	destination TEXT NOT NULL, target TEXT NOT NULL, expires INTEGER NOT NULL,
	UNIQUE(instance,sender)
);`

const chatLifetime = 15 * time.Second

var playerPattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,16}$`)
var errRelayOffline = errors.New("Minecraft relay is offline")
var errPlayerOffline = errors.New("player is offline")
var errRelayBusy = errors.New("Minecraft queue is full")
var errWhisperDenied = errors.New("whisper account not authorized")

type relayState struct {
	at      time.Time
	players map[string]bool
}

type chatMessage struct {
	ID     string  `json:"id"`
	Sender string  `json:"sender"`
	Target *string `json:"target"`
	Text   string  `json:"text"`
}

type whisperTicket struct {
	sender, destination, target string
	uid                         int64
}

func chatText(text string) string {
	text = bridge.PlainText(text)
	if strings.Contains(text, "\n") || utf8.RuneCountInString(text) > 200 {
		return ""
	}
	return text
}

func (c *community) authorizedRelay(w http.ResponseWriter, r *http.Request) string {
	destination := r.PathValue("destination")
	if !bridgeapi.Authorized(r.Header.Get("Authorization"), c.routes[destination]) {
		bridgeapi.Failure(w, 401, "invalid_credentials", "Invalid chat relay credential")
		return ""
	}
	return destination
}

func (c *community) poll(w http.ResponseWriter, r *http.Request) {
	destination := c.authorizedRelay(w, r)
	if destination == "" {
		return
	}
	var body struct {
		Players []string `json:"players"`
	}
	if !readObject(w, r, &body, "players") {
		return
	}
	if len(body.Players) > 350 {
		bridgeapi.Failure(w, 400, "invalid_request", "Invalid online player list")
		return
	}
	players := make(map[string]bool, len(body.Players))
	for _, player := range body.Players {
		if !playerPattern.MatchString(player) {
			bridgeapi.Failure(w, 400, "invalid_request", "Invalid online player list")
			return
		}
		players[strings.ToLower(player)] = true
	}
	now := time.Now()
	c.onlineMu.Lock()
	c.online[destination] = relayState{at: now, players: players}
	c.onlineMu.Unlock()
	messages, err := c.take(destination, now)
	if err != nil {
		fail(w, err)
		return
	}
	bridgeapi.Success(w, 200, map[string][]chatMessage{"messages": messages})
}

func (c *community) take(destination string, now time.Time) ([]chatMessage, error) {
	tx, err := c.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT id,sender,target,text FROM chat_inbox WHERE destination=? AND expires>? ORDER BY rowid LIMIT 16",
		destination, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []chatMessage{}
	var ids []string
	for rows.Next() {
		var msg chatMessage
		if err := rows.Scan(&msg.ID, &msg.Sender, &msg.Target, &msg.Text); err != nil {
			return nil, err
		}
		ids = append(ids, msg.ID)
		messages = append(messages, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := tx.Exec("DELETE FROM chat_inbox WHERE id=?", id); err != nil {
			return nil, err
		}
	}
	return messages, tx.Commit()
}

func (c *community) relaySubmit(w http.ResponseWriter, r *http.Request) {
	destination := c.authorizedRelay(w, r)
	if destination == "" {
		return
	}
	var body struct {
		Player string `json:"player"`
		Text   string `json:"text"`
	}
	if !readObject(w, r, &body, "player", "text") {
		return
	}
	text := chatText(body.Text)
	key := r.Header.Get("Idempotency-Key")
	if text == "" || !playerPattern.MatchString(body.Player) || !bridgeapi.KeyPattern.MatchString(key) {
		bridgeapi.Failure(w, 400, "invalid_request", "Invalid chat message")
		return
	}
	submission, err := c.submitChat(destination, key, "[Minecraft] "+body.Player+"："+text)
	switch {
	case errors.Is(err, bridge.ErrConflict):
		bridgeapi.Failure(w, 409, "botbridge_idempotency_conflict", "Idempotency key already used")
	case errors.Is(err, bridge.ErrCapacity):
		w.Header().Set("Retry-After", "60")
		bridgeapi.Failure(w, 429, "botbridge_capacity_reached", "Group message limit reached")
	case err != nil:
		fail(w, err)
	default:
		status := 200
		if submission.Created {
			status = 202
		}
		bridgeapi.Success(w, status, submission.MessageStatus)
	}
}

func (c *community) submitChat(destination, key, text string) (bridge.Submission, error) {
	c.submitMu.Lock()
	defer c.submitMu.Unlock()
	now := time.Now()
	service := "chat:" + destination
	var previous, pending, sent int
	err := c.db.QueryRow(`SELECT
		(SELECT count(*) FROM work WHERE kind='active' AND service=? AND request_key=?),
		(SELECT count(*) FROM work WHERE kind='active' AND service=? AND status IN ('queued','sending') AND expires>?),
		(SELECT count(*) FROM active_attempt WHERE destination=? AND at>?)`,
		service, key, service, now.UnixMilli(), destination, now.Add(-time.Minute).UnixMilli()).Scan(&previous, &pending, &sent)
	if err != nil {
		return bridge.Submission{}, err
	}
	if previous == 0 && (pending >= 2 || sent >= 2) {
		return bridge.Submission{}, bridge.ErrCapacity
	}
	return c.submit(service, destination, key, text, chatLifetime)
}

func (c *community) onlineStatus(destination, player string, now time.Time) error {
	c.onlineMu.Lock()
	defer c.onlineMu.Unlock()
	state := c.online[destination]
	if now.Sub(state.at) > 5*time.Second {
		return errRelayOffline
	}
	if player != "" && !state.players[strings.ToLower(player)] {
		return errPlayerOffline
	}
	return nil
}

func (c *community) enqueueChat(tx *sql.Tx, destination, sender, target, text string) error {
	now := time.Now()
	if err := c.onlineStatus(destination, target, now); err != nil {
		return err
	}
	var pending int
	if err := tx.QueryRow("SELECT count(*) FROM chat_inbox WHERE destination=? AND expires>?", destination, now.UnixMilli()).Scan(&pending); err != nil {
		return err
	}
	if pending >= 16 {
		return errRelayBusy
	}
	_, err := tx.Exec("INSERT INTO chat_inbox VALUES (?,?,?,nullif(?,''),?,?)", uuid.NewString(),
		destination, sender, target, text, now.Add(chatLifetime).UnixMilli())
	return err
}

func (c *community) chatCommand(destination, sender string, bound binding, command, args, locale string) (string, error) {
	tx, err := c.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if command == "shout" {
		if text := chatText(args); text != "" {
			err = c.enqueueChat(tx, destination, bound.name, "", text)
		} else {
			return localized(locale, "shoutUsage"), nil
		}
	} else {
		if !playerPattern.MatchString(args) {
			return localized(locale, "whisperUsage"), nil
		}
		err = c.onlineStatus(destination, args, time.Now())
	}
	switch {
	case errors.Is(err, errRelayOffline):
		return localized(locale, "chatOffline"), nil
	case errors.Is(err, errPlayerOffline):
		return localized(locale, "playerOffline"), nil
	case errors.Is(err, errRelayBusy):
		return localized(locale, "chatBusy"), nil
	case err != nil:
		return "", err
	}
	if command == "shout" {
		return localized(locale, "shoutQueued"), tx.Commit()
	}
	ticket := randomCode(24)
	_, err = tx.Exec(`INSERT INTO chat_whisper_ticket VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(instance,sender) DO UPDATE SET id=excluded.id,uid=excluded.uid,
		destination=excluded.destination,target=excluded.target,expires=excluded.expires`,
		bridgeapi.Fingerprint(ticket), c.instance, sender, bound.uid, destination, args,
		time.Now().Add(5*time.Minute).UnixMilli())
	if err != nil {
		return "", err
	}
	page, _ := c.panelLinks()
	return with(locale, "whisperLink", "link", page+"whisper."+ticket), tx.Commit()
}

func (c *community) readWhisper(db query, id string) (whisperTicket, error) {
	var ticket whisperTicket
	err := db.QueryRow("SELECT sender,uid,destination,target FROM chat_whisper_ticket WHERE id=? AND instance=? AND expires>?",
		id, c.instance, time.Now().UnixMilli()).Scan(&ticket.sender, &ticket.uid, &ticket.destination, &ticket.target)
	return ticket, err
}

func (c *community) sendWhisper(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var body struct {
		Ticket string `json:"ticket"`
		Text   string `json:"text"`
	}
	if !readObject(w, r, &body, "ticket", "text") {
		return
	}
	text := chatText(body.Text)
	if !ticketPattern.MatchString(body.Ticket) || text == "" {
		bridgeapi.Failure(w, 400, "invalid_request", "Invalid whisper")
		return
	}
	id := bridgeapi.Fingerprint(body.Ticket)
	if _, err := c.readWhisper(c.db, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			bridgeapi.Failure(w, 404, "botbridge_whisper_expired", "Whisper link expired")
		} else {
			fail(w, err)
		}
		return
	}
	user, err := c.accounts.armorialUser(r)
	if err != nil {
		accountFailure(w, err)
		return
	}
	switch err := c.useWhisper(id, user.UID, text); {
	case errors.Is(err, sql.ErrNoRows):
		bridgeapi.Failure(w, 404, "botbridge_whisper_expired", "Whisper link expired")
	case errors.Is(err, errWhisperDenied):
		bridgeapi.Failure(w, 403, "insufficient_auth_level", "Use the Armorial account linked to the requesting account")
	case errors.Is(err, errPlayerOffline):
		bridgeapi.Failure(w, 409, "botbridge_player_offline", "Player is offline")
	case errors.Is(err, errRelayOffline):
		bridgeapi.Failure(w, 503, "botbridge_unavailable", "Minecraft relay is offline")
	case errors.Is(err, errRelayBusy):
		w.Header().Set("Retry-After", "2")
		bridgeapi.Failure(w, 429, "botbridge_capacity_reached", "Minecraft relay queue is full")
	case err != nil:
		fail(w, err)
	default:
		bridgeapi.Success(w, 202, map[string]string{"status": "queued"})
	}
}

func (c *community) useWhisper(id string, uid int64, text string) error {
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ticket, err := c.readWhisper(tx, id)
	if err != nil {
		return err
	}
	if c.routes[ticket.destination] == "" {
		return sql.ErrNoRows
	}
	bound, err := c.getBinding(tx, ticket.sender)
	if err != nil {
		return err
	}
	if ticket.uid != uid || bound.uid != uid {
		return errWhisperDenied
	}
	if err := c.enqueueChat(tx, ticket.destination, bound.name, ticket.target, text); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM chat_whisper_ticket WHERE id=?", id); err != nil {
		return err
	}
	return tx.Commit()
}
