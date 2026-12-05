//go:build unix

package main

import (
	"os"
	"syscall"
	"testing"
	"time"
)

func TestInterruptContextCancelsOnSIGTERM(t *testing.T) {
	ctx, stop := interruptContext()
	defer stop()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGTERM did not cancel the replication context")
	}
}
