package externalruntime

import "sort"

// FailSessionsWithLostRelay ends every live session placed on relayProviderID
// that has already admitted clients. It is for a relay whose allocation table
// did not survive: a restarted in-process relay knows none of the transport
// keys (only their verifiers are persisted), so it drops every datagram while
// HTTP heartbeats would keep the match looking healthy. The match is not
// migrated; it fails, and whatever was captured is retained.
//
// A session nobody has enrolled in is left alone: its allocation is created on
// first admission, so it has lost nothing.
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
