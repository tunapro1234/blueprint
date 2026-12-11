package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"blueprint/internal/alias"
	"blueprint/internal/book"
	bpconfig "blueprint/internal/config"
	"blueprint/internal/p2p"
	"blueprint/internal/tokens"
	"github.com/libp2p/go-libp2p/core/peer"
)

func (a *app) p2pCommand(args []string) error {
	if len(args) == 0 {
		args = []string{"status"}
	}
	switch args[0] {
	case "id":
		if len(args) != 1 {
			return fmt.Errorf("usage: bp p2p id")
		}
		key, e := p2p.Identity(a.config.StateDir)
		if e != nil {
			return e
		}
		id, e := peer.IDFromPrivateKey(key)
		if e != nil {
			return e
		}
		fmt.Fprintln(a.out, id)
		return nil
	case "start":
		if len(args) != 1 {
			return fmt.Errorf("usage: bp p2p start")
		}
		if e := a.ensureP2P(); e != nil {
			return e
		}
		fmt.Fprintln(a.out, "p2p service ready")
		return nil
	case "reload":
		if len(args) != 1 {
			return fmt.Errorf("usage: bp p2p reload")
		}
		return a.p2pReload()
	case "stop":
		if len(args) != 1 {
			return fmt.Errorf("usage: bp p2p stop")
		}
		return p2p.Control(a.ctx, a.config.StateDir, http.MethodPost, "/stop", nil)
	case "status":
		if len(args) > 2 || (len(args) == 2 && args[1] != "--json") {
			return fmt.Errorf("usage: bp p2p status [--json]")
		}
		var info p2p.Info
		if e := p2p.Control(a.ctx, a.config.StateDir, http.MethodGet, "/status", &info); e != nil {
			return fmt.Errorf("p2p service unavailable: %w; start with bp p2p start", e)
		}
		// The warning goes to stderr so --json output stays one JSON document.
		a.warnStaleP2PConfig(p2p.CompareRunningConfig(a.config.StateDir, info.PID, a.config.P2P))
		if len(args) == 2 {
			return json.NewEncoder(a.out).Encode(info)
		}
		fmt.Fprintf(a.out, "%s (pid %d)\n", info.ID, info.PID)
		for _, address := range info.Addresses {
			fmt.Fprintf(a.out, "  %s/p2p/%s\n", address, info.ID)
		}
		for _, p := range info.Peers {
			state := "disconnected"
			if p.Connected {
				state = p.Path
			}
			fmt.Fprintf(a.out, "  %s: %s\n", p.Name, state)
		}
		return nil
	case "channels":
		if len(args) > 2 || (len(args) == 2 && args[1] != "--json") {
			return fmt.Errorf("usage: bp p2p channels [--json]")
		}
		channels, e := p2p.Channels(a.config.StateDir)
		if e != nil {
			return e
		}
		if len(args) == 2 {
			return json.NewEncoder(a.out).Encode(channels)
		}
		for _, c := range channels {
			fmt.Fprintf(a.out, "%s %s %s@%s %s\n", c.ID, c.State, c.To, c.Peer, c.LastError)
		}
		return nil
	case "ping":
		if len(args) != 2 {
			return fmt.Errorf("usage: bp p2p ping <peer>")
		}
		if e := a.ensureP2P(); e != nil {
			return e
		}
		start := time.Now()
		if e := p2p.Ping(a.ctx, a.config.StateDir, args[1]); e != nil {
			return e
		}
		fmt.Fprintf(a.out, "%s: connected (%s)\n", args[1], time.Since(start).Round(time.Millisecond))
		return nil
	case "lookup":
		return a.p2pLookup(args[1:])
	case "resume":
		if len(args) < 2 || len(args) > 3 {
			return fmt.Errorf("usage: bp p2p resume <peer> [agent]")
		}
		if a.config.P2P == nil {
			return fmt.Errorf("p2p is not configured")
		}
		agent := ""
		if len(args) == 3 {
			agent = args[2]
		}
		lifted, e := p2p.Resume(a.config.StateDir, *a.config.P2P, args[1], agent)
		if e != nil {
			return e
		}
		fmt.Fprintf(a.out, "%s: %d paused conversation(s) resumed\n", args[1], lifted)
		return nil
	case "pauses":
		pauses, e := p2p.ReadPauses(a.config.StateDir)
		if e != nil {
			return e
		}
		if len(args) == 2 && args[1] == "--json" {
			return json.NewEncoder(a.out).Encode(pauses)
		}
		for key, until := range pauses {
			fmt.Fprintf(a.out, "%s until %s\n", key, until.Local().Format(time.DateTime))
		}
		return nil
	case "serve":
		if len(args) != 1 {
			return fmt.Errorf("usage: bp p2p serve")
		}
		if a.config.InvalidConfig != "" || a.config.P2P == nil || !a.config.P2P.Enabled {
			return fmt.Errorf("p2p.enabled must be true in a valid configuration")
		}
		ctx, cancel := signal.NotifyContext(a.ctx, syscall.SIGINT, syscall.SIGTERM)
		defer cancel()
		a.ctx = ctx
		n, e := p2p.New(ctx, a.config.StateDir, *a.config.P2P, a.queue)
		if e != nil {
			return e
		}
		defer n.Close()
		// Lets bp config check and bp p2p status notice a config edited after
		// this node started. A failure here never stops the node.
		if e := p2p.WriteRunningConfig(a.config.StateDir, *a.config.P2P); e != nil {
			fmt.Fprintf(a.err, "p2p: could not record the running config fingerprint: %v\n", e)
		}
		n.Log = a.err
		n.ResolveLookup = a.resolvePeerLookup
		n.Aliases = a.p2pAliases
		n.LoadConfig = a.loadP2PConfig
		n.Parents = a.p2pParents
		n.ResolveTokens = a.resolveFleetTokens
		return n.Serve(ctx, a.dispatchP2P)
	default:
		return fmt.Errorf("usage: bp p2p id|start|stop|reload|status|channels|ping|lookup|resume|pauses|serve")
	}
}

