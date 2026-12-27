# DRAFT: external-runtime W4/W5 assessment

Status: **draft, 2026-12-23**. Not the ERM-504 publication. ERM-504 depends on
ERM-502 and ERM-503, which are open, and no evidence below comes from a game.
"Synthetic" means the players and observer were test code sending invented
events and datagrams. Latencies are invented numbers. Everything ran on one
machine over loopback.

Some findings below have changed since. The release seam, the request and
exclusions in a placement decision, and a served relay fleet now exist; see
[`relay-fleet.md`](../decisions/relay-fleet.md). The text is kept as written.

## What was run

| Evidence | How to repeat | Real parts | Simulated parts |
| --- | --- | --- | --- |
| Observer loss and stream comparison | `make external-runtime-acceptance` | built control plane, in-process native relay, HTTP, UDP, two-minute lease expiry, process kill | players, observer, events |
| Provider comparison | `deploy/provider-comparison/run.sh` in `bindery-ra2-adapter` (PR #49) | adapter control-plane and relay clients, control plane, pinned CnCNet tunnel image | players; CnCNet V2 datagrams are framed by the test, not by the game spawner |
| Placement replay | `go test ./internal/relay` | `ChoosePlacement` | regions, probes, capacity |

## Findings

### Held

- Identity, session, enrollment, lifecycle report and heartbeat calls were the
  same for `bindery-native` and `cncnet-private`. The placement record (provider
  id, endpoint) was enough to select the transport.
- An observer that reported degraded capture, reported failure, or went silent
  past its lease did not change a running session. The match ended normally and
  the players' streams still reconciled.
- A stream that was abandoned or had a sequence hole was excluded from the
  evidence set and named, with a reason, in `gate_results`.
- A disagreeing stream is identified by capture and observer id, and its events
  are publicly readable.

### Leaked

- **Transport binding is provider-specific.** The native relay uses the
  per-client transport credential. CnCNet ignores it, and peer ids come from the
  tunnel's `/request` call, which the control plane neither makes nor records.
  The same client code cannot send packets on both.
- **CnCNet has no admission or revocation tied to the session.** A party that
  never enrolled obtained ids and was carried, including after the match ended.
- **There is no release seam.** `RelayAdmitter` has no counterpart for session
  end. The native relay keeps forwarding for a finished session until its
  allocation lease ends (default 24 hours), and the served control plane never calls `CloseAllocation`.
  A draining relay therefore could not reach `Empty` when its matches end.
- **Coverage and disagreement are not separated by the comparison.** A producer
  numbers its own stream from zero, so an observer that started late passes the
  completeness gate and reads as `inconsistent`. Only the game-tick interval
  shows the difference. Reconciliation names differing streams, not differing
  events.
- **Relay state is not durable.** A control-plane restart loses every native
  allocation. Before this draft the restored sessions stayed `running` while no
  datagram could be delivered; they now fail with `relay-state-lost`.

### Requires change before the claim can be tested

- The served control plane advertises one configured endpoint.
  `ChoosePlacement` is not wired to it, and it has no relay registry, no drain
  trigger and no second-region capacity. "New admissions move to new capacity"
  cannot be tested on the served system.
- A placement decision records candidate inputs and policy version, but not the
  request or why a candidate was excluded, so it is reproducible only with the
  request kept alongside it.
  `docs/research/external-runtime-multiplayer/08-deployment-scaling-and-recovery.md`
  asks for exclusions to be recorded; `Decision` does not.

## Not proven

- Anything about RA2/YR: that two clients complete a match through an allocation
  from this code (ERM-204), what an observer costs or reveals in the game
  protocol (ERM-401), or whether real observer and player streams agree. A real
  observer may see different state from a player, which would make
  `ordered-hash` the wrong comparison.
- Behaviour across real regions, networks or NAT.
- Scale-out, drain or failover of a relay fleet, on Kubernetes or otherwise.
- The Bindery operator abstractions. The external runtime defines no CRDs, so
  `Realm`, `WorldInstance`, `Booklet` and `CapabilityBinding` from the research
  pack's alignment proposal were never exercised. Provider substitution here was
  an environment variable, not capability resolution. Nothing here says those
  abstractions held or leaked.
