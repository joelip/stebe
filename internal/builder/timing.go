package builder

import (
	"fmt"
	"os"
	"time"
)

// stageTimer prints how long each build stage took when STEBE_TIMINGS is set.
type stageTimer struct{ last time.Time }

func newStageTimer() *stageTimer { return &stageTimer{last: time.Now()} }

func (t *stageTimer) done(stage string) {
	now := time.Now()
	if os.Getenv("STEBE_TIMINGS") != "" {
		fmt.Fprintf(os.Stderr, "stebe: %-22s %6.2fs\n", stage, now.Sub(t.last).Seconds())
	}
	t.last = now
}
