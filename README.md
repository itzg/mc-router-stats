# mc-router-stats

> [!NOTE]
> This is a proof of concept. State is in memory only, and flags and metric names may change.

Receives [mc-router webhooks](https://github.com/itzg/mc-router#webhook-support) and exposes Prometheus metrics, optionally per player, with bounded cardinality. This keeps per-player dimensions, and their risks, out of the router itself.

## Docker Compose example

[compose.yaml](compose.yaml) runs mc-router, mc-router-stats, and a Minecraft server. It accepts the [Minecraft EULA](https://www.minecraft.net/eula) for you.

```bash
docker compose up -d --build
```

Connect a Minecraft client to `localhost:25565`, then view http://localhost:8080/metrics. Set `WEBHOOK_TOKEN` to replace the default token.

## Usage

```bash
go run . -metrics-players -webhook-token secret

mc-router -webhook-url http://localhost:8080/webhook \
  -webhook-headers "Authorization=Bearer secret"
```

The default binding is `127.0.0.1:8080`. In containers, set `BIND=:8080`. `/metrics` is not authenticated, so keep it private, especially with player metrics enabled.

Each flag can also be set by environment variable, such as `METRICS_PLAYERS=true`.

| Flag                 | Default          | Description                                      |
|----------------------|------------------|--------------------------------------------------|
| `-bind`              | `127.0.0.1:8080` | Address for `/webhook`, `/metrics`, `/healthz`   |
| `-webhook-token`     |                  | Required bearer token for `/webhook`             |
| `-metrics-players`   | `false`          | Expose metrics labeled by player                 |
| `-players`           |                  | Comma delimited allowlist of player labels       |
| `-servers`           |                  | Comma delimited allowlist of server labels       |
| `-max-player-series` | `500`            | Maximum player name+UUID+server combinations     |
| `-max-servers`       | `50`             | Maximum server labels when `-servers` is not set |
| `-idle-timeout`      | `1h`             | Remove series idle this long                     |
| `-max-sessions`      | `10000`          | Maximum concurrent sessions tracked              |
| `-session-ttl`       | `24h`            | Forget sessions whose disconnect was lost        |
| `-debug`             | `false`          | Enable debug logs                                |

## Cardinality limits

- Anything over a limit, outside an allowlist, or not a valid player name is aggregated as `~other`.
- Only a successful player connection can claim a new label. Addresses with no backend are never used as labels.
- Full limits do not evict existing labels. Slots are freed only by the idle timeout, which also limits series churn.
- `mc_router_stats_overflow_total` shows when limits are being hit.

A pruned series restarts from zero. Prometheus `increase()` can miss the first increment of a new series.

## Metrics

These keep the Prometheus names and labels that mc-router used before it dropped player labels, so existing queries mostly keep working:

| Metric                                | Labels                                         |
|---------------------------------------|------------------------------------------------|
| `mc_router_server_active_player`      | `player_name`, `player_uuid`, `server_address` |
| `mc_router_server_logins`             | `player_name`, `player_uuid`, `server_address` |
| `mc_router_server_active_connections` | `server_address`                               |
| `mc_router_backend_connections`       | `host`, `side`                                 |

Without `-metrics-players`, the player labels are empty.

mc-router still reports these names, without player labels and with a `route_type` label. When Prometheus scrapes both, select the `job` of mc-router-stats to avoid counting twice:

```promql
sum by (server_address) (mc_router_server_logins{job="mc-router-stats"})
```

Differences from the old mc-router metrics:

- Metrics come from mc-router-stats, so it has to be scraped and `job` selectors updated.
- Only Prometheus is supported, not InfluxDB or expvar.
- Player labels need `-metrics-players`, replacing mc-router's `-record-logins`.
- The limits above apply, so some values are labeled `~other`.
- Series of idle players and servers are removed, instead of being kept until restart.
- Active connections only include players, not server list pings.
- A server gets its own label after its first player login, unless `-servers` lists it. Until then, its pings are counted as `~other`.

Additional metrics:

| Metric                                          | Labels                                         |
|-------------------------------------------------|------------------------------------------------|
| `mc_router_stats_player_playtime_seconds_total` | `player_name`, `player_uuid`, `server_address` |
| `mc_router_stats_server_connections_total`      | `server_address`, `status`                     |
| `mc_router_stats_events_total`                  | `event`, `status`                              |
| `mc_router_stats_overflow_total`                | `limit`                                        |
| `mc_router_stats_pruned_total`                  | `kind`                                         |
| `mc_router_stats_tracked_sessions`              |                                                |

## Limitations

- Run a single instance. A restart loses counters and active sessions.
- Playtime is counted when a session ends.
- mc-router reports the connection before the backend authenticates the player, so a "login" may have been rejected, and names may be spoofed.
