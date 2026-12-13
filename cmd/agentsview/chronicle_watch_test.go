package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWatchTimingsKeepsExplicitCLIValues(t *testing.T) {
	debounce, interval := watchTimings(350*time.Millisecond, 90*time.Second)
	require.Equal(t, 350*time.Millisecond, debounce)
	require.Equal(t, 90*time.Second, interval)

	debounce, interval = watchTimings(5*time.Minute, 15*time.Minute)
	require.Equal(t, 5*time.Minute, debounce)
	require.Equal(t, 15*time.Minute, interval)
}
