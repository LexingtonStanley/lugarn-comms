package keys

import "os/exec"

// On Windows the verb itself is killed on timeout or overflow (os/exec's
// default Cancel), as the login-PATH capture's probes are.
func setup(*exec.Cmd)  {}
func finish(*exec.Cmd) {}
