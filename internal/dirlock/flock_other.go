//go:build !unix

package dirlock

import (
	"errors"
	"os"
)

// lockFile refuses on a platform with no flock, where latem is built and not
// run, as the agent's lock does.
func lockFile(*os.File) error {
	return errors.New("this needs flock, which this platform does not provide")
}
