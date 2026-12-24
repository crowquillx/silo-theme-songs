package pluginapp

import (
	"os"
	"testing"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
)

// TestMain shortens the pauses between requests: every server here is a local
// stand-in, and the real pauses made up nearly all of this package's run time.
// Package ratelimit tests the pacing itself, with the real values.
func TestMain(m *testing.M) {
	ratelimit.ExternalInterval = time.Millisecond
	ratelimit.SiloInterval = time.Millisecond
	ratelimit.FailureDelay = 10 * time.Millisecond
	os.Exit(m.Run())
}
