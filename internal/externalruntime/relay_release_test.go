package externalruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"
)

// releaseRig is a persistent service on a fake clock whose relay is a set of
// open allocations. The store and the relay can each be told to fail.
type releaseRig struct {
	t         *testing.T
	now       time.Time
	store     *flakyStore
	service   *Service
	open      map[string]bool // allocation id -> held by the relay
	delivered map[string]int
	refuse    bool
	next      int
	passes    int
}

// flakyStore keeps the encoded snapshot in memory, so a restart restores what
// was durable and nothing else.
type flakyStore struct {
	saved []byte
	fail  bool
}

func (s *flakyStore) Load() (serviceSnapshot, error) {
	if s.saved == nil {
		return emptyServiceSnapshot(), nil
	}
	var snapshot serviceSnapshot
	err := json.Unmarshal(s.saved, &snapshot)
	return snapshot, err
}

func (s *flakyStore) Save(snapshot serviceSnapshot) error {
	if s.fail {
		return errors.New("disk is full")
	}
	var err error
	s.saved, err = json.Marshal(snapshot)
	return err
}

func newReleaseRig(t *testing.T) *releaseRig {
	t.Helper()
	rig := &releaseRig{t: t, now: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC), store: &flakyStore{}, open: map[string]bool{}, delivered: map[string]int{}}
	rig.restart()
	return rig
}

// restart models a control part that stopped and came back while the relay
// kept its table.
func (r *releaseRig) restart() {
	r.t.Helper()
	service, err := OpenPersistentService(func(PlacementIntent) (PublicPlacement, error) {
		r.next++
		placement := *fixtureRelayPlacement()
		placement.RelayAllocationID = fmt.Sprintf("0198c2c3-4d5e-7f60-8123-%012x", r.next)
		r.open[placement.RelayAllocationID] = true
		return placement, nil
	}, r.store)
	if err != nil {
		r.t.Fatal(err)
	}
	service.clock = func() time.Time { return r.now }
	r.service = service
	service.SetRelayReleaser(func(_ context.Context, release RelayRelease) error {
		if r.refuse {
			return errors.New("relay did not answer")
		}
		delete(r.open, release.RelayAllocationID)
		r.delivered[release.RelayAllocationID]++
		return nil
	})
}

type releaseMatch struct {
	id, allocation string
	a, b           testEnrollmentSecrets
}

func (r *releaseRig) match(name string, run bool) releaseMatch {
	r.t.Helper()
	host := mustIdentity(r.t, r.service, name+"-host")
	guest := mustIdentity(r.t, r.service, name+"-guest")
	created, err := r.service.CreateSession(host.AccountToken, name, testSessionRequest())
	if err != nil {
		r.t.Fatal(err)
	}
	m := releaseMatch{id: created.PublicSession.SessionID, allocation: created.PublicSession.Placement.RelayAllocationID}
	m.a = mustEnroll(r.t, r.service, host.AccountToken, created.SessionJoinCredential, m.id, name+"-a", ClientPlayer)
	m.b = mustEnroll(r.t, r.service, guest.AccountToken, created.SessionJoinCredential, m.id, name+"-b", ClientPlayer)
	if run {
		for i, client := range []testEnrollmentSecrets{m.a, m.b} {
			reportReady(r.t, r.service, client, fmt.Sprintf("%s-ready-%d", name, i))
		}
		mustReport(r.t, r.service, m.a, name+"-start-a", "started")
		mustReport(r.t, r.service, m.b, name+"-start-b", "started")
	}
	return m
}

func (r *releaseRig) report(client testEnrollmentSecrets, id, kind string) error {
	_, err := r.service.Report(client.lease, client.id, id, LifecycleReportRequest{ReportID: id, Kind: kind})
	return err
}

// deliver runs one pass, late enough for any backoff to have ended.
func (r *releaseRig) deliver() (waiting bool) {
	r.passes++
	_, waiting = r.service.DeliverReleases(context.Background(), r.now.Add(time.Duration(r.passes)*time.Hour))
	return waiting
}

