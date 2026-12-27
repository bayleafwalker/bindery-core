package relayfleet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/externalruntime"
	"github.com/bayleafwalker/bindery-core/internal/relay"
)

// Spec is one relay as the operator lists it.
type Spec struct {
	RelayID string `json:"relay_id"`
	Region  string `json:"region"`
	// Endpoint is the UDP address clients are sent to. It is what a placement
	// records, so two relays may not share one.
	Endpoint   string `json:"endpoint"`
	ControlURL string `json:"control_url"`
	// Draining asks for the relay to be emptied. It cannot be taken back: a
	// relay that has begun to drain accepts again only after a restart.
	Draining bool `json:"draining,omitempty"`
}

// ParseSpecs reads the relay list and refuses one that could misplace a
// session.
func ParseSpecs(encoded []byte) ([]Spec, error) {
	var file struct {
		Relays []Spec `json:"relays"`
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("decode relay list: %w", err)
	}
	if len(file.Relays) > relay.MaxPlacementCandidates {
		return nil, fmt.Errorf("relay list names more than %d relays", relay.MaxPlacementCandidates)
	}
	if len(file.Relays) == 0 {
		return nil, errors.New("relay list names no relay")
	}
	ids, endpoints := map[string]bool{}, map[string]bool{}
	for _, spec := range file.Relays {
		host, port, err := net.SplitHostPort(spec.Endpoint)
		if spec.RelayID == "" || spec.Region == "" || len(spec.RelayID) > 128 || len(spec.Region) > 64 || err != nil || host == "" || port == "" {
			return nil, fmt.Errorf("relay %q needs relay_id, region and a host:port endpoint", spec.RelayID)
		}
		control, err := url.Parse(spec.ControlURL)
		if err != nil || control.Scheme != "https" || control.Host == "" {
			return nil, fmt.Errorf("relay %q control_url must be https: it carries transport keys", spec.RelayID)
		}
		if ids[spec.RelayID] || endpoints[spec.Endpoint] {
			return nil, fmt.Errorf("relay %q repeats a relay_id or endpoint", spec.RelayID)
		}
		ids[spec.RelayID], endpoints[spec.Endpoint] = true, true
	}
	return file.Relays, nil
}

type Options struct {
	ProviderID  string
	Lease       time.Duration // how long an allocation may last
	CallTimeout time.Duration // one control call
	PlaceWithin time.Duration // choosing a relay for one session, all calls together
	LossAfter   time.Duration // silence after which a relay's sessions fail
	DrainWithin time.Duration // how long a drain may take
	Headroom    int           // warn when fewer free places than this accept
	Clock       func() time.Time
	Logger      *slog.Logger
}

// lossMisses is how many polls in a row must fail before silence counts as
// loss. Time alone would blame the relay for a pause of this process.
const lossMisses = 3

// Reasons recorded on sessions that a relay took down.
const (
	ReasonRelayLost     = "relay-lost"                // it stopped answering
	ReasonStateLost     = "relay-state-lost"          // it answers and no longer knows the players
	ReasonRelayFailed   = "relay-failed"              // it says it failed
	ReasonDrainDeadline = relay.DrainDeadlineExceeded // its drain ran out of time
)

// Sessions is what the fleet needs from the session authority.
type Sessions interface {
	RelayHolds(providerID string) []externalruntime.RelayHold
	FailSessionsOnAllocations(reasons map[string]string) ([]string, error)
}

type member struct {
	spec     Spec
	unlisted bool    // no longer in, or never in, the operator's list
	control  Control // nil for a relay that sessions name and nobody lists
	busy     bool    // a round with it is under way
	polled   bool    // it has answered, or failed to, at least once
	table    Table
	reached  bool // the last call was answered
	lost     bool
	lastSeen time.Time
	misses   int
	logged   relay.State
}

// state is what the relay may be used for now, as opposed to what it last said.
func (m *member) state() relay.State {
	switch {
	case m.lost:
		return relay.Failed
	case !m.reached:
		return relay.Starting
	case m.spec.Draining && m.table.State == relay.Accepting:
		return relay.Draining
	}
	return m.table.State
}

func (m *member) free() int { return max(0, m.table.MaxAllocations-len(m.table.Allocations)) }

