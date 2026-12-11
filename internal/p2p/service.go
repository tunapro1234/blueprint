package p2p

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

type PeerStatus struct {
	Name      string `json:"name"`
	ID        string `json:"id"`
	Connected bool   `json:"connected"`
	Path      string `json:"path,omitempty"`
}
type Info struct {
	ID        string       `json:"id"`
	PID       int          `json:"pid"`
	Addresses []string     `json:"addresses"`
	Relay     bool         `json:"relay"`
	Peers     []PeerStatus `json:"peers"`
	Observed  time.Time    `json:"observed"`
}

func (n *Node) Info() Info {
	i := Info{ID: n.Host.ID().String(), PID: os.Getpid(), Addresses: n.Addresses(), Relay: n.cfg().Relay, Observed: time.Now().UTC(), Peers: []PeerStatus{}}
	for alias, p := range n.cfg().Peers {
		s := PeerStatus{Name: alias, ID: p.ID}
		id, _ := peer.Decode(p.ID)
		for _, c := range n.Host.Network().ConnsToPeer(id) {
			s.Connected = true
			if !c.Stat().Limited {
				s.Path = "direct"
				break
			}
			s.Path = "relay"
		}
		i.Peers = append(i.Peers, s)
	}
	return i
}
func SocketPath(root string) string { return statePath(root, "control.sock") }

// HopSocketPath is a second local control socket dedicated to hop transfers.
// It is separate from the main control socket so a long, large bundle upload
// does not run into that server's short read/write timeouts.
func HopSocketPath(root string) string { return statePath(root, "hop.sock") }

// Serve runs only transport and the caller's ordinary guarded queue dispatcher.
// The local control socket is private; no network endpoint can issue BP commands.
func (n *Node) Serve(ctx context.Context, dispatch func([]string)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	socket := SocketPath(n.Root)
	if info, e := os.Lstat(socket); e == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to replace non-socket %s", socket)
		}
		if e = os.Remove(socket); e != nil {
			return e
		} // stale socket; exclusive service lock held
	} else if !os.IsNotExist(e) {
		return e
	}
	listener, e := net.Listen("unix", socket)
	if e != nil {
		return e
	}
	defer listener.Close()
	if e = os.Chmod(socket, 0600); e != nil {
		return e
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", 405)
			return
		}
		_ = json.NewEncoder(w).Encode(n.Info())
	})
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", 405)
			return
		}
		p, ok := n.cfg().Peers[r.URL.Query().Get("peer")]
		if !ok {
			http.Error(w, "unknown peer", 404)
			return
		}
		id, _ := peer.Decode(p.ID)
		res, e := n.call(r.Context(), id, PingProtocol, request{})
		if e != nil {
			http.Error(w, e.Error(), 502)
			return
		}
		if res.ID != p.ID {
			http.Error(w, "identity mismatch", 502)
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	})
	mux.HandleFunc("/lookup", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", 405)
			return
		}
		query := r.URL.Query().Get("find")
		if !ValidLookupQuery(query) {
			http.Error(w, "invalid lookup query", 400)
			return
		}
		budget := 2 * time.Second
		if value := r.URL.Query().Get("timeout"); value != "" {
			parsed, err := time.ParseDuration(value)
			if err != nil || parsed <= 0 || parsed > 15*time.Second {
				http.Error(w, "invalid lookup timeout", 400)
				return
			}
			budget = parsed
		}
		report := n.lookupPeers(r.Context(), query, budget)
		_ = json.NewEncoder(w).Encode(report)
	})
	mux.HandleFunc("/reload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", 405)
			return
		}
		if n.LoadConfig == nil {
			http.Error(w, "this node cannot reload its config; restart it", 501)
			return
		}
		next, err := n.LoadConfig()
		if err == nil {
			err = n.Reload(next)
		}
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		_ = json.NewEncoder(w).Encode(n.Info())
	})
	mux.HandleFunc("/stop", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", 405)
			return
		}
		w.WriteHeader(204)
		cancel()
	})
	mux.HandleFunc("/tokens/fleet", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", 405)
			return
		}
		since := 1
		if value := r.URL.Query().Get("since"); value != "" {
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed <= 0 || parsed > MaxTokensSinceDays {
				http.Error(w, "invalid since window", 400)
				return
			}
			since = parsed
		}
		_ = json.NewEncoder(w).Encode(n.fleetTokens(r.Context(), since))
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()

	// The hop socket carries large bundle uploads, so it has its own server with
	// no body read/write deadline; the transfer is bounded by SendHop's own
	// timeout instead. It shares nothing with the main control server.
	hopServer, hopClosed, e := n.serveHop(ctx)
	if e != nil {
		cancel()
		_ = server.Close()
		return e
	}
	// Discovery can wait for offline rendezvous points; it cannot stop delivery
	// over existing direct connections or processing the local agent queue.
	discovered := make(chan struct{})
	go func() {
		defer close(discovered)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			if e := n.ConnectDiscovery(ctx); e != nil && ctx.Err() == nil && n.Log != nil {
				fmt.Fprintln(n.Log, "p2p discovery:", e)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	transferred := make(chan struct{})
	go func() {
		defer close(transferred)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if e := n.Step(ctx); e != nil && n.Log != nil {
					fmt.Fprintln(n.Log, "p2p outbox:", e)
				}
			}
		}
	}()
	defer func() {
		cancel()
		shutdown, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		_ = server.Shutdown(shutdown)
		_ = server.Close()
		_ = hopServer.Close()
		<-hopClosed
		<-discovered
		<-transferred
	}()
	retry := n.inboundRetry
	if retry <= 0 {
		retry = 30 * time.Second
	}
	ticker := time.NewTicker(retry)
	defer ticker.Stop()
	dispatchPending := func() {
		if dispatch != nil {
			if targets := n.pendingInboundTargets(); len(targets) > 0 {
				dispatch(targets)
			}
		}
	}
	// Recover accepted inbound records after a service restart without waiting
	// for the remote sender to retry.
	dispatchPending()
	for {
		select {
		case <-ctx.Done():
			return nil
		case e := <-done:
			return e
		case <-n.inbound:
			dispatchPending()
		case <-ticker.C:
			dispatchPending()
		}
	}
}