func (r *releaseRig) expect(m releaseMatch, open bool, deliveries int) {
	r.t.Helper()
	r.deliver()
	if r.open[m.allocation] != open || r.delivered[m.allocation] != deliveries {
		r.t.Fatalf("allocation open = %v after %d releases, want %v after %d", r.open[m.allocation], r.delivered[m.allocation], open, deliveries)
	}
}

func TestEveryWayASessionEndsReleasesItsRelayOnce(t *testing.T) {
	// Losing the relay takes the bystander on it down too.
	lapses := map[string]bool{"the relay state is lost": true}
	for name, end := range map[string]func(*releaseRig, releaseMatch){
		"all players exit": func(r *releaseRig, m releaseMatch) {
			mustReport(t, r.service, m.a, "exit-a", "exited")
			r.expect(m, true, 0) // one player is still in the match
			mustReport(t, r.service, m.b, "exit-b", "exited")
		},
		"a player fails": func(r *releaseRig, m releaseMatch) {
			mustReport(t, r.service, m.a, "fail-a", "failed")
		},
		"all players vanish": func(r *releaseRig, m releaseMatch) {
			if err := r.service.Converge(r.now.Add(3 * time.Minute)); err != nil {
				t.Fatal(err)
			}
		},
		"the relay state is lost": func(r *releaseRig, m releaseMatch) {
			if _, err := r.service.FailSessionsWithLostRelay(fixtureRelayPlacement().RelayProviderID); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseRig(t)
			m := r.match("ending", true)
			bystander := r.match("bystander", false)
			r.expect(m, true, 0)
			end(r, m)
			r.expect(m, false, 1)
			for i := 0; i < 3; i++ {
				if err := r.service.Converge(r.now); err != nil {
					t.Fatal(err)
				}
			}
			r.expect(m, false, 1)
			if !lapses[name] {
				r.expect(bystander, true, 0)
			}
		})
	}
}

