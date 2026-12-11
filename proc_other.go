//go:build !unix

package main

import "os/exec"

// killProcessGroup is a no-op: exec.CommandContext kills the process.
func killProcessGroup(*exec.Cmd) {}
