package main

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// otherLabel aggregates everything over the limits. '~' cannot appear in a player name.
	otherLabel = "~other"

	eventConnect    = "connect"
	eventDisconnect = "disconnect"
	statusSuccess   = "success"

	pruneSession         = "session"
	pruneEarlyDisconnect = "early_disconnect"
	prunePlayerSeries    = "player_series"
	pruneServerSeries    = "server_series"

	// how long to remember a disconnect that arrived before its connect
	earlyDisconnectTtl = time.Minute
	maxServerLength    = 253
)

var (
	playerNamePattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,16}$`)
	playerUuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

	playerLabelNames = []string{"player_name", "player_uuid", "server_address"}
)

var (
	eventsDesc = prometheus.NewDesc("mc_router_stats_events_total",
		"Webhook events received", []string{"event", "status"}, nil)
	overflowDesc = prometheus.NewDesc("mc_router_stats_overflow_total",
		"Events aggregated or not tracked due to a limit or filter", []string{"limit"}, nil)
	prunedDesc = prometheus.NewDesc("mc_router_stats_pruned_total",
		"Tracked objects removed by pruning", []string{"kind"}, nil)
	sessionsDesc = prometheus.NewDesc("mc_router_stats_tracked_sessions",
		"Sessions currently tracked", nil, nil)

	connectionsDesc = prometheus.NewDesc("mc_router_stats_server_connections_total",
		"Connection attempts, including server list pings", []string{"server_address", "status"}, nil)
	playtimeDesc = prometheus.NewDesc("mc_router_stats_player_playtime_seconds_total",
		"Duration of completed sessions", playerLabelNames, nil)

	// the following keep the names and labels that mc-router used for its own metrics
	backendConnectionsDesc = prometheus.NewDesc("mc_router_backend_connections",
		"The total number of backend connections", []string{"host"}, prometheus.Labels{"side": "backend"})
	activeConnectionsDesc = prometheus.NewDesc("mc_router_server_active_connections",
		"The number of active connections per server", []string{"server_address"}, nil)
	activePlayerDesc = prometheus.NewDesc("mc_router_server_active_player",
		"Player is active on server", playerLabelNames, nil)
	loginsDesc = prometheus.NewDesc("mc_router_server_logins",
		"The total number of player logins", playerLabelNames, nil)
)

type eventKey struct{ event, status string }

type playerKey struct{ player, uuid, server string }

type sessionKey struct {
	host           string
	port           int
	player, server string
}

type serverSeries struct {
	connections map[string]float64
	logins      float64
	active      int
	lastSeen    time.Time
}

type playerSeries struct {
	logins   float64
	playtime float64
	active   int
	lastSeen time.Time
}

type session struct {
	// the labels chosen at connect, so that disconnect updates the same series
	server   string
	player   playerKey
	start    time.Time
	received time.Time
}

type earlyDisconnect struct {
	timestamp time.Time
	received  time.Time
}

// Stats aggregates webhook events and is a prometheus.Collector
type Stats struct {
	config         StatsConfig
	allowedPlayers map[string]bool
	allowedServers map[string]bool
	now            func() time.Time

	mu           sync.Mutex
	events       map[eventKey]float64
	overflow     map[string]float64
	pruned       map[string]float64
	servers      map[string]*serverSeries
	players      map[playerKey]*playerSeries
	namedPlayers int
	sessions     map[sessionKey]session
	early        map[sessionKey]earlyDisconnect
}

func NewStats(config StatsConfig) *Stats {
	s := &Stats{
		config:         config,
		allowedPlayers: make(map[string]bool),
		allowedServers: make(map[string]bool),
		now:            time.Now,
		events:         make(map[eventKey]float64),
		overflow:       make(map[string]float64),
		pruned: map[string]float64{
			pruneSession: 0, pruneEarlyDisconnect: 0,
			prunePlayerSeries: 0, pruneServerSeries: 0,
		},
		servers:  make(map[string]*serverSeries),
		players:  make(map[playerKey]*playerSeries),
		sessions: make(map[sessionKey]session),
		early:    make(map[sessionKey]earlyDisconnect),
	}
	for _, name := range config.Players {
		s.allowedPlayers[strings.ToLower(name)] = true
	}
	for _, server := range config.Servers {
		s.allowedServers[normalizeServer(server)] = true
	}
	return s
}

func (s *Stats) Record(e Event) {
	if e.Event != eventConnect && e.Event != eventDisconnect {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	status := e.Status
	switch status {
	case statusSuccess, "missing-backend", "failed-backend-connection":
	default:
		status = "unknown"
	}
	s.events[eventKey{e.Event, status}]++

	// the requested address of a missing backend is entirely client controlled, so never label it
	if status != statusSuccess && status != "failed-backend-connection" {
		return
	}

	var key sessionKey
	hasPlayer := e.Player != nil && e.Player.Name != ""
	if hasPlayer {
		key = sessionKey{player: e.Player.Name, server: e.Server}
		if e.Client != nil {
			key.host, key.port = e.Client.Host, e.Client.Port
		}
	}

	switch {
	case e.Event == eventConnect:
		// only successful player connections may claim a new label
		login := hasPlayer && status == statusSuccess
		label := s.serverLabel(e.Server, login)
		server := s.server(label)
		server.connections[status]++
		if login {
			s.login(key, e.Player.Uuid, label, server, e.Timestamp)
		}
	case hasPlayer:
		s.logout(key, e.Timestamp)
	}
}

func (s *Stats) login(key sessionKey, uuid string, label string, server *serverSeries, timestamp time.Time) {
	server.logins++

	var pKey playerKey
	var player *playerSeries
	if s.config.MetricsPlayers {
		pKey = s.playerLabels(key.player, uuid, label)
		player = s.players[pKey]
		player.logins++
		player.lastSeen = s.now()
	}

	if early, ok := s.early[key]; ok {
		delete(s.early, key)
		if !early.timestamp.Before(timestamp) {
			if player != nil {
				player.playtime += early.timestamp.Sub(timestamp).Seconds()
			}
			return
		}
	}

	if old, ok := s.sessions[key]; ok {
		s.endSession(key, old)
	}
	if len(s.sessions) >= s.config.MaxSessions {
		s.overflow["session"]++
		return
	}
	s.sessions[key] = session{server: label, player: pKey, start: timestamp, received: s.now()}
	server.active++
	if player != nil {
		player.active++
	}
}

func (s *Stats) logout(key sessionKey, timestamp time.Time) {
	current, ok := s.sessions[key]
	if !ok {
		if len(s.early) < s.config.MaxSessions {
			s.early[key] = earlyDisconnect{timestamp: timestamp, received: s.now()}
		}
		return
	}
	if player := s.players[current.player]; player != nil {
		player.playtime += max(0, timestamp.Sub(current.start).Seconds())
	}
	s.endSession(key, current)
}

func (s *Stats) endSession(key sessionKey, ended session) {
	delete(s.sessions, key)
	if server := s.servers[ended.server]; server != nil {
		server.active--
		server.lastSeen = s.now()
	}
	if player := s.players[ended.player]; player != nil {
		player.active--
		player.lastSeen = s.now()
	}
}

func (s *Stats) serverLabel(address string, mayClaim bool) string {
	name := normalizeServer(address)
	if name != "" && len(name) <= maxServerLength {
		if len(s.allowedServers) > 0 {
			if s.allowedServers[name] {
				return name
			}
		} else if s.servers[name] != nil {
			return name
		} else if mayClaim {
			named := len(s.servers)
			if s.servers[otherLabel] != nil {
				named--
			}
			if named < s.config.MaxServers {
				return name
			}
		}
	}
	s.overflow["server"]++
	return otherLabel
}

func (s *Stats) server(label string) *serverSeries {
	server := s.servers[label]
	if server == nil {
		server = &serverSeries{connections: make(map[string]float64)}
		s.servers[label] = server
	}
	server.lastSeen = s.now()
	return server
}

// playerLabels returns the key of an existing series, creating it if needed
func (s *Stats) playerLabels(name, uuid, server string) playerKey {
	key := playerKey{player: name, uuid: uuid, server: server}
	allowed := playerNamePattern.MatchString(name) && playerUuidPattern.MatchString(uuid) &&
		(len(s.allowedPlayers) == 0 || s.allowedPlayers[strings.ToLower(name)])
	if allowed && s.players[key] != nil {
		return key
	}
	if allowed && s.namedPlayers < s.config.MaxPlayerSeries {
		s.namedPlayers++
	} else {
		s.overflow["player"]++
		key.player, key.uuid = otherLabel, otherLabel
	}
	if s.players[key] == nil {
		s.players[key] = &playerSeries{}
	}
	return key
}

// Prune removes expired sessions and idle series
func (s *Stats) Prune() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
}

func (s *Stats) prune() {
	now := s.now()
	for key, current := range s.sessions {
		if now.Sub(current.received) > s.config.SessionTtl {
			s.endSession(key, current)
			s.pruned[pruneSession]++
		}
	}
	for key, early := range s.early {
		if now.Sub(early.received) > earlyDisconnectTtl {
			delete(s.early, key)
			s.pruned[pruneEarlyDisconnect]++
		}
	}
	for key, player := range s.players {
		if player.active <= 0 && now.Sub(player.lastSeen) > s.config.IdleTimeout {
			delete(s.players, key)
			s.pruned[prunePlayerSeries]++
			if key.player != otherLabel {
				s.namedPlayers--
			}
		}
	}
	for label, server := range s.servers {
		if server.active <= 0 && now.Sub(server.lastSeen) > s.config.IdleTimeout {
			delete(s.servers, label)
			s.pruned[pruneServerSeries]++
		}
	}
}

func (s *Stats) PruneEvery(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Prune()
		}
	}
}

func (s *Stats) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{
		eventsDesc, overflowDesc, prunedDesc, sessionsDesc,
		connectionsDesc, playtimeDesc,
		backendConnectionsDesc, activeConnectionsDesc, activePlayerDesc, loginsDesc,
	} {
		ch <- desc
	}
}

func (s *Stats) Collect(ch chan<- prometheus.Metric) {
	for _, metric := range s.snapshot() {
		ch <- metric
	}
}

// snapshot avoids holding the lock while the registry consumes the metrics
func (s *Stats) snapshot() []prometheus.Metric {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()

	var metrics []prometheus.Metric
	add := func(desc *prometheus.Desc, valueType prometheus.ValueType, value float64, labels ...string) {
		metrics = append(metrics, prometheus.MustNewConstMetric(desc, valueType, value, labels...))
	}

	for key, count := range s.events {
		add(eventsDesc, prometheus.CounterValue, count, key.event, key.status)
	}
	for limit, count := range s.overflow {
		add(overflowDesc, prometheus.CounterValue, count, limit)
	}
	for kind, count := range s.pruned {
		add(prunedDesc, prometheus.CounterValue, count, kind)
	}
	add(sessionsDesc, prometheus.GaugeValue, float64(len(s.sessions)))

	for label, server := range s.servers {
		for status, count := range server.connections {
			add(connectionsDesc, prometheus.CounterValue, count, label, status)
		}
		add(backendConnectionsDesc, prometheus.CounterValue, server.connections[statusSuccess], label)
		add(activeConnectionsDesc, prometheus.GaugeValue, float64(server.active), label)
		if !s.config.MetricsPlayers {
			// Prometheus treats the empty player labels as absent
			add(activePlayerDesc, prometheus.GaugeValue, float64(server.active), "", "", label)
			add(loginsDesc, prometheus.CounterValue, server.logins, "", "", label)
		}
	}
	for key, player := range s.players {
		active := float64(player.active)
		if key.player != otherLabel {
			active = min(active, 1)
		}
		add(activePlayerDesc, prometheus.GaugeValue, active, key.player, key.uuid, key.server)
		add(loginsDesc, prometheus.CounterValue, player.logins, key.player, key.uuid, key.server)
		add(playtimeDesc, prometheus.CounterValue, player.playtime, key.player, key.uuid, key.server)
	}
	return metrics
}

func normalizeServer(address string) string {
	address, _, _ = strings.Cut(address, "\x00")
	address, _, _ = strings.Cut(address, "///")
	return strings.ToLower(strings.TrimSuffix(address, "."))
}
