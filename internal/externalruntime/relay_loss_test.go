package externalruntime

import (
	"slices"
	"testing"
	"time"
)

func TestFailSessionsWithLostRelayFailsOnlyAdmittedSessionsOnThatProvider(t *testing.T) {
	provider := fixtureRelayPlacement().RelayProviderID
	service := NewServiceWithPlacementAllocator(func(PlacementIntent) (PublicPlacement, error) {
		return *fixtureRelayPlacement(), nil
	})
	host := mustIdentity(t, service, "relay-loss-host")
	newSession := func(name string) CreateSessionResponse {
		created, err := service.CreateSession(host.AccountToken, name, testSessionRequest())
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	empty, admitted := newSession("empty"), newSession("admitted")
	watched, left := newSession("watched"), newSession("left")
	mustEnroll(t, service, host.AccountToken, watched.SessionJoinCredential, watched.PublicSession.SessionID, "client-o", ClientObserver)
	gone := mustEnroll(t, service, host.AccountToken, left.SessionJoinCredential, left.PublicSession.SessionID, "client-x", ClientPlayer)
	reportReady(t, service, gone, "ready-x")
	mustReport(t, service, gone, "exit-x", "exited")
	mustEnroll(t, service, host.AccountToken, admitted.SessionJoinCredential, admitted.PublicSession.SessionID, "client-a", ClientPlayer)

	if failed, err := service.FailSessionsWithLostRelay("another-provider"); err != nil || len(failed) != 0 {
		t.Fatalf("other provider: failed=%v err=%v", failed, err)
	}
	failed, err := service.FailSessionsWithLostRelay(provider)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(failed, []string{admitted.PublicSession.SessionID}) {
		t.Fatalf("failed = %v", failed)
	}
	for id, want := range map[string]SessionPhase{
		admitted.PublicSession.SessionID: SessionFailed,
		empty.PublicSession.SessionID:    SessionCreated,
		watched.PublicSession.SessionID:  SessionAdmitting,
		left.PublicSession.SessionID:     SessionAdmitting,
	} {
		session, err := service.GetSession(id)
		if err != nil {
			t.Fatal(err)
		}
		if session.Phase != want {
			t.Fatalf("session %s phase = %s, want %s", id, session.Phase, want)
		}
	}
	if again, err := service.FailSessionsWithLostRelay(provider); err != nil || len(again) != 0 {
		t.Fatalf("second sweep: failed=%v err=%v", again, err)
	}
}

func TestFailSessionsWithLostRelayNamesTheRelayAfterALongOutage(t *testing.T) {
	service := NewServiceWithPlacementAllocator(func(PlacementIntent) (PublicPlacement, error) {
		return *fixtureRelayPlacement(), nil
	})
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	service.clock = func() time.Time { return now }
	host := mustIdentity(t, service, "relay-outage-host")
	created, err := service.CreateSession(host.AccountToken, "outage", testSessionRequest())
	if err != nil {
		t.Fatal(err)
	}
	lapsed, err := service.CreateSession(host.AccountToken, "lapsed", testSessionRequest())
	if err != nil {
		t.Fatal(err)
	}
	join, id := created.SessionJoinCredential, created.PublicSession.SessionID
	a := mustEnroll(t, service, host.AccountToken, join, id, "client-a", ClientPlayer)
	b := mustEnroll(t, service, mustIdentity(t, service, "relay-outage-guest").AccountToken, join, id, "client-b", ClientPlayer)
	reportReady(t, service, a, "ready-a")
	reportReady(t, service, b, "ready-b")
	mustReport(t, service, a, "start-a", "started")
	mustEnroll(t, service, host.AccountToken, lapsed.SessionJoinCredential, lapsed.PublicSession.SessionID, "client-c", ClientPlayer)

	now = lapsed.ExpiresAt.Add(time.Hour)
	failed, err := service.FailSessionsWithLostRelay(fixtureRelayPlacement().RelayProviderID)
	if err != nil || !slices.Equal(failed, []string{id}) {
		t.Fatalf("failed = %v, err = %v", failed, err)
	}
	session, err := service.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if last := session.Transitions[len(session.Transitions)-1]; last.Reason != "relay-state-lost" {
		t.Fatalf("reason = %s", last.Reason)
	}
	other, err := service.GetSession(lapsed.PublicSession.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if other.Phase != SessionExpired {
		t.Fatalf("lapsed admission phase = %s, want expired", other.Phase)
	}
}
