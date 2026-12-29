package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const testUuid = "5cddfd26-fc86-4981-b52e-c42bb10bfdef"

func testConfig() StatsConfig {
	return StatsConfig{
		MetricsPlayers:  true,
		MaxPlayerSeries: 2,
		MaxServers:      2,
		IdleTimeout:     time.Hour,
		MaxSessions:     100,
		SessionTtl:      24 * time.Hour,
	}
}

func send(t *testing.T, stats *Stats, event, status, server, player string, port int, at time.Duration) {
	t.Helper()
	body := fmt.Sprintf(`{"event":%q,"status":%q,"server":%q,"timestamp":%q,"client":{"host":"10.0.0.1","port":%d},"player":{"name":%q,"uuid":%q}}`,
		event, status, server, start.Add(at).Format(time.RFC3339), port, player, testUuid)
	response := httptest.NewRecorder()
	webhookHandler(stats, "").ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body)))
	require.Equal(t, http.StatusNoContent, response.Code)
}

// gather returns values keyed by name and label values, which are ordered by label name
func gather(t *testing.T, stats *Stats) map[string]float64 {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	require.NoError(t, registry.Register(stats))
	families, err := registry.Gather()
	require.NoError(t, err)

	values := make(map[string]float64)
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			key := strings.TrimPrefix(family.GetName(), "mc_router_stats_")
			for _, label := range metric.GetLabel() {
				key += " " + label.GetValue()
			}
			values[key] = metric.GetCounter().GetValue() + metric.GetGauge().GetValue()
		}
	}
	return values
}

func TestSessions(t *testing.T) {
	tests := []struct {
		name   string
		events []string
	}{
		{name: "in order", events: []string{"connect", "disconnect"}},
		{name: "disconnect delivered first", events: []string{"disconnect", "connect"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stats := NewStats(testConfig())
			for _, event := range test.events {
				at := time.Duration(0)
				if event == "disconnect" {
					at = 90 * time.Second
				}
				send(t, stats, event, "success", "MC.example.com.", "itzg", 1000, at)
			}

			values := gather(t, stats)
			labels := " itzg " + testUuid + " mc.example.com"
			assert.Equal(t, 1.0, values["mc_router_server_logins"+labels])
			assert.Equal(t, 90.0, values["player_playtime_seconds_total"+labels])
			assert.Contains(t, values, "mc_router_server_active_player"+labels)
			assert.Equal(t, 0.0, values["mc_router_server_active_player"+labels])
			assert.Contains(t, values, "mc_router_server_active_connections mc.example.com")
			assert.Equal(t, 1.0, values["mc_router_backend_connections mc.example.com backend"])
		})
	}
}

func TestCardinalityLimitsAndPruning(t *testing.T) {
	stats := NewStats(testConfig())
	now := start
	stats.now = func() time.Time { return now }

	for i := range 10 {
		name := fmt.Sprintf("player%d", i)
		send(t, stats, "connect", "success", fmt.Sprintf("s%d.example.com", i), name, i, 0)
	}
	send(t, stats, "connect", "missing-backend", "random.example.com", "x", 100, 0)

	values := gather(t, stats)
	var playerSeries, serverSeries int
	for key := range values {
		if strings.HasPrefix(key, "mc_router_server_logins") {
			playerSeries++
		}
		if strings.HasPrefix(key, "mc_router_backend_connections") {
			serverSeries++
		}
		assert.NotContains(t, key, "random.example.com")
	}
	// two named plus the aggregates
	assert.Equal(t, 3, playerSeries)
	assert.Equal(t, 3, serverSeries)
	assert.Equal(t, 8.0, values["mc_router_server_logins ~other ~other ~other"])

	for i := range 10 {
		send(t, stats, "disconnect", "success", fmt.Sprintf("s%d.example.com", i), fmt.Sprintf("player%d", i), i, time.Minute)
	}
	now = now.Add(2 * time.Hour)
	stats.Prune()
	send(t, stats, "connect", "success", "new.example.com", "newcomer", 200, 2*time.Hour)

	values = gather(t, stats)
	assert.Equal(t, 1.0, values["mc_router_server_logins newcomer "+testUuid+" new.example.com"])
	assert.NotContains(t, values, "mc_router_server_logins player0 "+testUuid+" s0.example.com")
	assert.NotContains(t, values, "mc_router_backend_connections s0.example.com backend")
}

func TestLostDisconnectExpires(t *testing.T) {
	stats := NewStats(testConfig())
	now := start
	stats.now = func() time.Time { return now }
	send(t, stats, "connect", "success", "mc.example.com", "itzg", 1, 0)

	now = now.Add(25 * time.Hour)

	assert.Equal(t, 0.0, gather(t, stats)["tracked_sessions"])
}

func TestPruneMetrics(t *testing.T) {
	stats := NewStats(testConfig())
	now := start
	stats.now = func() time.Time { return now }
	send(t, stats, "connect", "success", "mc.example.com", "active", 1, 0)
	send(t, stats, "disconnect", "success", "mc.example.com", "early", 2, 0)

	now = now.Add(25 * time.Hour)
	stats.Prune()
	now = now.Add(2 * time.Hour)
	stats.Prune()

	values := gather(t, stats)
	assert.Equal(t, 1.0, values["pruned_total session"])
	assert.Equal(t, 1.0, values["pruned_total early_disconnect"])
	assert.Equal(t, 1.0, values["pruned_total player_series"])
	assert.Equal(t, 1.0, values["pruned_total server_series"])
}

func TestLabelFilters(t *testing.T) {
	tests := []struct {
		name     string
		config   func(*StatsConfig)
		player   string
		expected string
	}{
		{name: "not in player allowlist", player: "someone",
			config:   func(c *StatsConfig) { c.Players = []string{"ITZG"} },
			expected: "mc_router_server_logins ~other ~other mc.example.com"},
		{name: "not in server allowlist", player: "itzg",
			config:   func(c *StatsConfig) { c.Servers = []string{"other.example.com"} },
			expected: "mc_router_server_logins itzg " + testUuid + " ~other"},
		{name: "invalid player name", player: "not a name",
			config:   func(*StatsConfig) {},
			expected: "mc_router_server_logins ~other ~other mc.example.com"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := testConfig()
			test.config(&config)
			stats := NewStats(config)

			send(t, stats, "connect", "success", "mc.example.com", test.player, 1, 0)

			assert.Equal(t, 1.0, gather(t, stats)[test.expected])
		})
	}
}

func TestPlayerMetricsAreOptIn(t *testing.T) {
	config := testConfig()
	config.MetricsPlayers = false
	stats := NewStats(config)

	send(t, stats, "connect", "success", "mc.example.com", "itzg", 1, 0)

	values := gather(t, stats)
	assert.Equal(t, 1.0, values["mc_router_server_logins   mc.example.com"])
	for key := range values {
		assert.NotContains(t, key, "itzg")
	}
}

func TestWebhookRequiresToken(t *testing.T) {
	tests := []struct {
		header string
		status int
	}{
		{header: "", status: http.StatusUnauthorized},
		{header: "Bearer wrong", status: http.StatusUnauthorized},
		{header: "Bearer secret", status: http.StatusNoContent},
	}
	for _, test := range tests {
		t.Run(test.header, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(`{}`))
			request.Header.Set("Authorization", test.header)
			response := httptest.NewRecorder()

			webhookHandler(NewStats(testConfig()), "secret").ServeHTTP(response, request)

			assert.Equal(t, test.status, response.Code)
		})
	}
}
