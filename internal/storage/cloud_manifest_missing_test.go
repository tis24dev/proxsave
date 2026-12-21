package storage

import (
	"fmt"
	"os/exec"
)

// rcloneExit is the error a run of rclone that ended with the given status returns: the
// manifest read tells a manifest that is not there (status 3) from every other failure by it.
func rcloneExit(code int) error {
	return exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
}
