package update

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
)

type receipt struct {
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Receive is the other end of a single operator-initiated SSH transfer. The
// trusted sender has already checked the release and, for unattended updates,
// its provenance. The peer never accepts an install path or a download URL.
func Receive(stdin io.Reader, stdout io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var req transfer
	r := bufio.NewReaderSize(stdin, 16<<10)
	var res receipt
	var err error
	if os.Getenv("SSH_CONNECTION") == "" {
		err = errors.New("expected an SSH update from ax update --host")
	} else if line, e := r.ReadSlice('\n'); e != nil || json.Unmarshal(line, &req) != nil {
		err = errors.New("invalid update header")
	} else if req.Size < 0 || req.Size > maxArchive || req.Rollback != (req.Size == 0) {
		err = errors.New("invalid transfer size")
	} else {
		// Never hold the installation lock while waiting for SSH input.
		data := make([]byte, req.Size)
		if _, err = io.ReadFull(r, data); err == nil {
			res.Version, err = apply(ctx, req, data)
		}
	}
	if err != nil {
		res.Error = err.Error()
	}
	if e := json.NewEncoder(stdout).Encode(res); e != nil || err != nil {
		return 1
	}
	return 0
}