// Fleet is the control plane's view of its relays. The relays are the
// authority: each owns its table, counts its own places and keeps forwarding
// when the control plane is gone. The fleet holds no state that a restart
// could lose; a round rebuilds it from the relays and the sessions.
//
// Call SetRelays and StartRound (or Reconcile) from one goroutine. The other methods may be
// called from any, at any time.
type Fleet struct {
	options Options
	dial    func(Spec) Control
	wake    chan struct{}

	mu      sync.Mutex
	members map[string]*member // by relay id
	// routes finds the relay behind the endpoint a placement recorded. It keeps
	// the endpoints a relay had before a correction of the list, until another
	// relay is listed there.
	routes   map[string]*member
	placing  map[claim]time.Time // places held for sessions not seen recorded yet
	digest   string
	starving bool
}

// claim is one allocation on one relay. Both parts matter: a placement retried
// after a lost answer leaves the same allocation id on a relay the session does
// not use.
type claim struct {
	on           *member
	allocationID string
}

// placingFor is how long a place is held for a session that never appears. It
// only has to outlast a creation.
const placingFor = 30 * time.Second

func New(options Options, dial func(Spec) Control) *Fleet {
	return &Fleet{options: options, dial: dial, wake: make(chan struct{}, 1), members: map[string]*member{}, routes: map[string]*member{}, placing: map[claim]time.Time{}}
}

// SetRelays replaces the relay list. Adding a relay adds capacity from its
// first answered poll. A relay taken off the list is drained and forgotten once
// it holds nothing. A relay is its relay id: its addresses can be corrected, and
// sessions placed at the former endpoint stay its own.
func (f *Fleet) SetRelays(specs []Spec) {
	encoded, _ := json.Marshal(specs)
	digest := sha256.Sum256(encoded)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digest = "sha256:" + hex.EncodeToString(digest[:])
	listed := map[string]bool{}
	for _, spec := range specs {
		listed[spec.RelayID] = true
		m := f.members[spec.RelayID]
		if m == nil {
			m = &member{}
			f.members[spec.RelayID] = m
		}
		if m.control == nil || m.spec.ControlURL != spec.ControlURL {
			m.control, m.reached, m.lost, m.misses, m.lastSeen = f.dial(spec), false, false, 0, f.options.Clock()
		}
		m.spec = spec
		f.routes[spec.Endpoint] = m
	}
	for id, m := range f.members {
		if m.unlisted = !listed[id]; m.unlisted {
			m.spec.Draining = true
		}
	}
}

// Placed is a successful allocation.
type Placed struct {
	Decision     relay.Decision
	Endpoint     string
	ConfigDigest string
}

// Allocate chooses a relay and holds a place on it. The relay has the last
// word: when it refuses or does not answer, the choice is made again with that
// known, so the returned decision explains the relay that was really used.
//
// PlaceWithin limits all of it. A relay that does not answer may not be the
// only one, so the first silence has every other candidate asked at once.
func (f *Fleet) Allocate(allocationID string, request relay.PlacementRequest) (Placed, error) {
	ctx, cancel := context.WithTimeout(context.Background(), f.options.PlaceWithin)
	defer cancel()
	for {
		f.mu.Lock()
		candidates := make([]relay.Candidate, 0, len(f.members))
		for _, member := range f.members {
			candidates = append(candidates, relay.Candidate{
				ProviderID:             f.options.ProviderID,
				RelayID:                member.spec.RelayID,
				Region:                 member.spec.Region,
				State:                  member.state(),
				RemainingPacketRate:    member.free() * member.table.PacketsPerSecond,
				RemainingEgressBytesPS: member.free() * member.table.BytesPerSecond,
			})
		}
		slices.SortFunc(candidates, func(a, b relay.Candidate) int { return strings.Compare(a.RelayID, b.RelayID) })
		decision, err := relay.ChoosePlacement(request, candidates)
		if err != nil {
			f.mu.Unlock()
			return Placed{Decision: decision}, err
		}
		chosen := f.members[decision.RelayID]
		control, digest, place := chosen.control, f.digest, claim{chosen, allocationID}
		f.placing[place] = f.options.Clock()
		f.mu.Unlock()

		err = f.call(ctx, func(ctx context.Context) error { return control.Reserve(ctx, allocationID, f.options.Lease) })

		f.mu.Lock()
		if err == nil {
			chosen.hold(allocationID)
			endpoint := chosen.spec.Endpoint
			f.mu.Unlock()
			return Placed{Decision: decision, Endpoint: endpoint, ConfigDigest: digest}, nil
		}
		delete(f.placing, place)
		silent := false
		switch {
		case errors.Is(err, relay.ErrAtCapacity):
			chosen.table.MaxAllocations = 0
		case errors.Is(err, relay.ErrNotAccepting):
			chosen.table.State = relay.Draining
		default:
			// It may hold the place or not. A round closes it if it does.
			chosen.reached = false
			silent = !isRefusal(err)
		}
		f.mu.Unlock()
		f.options.Logger.Warn("relay refused a placement", "relay_id", decision.RelayID, "allocation_id", allocationID, "error", err)
		if ctx.Err() != nil {
			return Placed{Decision: decision}, fmt.Errorf("no relay answered in time: %w", relay.ErrRelayUnavailable)
		}
		if silent {
			f.probe(ctx)
		}
	}
}

