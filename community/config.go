package community

import (
	"errors"
	"net/url"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

type Config struct {
	Accounts *AccountsConfig `json:"accounts"`
	Groups   map[string]struct {
		Chat *struct {
			Enabled  *bool  `json:"enabled"`
			TokenEnv string `json:"tokenEnv"`
		} `json:"chat"`
	} `json:"groups"`
}

type AccountsConfig struct {
	PanelURL      string `json:"panelURL"`
	ArmorialURL   string `json:"armorialURL"`
	YggdrasilURL  string `json:"yggdrasilURL"`
	RedisURLEnv   string `json:"redisURLEnv"`
	ProfileLookup *struct {
		ClientIDEnv     string `json:"clientIdEnv"`
		ClientSecretEnv string `json:"clientSecretEnv"`
	} `json:"profileLookup"`
	clientID     string
	clientSecret string
	redisURL     string
}

func (c Config) Register(core bridge.Config) (bridge.FeatureRegistrar, error) {
	used := make(map[string]bool)
	for _, peer := range core.Services {
		for _, env := range []string{peer.CommandTokenEnv, peer.ProducerTokenEnv} {
			token, err := bridgeapi.Token(env)
			if err != nil {
				return nil, err
			}
			used[token] = true
		}
	}
	if c.Accounts != nil {
		if err := c.Accounts.validate(); err != nil {
			return nil, err
		}
	}
	routes := make(map[string]string)
	for group, settings := range c.Groups {
		if settings.Chat == nil {
			continue
		}
		if settings.Chat.Enabled == nil {
			return nil, errors.New("expected an explicit chat enabled flag")
		}
		if !*settings.Chat.Enabled {
			continue
		}
		if c.Accounts == nil {
			return nil, errors.New("chat relay needs Armorial account binding")
		}
		token, err := bridgeapi.Token(settings.Chat.TokenEnv)
		if err != nil {
			return nil, err
		}
		if used[token] {
			return nil, errors.New("configure independent directional credentials")
		}
		used[token] = true
		routes[group] = token
	}
	return func(deps bridge.Dependencies) (bridge.Feature, error) {
		return open(deps, c.Accounts, routes)
	}, nil
}

func (c *AccountsConfig) validate() error {
	for _, value := range []*string{&c.PanelURL, &c.ArmorialURL, &c.YggdrasilURL} {
		formatted, err := bridgeapi.ServiceURL(*value, false)
		if err != nil {
			return err
		}
		*value = formatted
	}
	panel, _ := url.Parse(c.PanelURL)
	if panel.Path != "/vicar" && panel.Path != "/botbridge" {
		return errors.New("set the Armorial panel URL to /vicar")
	}
	var err error
	if c.ProfileLookup != nil {
		if c.clientID, err = bridgeapi.Env(c.ProfileLookup.ClientIDEnv); err != nil {
			return err
		}
		if c.clientSecret, err = bridgeapi.Env(c.ProfileLookup.ClientSecretEnv); err != nil {
			return err
		}
	}
	if c.RedisURLEnv != "" {
		if c.redisURL, err = bridgeapi.Env(c.RedisURLEnv); err != nil {
			return err
		}
	}
	return nil
}