func TestAdmissionThatExpiresReleasesItsRelay(t *testing.T) {
	r := newReleaseRig(t)
	m := r.match("lapsed", false)
	if err := r.service.Converge(r.now.Add(16 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	r.expect(m, false, 1)
}

func TestReleaseIsRetriedUntilTheRelayTakesIt(t *testing.T) {
	r := newReleaseRig(t)
	m := r.match("refused", true)
	r.refuse = true
	mustReport(t, r.service, m.a, "fail-a", "failed") // the session still ends
	r.expect(m, true, 0)
	r.refuse = false
	r.expect(m, false, 1)
}

// The control part stops after recording the end and before the relay heard of
// it, then again after the relay did.
func TestRestartRepeatsReleasesAndNothingElse(t *testing.T) {
	r := newReleaseRig(t)
	ended, running := r.match("ended", true), r.match("running", true)
	r.refuse = true
	mustReport(t, r.service, ended.a, "fail-a", "failed")
	r.deliver()
	r.refuse = false
	r.restart()
	r.expect(ended, false, 1)
	r.restart()
	r.expect(ended, false, 2)
	r.expect(running, true, 0)
}

// An end that could not be written down has not happened. Releasing for it
// would cut off a match the control plane still calls running.
func TestAnEndThatIsNotDurableDoesNotRelease(t *testing.T) {
	r := newReleaseRig(t)
	m := r.match("undurable", true)
	r.store.fail = true
	if err := r.report(m.a, "fail-a", "failed"); !hasCode(err, "STATE_PERSISTENCE_FAILED") {
		t.Fatalf("error = %v", err)
	}
	r.expect(m, true, 0)
	r.store.fail = false
	mustReport(t, r.service, m.a, "fail-a", "failed")
	r.expect(m, false, 1)
}

func TestASessionThatWasNotRecordedReleasesItsPlacement(t *testing.T) {
	r := newReleaseRig(t)
	host := mustIdentity(t, r.service, "unrecorded-host")
	r.store.fail = true
	if _, err := r.service.CreateSession(host.AccountToken, "unrecorded", testSessionRequest()); !hasCode(err, "STATE_PERSISTENCE_FAILED") {
		t.Fatalf("error = %v", err)
	}
	r.deliver()
	if len(r.open) != 0 {
		t.Fatalf("allocations left open: %v", r.open)
	}
}

// A client that had not reported ready when its session failed can still
// report. That must not bring back a session whose relay is gone, and a late
// ready must not take a running session back to ready.
func TestLateReadyDoesNotMoveASessionBack(t *testing.T) {
	r := newReleaseRig(t)
	m := r.match("late", false)
	reportReady(t, r.service, m.b, "ready-b")
	if _, err := r.service.FailSessionsWithLostRelay(fixtureRelayPlacement().RelayProviderID); err != nil {
		t.Fatal(err)
	}
	reportReady(t, r.service, m.a, "ready-a")
	mustReport(t, r.service, m.a, "start-a", "started")
	session, err := r.service.GetSession(m.id)
	if err != nil {
		t.Fatal(err)
	}
	if session.Phase != SessionFailed {
		t.Fatalf("phase = %s, want failed", session.Phase)
	}
}

// Random lifecycles with a store and a relay that fail at any point and a
// control part that restarts at any point. At every step a live session keeps
// its allocation; once faults stop, only live sessions hold one.
func TestReleasePropertiesUnderFaults(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		r := newReleaseRig(t)
		random := rand.New(rand.NewSource(seed))
		var matches []releaseMatch
		check := func(settled bool) {
			t.Helper()
			live := map[string]bool{}
			for _, session := range r.service.sessions {
				if !session.Phase.terminal() {
					live[session.Placement.RelayAllocationID] = true
				}
			}
			for allocation := range live {
				if !r.open[allocation] {
					t.Fatalf("seed %d: a live session lost its allocation", seed)
				}
			}
			if settled && len(live) != len(r.open) {
				t.Fatalf("seed %d: %d allocations open for %d live sessions", seed, len(r.open), len(live))
			}
		}
		for step := 0; step < 60; step++ {
			switch op := random.Intn(10); {
			case op < 2 && !r.store.fail:
				matches = append(matches, r.match(fmt.Sprintf("s%d-%d", seed, step), random.Intn(2) == 0))
			case op < 6 && len(matches) > 0:
				m := matches[random.Intn(len(matches))]
				client := []testEnrollmentSecrets{m.a, m.b}[random.Intn(2)]
				kind := []string{"ready", "started", "exited", "failed"}[random.Intn(4)]
				_ = r.report(client, fmt.Sprintf("r%d", step), kind)
			case op == 6:
				r.now = r.now.Add(time.Duration(random.Intn(90)) * time.Second)
				_ = r.service.Converge(r.now)
			case op == 7:
				r.store.fail = !r.store.fail
			case op == 8:
				r.refuse = !r.refuse
			case op == 9:
				r.restart()
			}
			if random.Intn(3) == 0 {
				r.deliver()
			}
			check(false)
		}
		r.store.fail, r.refuse = false, false
		if err := r.service.Converge(r.now); err != nil {
			t.Fatal(err)
		}
		for waiting := true; waiting; {
			waiting = r.deliver()
		}
		check(true)
	}
}

// A relay that does not answer must cost nobody but itself.
func TestASlowRelayDoesNotHoldTheService(t *testing.T) {
	r := newReleaseRig(t)
	calls := 0
	entered, leave := make(chan struct{}), make(chan struct{})
	r.service.SetRelayReleaser(func(ctx context.Context, release RelayRelease) error {
		if calls++; calls == 1 {
			close(entered)
			<-leave
		}
		if _, limited := ctx.Deadline(); !limited {
			t.Error("the call has no time limit")
		}
		return errors.New("no answer")
	})
	ended, running := r.match("ended", true), r.match("running", true)
	mustReport(t, r.service, ended.a, "fail-a", "failed")
	done := make(chan time.Time)
	go func() {
		next, _ := r.service.DeliverReleases(context.Background(), r.now)
		done <- next
	}()
	<-entered
	if _, err := r.service.Heartbeat(running.a.lease, running.a.id); err != nil { // blocks if locked
		t.Fatal(err)
	}
	close(leave)
	next := <-done
	if wait := next.Sub(r.now); wait < releaseBackoff || wait > releaseBackoff+10*time.Second {
		t.Fatalf("first retry after %s", wait)
	}
	for i := 0; i < 5; i++ { // requests do not hurry it
		if _, err := r.service.Heartbeat(running.a.lease, running.a.id); err != nil {
			t.Fatal(err)
		}
		r.service.DeliverReleases(context.Background(), r.now)
	}
	if calls != 1 {
		t.Fatalf("%d calls before the backoff ended", calls)
	}
	previous := time.Duration(0)
	for i := 0; i < 10; i++ {
		at := next
		next, _ = r.service.DeliverReleases(context.Background(), at)
		wait := next.Sub(at)
		if wait < previous || wait > releaseBackoffMax+time.Second {
			t.Fatalf("retry %d after %s, previous %s", i, wait, previous)
		}
		previous = wait.Truncate(time.Second)
	}
	if previous != releaseBackoffMax {
		t.Fatalf("backoff settled at %s", previous)
	}
}

func TestAnUnusableOrReusedPlacementIsRefused(t *testing.T) {
	var placement PublicPlacement
	service := NewServiceWithPlacementAllocator(func(PlacementIntent) (PublicPlacement, error) { return placement, nil })
	var released []string
	service.SetRelayReleaser(func(_ context.Context, release RelayRelease) error {
		released = append(released, release.RelayAllocationID)
		return nil
	})
	host := mustIdentity(t, service, "placement-host")
	create := func(name string) error {
		_, err := service.CreateSession(host.AccountToken, name, testSessionRequest())
		service.DeliverReleases(context.Background(), time.Now())
		return err
	}
	placement = uniqueRelayPlacement()
	if err := create("first"); err != nil {
		t.Fatal(err)
	}
	if err := create("reused"); !hasCode(err, "PLACEMENT_INVALID") || len(released) != 0 {
		t.Fatalf("reused allocation: err = %v, released %v", err, released)
	}
	placement = uniqueRelayPlacement()
	placement.RelayEndpoint = "nowhere"
	if err := create("invalid"); !hasCode(err, "PLACEMENT_INVALID") || !slices.Equal(released, []string{placement.RelayAllocationID}) {
		t.Fatalf("invalid placement: err = %v, released %v", err, released)
	}
}

func TestAPlayerWhoNeverReadiedDoesNotEndTheMatch(t *testing.T) {
	for name, test := range map[string]struct {
		leaver bool // a ready player has left, so the match is below its required number
		want   SessionPhase
	}{
		"enough ready players": {false, SessionRunning},
		"too few":              {true, SessionFailed},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseRig(t)
			host := mustIdentity(t, r.service, "idle-host")
			request := testSessionRequest()
			request.ParticipantPolicy = ParticipantPolicy{RequiredPlayers: 2, MaximumPlayers: 3}
			created, err := r.service.CreateSession(host.AccountToken, "idle", request)
			if err != nil {
				t.Fatal(err)
			}
			id := created.PublicSession.SessionID
			var players []testEnrollmentSecrets
			for _, seat := range []string{"a", "b", "idle"} {
				players = append(players, mustEnroll(t, r.service, host.AccountToken, created.SessionJoinCredential, id, seat, ClientPlayer))
			}
			for i, player := range players[:2] {
				reportReady(t, r.service, player, fmt.Sprint("ready", i))
			}
			for i, player := range players[:2] {
				mustReport(t, r.service, player, fmt.Sprint("start", i), "started")
			}
			if test.leaver {
				mustReport(t, r.service, players[1], "exit", "exited")
			}
			r.now = r.now.Add(90 * time.Second)
			for _, player := range players[:2] {
				if _, err := r.service.Heartbeat(player.lease, player.id); err != nil && !test.leaver {
					t.Fatal(err)
				}
			}
			r.now = r.now.Add(60 * time.Second) // the idle player's lease is over
			session, err := r.service.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if session.Phase != test.want {
				t.Fatalf("phase = %s, want %s", session.Phase, test.want)
			}
			idle, err := r.service.GetEnrollment(players[2].id)
			if err != nil || idle.Phase != EnrollmentExpired {
				t.Fatalf("idle player = %s, err = %v", idle.Phase, err)
			}
			if !test.leaver { // the existing rule still holds for the others
				r.now = r.now.Add(3 * time.Minute)
				if session, err = r.service.GetSession(id); err != nil || session.Phase != SessionFailed {
					t.Fatalf("after a ready player vanished: %s, err = %v", session.Phase, err)
				}
			}
		})
	}
}

