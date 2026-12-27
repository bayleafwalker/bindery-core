# Relay fleet

Several `bindery-udp-relay` processes carry the sessions of one
`bindery-external-runtime`. Code: `internal/relayfleet` (registry and control
channel), `internal/relay` (one relay). Decision and reasons:
[`../decisions/relay-fleet.md`](../decisions/relay-fleet.md).

Evidence so far is tests, and one run of real processes on one machine over
loopback (`make external-runtime-acceptance`). It has not been deployed and has
not carried a game.

## How a session uses it

1. **Create.** The control plane chooses a relay with `ChoosePlacement` and
   reserves a place on it. If the relay refuses or does not answer within a
   second, it chooses again without that relay, after asking all the others at
   once which of them still answer. All of it takes at most three seconds. Clients are sent to the relay's
   own endpoint, which stays the same for the whole session.
2. **Enroll.** The client's transport key goes to that relay over the control
   channel. If the relay cannot take it, the enrollment fails and can be retried.
3. **End.** The allocation is closed.

Only the request itself waits for a relay. Other requests, heartbeats among them,
go on. A relay that did not answer is skipped until it answers again.

## Reconciliation

Every two seconds, and right after a session ends, the control plane asks every
relay for its table and compares it with its own sessions. Each relay is handled
on its own, with at most three calls of one second each, so a slow one delays
nothing about the others.

| Found | Done |
| --- | --- |
| An allocation no live session claims | closed |
| A session with a player the relay does not know | session fails, `relay-state-lost` |
| No answer for 10 seconds and three polls | the relay's sessions fail, `relay-lost` |
| The relay says it failed | its sessions fail, `relay-failed` |
| Its drain ran out of time | its sessions fail, `drain-deadline-exceeded` |

A place reserved for a session still being created is left alone for 30 seconds.
One round closes up to 256 allocations on a relay; the rest wait for the next.
A call that times out takes its connection with it, so a connection that died
silently costs one poll.

A session that no player has joined is not failed; it can still be joined if the
relay comes back, and expires otherwise. No session moves to another relay.

A relay that was only cut off from the control plane keeps carrying its matches.
If that lasts longer than the loss time, those sessions are on record as failed
while the players still play. The record stays, and the relay closes them when
it is reachable again.

## What a relay can do to the others

Nothing, through the control plane. Every relay obeys the control plane's
certificate, so the control plane sends it only to the `control_url` in the list:
it follows no redirect, and nothing a relay answers becomes part of an address, a
path or a method. A table is refused if it is over 1 MiB, 1024 allocations or 8192
clients, or holds a malformed id or an unknown state; the relay then counts as not
answering. A hostile relay can still harm the sessions placed on it.

## Restarts

- **Control plane.** Matches go on. It reads its sessions, asks the relays, and
  continues. A release or a drain order that was under way is found again.
- **Relay.** Its sessions are lost, because transport keys are never stored. It
  takes new sessions as soon as it answers.

## Draining

Set `"draining": true` in the relay list, or send the relay SIGTERM. It takes no
new session from then on, still lets the missing players of its existing sessions join, and
is `Empty` when the last one ends. At the deadline (`BINDERY_RELAY_DRAIN_SECONDS`)
it stops whatever is left. Repeating the order can bring the deadline forward and
never moves it back.

A relay drained through the list stays running and empty until it is stopped. A
relay stopped by SIGTERM exits by itself: 0 when it became empty, 1 when it cut
sessions off. Draining cannot be cancelled; restart the relay to use it again.

## Configuration

Control plane, in addition to its usual settings:

| Variable | Default | |
| --- | --- | --- |
| `BINDERY_RELAY_PROVIDER` | | `bindery-native` |
| `BINDERY_RELAY_FLEET` | | path of the relay list; turns the fleet on |
| `BINDERY_RELAY_CONTROL_TLS_CERT`, `_KEY`, `_CA` | | PEM files; certificate for client authentication |
| `BINDERY_RELAY_POLL_SECONDS` | 2 | |
| `BINDERY_RELAY_LOSS_SECONDS` | 10 | |
| `BINDERY_RELAY_DRAIN_SECONDS` | 3600 | |
| `BINDERY_RELAY_LEASE_SECONDS` | 86400 | longest session |
| `BINDERY_RELAY_HEADROOM` | 1 | logs a warning below this many free places |

`BINDERY_RELAY_ENDPOINT` must not be set. The region and the policy version come
from the relay list and the placement policy.

Relay:

| Variable | Default | |
| --- | --- | --- |
| `BINDERY_RELAY_CONTROL_ADDR` | | listen address of the control channel; turns fleet mode on |
| `BINDERY_RELAY_CONTROL_TLS_CERT`, `_KEY`, `_CA` | | certificate for server authentication, naming the host in `control_url` |
| `BINDERY_RELAY_ID` | | as in the relay list |
| `BINDERY_RELAY_ADDR` | `:40000` | UDP |
| `BINDERY_RELAY_MAX_ALLOCATIONS` | 64 | places, at most 1024 |
| `BINDERY_RELAY_DRAIN_SECONDS` | 3600 | used on SIGTERM |
| `BINDERY_RELAY_ADMIN_ADDR` | `:9090` | `/readyz` and `/metrics`, no authentication |

The relay list is read again on every poll. A list that cannot be read or is
invalid is logged, and the previous one stays in use.

```json
{"relays": [
  {"relay_id": "north-1", "region": "eu-north",
   "endpoint": "198.51.100.10:40000", "control_url": "https://relay-north-1:9443"},
  {"relay_id": "north-2", "region": "eu-north",
   "endpoint": "198.51.100.11:40000", "control_url": "https://relay-north-2:9443",
   "draining": true}
]}
```

A relay is known by its `relay_id`; its `endpoint` and `control_url` can be
corrected at any time without a drain. Sessions placed at the former endpoint stay
with it while this control plane runs. After a restart only the listed endpoint is
known, and sessions on record at the former one fail as `relay-lost`.

To add a relay, start it and add its entry. To remove one, set `draining`, wait
until `bindery_relay_allocations` is 0, stop it, then remove the entry. An entry
removed early is drained all the same, but only while this control plane keeps
running: after a restart it no longer knows the control address, and the
sessions still on that relay fail.

## What a deployment needs

The charts in this repository do not deploy a fleet yet.

- **A stable UDP address per relay**, not one Service in front of several.
  Packets of a session must all reach the relay that holds it.
- **A CA used for nothing else.** Whoever holds a client certificate from it can
  read which clients a relay has and give it orders. Relays get server certificates
  only, so that a relay cannot command another. Certificates are read at start;
  renewing one needs a restart, which for a relay means a drain first.
- **Network policy**: the control port reachable from the control plane only, the
  admin port from monitoring only.
- **A termination grace period longer than the relay's drain time**, and a
  disruption budget that keeps voluntary evictions from killing active relays.
- **Something that starts relays and edits the list.** Signals for it:
  `bindery_relay_allocations` against the configured places, and the
  control plane's headroom warning. The operator's `ShardAutoscaler` is not it.
- **One control plane**, as now, on storage whose file locks work across the
  hosts it can run on. The lock is what stops a second one.
- **A way back**: unset `BINDERY_RELAY_FLEET` and set `BINDERY_RELAY_ENDPOINT` to
  return to the in-process relay. Sessions on the fleet fail at that restart, so
  drain first.
