package p2p

import (
	"context"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"

	logging "github.com/libp2p/go-libp2p/gologshim"
)

// interfaceAddrsError is the libp2p error logged each time its interface
// address cache refreshes (once a minute) and the OS refuses the read. Android
// closes netlink to apps, so on a phone it repeats for as long as the node
// runs while nothing is wrong.
const interfaceAddrsError = "failed to resolve local interface addresses"

var quietLogOnce sync.Once

// quietRepeatedInterfaceErrors makes libp2p report interfaceAddrsError once
// instead of every minute on Android. Every other libp2p record passes
// unchanged at the usual error level. An explicit GOLOG_LOG_LEVEL keeps
// libp2p's own logging untouched. It must run before libp2p logs anything.
func quietRepeatedInterfaceErrors(goos string) {
	if goos != "android" || os.Getenv("GOLOG_LOG_LEVEL") != "" {
		return
	}
	quietLogOnce.Do(func() {
		logging.SetDefaultHandler(newOnceMessageHandler(os.Stderr, interfaceAddrsError))
	})
}

// onceMessageHandler drops every record whose message is msg after the first.
type onceMessageHandler struct {
	inner slog.Handler
	msg   string
	seen  *atomic.Bool
}

func newOnceMessageHandler(w io.Writer, msg string) *onceMessageHandler {
	inner := slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelError})
	return &onceMessageHandler{inner: inner, msg: msg, seen: new(atomic.Bool)}
}

func (h *onceMessageHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *onceMessageHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == h.msg && h.seen.Swap(true) {
		return nil
	}
	return h.inner.Handle(ctx, record)
}

func (h *onceMessageHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &onceMessageHandler{inner: h.inner.WithAttrs(attrs), msg: h.msg, seen: h.seen}
}

func (h *onceMessageHandler) WithGroup(name string) slog.Handler {
	return &onceMessageHandler{inner: h.inner.WithGroup(name), msg: h.msg, seen: h.seen}
}
