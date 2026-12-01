package main

import (
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/DIMO-Network/oracle-example/internal/onboarding"
	"github.com/riverqueue/river"
	"github.com/rs/zerolog"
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

// TestRiverRescuesDeadMintJobsWhenRecoveryDoes: River's rescuer discarded a job a
// killed pod left running only after an hour, while mint recovery took it for dead
// and failed its record sooner. In between, the dead job held the VIN's unique
// mint job slot: a new mint was skipped as a duplicate, and nothing ran.
func TestRiverRescuesDeadMintJobsWhenRecoveryDoes(t *testing.T) {
	config := riverConfig(zerolog.Nop(), river.NewWorkers())
	require.Equal(t, onboarding.MintJobDeadAfter, config.RescueStuckJobsAfter)
}