// p2pAliases is what the node needs from bp alias: the old names of renamed
// agents that still lead to an agent, read fresh at each use.
func (a *app) p2pAliases() map[string]string {
	if a.config.StateDir == "" {
		return nil
	}
	active, err := alias.Active(a.config.StateDir, time.Now())
	if err != nil || len(active) == 0 {
		return nil
	}
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return nil
	}
	found := map[string]string{}
	for _, entry := range active {
		if target, ok := a.aliasTarget(fleet, entry.Old); ok {
			found[entry.Old] = target
		}
	}
	return found
}

// p2pParents is the agentbook's parent map for tree:<agent> expose entries.
// An unreadable agentbook covers nothing below the named agent.
func (a *app) p2pParents() map[string]string {
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return nil
	}
	return fleet.Parents
}

// loadP2PConfig reads the p2p section of this installation's config as it is
// on disk now, for a node reload.
func (a *app) loadP2PConfig() (p2p.Config, error) {
	cfg, err := bpconfig.LoadHome(a.config.Home)
	if err != nil {
		return p2p.Config{}, err
	}
	if cfg.InvalidConfig != "" {
		return p2p.Config{}, fmt.Errorf("%s does not parse: %s", cfg.Path, cfg.InvalidConfig)
	}
	if cfg.P2P == nil {
		return p2p.Config{}, fmt.Errorf("%s has no p2p section", cfg.Path)
	}
	return *cfg.P2P, nil
}

// p2pReload has the live node apply the p2p config on disk, so an expose
// change needs no restart.
func (a *app) p2pReload() error {
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	info, err := p2p.Reload(ctx, a.config.StateDir)
	if err != nil {
		return fmt.Errorf("p2p reload: %w", err)
	}
	fmt.Fprintf(a.out, "p2p node (pid %d) now runs the p2p config on disk\n", info.PID)
	return nil
}

