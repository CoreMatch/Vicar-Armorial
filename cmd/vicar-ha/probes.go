package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"github.com/CoreMatch/Vicar/bridgeapi"
	"github.com/CoreMatch/Vicar/monitor"
)

type responseBody struct {
	Status  string          `json:"status"`
	Error   string          `json:"error"`
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
}

type validation func(responseBody) bool

type probe struct {
	path     string
	status   int
	validate validation
}

var smoke = map[string]probe{
	"profile": {"/sessionserver/session/minecraft/profile/00000000-0000-0000-0000-000000000000", 404,
		func(body responseBody) bool { return body.Error == "ProfileNotFoundException" }},
	"join": {"/sessionserver/session/minecraft/hasJoined?username=ha_smoke_probe_zz9999&server=ha-smoke", 204, nil},
	"skins": {"/texture/listpreview", 200, func(body responseBody) bool {
		if !body.Success {
			return false
		}
		var items []json.RawMessage
		if json.Unmarshal(body.Data, &items) == nil && items != nil {
			return true
		}
		var page struct {
			Items []json.RawMessage `json:"items"`
		}
		return json.Unmarshal(body.Data, &page) == nil && page.Items != nil
	}},
	"compat": {"/ha_smoke_probe_zz9999.json", 404,
		func(body responseBody) bool { return body.Error == "user not found" }},
}

func checks(targets map[string]string) []monitor.Check {
	client := bridgeapi.Client(3500 * time.Millisecond)
	var checks []monitor.Check
	for _, name := range capabilities {
		bare := name == "join" || name == "compat"
		health := probe{"/health", 200, func(body responseBody) bool {
			if bare {
				return body.Status == "ok"
			}
			var data responseBody
			return body.Success && json.Unmarshal(body.Data, &data) == nil && data.Status == "ok"
		}}
		checks = append(checks, check(client, name+".health", targets[name], 30*time.Second, health))
		if other, ok := smoke[name]; ok {
			checks = append(checks, check(client, name+".smoke", targets[name], time.Minute, other))
		}
	}
	return checks
}

func check(client *http.Client, id, base string, interval time.Duration, p probe) monitor.Check {
	return monitor.Check{ID: id, Interval: interval, Probe: func(ctx context.Context) monitor.Result {
		target, err := url.Parse(base)
		if err != nil {
			return monitor.Result{}
		}
		endpoint, err := target.Parse(p.path)
		if err != nil {
			return monitor.Result{}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
		if err != nil {
			return monitor.Result{}
		}
		res, err := client.Do(req)
		if err != nil {
			return monitor.Result{}
		}
		defer res.Body.Close()
		if res.StatusCode != p.status {
			return monitor.Result{}
		}
		if p.validate == nil {
			return monitor.Result{OK: true}
		}
		var body responseBody
		return monitor.Result{OK: bridgeapi.Decode(res.Body, 512_000, &body) == nil && p.validate(body)}
	}}
}
