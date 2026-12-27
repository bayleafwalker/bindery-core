package externalruntime

import (
	"slices"
	"sort"
	"time"
)

// RelayHold is a live session's claim on a relay.
type RelayHold struct {
	AllocationID string
	Endpoint     string
	// Players are the clients the relay must know the transport keys of for
	// the match to go on. A session with none has not begun, and a relay that
	// lost its table can still take it.
	Players []string
}

// RelayHolds lists the claims of every session that is not over and is placed
// on relayProviderID. Because an enrollment admits to the relay and commits
// under one lock, a relay asked for its table after this returns must know
// every player listed here.
func (s *Service) RelayHolds(relayProviderID string) []RelayHold {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var holds []RelayHold
	for _, session := range s.sessions {
		if session.Placement == nil || session.Placement.RelayProviderID != relayProviderID || session.Phase.terminal() {
			continue
		}
		holds = append(holds, RelayHold{
			AllocationID: session.Placement.RelayAllocationID,
			Endpoint:     session.Placement.RelayEndpoint,
			Players:      heldPlayers(session),
		})
	}
	return holds
}

// FailSessionsWithLostRelay ends every live session placed on relayProviderID
// that is running or still holds a player's place. It is for a relay whose
// allocation table did not survive: a restarted in-process relay knows none of
// the transport keys (only their verifiers are persisted), so it drops every
// datagram while HTTP heartbeats would keep the match looking healthy. The
// match is not migrated; it fails, and whatever was captured is retained.
//
// Call it before anything converges leases. After an outage longer than the
// client lease, convergence would otherwise fail a running session first and
// record the players, not the relay, as the cause.
func (s *Service) FailSessionsWithLostRelay(relayProviderID string) ([]string, error) {
	return s.failRelaySessions(func(placement *PublicPlacement) string {
		if placement.RelayProviderID != relayProviderID {
			return ""
		}
		return "relay-state-lost"
	})
}

// FailSessionsOnAllocations is FailSessionsWithLostRelay for named relay
// allocations, each with the reason to record.
func (s *Service) FailSessionsOnAllocations(reasons map[string]string) ([]string, error) {
	if len(reasons) == 0 {
		return nil, nil
	}
	return s.failRelaySessions(func(placement *PublicPlacement) string {
		return reasons[placement.RelayAllocationID]
	})
}

// failRelaySessions fails the sessions reason names one for.
//
// A session that is not yet running and has no player in it (nobody enrolled,
// only observers, or every player gone) is left alone: a player can still join,
// and losing an observer must not fail a match that has not started. An
// admission window that lapsed is left to convergence: that session expired.
func (s *Service) failRelaySessions(reason func(*PublicPlacement) string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	before := s.snapshotLocked()
	var failed []string
	for id, session := range s.sessions {
		if session.Placement == nil || !relayLossFails(session, now) {
			continue
		}
		why := reason(session.Placement)
		if why == "" {
			continue
		}
		transitionSession(session, SessionFailed, "relay-allocator", why, now)
		s.syncExecutionLocked(session, now)
		failed = append(failed, id)
	}
	sort.Strings(failed)
	if !s.convergeLocked(now) && len(failed) == 0 {
		return nil, nil
	}
	if err := s.commitLocked(before); err != nil {
		return nil, err
	}
	return failed, nil
}

func relayLossFails(session *sessionRecord, now time.Time) bool {
	switch session.Phase {
	case SessionRunning:
		return true
	case SessionAdmitting, SessionReady:
		return !session.expiresAt.Before(now) && len(heldPlayers(session)) > 0
	}
	return false
}

// heldPlayers lists the players still enrolled who have not left.
func heldPlayers(session *sessionRecord) []string {
	var players []string
	for id, enrollment := range session.enrollments {
		if enrollment.ClientClass != ClientPlayer {
			continue
		}
		switch enrollment.Phase {
		case EnrollmentRegistered, EnrollmentReady, EnrollmentActive:
			players = append(players, id)
		}
	}
	slices.Sort(players)
	return players
}