// serveHop starts the hop control server on its own socket and returns the
// server plus a channel closed when it stops. It carries large bundle uploads,
// so it sets no body timeouts; SendHop bounds the transfer.
func (n *Node) serveHop(ctx context.Context) (*http.Server, chan struct{}, error) {
	socket := HopSocketPath(n.Root)
	if info, e := os.Lstat(socket); e == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, nil, fmt.Errorf("refusing to replace non-socket %s", socket)
		}
		if e = os.Remove(socket); e != nil {
			return nil, nil, e
		}
	} else if !os.IsNotExist(e) {
		return nil, nil, e
	}
	listener, e := net.Listen("unix", socket)
	if e != nil {
		return nil, nil, e
	}
	if e = os.Chmod(socket, 0600); e != nil {
		_ = listener.Close()
		return nil, nil, e
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/hop", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", 405)
			return
		}
		alias := r.URL.Query().Get("peer")
		if _, ok := n.cfg().Peers[alias]; !ok {
			http.Error(w, "unknown peer", 404)
			return
		}
		var header HopHeader
		if err := readFrame(r.Body, &header); err != nil {
			http.Error(w, "invalid hop header", 400)
			return
		}
		res, err := n.SendHop(r.Context(), alias, header, r.Body)
		if err != nil {
			// The request was well formed; the transfer failed. Report it in the
			// body so the CLI can show the reason rather than a bare 5xx.
			_ = json.NewEncoder(w).Encode(HopResult{Error: err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = server.Serve(listener)
	}()
	return server, closed, nil
}

// SendHopControl asks the local daemon to push a bundle to a peer. The request
// body is the framed header followed by the raw bundle; the daemon streams it
// to the peer over HopProtocol and returns the peer's result.
func SendHopControl(ctx context.Context, root, alias string, header HopHeader, body io.Reader) (HopResult, error) {
	frame, err := frameBytes(header)
	if err != nil {
		return HopResult{}, err
	}
	reader := io.MultiReader(bytes.NewReader(frame), body)
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", HopSocketPath(root))
	}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: hopTimeout + time.Minute}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://bp/hop?peer="+url.QueryEscape(alias), reader)
	if err != nil {
		return HopResult{}, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := client.Do(req)
	if err != nil {
		return HopResult{}, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return HopResult{}, fmt.Errorf("p2p hop: %s: %s", res.Status, string(b))
	}
	var result HopResult
	if err := json.NewDecoder(io.LimitReader(res.Body, maxFrame)).Decode(&result); err != nil {
		return HopResult{}, err
	}
	return result, nil
}

func frameBytes(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeFrame(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func Control(ctx context.Context, root, method, endpoint string, result any) error {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", SocketPath(root))
	}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 15 * time.Second}
	req, e := http.NewRequestWithContext(ctx, method, "http://bp"+endpoint, nil)
	if e != nil {
		return e
	}
	res, e := client.Do(req)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("p2p: %s: %s", res.Status, string(b))
	}
	if result != nil {
		return json.NewDecoder(io.LimitReader(res.Body, maxFrame)).Decode(result)
	}
	return nil
}

