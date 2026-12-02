//go:build !linux && !darwin

package agentapp

import "os/exec"

func setPipCommandCredentials(cmd *exec.Cmd, targetUser string) error { return nil }
