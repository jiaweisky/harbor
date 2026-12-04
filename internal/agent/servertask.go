package agent

import (
	"crypto/sha256"
	"encoding/hex"
)

// ServerTaskKey names a pooled server process in the runner. A server-per-workdir
// pool needs a key that is stable for a directory but distinct between
// directories, so killing one server never disturbs another's.
func ServerTaskKey(name, dir string) string {
	sum := sha256.Sum256([]byte(dir))

	return name + ":server:" + hex.EncodeToString(sum[:4])
}