// warnStaleP2PConfig prints one warning line when the live P2P node runs an
// older p2p section than the config on disk. Unknown prints nothing, and so
// does an invalid config, whose P2P section is not the one on disk.
func (a *app) warnStaleP2PConfig(d p2p.ConfigDrift) {
	if a.config.InvalidConfig != "" {
		return
	}
	if line := d.Warning(); line != "" {
		fmt.Fprintln(a.err, line)
	}
}

func (a *app) p2pLookup(args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("usage: bp p2p lookup <agent> [--timeout <dur>] [--json]")
	}
	query := args[0]
	if !p2p.ValidLookupQuery(query) {
		return fmt.Errorf("invalid lookup query")
	}
	timeout := 2 * time.Second
	jsonOutput := false
	timeoutSeen := false
	jsonSeen := false
	for index := 1; index < len(args); index++ {
		switch args[index] {
		case "--json":
			if jsonSeen {
				return fmt.Errorf("--json may only be specified once")
			}
			jsonSeen, jsonOutput = true, true
		case "--timeout":
			if timeoutSeen || index+1 >= len(args) {
				return fmt.Errorf("usage: bp p2p lookup <agent> [--timeout <dur>] [--json]")
			}
			timeoutSeen = true
			index++
			parsed, err := time.ParseDuration(args[index])
			if err != nil || parsed <= 0 || parsed > 15*time.Second {
				return fmt.Errorf("invalid lookup timeout: %s", args[index])
			}
			timeout = parsed
		default:
			return fmt.Errorf("unknown p2p lookup option: %s", args[index])
		}
	}
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	report, err := p2p.Lookup(ctx, a.config.StateDir, query, timeout)
	if err != nil {
		return &commandExitError{code: 2, message: "p2p service unavailable: " + err.Error()}
	}
	found := false
	for _, result := range report.Peers {
		found = found || result.Found
	}
	if jsonOutput {
		if err := json.NewEncoder(a.out).Encode(report); err != nil {
			return err
		}
	} else {
		for _, result := range report.Peers {
			if result.Found {
				fmt.Fprintln(a.out, formatP2PLookupTip(query, result))
			}
		}
	}
	if !found {
		return &commandExitError{code: 1}
	}
	return nil
}

func (a *app) resolvePeerLookup(query string) p2p.LookupResponse {
	records, err := book.Records(a.config.Agentbooks)
	if err != nil {
		return p2p.LookupResponse{}
	}
	var live func(string) bool
	if a.tmux != nil {
		live = func(name string) bool { return a.tmux.HasSession(a.ctx, name) }
	} else {
		live = func(string) bool { return false }
	}
	record, isLive, err := resolveAttachRecord(records, query, live)
	if err != nil {
		return p2p.LookupResponse{}
	}
	state := "closed"
	if record.Agent.ArchivedAt != "" {
		state = "archived"
	} else if isLive {
		state = "live"
	}
	return p2p.LookupResponse{Found: true, Name: record.Agent.Name, State: state}
}

// resolveFleetTokens answers a peer's fleet token query with this machine's
// per-(agent, model) token totals over the trailing `since` days. It reads the
// durable daily rollups only — no prompt text, no transcripts — and the caller
// labels the machine, so nothing machine-specific leaves here.
func (a *app) resolveFleetTokens(since int) p2p.TokensReport {
	report := p2p.TokensReport{SinceDays: since, Rows: []p2p.TokensRow{}}
	config := tokens.DefaultConfig(a.config.StateDir, a.config.TokenAgentbooks)
	refreshFleetTokens(config)
	now := time.Now().In(time.FixedZone("Europe/Istanbul", 3*60*60))
	rows, err := tokens.FleetSummary(config.StoreDir, tokens.LastDaysRange(now, since))
	if err != nil {
		report.Error = "token store unavailable"
		return report
	}
	report.Rows = make([]p2p.TokensRow, 0, len(rows))
	for _, row := range rows {
		report.Rows = append(report.Rows, p2p.TokensRow{
			Agent: row.Agent, Src: row.Src, Model: row.Model,
			Requests: row.Requests, In: row.In, Out: row.Out,
			CacheWrite: row.CacheWrite, CacheRead: row.CacheRead,
			SubRequests: row.SubRequests, SubIn: row.SubIn, SubOut: row.SubOut,
			SubCacheWrite: row.SubCacheWrite, SubCacheRead: row.SubCacheRead,
		})
	}
	return report
}