// probe asks every relay that could take a session whether it still answers.
func (f *Fleet) probe(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, f.options.CallTimeout/2)
	defer cancel()
	var group sync.WaitGroup
	f.mu.Lock()
	for _, m := range f.members {
		if m.state() != relay.Accepting {
			continue
		}
		control, relayID := m.control, m.spec.RelayID
		group.Add(1)
		go func() {
			defer group.Done()
			if _, err := f.poll(ctx, control, relayID); err != nil {
				f.mu.Lock()
				defer f.mu.Unlock()
				m.reached = m.reached && m.control != control
			}
		}()
	}
	f.mu.Unlock()
	group.Wait()
}

func (m *member) hold(allocationID string) {
	allocations := map[string][]string{allocationID: nil}
	for id, clients := range m.table.Allocations {
		allocations[id] = clients
	}
	m.table.Allocations = allocations
}

// Admit hands a client's transport key to the relay its session was placed on.
func (f *Fleet) Admit(endpoint, allocationID, clientID string, key []byte) error {
	f.mu.Lock()
	member, ok := f.routes[endpoint]
	if !ok || member.control == nil || !member.reached {
		f.mu.Unlock()
		return relay.ErrRelayUnavailable // known already; do not make the caller wait for it
	}
	control := member.control
	f.mu.Unlock()
	err := f.call(context.Background(), func(ctx context.Context) error {
		return control.Admit(ctx, allocationID, clientID, key, f.options.Lease)
	})
	if err != nil && !isRefusal(err) {
		f.mu.Lock()
		member.reached = member.reached && member.control != control
		f.mu.Unlock()
	}
	return err
}

func isRefusal(err error) bool {
	return errors.Is(err, relay.ErrAtCapacity) || errors.Is(err, relay.ErrNotAccepting) || errors.Is(err, errRejected)
}

func (f *Fleet) call(ctx context.Context, do func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, f.options.CallTimeout)
	defer cancel()
	return do(ctx)
}

