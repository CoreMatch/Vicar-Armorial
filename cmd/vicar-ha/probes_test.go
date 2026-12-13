package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoreMatch/Vicar/monitor"
)

func TestFixedHAProbeContracts(t *testing.T) {
	const envelopeHealth = `{"success":true,"data":{"status":"ok"}}`
	const bareHealth = `{"status":"ok"}`
	for _, tc := range []struct {
		id, path, body, rejectedBody string
		code, rejectedCode           int
		interval                     time.Duration
	}{
		{"armorial.health", "/health", envelopeHealth, bareHealth, 200, 200, 30 * time.Second},
		{"profile.health", "/health", envelopeHealth, bareHealth, 200, 200, 30 * time.Second},
		{"join.health", "/health", bareHealth, envelopeHealth, 200, 200, 30 * time.Second},
		{"skins.health", "/health", envelopeHealth, bareHealth, 200, 200, 30 * time.Second},
		{"compat.health", "/health", bareHealth, envelopeHealth, 200, 200, 30 * time.Second},
		{"profile.smoke", "/sessionserver/session/minecraft/profile/00000000-0000-0000-0000-000000000000",
			`{"error":"ProfileNotFoundException"}`, `{"error":"UpstreamUnavailable"}`, 404, 404, time.Minute},
		{"join.smoke", "/sessionserver/session/minecraft/hasJoined?username=ha_smoke_probe_zz9999&server=ha-smoke",
			"", `{"id":"fixture"}`, 204, 200, time.Minute},
		{"skins.smoke", "/texture/listpreview", `{"success":true,"data":[]}`,
			`{"success":true,"data":null}`, 200, 200, time.Minute},
		{"skins.smoke", "/texture/listpreview", `{"success":true,"data":{"items":[]}}`,
			`{"success":false,"data":{"items":[]}}`, 200, 200, time.Minute},
		{"compat.smoke", "/ha_smoke_probe_zz9999.json", `{"error":"user not found"}`,
			`{"error":"upstream unavailable"}`, 404, 404, time.Minute},
	} {
		t.Run(tc.id, func(t *testing.T) {
			var reject atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != tc.path ||
					r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Errorf("unexpected probe request: %s %s", r.Method, r.URL.RequestURI())
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				code, body := tc.code, tc.body
				if reject.Load() {
					code, body = tc.rejectedCode, tc.rejectedBody
				}
				w.WriteHeader(code)
				if body != "" {
					_, _ = io.WriteString(w, body)
				}
			}))
			defer server.Close()
			targets := make(map[string]string, len(capabilities))
			for _, capability := range capabilities {
				targets[capability] = server.URL
			}
			plan := checks(targets)
			i := slices.IndexFunc(plan, func(c monitor.Check) bool { return c.ID == tc.id })
			if i < 0 || plan[i].Interval != tc.interval {
				t.Fatalf("missing check or wrong sampling interval: %s", tc.id)
			}
			if !plan[i].Probe(t.Context()).OK {
				t.Fatal("documented response was rejected")
			}
			reject.Store(true)
			if plan[i].Probe(t.Context()).OK {
				t.Fatal("incompatible response was accepted")
			}
		})
	}
}
