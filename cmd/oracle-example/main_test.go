package main

import (
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSIGTERMStopsTheApp: the app stopped only on an interrupt, and Kubernetes
// stops a pod with SIGTERM, so River never stopped gracefully: the pod was killed
// with its jobs running.
func TestSIGTERMStopsTheApp(t *testing.T) {
	ctx, cancel := shutdownContext()
	defer cancel()

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))

	require.Eventually(t, func() bool { return ctx.Err() != nil }, 5*time.Second, 10*time.Millisecond)
}
