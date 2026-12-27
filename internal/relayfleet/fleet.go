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
	"net"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/externalruntime"
	"github.com/bayleafwalker/bindery-core/internal/relay"
)

// Spec is one relay as the operator lists it.
type Spec struct {
	RelayID string `json:"relay_id"`
	Region  string `json:"region"`
	// Endpoint is the UDP address clients are sent to. It identifies the relay
	// in every placement, so two relays may not share one, and a relay's
	// endpoint may not change while it carries sessions.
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
	CallTimeout time.Duration // one control call; session creation waits for it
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
// could lose; Reconcile rebuilds it from the relays and the sessions.
//
// Call SetRelays and Reconcile from one goroutine. The other methods may be
// called from any, at any time.
type Fleet struct {
	options Options
	dial    func(Spec) Control
	wake    chan struct{}

	mu       sync.Mutex
	members  map[string]*member // by endpoint
	digest   string
	starving bool
}

func New(options Options, dial func(Spec) Control) *Fleet {
	return &Fleet{options: options, dial: dial, wake: make(chan struct{}, 1), members: make(map[string]*member)}
}

// SetRelays replaces the relay list. Adding a relay adds capacity from its
// first answered poll. A relay taken off the list is drained and forgotten once
// it holds nothing.
func (f *Fleet) SetRelays(specs []Spec) {
	encoded, _ := json.Marshal(specs)
	digest := sha256.Sum256(encoded)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digest = "sha256:" + hex.EncodeToString(digest[:])
	listed := map[string]bool{}
	for _, spec := range specs {
		listed[spec.Endpoint] = true
		existing, ok := f.members[spec.Endpoint]
		if ok && existing.control != nil && existing.spec.ControlURL == spec.ControlURL && existing.spec.RelayID == spec.RelayID {
			existing.spec = spec
			continue
		}
		f.members[spec.Endpoint] = &member{spec: spec, control: f.dial(spec), lastSeen: f.options.Clock()}
	}
	for endpoint, existing := range f.members {
		if existing.unlisted = !listed[endpoint]; existing.unlisted {
			existing.spec.Draining = true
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
func (f *Fleet) Allocate(allocationID string, request relay.PlacementRequest) (Placed, error) {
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
		slices.SortFunc(candidates, func(a, b relay.Candidate) int { return bytes.Compare([]byte(a.RelayID), []byte(b.RelayID)) })
		decision, err := relay.ChoosePlacement(request, candidates)
		if err != nil {
			f.mu.Unlock()
			return Placed{Decision: decision}, err
		}
		var chosen *member
		for _, member := range f.members {
			if !member.unlisted && member.spec.RelayID == decision.RelayID {
				chosen = member
			}
		}
		control, digest := chosen.control, f.digest
		f.mu.Unlock()

		err = f.call(func(ctx context.Context) error { return control.Reserve(ctx, allocationID, f.options.Lease) })

		// Every failure leaves the chosen relay ineligible, so this ends.
		f.mu.Lock()
		switch {
		case err == nil:
			chosen.hold(allocationID)
			f.mu.Unlock()
			return Placed{Decision: decision, Endpoint: chosen.spec.Endpoint, ConfigDigest: digest}, nil
		case errors.Is(err, relay.ErrAtCapacity):
			chosen.table.MaxAllocations = 0
		case errors.Is(err, relay.ErrNotAccepting):
			chosen.table.State = relay.Draining
		default:
			// It may hold the place or not. Reconcile closes it if it does.
			chosen.reached = false
		}
		f.mu.Unlock()
		f.options.Logger.Warn("relay refused a placement", "relay_id", decision.RelayID, "allocation_id", allocationID, "error", err)
	}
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
	member, ok := f.members[endpoint]
	if !ok || member.control == nil || !member.reached {
		f.mu.Unlock()
		return relay.ErrRelayUnavailable // known already; do not make the caller wait for it
	}
	control := member.control
	f.mu.Unlock()
	err := f.call(func(ctx context.Context) error {
		return control.Admit(ctx, allocationID, clientID, key, f.options.Lease)
	})
	if err != nil && !isRefusal(err) {
		f.mu.Lock()
		member.reached = false
		f.mu.Unlock()
	}
	return err
}

func isRefusal(err error) bool {
	return errors.Is(err, relay.ErrAtCapacity) || errors.Is(err, relay.ErrNotAccepting) || errors.Is(err, errRejected)
}

func (f *Fleet) call(do func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), f.options.CallTimeout)
	defer cancel()
	return do(ctx)
}

// Release asks for a reconciliation soon. The session is already over, so
// Reconcile will find its allocation unclaimed and close it; there is nothing
// to remember, and nothing to lose if this process stops here.
func (f *Fleet) Release() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// Woken delivers after a Release.
func (f *Fleet) Woken() <-chan struct{} { return f.wake }

// Reconcile makes the relays and the sessions agree: it fails sessions whose
// relay cannot carry them any more, closes allocations no session claims, and
// orders drains.
//
// The claims are read on both sides of the tables. A claim from before must be
// in the table, or the relay lost it. An allocation in the table must be
// claimed after, or nobody owns it; a session being created meanwhile holds
// the service lock until it is recorded, so its claim is seen.
func (f *Fleet) Reconcile(sessions Sessions) error {
	before := sessions.RelayHolds(f.options.ProviderID)
	f.adopt(before)

	f.mu.Lock()
	polled := make([]*member, 0, len(f.members))
	for _, member := range f.members {
		polled = append(polled, member)
	}
	f.mu.Unlock()
	tables := make([]Table, len(polled))
	failures := make([]error, len(polled))
	var group sync.WaitGroup
	for i, member := range polled {
		group.Add(1)
		go func() {
			defer group.Done()
			tables[i], failures[i] = f.poll(member)
		}()
	}
	group.Wait()

	after := sessions.RelayHolds(f.options.ProviderID)
	// By endpoint too: a placement retried after a lost answer leaves the same
	// allocation id on a relay the session does not use.
	claimed := make(map[claim]bool, len(after))
	for _, hold := range after {
		claimed[claim{hold.Endpoint, hold.AllocationID}] = true
	}
	reasons := map[string]string{}
	for i, member := range polled {
		f.record(member, tables[i], failures[i])
		f.judge(member, tables[i], failures[i], before, after, reasons)
	}
	failed, err := sessions.FailSessionsOnAllocations(reasons)
	if err != nil {
		return fmt.Errorf("fail sessions of lost relays: %w", err)
	}
	for _, sessionID := range failed {
		f.options.Logger.Warn("session failed: its relay cannot carry it", "session_id", sessionID)
	}
	for i, member := range polled {
		if failures[i] != nil {
			continue
		}
		group.Add(1)
		go func() {
			defer group.Done()
			f.order(member, tables[i], claimed)
		}()
	}
	group.Wait()
	f.forget(after)
	f.watchHeadroom()
	return nil
}

// adopt gives every endpoint that sessions name a member. After a restart with
// a changed list such a relay cannot be asked anything, but its sessions must
// still end like those of any relay that stopped answering.
func (f *Fleet) adopt(holds []externalruntime.RelayHold) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, hold := range holds {
		if _, ok := f.members[hold.Endpoint]; !ok {
			f.members[hold.Endpoint] = &member{spec: Spec{RelayID: "unlisted@" + hold.Endpoint, Endpoint: hold.Endpoint, Draining: true}, unlisted: true, lastSeen: f.options.Clock()}
		}
	}
}

