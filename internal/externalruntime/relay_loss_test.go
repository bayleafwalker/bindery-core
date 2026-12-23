package externalruntime

import (
	"slices"
	"testing"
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
	for id, want := range map[string]SessionPhase{admitted.PublicSession.SessionID: SessionFailed, empty.PublicSession.SessionID: SessionCreated} {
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
