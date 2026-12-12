// Package bot composes the shared community and Portal Chat features.
package bot

import (
	"context"
	"errors"
	"strings"

	"github.com/CoreMatch/Vicar-Armorial/community"
	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

type Config struct {
	community.Config
	PortalChat struct {
		URL          string   `json:"url"`
		Destinations []string `json:"destinations"`
	} `json:"portalChat"`
}

func Serve(ctx context.Context, config bridge.Config, extensions Config, adapter bridge.Adapter) error {
	register, err := extensions.Config.Register(config)
	if err != nil {
		return err
	}
	if len(extensions.PortalChat.Destinations) > 0 {
		endpoint, err := bridgeapi.ServiceURL(extensions.PortalChat.URL, false)
		if err != nil {
			return errors.New("invalid Portal Chat URL")
		}
		portalRoutes := make(map[string]string)
		for _, destination := range extensions.PortalChat.Destinations {
			if _, ok := config.Groups[destination]; !ok {
				return errors.New("unknown Portal Chat destination " + destination)
			}
			portalRoutes[destination] = endpoint
		}
		register = withPortalChat(register, portalRoutes)
	}
	return bridge.Serve(ctx, config, adapter, register)
}

// Menu exposes only zero-argument actions as callbacks.
func Menu(panel bridge.Panel) (string, [][]bridge.Button) {
	text := panel.Markdown
	var rows [][]bridge.Button
	for _, row := range panel.Rows {
		var actions []bridge.Button
		for _, button := range row {
			if button.URL != "" || button.Enter {
				actions = append(actions, button)
			} else {
				text += "\n" + button.Label + "　/vicar " + strings.TrimSpace(button.Command) + " …"
			}
		}
		if len(actions) > 0 {
			rows = append(rows, actions)
		}
	}
	return text, rows
}

func Action(id string) string {
	switch id {
	case "vicar:bind", "vicar:skin":
		return "/vicar " + strings.TrimPrefix(id, "vicar:")
	}
	return ""
}
