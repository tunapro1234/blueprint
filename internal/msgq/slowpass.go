package msgq

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// slowPassEvery rate-limits the slow-pass line: a host under load makes every
// pass slow, and one line per ten minutes says so without burying the log.
const slowPassEvery = 10 * time.Minute

// slowPassTop is how many of the slowest lines the report names.
const slowPassTop = 3

// passTiming is what one dispatch pass measured: its start, and how long each
// target's line took to walk (probes, captures, pastes and their checks).
type passTiming struct {
	started time.Time
	lines   []lineTiming
	records int
}

type lineTiming struct {
	to      string
	records int
	took    time.Duration
}

func (p *passTiming) add(to string, records int, took time.Duration) {
	p.lines = append(p.lines, lineTiming{to: to, records: records, took: took})
	p.records += records
}

// reportSlowPass writes one line when a pass ran longer than Queue.SlowPass.
// A pass is serial, so one slow target delays every line after it; naming the
// slowest lines is what tells a loaded host from one stuck pane.
func (q *Queue) reportSlowPass(timing passTiming, report func(string)) {
	if q.SlowPass <= 0 || report == nil {
		return
	}
	took := time.Since(timing.started)
	if took < q.SlowPass {
		return
	}
	now := time.Now()
	if !q.slowPassLogged.IsZero() && now.Sub(q.slowPassLogged) < slowPassEvery {
		return
	}
	q.slowPassLogged = now
	lines := append([]lineTiming(nil), timing.lines...)
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].took > lines[j].took })
	if len(lines) > slowPassTop {
		lines = lines[:slowPassTop]
	}
	slowest := make([]string, 0, len(lines))
	for _, line := range lines {
		slowest = append(slowest, fmt.Sprintf("%s %s (%d records)", line.to, line.took.Round(100*time.Millisecond), line.records))
	}
	report(fmt.Sprintf("msgq: slow delivery pass: %s for %d lines and %d records; slowest: %s (next such line in %s at the earliest)",
		took.Round(100*time.Millisecond), len(timing.lines), timing.records, strings.Join(slowest, ", "), slowPassEvery))
}
