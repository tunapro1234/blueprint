package daemon

import (
	"testing"

	"blueprint/internal/config"
)

func TestWatchRadarSwitch(t *testing.T) {
	off, on := false, true
	cases := []struct {
		env  string
		cfg  *bool
		want bool
	}{
		{"", nil, true},
		{"", &on, true},
		{"", &off, false},
		{"0", nil, false},
		{"off", &on, false},
		{"1", &off, true},
	}
	for _, c := range cases {
		t.Setenv("BP_WATCH_RADAR", c.env)
		s := &Service{config: config.Config{WatchRadar: c.cfg}}
		if got := s.watchRadarOn(); got != c.want {
			t.Errorf("env %q config %v: got %v, want %v", c.env, c.cfg, got, c.want)
		}
	}
}
