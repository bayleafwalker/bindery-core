# Relay release, placement record and relay fleet

Decided by the repository owner on 2026-12-27. `AGENTS.md` asks before a concept
or field is added; this is that answer. It approves three things for the
external runtime, and nothing in the Kubernetes operator.

## 1. A release seam

`externalruntime.RelayReleaser` is the counterpart of `RelayAdmitter`. Before
it, nothing told a relay that a session was over: the native relay kept
forwarding until its allocation lease ended, 24 hours by default, and a
draining relay could not become `Empty` when its matches ended.

What it guarantees:

- A session that ended, failed or expired releases its allocation. So does a
  placement that was allocated and then could not be used or recorded.
- The release follows the durable commit. A session end that was rolled back
  releases nothing, so a running match is never cut off by a failed write.
- For a recorded session, delivery is at least once: a refusal is retried with
  a backoff of one second to one minute, and after a restart every finished
  session is offered again. Releasing an allocation the relay does not hold is a
  success. No release state is persisted, because repeating a release is
  harmless and losing one is not.
- For a placement whose session was never recorded, retries last only as long as
  the process: nothing durable names it. The in-process relay restarts empty,
  and the fleet compares relay tables with sessions, so neither leaks one.
- Releases run outside the service lock, one at a time, each limited to five
  seconds. A relay that does not answer delays other releases and nothing else.
- A release names its session as well as its allocation. An allocation id that
  any recorded session already used is refused at placement.
- A finished session stays finished. A client reporting `ready` late used to be
  able to move a failed session back to `ready`, and a running one too; its
  relay would now be gone. Only an `admitting` session can become `ready`.

The service converges expired leases every 15 seconds on its own. Until now
only requests did that, so a session whose players all vanished stayed open.

A player who never reported `ready` does not count towards a running match.
When such a player's lease lapses, the place is given back and the match goes on
while it still has its required number of ready players. Below that number, and
for a player who had reported `ready`, a lapsed lease fails the match as before.

The exception is an explicit `failed` report: it ends the match even from a player
who was never ready. It needs the session's join credential, and whoever has that
can report `ready` and then `failed` to the same effect.

## 2. A placement record that can be replayed

`relay.Decision` has two new fields: `request`, and `exclusion` on every
candidate input. `ChoosePlacement` over the recorded request and candidates
gives the same decision. A refusal is recorded the same way.

| `exclusion` | Meaning |
| --- | --- |
| empty | eligible, chosen or not |
| `not-recorded` | read from a record older than this field |
| `relay-not-accepting` | state is not `Accepting` |
| `region-not-allowed` | outside the request's regions |
| `no-remaining-capacity` | no free place |
| `participant-rtt-missing` | a participant has no usable probe |
| `participant-rtt-over-limit` | slowest participant is over the requested limit |

A candidate that fails several constraints records the first in this order.
Only the participants' probes are kept, and a request with more than 64 regions
or participants, or more than 256 candidates, is refused without a record.

Policy `latency-capacity-v2` differs from v1 in two ways: a full relay is
excluded, and a request that names no participants is ranked by capacity alone.

The public placement resource is unchanged. Publishing the decision there
would add fields to the v1 contract, which this approval does not name.

## 3. A served fleet

Several relay processes serve sessions for one control plane. How it works and
how to run it is in [`relay-fleet.md`](../architecture/relay-fleet.md). The
choices behind it:

- **The relay is the authority on its own table.** It counts its own places, so
  two sessions cannot both get the last one, and it keeps forwarding while the
  control plane is down. The control plane persists nothing about relays; it
  compares their tables with its sessions and corrects the difference.
- **Mutual TLS between them.** Gate 7 in
  [`operator-gates.md`](operator-gates.md) asked for an authenticated, encrypted
  channel before a transport key may leave the process.
- **A relay belongs to one control plane at a time**, for as long as it holds a
  session. A state file is used by one control plane at a time; a second one
  refuses to start.
- **A file lists the relays.** Scaling is an edit to it. Starting and stopping
  relay processes belongs to the deployment.

## What changes without a fleet

The in-process relay stays the default, and the HTTP contract is the same. These
apply to every deployment of the external runtime:

- The state file gets a neighbour, `<state>.controller`, which holds the control
  plane's identity and its lock. The directory must allow it.
- A second process on the same state file exits with status 2.
- A relay's `/metrics` has one more line, `bindery_relay_allocations`.
- A player who never reported `ready` no longer ends a running match by vanishing.
- Releases run in the background, and expired leases converge without a request.
- A relay is asked without the service lock. Two identical creations at once can
  each reserve a place; one session is made and the other place is given back.

## What this does not decide

- No match moves between relays. A lost relay fails its sessions.
- No deployment. Nothing here was run on a cluster.
- No change to the v1 HTTP contract. Three things would need one:
  - Placing by latency. A session is placed before its players enroll, so no
    round-trip time is known; the requested limit is recorded and not checked.
  - Publishing the placement record. It is written to the control plane's log.
  - A distinct error for "no relay has room". Clients get `INTERNAL_ERROR` (500),
    as they already do when no region matches.