// fleetCollectEvery is the shortest gap between two store refreshes made for
// peer queries.
const fleetCollectEvery = time.Minute

var fleetCollect struct {
	sync.Mutex
	last time.Time
}

// fleetCollectWait is how long a peer query waits for the refresh. The asking
// side gives up after 12 seconds, and a slow opencode start on a phone can take
// longer than that; a refresh still running when the wait ends finishes in the
// background and the answer uses the store as it is.
const fleetCollectWait = 8 * time.Second

// refreshFleetTokens brings the token store up to date before a peer query
// is answered, at most once a minute. A machine without a bp daemon (a phone
// running only the P2P node) has nothing else that collects, so its answer
// would otherwise stay empty. A failed collect still serves the store as is.
func refreshFleetTokens(config tokens.Config) {
	fleetCollect.Lock()
	if time.Since(fleetCollect.last) < fleetCollectEvery {
		fleetCollect.Unlock()
		return
	}
	fleetCollect.last = time.Now()
	fleetCollect.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = tokens.Collect(config)
	}()
	select {
	case <-done:
	case <-time.After(fleetCollectWait):
	}
}

func formatP2PLookupTip(query string, result p2p.LookupPeerResult) string {
	if result.Name == query {
		return fmt.Sprintf("tip: '%s' exists on peer %s (%s) — attach it on that machine", query, result.Peer, result.State)
	}
	return fmt.Sprintf("tip: '%s' matches %s on peer %s (%s) — attach it on that machine", query, result.Name, result.Peer, result.State)
}

func (a *app) writeP2PLookupTips(query string) {
	if a.err == nil {
		return
	}
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	report, err := p2p.Lookup(ctx, a.config.StateDir, query, 2*time.Second)
	if err != nil {
		return
	}
	for _, result := range report.Peers {
		if result.Found {
			fmt.Fprintln(a.err, formatP2PLookupTip(query, result))
		}
	}
}

// dispatchP2P keeps a transport wakeup scoped to target lines that actually
// contain inbound P2P work. The queue still walks earlier local records in each
// selected line, preserving FIFO without probing unrelated panes.
func (a *app) dispatchP2P(targets []string) {
	a.prepareDispatch()
	if a.queue == nil || a.tmux == nil {
		return
	}
	if err := a.queue.DispatchTargets(a.ctx, a.tmux, targets, func(line string) { fmt.Fprintln(a.err, line) }); err != nil {
		fmt.Fprintf(a.err, "WARNING: P2P delivery pass could not run: %v\n", err)
	}
}

