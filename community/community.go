package community

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

const schema = `
CREATE TABLE IF NOT EXISTS community_command (id TEXT PRIMARY KEY, sender TEXT NOT NULL, at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS community_command_sender ON community_command (sender,at);
CREATE TABLE IF NOT EXISTS skin_preview (id TEXT PRIMARY KEY, gif BLOB NOT NULL, expires INTEGER NOT NULL);`

var commandPattern = regexp.MustCompile(`^(?:(?:vicar|bb)(?:[ \t]+|$))?(?:([^ \t]+)(?:[ \t]+(.+))?)?$`)
var aliases = map[string]string{
	"帮助": "help", "菜单": "help", "绑定": "bind", "同步": "skin", "确认": "confirm",
	"解绑": "unlink", "皮肤": "skin", "喊话": "shout", "私聊": "whisper",
	"help": "help", "menu": "help", "bind": "bind", "sync": "skin", "confirm": "confirm",
	"unlink": "unlink", "skin": "skin", "shout": "shout", "whisper": "whisper",
}

type community struct {
	db         *sql.DB
	adapter    bridge.Adapter
	instance   string
	groups     map[string]bridge.Group
	routes     map[string]string
	accounts   *accountClient
	skins      *skinClient
	submit     func(string, string, string, string, time.Duration) (bridge.Submission, error)
	statuses   func(context.Context, bridge.Event, string, string) []string
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	mu         sync.Mutex
	processing map[string]bool
	onlineMu   sync.Mutex
	online     map[string]relayState
	submitMu   sync.Mutex
}

func open(deps bridge.Dependencies, accounts *AccountsConfig, routes map[string]string) (*community, error) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &community{
		db: deps.DB, adapter: deps.Adapter, instance: deps.Adapter.Instance(), groups: deps.Groups,
		routes: routes, submit: deps.Submit, statuses: deps.Statuses,
		ctx: ctx, cancel: cancel, processing: make(map[string]bool), online: make(map[string]relayState),
	}
	for _, ddl := range []string{schema, accountSchema, chatSchema} {
		if _, err := c.db.Exec(ddl); err != nil {
			cancel()
			return nil, err
		}
	}
	if accounts != nil {
		c.accounts = &accountClient{config: accounts, client: bridgeapi.Client(4 * time.Second), identities: make(map[int64]identityCache)}
		skins, err := newSkinClient(accounts)
		if err != nil {
			cancel()
			return nil, err
		}
		c.skins = skins
		deps.Mux.HandleFunc("POST /v1/bindings/claim", c.claim)
		deps.Mux.HandleFunc("DELETE /v1/bindings/me", c.unlink)
		deps.Mux.HandleFunc("GET /v1/skin-previews/{preview}", c.previewHTTP)
	}
	if len(routes) > 0 {
		deps.Mux.HandleFunc("POST /v1/chat/{destination}/deliveries", c.poll)
		deps.Mux.HandleFunc("POST /v1/chat/{destination}/messages", c.relaySubmit)
		deps.Mux.HandleFunc("POST /v1/chat/whispers", c.sendWhisper)
	}
	return c, nil
}

func fail(w http.ResponseWriter, err error) {
	slog.Error("Community handler failed", "error", err)
	bridgeapi.Failure(w, 503, "botbridge_unavailable", "Service unavailable")
}

func accountFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, errUnauthorized) {
		bridgeapi.Failure(w, 401, "invalid_credentials", "Sign in to Armorial")
		return
	}
	fail(w, err)
}

func readObject(w http.ResponseWriter, r *http.Request, dest any, fields ...string) bool {
	var body json.RawMessage
	var object map[string]json.RawMessage
	err := bridgeapi.Decode(r.Body, 8192, &body)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		bridgeapi.Failure(w, 413, "invalid_request", "Request body is too large")
		return false
	}
	valid := err == nil && json.Unmarshal(body, &object) == nil && object != nil
	if valid {
		for _, key := range fields {
			name, optional := strings.CutSuffix(key, "?")
			data := object[name]
			if (!optional && data == nil) || string(data) == "null" {
				valid = false
				break
			}
			delete(object, name)
		}
	}
	if !valid || len(object) != 0 || json.Unmarshal(body, dest) != nil {
		bridgeapi.Failure(w, 400, "invalid_request", "Invalid request")
		return false
	}
	return true
}

