package broker

import (
	"crypto/sha256"
	"fmt"
	"os"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func launchPath(key string) string {
	return axdir.StatePath("pending-launches", fmt.Sprintf("%x", sha256.Sum256([]byte(key))))
}

// ExpectLaunch lets only the first supervisor for this invocation attest to
// its generation. A mux may replay the same command, including its launch key.
func ExpectLaunch(id, key string) (cancel func(), err error) {
	path := launchPath(key)
	if err := axdir.WriteFileExclusive(path, []byte(id), 0600); err != nil {
		return nil, err
	}
	return func() { _ = os.Remove(path) }, nil
}

// Called with the invocation claim held, before publishing any owner.
func consumeLaunch(id, key string) bool {
	if key == "" {
		return false
	}
	path := launchPath(key)
	data, err := os.ReadFile(path)
	return err == nil && string(data) == id && os.Remove(path) == nil
}
