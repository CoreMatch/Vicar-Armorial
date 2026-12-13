package bot

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode"
)

const portalDisplayNameLimit = 32

var portalInvalidName = portalHint{
	zh: "请提供 1 到 32 个字符的称呼，也可以发送「清除称呼」。",
	en: "Use a name of 1–32 characters, or send “clear name”.",
}
var portalNameSet = portalHint{zh: "已更新你在本群话题中的称呼。", en: "Your name for this group's conversations was updated."}
var portalNameCleared = portalHint{zh: "已清除你在本群设置的称呼。", en: "Your preferred name for this group was cleared."}

func portalNameChange(question string) (string, bool) {
	if question == "清除称呼" || strings.EqualFold(question, "clear name") {
		return "", true
	}
	if question == "称呼" || strings.EqualFold(question, "call me") {
		return " ", true
	}
	for _, prefix := range []string{"称呼 ", "call me "} {
		if strings.HasPrefix(strings.ToLower(question), prefix) {
			return strings.TrimSpace(question[len(prefix):]), true
		}
	}
	return "", false
}

func portalDisplayName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if len([]rune(name)) > portalDisplayNameLimit ||
		strings.ContainsFunc(name, func(r rune) bool {
			return unicode.IsControl(r) || unicode.In(r, unicode.Cf) || strings.ContainsRune("[]<>", r)
		}) {
		return ""
	}
	return name
}

func (p *portalChat) characterName(eventSender string) string {
	namer, ok := p.Feature.(interface {
		PortalCharacterName(context.Context, string) string
	})
	if !ok || eventSender == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(p.ctx, time.Second)
	defer cancel()
	return portalDisplayName(namer.PortalCharacterName(ctx, eventSender))
}

func (p *portalChat) speaker(ctx context.Context, group, sender, fallback string) (string, error) {
	if sender == "" {
		return "", nil
	}
	if _, err := p.db.ExecContext(ctx, "INSERT OR IGNORE INTO portal_group_member (group_id,sender,label) VALUES (?,?,?)",
		p.topics.groupKey(group), sender, rand.Text()[:12]); err != nil {
		return "", err
	}
	var name, label string
	err := p.db.QueryRowContext(ctx, "SELECT name,label FROM portal_group_member WHERE group_id=? AND sender=?",
		p.topics.groupKey(group), sender).Scan(&name, &label)
	if err != nil {
		return "", err
	}
	if name == "" {
		name = fallback
	}
	if name == "" {
		return "Member " + label, nil
	}
	return name + " (" + label + ")", nil
}

func (p *portalChat) setSpeaker(group, sender, name string) error {
	result, err := p.db.ExecContext(p.ctx, "UPDATE portal_group_member SET name=? WHERE group_id=? AND sender=?",
		name, p.topics.groupKey(group), sender)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return errors.New("Portal Chat speaker is not registered")
	}
	return err
}

func (p *portalChat) hasPreferredName(group, sender string) bool {
	var name string
	err := p.db.QueryRowContext(p.ctx, "SELECT name FROM portal_group_member WHERE group_id=? AND sender=?",
		p.topics.groupKey(group), sender).Scan(&name)
	return !errors.Is(err, sql.ErrNoRows) && name != ""
}
