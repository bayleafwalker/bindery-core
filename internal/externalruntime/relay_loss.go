package externalruntime

import "sort"

// FailSessionsWithLostRelay ends every live session placed on relayProviderID
// that is running or still holds a player's place. It is for a relay whose allocation table
// did not survive: a restarted in-process relay knows none of the transport
// keys (only their verifiers are persisted), so it drops every datagram while
// HTTP heartbeats would keep the match looking healthy. The match is not
// migrated; it fails, and whatever was captured is retained.
//
// A session that is not yet running and has no player in it (nobody enrolled,
// only observers, or every player gone) is left alone: a player can still join,
// and losing an observer must not fail a match that has not started.
//
// Call it before anything converges leases. After an outage longer than the
// client lease, convergence would otherwise fail a running session first and
// record the players, not the relay, as the cause. An admission window that
// lapsed is left to convergence: that session expired.
func (s *Service) FailSessionsWithLostRelay(relayProviderID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	before := s.snapshotLocked()
	var failed []string
	for id, session := range s.sessions {
		if session.Placement == nil || session.Placement.RelayProviderID != relayProviderID {
			continue
		}
		if session.Phase != SessionAdmitting && session.Phase != SessionReady && session.Phase != SessionRunning {
			continue
		}
		if session.Phase != SessionRunning && session.expiresAt.Before(now) {
			continue
		}
		if session.Phase != SessionRunning && !holdsPlayer(session) {
			continue
		}
		transitionSession(session, SessionFailed, "relay-allocator", "relay-state-lost", now)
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

// holdsPlayer reports whether any player is still enrolled and has not left.
func holdsPlayer(session *sessionRecord) bool {
	for _, enrollment := range session.enrollments {
		if enrollment.ClientClass != ClientPlayer {
			continue
		}
		switch enrollment.Phase {
		case EnrollmentRegistered, EnrollmentReady, EnrollmentActive:
			return true
		}
	}
	return false
}