// Reload asks the live node to apply the p2p config now on disk (see
// Node.Reload).
func Reload(ctx context.Context, root string) (Info, error) {
	var info Info
	err := Control(ctx, root, http.MethodPost, "/reload", &info)
	return info, err
}

func Ping(ctx context.Context, root, alias string) error {
	return Control(ctx, root, http.MethodGet, "/ping?peer="+url.QueryEscape(alias), &response{})
}

// FleetTokens asks the local daemon for the fleet-wide token-usage report over
// a trailing window of `since` days. The daemon returns this machine's usage
// plus each connected, opted-in peer's. The body can be larger than one wire
// frame, so it is decoded with a generous cap rather than the shared Control.
func FleetTokens(ctx context.Context, root string, since int) (FleetTokensReport, error) {
	if since <= 0 || since > MaxTokensSinceDays {
		return FleetTokensReport{}, fmt.Errorf("invalid since window")
	}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", SocketPath(root))
	}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://bp/tokens/fleet?since="+strconv.Itoa(since), nil)
	if err != nil {
		return FleetTokensReport{}, err
	}
	res, err := client.Do(req)
	if err != nil {
		return FleetTokensReport{}, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return FleetTokensReport{}, fmt.Errorf("p2p: %s: %s", res.Status, string(b))
	}
	var report FleetTokensReport
	if err := json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&report); err != nil {
		return FleetTokensReport{}, err
	}
	return report, nil
}

func Lookup(ctx context.Context, root, query string, budget time.Duration) (LookupReport, error) {
	if !ValidLookupQuery(query) {
		return LookupReport{}, fmt.Errorf("invalid lookup query")
	}
	if budget <= 0 || budget > 15*time.Second {
		return LookupReport{}, fmt.Errorf("invalid lookup timeout")
	}
	var report LookupReport
	endpoint := "/lookup?find=" + url.QueryEscape(query) + "&timeout=" + url.QueryEscape(budget.String())
	if err := Control(ctx, root, http.MethodGet, endpoint, &report); err != nil {
		return LookupReport{}, err
	}
	return report, nil
}

func (n *Node) lookupPeers(ctx context.Context, query string, budget time.Duration) LookupReport {
	report := LookupReport{Query: query, Peers: []LookupPeerResult{}}
	aliases := make([]string, 0, len(n.cfg().Peers))
	for alias, configured := range n.cfg().Peers {
		id, err := peer.Decode(configured.ID)
		if err == nil && len(n.Host.Network().ConnsToPeer(id)) > 0 {
			aliases = append(aliases, alias)
		}
	}
	sort.Strings(aliases)
	report.Peers = make([]LookupPeerResult, len(aliases))
	if len(aliases) == 0 {
		return report
	}
	peerBudget := budget - min(100*time.Millisecond, budget/10)
	if peerBudget <= 0 {
		peerBudget = budget
	}
	lookupCtx, cancel := context.WithTimeout(ctx, peerBudget)
	defer cancel()
	var wg sync.WaitGroup
	for index, alias := range aliases {
		index, alias := index, alias
		wg.Add(1)
		go func() {
			defer wg.Done()
			result := LookupPeerResult{Peer: alias}
			configured := n.cfg().Peers[alias]
			id, err := peer.Decode(configured.ID)
			if err == nil {
				var response LookupResponse
				response, err = n.callLookup(lookupCtx, id, query)
				if err == nil {
					if response.Found && response.Name != "" && (response.State == "live" || response.State == "closed" || response.State == "archived") {
						result.Found, result.Name, result.State = true, response.Name, response.State
					} else if response.Found {
						err = fmt.Errorf("invalid lookup response")
					}
				}
			}
			if err != nil {
				result.Error = "error"
			}
			report.Peers[index] = result
		}()
	}
	wg.Wait()
	return report
}

func LogPath(root string) string { return filepath.Join(root, "p2p", "service.log") }

// A relay with no inbound messages must not repeatedly probe the whole local
// fleet. Once P2P work exists, the normal dispatcher still owns all ordering.
func (n *Node) pendingInboundTargets() []string {
	rows, err := n.Queue.List()
	if err != nil {
		if n.Log != nil {
			fmt.Fprintln(n.Log, "p2p inbound:", err)
		}
		return nil
	}
	seen := make(map[string]struct{})
	for _, m := range rows {
		if m.Origin != nil && m.Origin.Transport == "libp2p" {
			seen[m.To] = struct{}{}
		}
	}
	targets := make([]string, 0, len(seen))
	for target := range seen {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	return targets
}
