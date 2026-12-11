package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/CoreMatch/Vicar/bridgeapi"
	"github.com/CoreMatch/Vicar/monitor"
)

var capabilities = []string{"armorial", "profile", "join", "skins", "compat"}

func run(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: vicar-ha <config.json>")
	}
	var config monitor.Config
	var file struct {
		Targets map[string]string `json:"targets"`
	}
	if err := monitor.LoadConfig(args[0], &config, &file); err != nil {
		return err
	}
	for _, name := range capabilities {
		base, err := bridgeapi.ServiceURL(file.Targets[name], true)
		if err != nil {
			return fmt.Errorf("%s target: %w", name, err)
		}
		file.Targets[name] = base
	}
	return monitor.Serve(ctx, config, monitor.Profile{
		Command: "ha.status", Capabilities: capabilities,
		Checks: checks(file.Targets), GroupWindow: time.Minute,
		Reply: reply, Notice: notice,
	})
}

var labels = map[string][2]string{
	"armorial":    {"Armorial 进程", "Armorial process"},
	"profile":     {"游戏档案查询", "Game profile lookup"},
	"join":        {"进服查询", "Join lookup"},
	"skins":       {"皮肤库", "Skin library"},
	"compat":      {"皮肤兼容接口", "Skin compatibility API"},
	"available":   {"正常", " is operational"},
	"degraded":    {"异常", " is degraded"},
	"unavailable": {"不可用", " is unavailable"},
	"unknown":     {"状态未确认", " status is unconfirmed"},
	"recovered":   {"已恢复", " has recovered"},
	"unverified":  {"Armorial 签发未验证", "Armorial token issuance unverified"},
	"first":       {"等待首次探测", "Waiting for the first check"},
	"last":        {"最近探测 ", "Last checked at "},
	"change":      {"HA 状态变化：", "HA status changed: "},
	"delimiter":   {"、", ", "},
}

func label(locale, term string) string {
	if locale == "en" {
		return labels[term][1]
	}
	return labels[term][0]
}

func reply(locale string, snapshot monitor.Snapshot) string {
	parts := []string{label(locale, "unverified")}
	for _, status := range snapshot.Statuses {
		parts = append(parts, label(locale, status.ID)+label(locale, status.State))
	}
	observed := label(locale, "first")
	if !snapshot.Latest.IsZero() {
		observed = label(locale, "last") + monitor.Clock(snapshot.Latest)
	}
	return strings.Join(append(parts, observed), " · ")
}

func notice(locale string, changes []monitor.Change, now time.Time) string {
	parts := make([]string, 0, len(changes))
	for _, change := range changes {
		state := change.State
		if state == "available" {
			state = "recovered"
		}
		parts = append(parts, label(locale, change.ID)+label(locale, state))
	}
	return label(locale, "change") + strings.Join(parts, label(locale, "delimiter")) + " · " + monitor.Clock(now)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		slog.Error("HA integration stopped", "error", err)
		os.Exit(1)
	}
}
