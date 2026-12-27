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

- A session that ended, failed or expired releases its allocation, and so does
  a placement whose session could not be recorded.
- The release follows the durable commit. A session end that was rolled back
  releases nothing, so a running match is never cut off by a failed write.
- Delivery is at least once: a refused release is retried on the next request
  or convergence, and after a restart every finished session is offered again.
  Releasing an allocation the relay does not hold is a success. No release
  state is persisted, because repeating a release is harmless and losing one
  is not.
- A finished session stays finished. A client reporting `ready` late used to be
  able to move a failed session back to `ready`, and a running one too; its
  relay would now be gone. Only an `admitting` session can become `ready`.

The service converges expired leases every 15 seconds on its own. Until now
only requests did that, so a session whose players all vanished stayed open.

## 2. A placement record that can be replayed

`relay.Decision` has two new fields: `request`, and `exclusion` on every
candidate input. `ChoosePlacement` over the recorded request and candidates
gives the same decision. A refusal is recorded the same way.

| `exclusion` | Meaning |
| --- | --- |
| absent | eligible, chosen or not |
| `relay-not-accepting` | state is not `Accepting` |
| `region-not-allowed` | outside the request's regions |
| `participant-rtt-missing` | a participant has no usable probe |
| `participant-rtt-over-limit` | slowest participant is over the requested limit |

A candidate that fails several constraints records the first in this order.

The public placement resource is unchanged. Publishing the decision there
would add fields to the v1 contract, which this approval does not name.

## 3. A served fleet

Several relays that serve sessions, with allocation, draining, loss of a relay
and scaling. Approved; not part of the change that added this document.

## What this does not decide

- No match moves between relays. A lost relay fails its sessions.
- No deployment. Nothing here was run on a cluster.