// Release asks for a round soon. The session is already over, so the round will
// find its allocation unclaimed and close it; there is nothing to remember, and
// nothing to lose if this process stops here.
func (f *Fleet) Release(allocationID string) {
	f.mu.Lock()
	for place := range f.placing {
		if place.allocationID == allocationID {
			delete(f.placing, place)
		}
	}
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// Woken delivers after a Release.
func (f *Fleet) Woken() <-chan struct{} { return f.wake }

// Reconcile runs a round with every relay and waits for all of them.
func (f *Fleet) Reconcile(sessions Sessions) error {
	return f.StartRound(sessions)()
}

// StartRound begins to make the relays and the sessions agree: a round fails
// sessions whose relay cannot carry them any more, closes allocations no
// session claims, and orders drains. The returned function waits for the end.
//
// Every relay has its own round, of at most three calls, and no round waits for
// another: a slow relay delays only what concerns itself. One still busy with
// its last round is left out.
func (f *Fleet) StartRound(sessions Sessions) func() error {
	before := sessions.RelayHolds(f.options.ProviderID)
	f.mu.Lock()
	f.adopt(before)
	f.settle(before)
	var idle []*member
	for _, m := range f.members {
		if !m.busy {
			m.busy = true
			idle = append(idle, m)
		}
	}
	f.watchHeadroom()
	f.mu.Unlock()

	var group sync.WaitGroup
	failures := make([]error, len(idle))
	for i, m := range idle {
		group.Add(1)
		go func() {
			defer group.Done()
			failures[i] = f.round(m, sessions, before)
			f.mu.Lock()
			m.busy = false
			f.mu.Unlock()
		}()
	}
	return func() error {
		group.Wait()
		return errors.Join(failures...)
	}
}

// adopt gives every endpoint that sessions name a member. After a restart with
// a changed list such a relay cannot be asked anything, but its sessions must
// still end like those of any relay that stopped answering.
func (f *Fleet) adopt(holds []externalruntime.RelayHold) {
	for _, hold := range holds {
		if f.routes[hold.Endpoint] == nil {
			m := &member{spec: Spec{RelayID: "unlisted@" + hold.Endpoint, Endpoint: hold.Endpoint, Draining: true}, unlisted: true, lastSeen: f.options.Clock()}
			f.members[m.spec.RelayID], f.routes[hold.Endpoint] = m, m
		}
	}
}

// settle drops what is no longer needed: held places whose session is recorded
// or never came, and relays that are off the list and carry nothing.
func (f *Fleet) settle(holds []externalruntime.RelayHold) {
	used := map[*member]bool{}
	for _, hold := range holds {
		on := f.routes[hold.Endpoint]
		used[on] = true
		delete(f.placing, claim{on, hold.AllocationID})
	}
	for place, since := range f.placing {
		if f.options.Clock().Sub(since) > placingFor {
			delete(f.placing, place)
			continue
		}
		used[place.on] = true
	}
	for id, m := range f.members {
		if m.unlisted && !m.busy && !used[m] && (m.lost || m.control == nil || (m.reached && len(m.table.Allocations) == 0)) {
			delete(f.members, id)
			for endpoint, on := range f.routes {
				if on == m {
					delete(f.routes, endpoint)
				}
			}
			f.options.Logger.Info("relay forgotten", "relay_id", id)
		}
	}
}

// round is one relay's part of StartRound.
//
// The claims are read on both sides of the table. A claim from before must be
// in the table, or the relay lost it. An allocation in the table must be
// claimed after, or nobody owns it; a session still being created is not
// recorded, so its place is looked up in placing, and that before the claims,
// because it stays there until its claim has been seen.
func (f *Fleet) round(m *member, sessions Sessions, before []externalruntime.RelayHold) error {
	f.mu.Lock()
	control, relayID := m.control, m.spec.RelayID
	f.mu.Unlock()
	table, failure := f.poll(context.Background(), control, relayID)

	f.mu.Lock()
	if m.control != control {
		f.mu.Unlock()
		return nil // its address was corrected meanwhile; this answer is not its own
	}
	f.record(m, table, failure)
	lost, drain := m.lost, m.spec.Draining && table.State == relay.Accepting
	claimed := map[string]bool{}
	for place := range f.placing {
		if place.on == m {
			claimed[place.allocationID] = true
		}
	}
	f.mu.Unlock()

	after := f.on(m, sessions.RelayHolds(f.options.ProviderID))
	for _, hold := range after {
		claimed[hold.AllocationID] = true
	}
	failed, err := sessions.FailSessionsOnAllocations(verdicts(lost, table, failure, f.on(m, before), after))
	if err != nil {
		return fmt.Errorf("fail sessions of relay %s: %w", relayID, err)
	}
	for _, sessionID := range failed {
		f.options.Logger.Warn("session failed: its relay cannot carry it", "relay_id", relayID, "session_id", sessionID)
	}
	if failure == nil {
		f.order(m, control, drain, table, claimed)
	}
	return nil
}

func (f *Fleet) on(m *member, holds []externalruntime.RelayHold) []externalruntime.RelayHold {
	f.mu.Lock()
	defer f.mu.Unlock()
	var own []externalruntime.RelayHold
	for _, hold := range holds {
		if f.routes[hold.Endpoint] == m {
			own = append(own, hold)
		}
	}
	return own
}

func (f *Fleet) poll(ctx context.Context, control Control, relayID string) (table Table, err error) {
	if control == nil {
		return Table{}, errors.New("relay is not listed")
	}
	err = f.call(ctx, func(ctx context.Context) error {
		table, err = control.Table(ctx)
		return err
	})
	if err == nil {
		err = table.check(relayID)
	}
	if err != nil {
		return Table{}, err
	}
	return table, nil
}

func (f *Fleet) record(m *member, table Table, failure error) {
	now := f.options.Clock()
	m.polled = true
	if failure == nil {
		m.table, m.reached, m.lost, m.lastSeen, m.misses = table, true, false, now, 0
	} else {
		m.reached = false
		m.misses++
		m.lost = m.lost || (m.misses >= lossMisses && now.Sub(m.lastSeen) >= f.options.LossAfter)
	}
	if state := m.state(); state != m.logged {
		f.options.Logger.Info("relay state changed", "relay_id", m.spec.RelayID, "from", string(m.logged), "to", string(state), "reached", m.reached, "allocations", len(m.table.Allocations), "failure", m.table.Failure, "error", failure)
		m.logged = state
	}
}

// verdicts gives the reason to fail each session, by allocation.
func verdicts(lost bool, table Table, failure error, before, after []externalruntime.RelayHold) map[string]string {
	reasons := map[string]string{}
	reason := ""
	switch {
	case lost:
		reason = ReasonRelayLost
	case failure != nil:
		return nil
	case table.State == relay.Failed && table.Failure == relay.DrainDeadlineExceeded:
		reason = ReasonDrainDeadline
	case table.State == relay.Failed:
		reason = ReasonRelayFailed
	}
	if reason != "" {
		for _, hold := range after {
			reasons[hold.AllocationID] = reason
		}
		return reasons
	}
	for _, hold := range before {
		known := table.Allocations[hold.AllocationID]
		for _, player := range hold.Players {
			if !slices.Contains(known, player) {
				reasons[hold.AllocationID] = ReasonStateLost
			}
		}
	}
	return reasons
}

func (f *Fleet) order(m *member, control Control, drain bool, table Table, claimed map[string]bool) {
	if drain {
		if err := f.call(context.Background(), func(ctx context.Context) error { return control.Drain(ctx, f.options.DrainWithin) }); err != nil {
			f.options.Logger.Warn("relay drain order failed", "relay_id", table.RelayID, "error", err)
			return
		}
	}
	var unclaimed []string
	for allocationID := range table.Allocations {
		if !claimed[allocationID] && len(unclaimed) < maxCloses {
			unclaimed = append(unclaimed, allocationID)
		}
	}
	if len(unclaimed) == 0 {
		return
	}
	if err := f.call(context.Background(), func(ctx context.Context) error { return control.Close(ctx, unclaimed) }); err != nil {
		f.options.Logger.Warn("relay allocations could not be closed", "relay_id", table.RelayID, "allocations", len(unclaimed), "error", err)
		return // the next round finds them again
	}
	f.mu.Lock()
	m.table.Allocations = maps.Clone(m.table.Allocations) // the caller's table shares it
	for _, allocationID := range unclaimed {
		delete(m.table.Allocations, allocationID)
	}
	f.mu.Unlock()
	f.options.Logger.Info("relay allocations closed", "relay_id", table.RelayID, "allocation_ids", unclaimed)
}

// Free counts the places new sessions can take now.
func (f *Fleet) Free() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.free()
}

func (f *Fleet) free() int {
	free := 0
	for _, member := range f.members {
		if member.state() == relay.Accepting {
			free += member.free()
		}
	}
	return free
}

func (f *Fleet) watchHeadroom() {
	for _, m := range f.members {
		if !m.polled {
			return // not known yet
		}
	}
	free := f.free()
	starving := free < f.options.Headroom
	if starving == f.starving {
		return
	}
	f.starving = starving
	if starving {
		f.options.Logger.Warn("relay fleet is short of places: add a relay", "free", free, "headroom", f.options.Headroom)
	} else {
		f.options.Logger.Info("relay fleet has headroom again", "free", free, "headroom", f.options.Headroom)
	}
}
