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
func (s *Service) FailSessionsWithLostRelay(relayProviderID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if err := s.convergeAndPersistLocked(now); err != nil {
		return nil, err
	}
	before := s.snapshotLocked()
	var failed []string
	for id, session := range s.sessions {
		if session.Placement == nil || session.Placement.RelayProviderID != relayProviderID {
			continue
		}
		if session.Phase != SessionAdmitting && session.Phase != SessionReady && session.Phase != SessionRunning {
			continue
		}
		transitionSession(session, SessionFailed, "relay-allocator", "relay-state-lost", now)
		s.syncExecutionLocked(session, now)
		failed = append(failed, id)
	}
	if len(failed) == 0 {
		return nil, nil
	}
	sort.Strings(failed)
	if err := s.commitLocked(before); err != nil {
		return nil, err
	}
	return failed, nil
}
