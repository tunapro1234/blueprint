package p2p

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestInterfaceAddressErrorIsLoggedOnce(t *testing.T) {
	var out bytes.Buffer
	handler := newOnceMessageHandler(&out, interfaceAddrsError)
	// Each libp2p subsystem logger derives its own handler; they share one
	// "seen" mark.
	first := slog.New(handler.WithAttrs([]slog.Attr{slog.String("logger", "basichost")}))
	other := slog.New(handler.WithAttrs([]slog.Attr{slog.String("logger", "swarm")}))
	for i := 0; i < 3; i++ {
		first.Error(interfaceAddrsError, "err", "netlinkrib: permission denied")
		other.Error(interfaceAddrsError, "err", "netlinkrib: permission denied")
	}
	first.Error("some other failure")
	first.Info("below the error level")
	text := out.String()
	if got := strings.Count(text, interfaceAddrsError); got != 1 {
		t.Fatalf("interface address error logged %d times, want 1:\n%s", got, text)
	}
	if !strings.Contains(text, "some other failure") {
		t.Fatalf("another error was dropped:\n%s", text)
	}
	if strings.Contains(text, "below the error level") {
		t.Fatalf("an info record was logged:\n%s", text)
	}
}
