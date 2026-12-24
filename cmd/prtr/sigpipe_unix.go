//go:build unix

package main

import (
	"os/signal"
	"syscall"
)

func ignoreSigpipe() {
	signal.Ignore(syscall.SIGPIPE)
}
