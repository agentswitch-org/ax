//go:build darwin || linux

package broker

import (
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSendRequiresMatchingSupervisorReceipt(t *testing.T) {
	spec := isolate(t)
	dir, err := runtimeDir(false)
	if err != nil {
		t.Fatal(err)
	}
	info := Info{ID: spec.ID, RunID: strings.Repeat("a", 32)}
	other := info
	other.RunID = strings.Repeat("b", 32)
	wrong := info
	wrong.ID = "another-session"
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, info.RunID+".sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, tc := range []struct {
		name      string
		interrupt bool
		ack       any
		want      error
	}{
		{"lost submit", false, nil, ErrDeliveryUnknown},
		{"lost interrupt", true, nil, ErrDeliveryUnknown},
		{"wrong run", false, result(other, nil), ErrDeliveryUnknown},
		{"wrong Session", false, result(wrong, nil), ErrDeliveryUnknown},
		{"incomplete", false, map[string]any{"Info": info}, ErrDeliveryUnknown},
		{"contradictory", true, result(info, ErrStaged), ErrDeliveryUnknown},
		{"wrong staged receipt", false, result(other, ErrStaged), ErrDeliveryUnknown},
		{"partial paste", false, result(info, ErrStaged), ErrStaged},
		{"refused before write", false, result(wrong, errStale), errStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := l.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				c, err := l.AcceptUnix()
				if err == nil {
					defer c.Close()
					var req request
					if err = readMessage(c, &req); err == nil && tc.ack != nil {
						err = writeMessage(c, tc.ack)
					}
				}
				done <- err
			}()
			text := "message"
			if tc.interrupt {
				text = ""
			}
			err := Send(t.Context(), info.ID, info.RunID, text, !tc.interrupt, tc.interrupt)
			if peerErr := <-done; peerErr != nil || !errors.Is(err, tc.want) {
				t.Fatalf("send: %v, want %v; peer: %v", err, tc.want, peerErr)
			}
		})
	}
}
