//go:build !darwin && !linux

package mux

import (
	"errors"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

type splitOrigin struct {
	Mux     string
	Server  string
	Window  string
	Origin  string
	RootPID int
	FgPID   int
}

type splitHandoffHooks struct {
	Revalidate func() error
	Confirm    func(viewerPID int) error
}

type splitPeerAttach struct {
	host     config.Host
	id       string
	mode     string
	endpoint string
	argv     []string
}

func SplitHandoffDir(bool) (string, error) {
	return "", errors.New("split handoff is unsupported on this platform")
}

func ExecPeerPopupView(_, _, _, _, _ string) error {
	return errors.New("peer split handoff is unsupported on this platform")
}

func ExecPeerSplitAttach(_, _, _, _ string) error {
	return errors.New("peer split handoff is unsupported on this platform")
}

func trySplitHandoff(splitOrigin, *popupVisit, splitHandoffHooks) (bool, error) {
	return false, nil
}

func trySplitPeerAttach(splitOrigin, splitPeerAttach, splitHandoffHooks) (bool, int, error) {
	return false, 0, nil
}

func verifyOriginShellProcess(int, int) (int64, time.Time, bool) { return 0, time.Time{}, false }

func verifySelfInRootProcess(int) bool { return false }

func prepareSplitPeerAttach(sshAttach) (splitPeerAttach, bool) { return splitPeerAttach{}, false }