func (c *community) Locale(ctx context.Context, sender, fallback string) string {
	if c.accounts == nil || c.accounts.config.ProfileLookup == nil || sender == "" || len(sender) > 128 {
		return fallback
	}
	bound, err := c.getBinding(c.db, sender)
	if err != nil || bound.uid == 0 {
		return fallback
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	user, err := c.accounts.identity(ctx, bound.uid)
	if err == nil && bridgeapi.SupportedLocale(user.Locale) {
		return user.Locale
	}
	return fallback
}

func (c *community) CanDeliver(service, destination string) bool {
	return service == "chat:"+destination && c.routes[destination] != ""
}

func parseCommand(text string, mentioned bool) (string, string) {
	var command, args string
	if mentioned && codePattern.MatchString(text) {
		command, args = "confirm", text
	} else if match := commandPattern.FindStringSubmatch(text); match != nil {
		command, args = aliases[match[1]], strings.TrimSpace(match[2])
		if match[1] == "" {
			command = "help"
		}
	}
	return command, args
}

// IsCommand reports whether the community command parser recognizes the text.
func IsCommand(text string, mentioned bool) bool {
	command, _ := parseCommand(text, mentioned)
	return command != ""
}

func (c *community) Admit(event bridge.Event, destination, text string) bool {
	command, args := parseCommand(text, event.Mentioned)
	if command == "" {
		return false
	}
	if event.Sender == "" || len(event.Sender) > 128 || len(event.Content) > 1024 {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.processing) >= 8 || c.processing[event.Sender] {
		return true
	}
	senderKey := key(c.instance, event.Sender)
	id := key(c.instance, event.Group, event.ID)
	now := time.Now()
	changed, err := c.db.Exec(`INSERT OR IGNORE INTO community_command
		SELECT ?,?,? WHERE (SELECT count(*) FROM community_command WHERE sender=? AND at>?)<4`,
		id, senderKey, now.UnixMilli(), senderKey, now.Add(-15*time.Second).UnixMilli())
	if err != nil {
		slog.Error("Could not admit community command", "error", err)
		return true
	}
	n, _ := changed.RowsAffected()
	if n == 0 {
		return true
	}
	c.processing[event.Sender] = true
	c.wg.Go(func() {
		defer func() {
			c.mu.Lock()
			delete(c.processing, event.Sender)
			c.mu.Unlock()
		}()
		locale := c.Locale(c.ctx, event.Sender, c.groups[destination].Locale)
		if err := c.execute(event, destination, command, args, locale); err != nil && c.ctx.Err() == nil {
			slog.Warn("Community command failed", "command", command, "error", err)
			c.adapter.Send(c.ctx, event.Group, localized(locale, "commandFailed"), event.ID)
		}
	})
	return true
}

func key(parts ...string) string {
	var jsonBody strings.Builder
	encoder := json.NewEncoder(&jsonBody)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(parts)
	return bridgeapi.Fingerprint(strings.TrimSuffix(jsonBody.String(), "\n"))
}

func (c *community) message(locale, key string) string {
	return strings.ReplaceAll(localized(locale, key), "QQ", c.platform())
}

func (c *community) platform() string {
	switch c.adapter.Name() {
	case "telegram":
		return "Telegram"
	case "discord":
		return "Discord"
	default:
		return "QQ"
	}
}

func (c *community) panelLinks() (page, api string) {
	base := c.accounts.config.PanelURL
	if platform := c.adapter.Name(); platform == "telegram" || platform == "discord" {
		return base + "#" + platform + ".", base + "/" + platform
	}
	return base + "#", base
}

func (c *community) execute(event bridge.Event, destination, command, args, locale string) error {
	bound, err := c.getBinding(c.db, event.Sender)
	if err != nil {
		return err
	}
	send := func(text string) {
		c.adapter.Send(c.ctx, event.Group, text, event.ID)
	}
	switch command {
	case "help":
		return c.sendMenu(event, destination, locale, bound.uid != 0)
	case "shout", "whisper":
		switch {
		case c.routes[destination] == "":
			send(localized(locale, "chatDisabled"))
		case bound.uid == 0:
			send(localized(locale, "bindFirst"))
		default:
			text, err := c.chatCommand(destination, event.Sender, bound, command, args, locale)
			if err != nil {
				return err
			}
			send(text)
		}
		return nil
	}
	if c.accounts == nil {
		send(localized(locale, "bindingDisabled"))
		return nil
	}
	switch {
	case command == "bind" && args == "":
		text, err := c.start(event.Sender, destination, locale)
		if err != nil {
			return err
		}
		send(text)
	case command == "confirm":
		if !codePattern.MatchString(args) && !legacyCodePattern.MatchString(args) {
			send(localized(locale, "confirmUsage"))
			return nil
		}
		message, err := c.confirm(event.Sender, destination, args)
		if err != nil {
			return err
		}
		if bound.uid == 0 {
			locale = c.Locale(c.ctx, event.Sender, locale)
		}
		send(c.message(locale, message))
	case command == "unlink" && args == "":
		if _, err := c.remove(event.Sender, 0); err != nil {
			return err
		}
		send(c.message(locale, "unlinked"))
	case command == "skin" && args == "":
		if bound.uid == 0 {
			send(localized(locale, "bindFirst"))
			return nil
		}
		profile, err := c.accounts.currentProfile(c.ctx, bound)
		if err != nil {
			send(localized(locale, "defaultProfileFailed"))
			return nil
		}
		if profile == "" {
			send(localized(locale, "noDefaultProfile"))
			return nil
		}
		return c.sendPreview(event, locale, profile)
	default:
		send(localized(locale, "helpUsage"))
	}
	return nil
}

var markdownEscape = strings.NewReplacer(
	"\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "{", "\\{", "}", "\\}", "[", "\\[", "]", "\\]", "(", "\\(", ")", "\\)",
	"#", "\\#", "+", "\\+", ".", "\\.", "!", "\\!", "|", "\\|", "<", "\\<", ">", "\\>", "~", "\\~", "&", "\\&", "-", "\\-",
)

func (c *community) sendMenu(event bridge.Event, destination, locale string, bound bool) error {
	var buttons []bridge.Button
	var usages, hints []string
	add := func(id, label, chinese, argument string, enter bool) {
		command := chinese
		if locale == "en" {
			command = id
		}
		usage := "/vicar " + command
		if argument != "" {
			usage += " " + localized(locale, argument)
		}
		hint := with(locale, "manualCommand", "command", command)
		if argument != "" {
			command += " "
		}
		buttons = append(buttons, bridge.Button{ID: id, Label: localized(locale, label), Command: command, Enter: enter, Hint: hint})
		usages = append(usages, localized(locale, label)+"　"+usage)
	}
	chat := c.routes[destination] != ""
	if c.accounts != nil {
		pending, err := c.pending(c.db, event.Sender, destination)
		if err != nil {
			return err
		}
		if !bound {
			if pending != "" {
				add("confirm", "confirmLabel", "确认", "codeArgument", false)
				hints = append(hints, localized(locale, "pendingHint"))
			} else {
				add("bind", "bindLabel", "绑定", "", true)
			}
		}
		add("skin", "skinLabel", "皮肤", "", true)
		if chat {
			add("shout", "shoutLabel", "喊话", "textArgument", false)
			add("whisper", "whisperLabel", "私聊", "playerArgument", false)
		}
		panelURL, _ := c.panelLinks()
		panelURL = strings.TrimSuffix(panelURL, "#")
		buttons = append(buttons, bridge.Button{ID: "armorial", Label: localized(locale, "webPanel"), URL: panelURL, Hint: panelURL})
		usages = append(usages, localized(locale, "webPanel")+"　"+panelURL)
		if !bound {
			key := "boundSkinHint"
			if chat {
				key = "boundChatHint"
			}
			hints = append(hints, localized(locale, key))
		}
		if chat {
			hints = append(hints, localized(locale, "chatHint"), strings.ReplaceAll(localized(locale, "relayHint"), "/vicar qq", "/vicar "+c.adapter.Name()))
		}
	}
	statuses := c.statuses(c.ctx, event, destination, locale)
	title := localized(locale, "panelTitle")
	if sender, ok := c.adapter.(bridge.PanelSender); ok && len(buttons) != 0 {
		var panel bridge.Panel
		for i := 0; i < len(buttons); i += 3 {
			panel.Rows = append(panel.Rows, buttons[i:min(i+3, len(buttons))])
		}
		md := []string{"**" + title + "**"}
		for _, status := range statuses {
			md = append(md, markdownEscape.Replace(status))
		}
		md = append(md, localized(locale, "chooseButton"))
		panel.Markdown = strings.Join(append(md, hints...), "\n\n")
		if delivery := sender.SendPanel(c.ctx, event.Group, panel, event.ID); delivery.Status != "failed" {
			return nil
		}
	}
	text := append([]string{title}, statuses...)
	text = append(text, usages...)
	c.adapter.Send(c.ctx, event.Group, strings.Join(append(text, hints...), "\n"), event.ID)
	return nil
}

func (c *community) Cleanup(now time.Time) error {
	if c.accounts != nil {
		c.accounts.mu.Lock()
		for uid, cached := range c.accounts.identities {
			if !now.Before(cached.expiry) {
				delete(c.accounts.identities, uid)
			}
		}
		c.accounts.mu.Unlock()
	}
	for _, row := range []struct {
		table, column string
		at            time.Time
	}{
		{"community_command", "at", now.Add(-24 * time.Hour)},
		{"skin_preview", "expires", now}, {"qq_binding_request", "expires", now},
		{"chat_inbox", "expires", now}, {"chat_whisper_ticket", "expires", now},
	} {
		if _, err := c.db.Exec("DELETE FROM "+row.table+" WHERE "+row.column+"<=?", row.at.UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

func (c *community) Close() {
	c.cancel()
	c.wg.Wait()
	if c.skins != nil {
		c.skins.close()
	}
}
