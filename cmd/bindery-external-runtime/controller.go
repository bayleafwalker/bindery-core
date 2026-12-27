package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/bayleafwalker/bindery-core/pkg/relayv1"
)

// claimState makes this process the only control plane on a state file and
// returns the identity that belongs to it. Each process holds the whole state
// in memory, so a second one would release matches the first calls running.
//
// The claim is an advisory lock and ends with the process, however it ends. It
// reaches as far as the filesystem's locks do. The identity is kept in the lock
// file, so it survives a restart and is lost with the volume, as the sessions
// are. Keep the file open for as long as the claim must hold.
func claimState(statePath string) (identity string, claim *os.File, err error) {
	if statePath == "" {
		return "", nil, errors.New("state path is required")
	}
	file, err := os.OpenFile(statePath+".controller", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return "", nil, fmt.Errorf("claim control state: %w", err)
	}
	defer func() {
		if err != nil {
			file.Close()
		}
	}()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return "", nil, fmt.Errorf("another control plane is using %s: %w", statePath, err)
	}
	encoded, err := io.ReadAll(io.LimitReader(file, 128))
	if err != nil {
		return "", nil, fmt.Errorf("read control plane identity: %w", err)
	}
	identity = strings.TrimSpace(string(encoded))
	if identity == "" {
		if identity, err = newUUIDv4(); err != nil {
			return "", nil, err
		}
		if _, err := file.WriteAt([]byte(identity+"\n"), 0); err != nil {
			return "", nil, fmt.Errorf("write control plane identity: %w", err)
		}
		if err := file.Sync(); err != nil {
			return "", nil, fmt.Errorf("write control plane identity: %w", err)
		}
	}
	if _, err := relayv1.PeekMustUUID(identity); err != nil {
		return "", nil, fmt.Errorf("control plane identity in %s.controller is damaged: %w", statePath, err)
	}
	return identity, file, nil
}