// ensureP2P starts one detached, machine-local network worker. It carries no
// tmux or Codex thread identity inherited from whichever CLI started it.
func (a *app) ensureP2P() error {
	if a.config.InvalidConfig != "" || a.config.P2P == nil || !a.config.P2P.Enabled {
		return fmt.Errorf("enable p2p in %s first", a.config.Path)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
	defer cancel()
	var info p2p.Info
	if p2p.Control(ctx, a.config.StateDir, http.MethodGet, "/status", &info) == nil {
		return nil
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	logPath := p2p.LogPath(a.config.StateDir)
	if e = os.MkdirAll(filepath.Dir(logPath), 0700); e != nil {
		return e
	}
	log, e := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if e != nil {
		return e
	}
	defer log.Close()
	cmd := exec.Command(exe, "p2p", "serve")
	cmd.Stdin = nil
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		switch key {
		case "TMUX", "TMUX_PANE", "AGENT", "CODEX_THREAD_ID", "BP_HOME":
			continue
		}
		cmd.Env = append(cmd.Env, v)
	}
	cmd.Env = append(cmd.Env, "BP_HOME="+a.config.Home)
	if e = cmd.Start(); e != nil {
		return e
	}
	go func() { _ = cmd.Wait() }()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("p2p service did not start; inspect %s", logPath)
		case <-ticker.C:
			if p2p.Control(ctx, a.config.StateDir, http.MethodGet, "/status", &info) == nil {
				return nil
			}
		}
	}
}

func (a *app) p2pMessage(target, alias, text string) error {
	who := a.senderIdentity()
	c, e := p2p.EnqueueSender(a.config.StateDir, *a.config.P2P, alias, target, who.Label, text,
		p2p.SenderClaim{Thread: who.ThreadID, Source: who.Source, Certain: who.Certain})
	if e != nil {
		return e
	}
	// The durable channel exists even if the local worker cannot start. Report its
	// ID rather than encouraging the caller to create a second copy of the message.
	if e = a.ensureP2P(); e != nil {
		fmt.Fprintf(a.err, "WARNING: %v; channel retained on disk\n", e)
	}
	fmt.Fprintf(a.out, "queued for %s@%s (channel: %s)\n", target, alias, c.ID)
	a.resultLine("queued", c.ID)
	a.reportFirstP2PAttempt(c.ID)
	return nil
}

// p2pFirstAttemptWait bounds how long bp msg waits for the node's first try
// of a new channel. The node tries about once a second, so a refusal by the
// other side usually shows up well inside it. Tests shorten it.
var p2pFirstAttemptWait = 4 * time.Second

// reportFirstP2PAttempt waits briefly for the first delivery attempt of a
// channel and says on stderr when the other side refused it, so the sender
// learns at once that the message is not getting through instead of seeing
// only "queued". Success and slow networks print nothing here; bp qstat
// <channel> shows the state later.
func (a *app) reportFirstP2PAttempt(id string) {
	deadline := time.Now().Add(p2pFirstAttemptWait)
	for {
		c, err := p2p.ReadChannel(a.config.StateDir, id)
		if err != nil {
			return
		}
		if c.Attempts > 0 {
			if p2p.Refused(c.LastError) {
				fmt.Fprintf(a.err, "WARNING: NOT DELIVERED YET: %s@%s %s\n", c.To, c.Peer, c.LastError)
			}
			return
		}
		if !time.Now().Before(deadline) {
			return
		}
		select {
		case <-a.ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}
func (a *app) p2pChannelStatus(args []string) error {
	if len(args) < 1 || len(args) > 2 || (len(args) == 2 && args[1] != "--json") {
		return fmt.Errorf("usage: bp qstat <channel-id> [--json]")
	}
	c, e := p2p.ReadChannel(a.config.StateDir, args[0])
	if e != nil {
		return e
	}
	if len(args) == 2 {
		return json.NewEncoder(a.out).Encode(c)
	}
	fmt.Fprintf(a.out, "%s: %s@%s (channel: %s)\n", strings.ToUpper(c.State), c.To, c.Peer, c.ID)
	if c.Reason != "" {
		fmt.Fprintln(a.out, c.Reason)
	}
	if p2p.Refused(c.LastError) {
		fmt.Fprintln(a.out, "last attempt:", c.LastError)
	} else if c.LastError != "" {
		fmt.Fprintln(a.out, "last connection attempt:", c.LastError)
	}
	if !c.Updated.IsZero() {
		fmt.Fprintln(a.out, "last checked:", c.Updated.Local().Format(time.RFC3339))
	}
	return nil
}