func (f *Fleet) poll(m *member) (Table, error) {
	if m.control == nil {
		return Table{}, errors.New("relay is not listed")
	}
	var table Table
	err := f.call(func(ctx context.Context) (err error) {
		table, err = m.control.Table(ctx)
		return err
	})
	if err == nil && table.RelayID != m.spec.RelayID {
		err = fmt.Errorf("control address answers as relay %q", table.RelayID)
	}
	return table, err
}

func (f *Fleet) record(m *member, table Table, failure error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.options.Clock()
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

func (f *Fleet) judge(m *member, table Table, failure error, before, after []externalruntime.RelayHold, reasons map[string]string) {
	f.mu.Lock()
	lost := m.lost
	f.mu.Unlock()
	reason := ""
	switch {
	case lost:
		reason = ReasonRelayLost
	case failure == nil && table.State == relay.Failed && table.Failure == relay.DrainDeadlineExceeded:
		reason = ReasonDrainDeadline
	case failure == nil && table.State == relay.Failed:
		reason = ReasonRelayFailed
	}
	if reason != "" {
		for _, hold := range after {
			if hold.Endpoint == m.spec.Endpoint {
				reasons[hold.AllocationID] = reason
			}
		}
		return
	}
	if failure != nil {
		return
	}
	for _, hold := range before {
		if hold.Endpoint != m.spec.Endpoint {
			continue
		}
		known := table.Allocations[hold.AllocationID]
		for _, player := range hold.Players {
			if !slices.Contains(known, player) {
				reasons[hold.AllocationID] = ReasonStateLost
			}
		}
	}
}

type claim struct{ endpoint, allocationID string }

func (f *Fleet) order(m *member, table Table, claimed map[claim]bool) {
	f.mu.Lock()
	drain := m.spec.Draining && table.State == relay.Accepting
	f.mu.Unlock()
	if drain {
		if err := f.call(func(ctx context.Context) error { return m.control.Drain(ctx, f.options.DrainWithin) }); err != nil {
			f.options.Logger.Warn("relay drain order failed", "relay_id", m.spec.RelayID, "error", err)
			return
		}
	}
	for allocationID := range table.Allocations {
		if claimed[claim{m.spec.Endpoint, allocationID}] {
			continue
		}
		if err := f.call(func(ctx context.Context) error { return m.control.Close(ctx, allocationID) }); err != nil {
			f.options.Logger.Warn("relay allocation could not be closed", "relay_id", m.spec.RelayID, "allocation_id", allocationID, "error", err)
			return // the next round finds it again
		}
		f.mu.Lock()
		if _, held := m.table.Allocations[allocationID]; held {
			allocations := make(map[string][]string, len(m.table.Allocations))
			for id, clients := range m.table.Allocations {
				if id != allocationID {
					allocations[id] = clients
				}
			}
			m.table.Allocations = allocations
		}
		f.mu.Unlock()
		f.options.Logger.Info("relay allocation closed", "relay_id", m.spec.RelayID, "allocation_id", allocationID)
	}
}

// forget drops relays that are off the list and carry nothing.
func (f *Fleet) forget(holds []externalruntime.RelayHold) {
	f.mu.Lock()
	defer f.mu.Unlock()
	used := map[string]bool{}
	for _, hold := range holds {
		used[hold.Endpoint] = true
	}
	for endpoint, member := range f.members {
		if member.unlisted && !used[endpoint] && (member.lost || member.control == nil || (member.reached && len(member.table.Allocations) == 0)) {
			delete(f.members, endpoint)
			f.options.Logger.Info("relay forgotten", "relay_id", member.spec.RelayID)
		}
	}
}

// Free counts the places new sessions can take now.
func (f *Fleet) Free() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	free := 0
	for _, member := range f.members {
		if member.state() == relay.Accepting {
			free += member.free()
		}
	}
	return free
}

func (f *Fleet) watchHeadroom() {
	free := f.Free()
	f.mu.Lock()
	changed := f.starving != (free < f.options.Headroom)
	f.starving = free < f.options.Headroom
	starving := f.starving
	f.mu.Unlock()
	if changed && starving {
		f.options.Logger.Warn("relay fleet is short of places: add a relay", "free", free, "headroom", f.options.Headroom)
	} else if changed {
		f.options.Logger.Info("relay fleet has headroom again", "free", free, "headroom", f.options.Headroom)
	}
}