// Relays are asked without the service lock, so anything can happen to a
// session meanwhile. Two identical requests make one session, and the place the
// second one took is given back.
func TestIdenticalCreationsAtOnceMakeOneSession(t *testing.T) {
	r := newReleaseRig(t)
	host := mustIdentity(t, r.service, "twice-host")
	allocate, nested := r.service.placementAllocator, false
	var inner CreateSessionResponse
	r.service.placementAllocator = func(intent PlacementIntent) (PublicPlacement, error) {
		if !nested {
			nested = true
			var err error
			if inner, err = r.service.CreateSession(host.AccountToken, "twice", testSessionRequest()); err != nil {
				t.Error(err)
			}
		}
		return allocate(intent)
	}
	outer, err := r.service.CreateSession(host.AccountToken, "twice", testSessionRequest())
	if err != nil || outer.PublicSession.SessionID != inner.PublicSession.SessionID {
		t.Fatalf("sessions %q and %q, err = %v", outer.PublicSession.SessionID, inner.PublicSession.SessionID, err)
	}
	r.deliver()
	if len(r.open) != 1 || !r.open[inner.PublicSession.Placement.RelayAllocationID] {
		t.Fatalf("open allocations: %v", r.open)
	}
}

// The session ends, and its relay is told, while a client is being admitted.
// The admission opens the allocation again, so it must be closed again, also
// when that second release is queued during the first.
func TestASessionThatEndsDuringAnAdmissionLeavesNothingOpen(t *testing.T) {
	r := newReleaseRig(t)
	m := r.match("closing", false)
	created := r.service.sessions[m.id]
	created.ParticipantPolicy.MaximumPlayers = 3
	guest := mustIdentity(t, r.service, "closing-late")
	join, verifier, err := newCredential()
	if err != nil {
		t.Fatal(err)
	}
	created.joinVerifier = verifier
	r.service.SetRelayAdmitter(func(a RelayAdmission) error {
		if err := r.report(m.a, "fail-a", "failed"); err != nil {
			t.Error(err)
		}
		r.deliver()
		if r.open[a.RelayAllocationID] {
			t.Error("the first release did not arrive")
		}
		r.open[a.RelayAllocationID] = true
		return nil
	})
	request := EnrollmentRequest{ClientInstanceID: "closing-late", ClientClass: ClientPlayer, Adapter: AdapterRef{ID: "bindery.ra2-adapter", Version: "0.1.0"}, Compatibility: ClientHashes{GameHash: testHashA, ModHash: testHashA, MapHash: testHashB}}
	if _, err := r.service.Enroll(guest.AccountToken, join, m.id, "closing-late", request); !hasCode(err, "SESSION_NOT_ADMITTING") {
		t.Fatalf("error = %v", err)
	}
	r.expect(m, false, 2)
}

func TestAReleaseQueuedDuringItsOwnDeliveryIsDeliveredAgain(t *testing.T) {
	r := newReleaseRig(t)
	m := r.match("again", true)
	mustReport(t, r.service, m.a, "fail-a", "failed")
	calls := 0
	r.service.SetRelayReleaser(func(context.Context, RelayRelease) error {
		if calls++; calls == 1 {
			r.service.mu.Lock()
			r.service.abandonPlacementLocked(r.service.sessions[m.id].Placement, r.now)
			r.service.mu.Unlock()
		}
		return nil
	})
	r.deliver()
	if r.deliver(); calls != 2 {
		t.Fatalf("%d deliveries, want 2", calls)
	}
}
