package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"blueprint/internal/audit"
	"blueprint/internal/book"
	"blueprint/internal/buildinfo"
	"blueprint/internal/cache"
	"blueprint/internal/codexrpc"
	"blueprint/internal/config"
	"blueprint/internal/dashboard"
	"blueprint/internal/delivery"
	"blueprint/internal/fed"
	"blueprint/internal/lowprio"
	"blueprint/internal/modules"
	"blueprint/internal/msgq"
	"blueprint/internal/pending"
	bptmux "blueprint/internal/tmux"
	"blueprint/internal/tokens"
	"blueprint/internal/workflow"
)

type Service struct {
	config config.Config
	state  *State
	tmux   *bptmux.Client
	// choices remembers the Claude choice screens already alarmed about.
	choices claudeChoiceMemory
	queue   *msgq.Queue
	log     *log.Logger
	wg      sync.WaitGroup
	// serverProcessAlive reports whether a tmux server process of this user
	// is running; nil scans /proc (tmuxServerProcessAlive). Tests inject it.
	serverProcessAlive func() bool
	// waOps finds, signals and starts WhatsApp bridge processes; nil uses
	// defaultBridgeOps. Tests inject it.
	waOps *bridgeProcessOps
	// reconcileHeld is true while the reconcile is held because the socket
	// does not answer but a server process lives; it makes the hold and its
	// end log once each. Only the agentbook-reconcile loop touches it.
	reconcileHeld bool
}

var archiveThreadIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// announceReleasePoll is how often the release timer reads the slot hint while
// no announcement is scheduled. Below the slot interval (10 seconds at the
// default 6 per minute) the first held slot of a new announcement is seen
// before it is due; at a faster rate the first slots may go out together and
// the later ones keep time.
const announceReleasePoll = 2 * time.Second

func New(logger *log.Logger, cfg config.Config) *Service {
	if logger == nil {
		logger = log.New(os.Stderr, "blueprint: ", log.LstdFlags)
	}
	queue := msgq.New(cfg.MsgqRoot)
	if fleet, err := book.LoadFleet(book.Paths(cfg.Agentbooks)); err == nil && fleet.Root != "" {
		queue.NoticeOwner = fleet.Root
	}
	// Reconciliation: before the queue re-pastes anything, it asks the target's own
	// transcript whether the message already arrived. Without this, a message that
	// landed some other way (hand-delivered, or submitted out of a composer where
	// it had been hanging) is pasted a second time.
	queue.Witness = book.DeliveryWitness(cfg.Agentbooks, bptmux.ClaudeProjectsRoot())
	queue.WitnessAll = book.DeliveryWitnessAll(cfg.Agentbooks, bptmux.ClaudeProjectsRoot())
	// And the other half of the same question: whether a given text is one the
	// witness could ever recognise. The queue holds an unconfirmed delivery open
	// for the transcript only when the answer is yes — otherwise nothing would
	// ever settle the record.
	queue.CanWitness = book.CanWitness
	queue.HasTranscript = book.TranscriptExists(cfg.Agentbooks, bptmux.ClaudeProjectsRoot())
	// The busy question, asked of the transcript rather than the screen. The pane
	// draws nothing at all while a long answer streams, so the screen gate alone
	// lets the queue paste into a working agent; this is what closes that window.
	queue.TurnOpen = book.TurnOpenProbe(cfg.Agentbooks, bptmux.ClaudeProjectsRoot())
	queue.RuntimeBlock = book.RuntimeBlockProbe(cfg.Agentbooks)
	queue.Binding = book.DeliveryBindingProbe(cfg.Agentbooks)
	// Combined delivery (off unless the config turns it on) and the agents it
	// may reach.
	queue.Batch = msgq.BatchConfig{Enabled: cfg.Delivery.Batch, MaxMessages: cfg.Delivery.BatchMaxMessages, MaxBytes: cfg.Delivery.BatchMaxBytes, Targets: cfg.Delivery.BatchTargets, Highlight: cfg.Delivery.BatchHighlight}
	queue.CanBatch = book.CanBatch
	// A delivery pass slower than this is reported once per slowPassEvery.
	queue.SlowPass = time.Minute
	// A spread announcement whose target went cold while it waited for its slot
	// goes to the offline spool instead of waking the agent.
	if cfg.StateDir != "" {
		queue.DeferCold = delivery.AnnounceDeferrer(cfg.StateDir, book.AnnounceWarmProbe(cfg.Agentbooks))
	}
	// Messages that crossed a trust boundary are pasted wrapped in an
	// untrusted-input frame. The framer key lives under StateDir so the daemon
	// and a synchronous bp msg frame a record identically; without a StateDir, or
	// if the key cannot be loaded, delivery runs unframed and says so loudly
	// rather than refusing to start.
	if cfg.StateDir != "" {
		queue.FrameExternal = delivery.External
		if render, err := delivery.Renderer(cfg.StateDir); err != nil {
			// Fail CLOSED: hold external records instead of pasting them raw, and
			// record the gap in the audit log the owner reads. (bp-guard D2.)
			queue.Render = delivery.FailClosedRenderer()
			logger.Printf("WARNING: inbound framing unavailable: %v; external messages are HELD, not delivered unframed", err)
			if auditErr := audit.Append(cfg.StateDir, audit.Event{Kind: "guard.frame.unavailable", Severity: audit.Alert, Reason: err.Error()}); auditErr != nil {
				logger.Printf("WARNING: could not record guard.frame.unavailable: %v", auditErr)
			}
		} else {
			queue.Render = render
		}
	}
	service := &Service{config: cfg, state: NewState(filepath.Join(cfg.StateDir, "jobs.json")), tmux: bptmux.New(), queue: queue, log: logger}
	return service
}

func (s *Service) Run(ctx context.Context) {
	if err := buildinfo.Record(filepath.Join(s.config.StateDir, "daemon-runtime.json")); err != nil {
		s.log.Printf("record daemon identity: %v", err)
	}
	// Before the first pass: a CLI with combined delivery on waits for this
	// marker, and this daemon starts combined pastes only while the binary it
	// runs is still the one on disk (msgq/batchcap.go).
	if err := s.queue.WriteBatchMarker(); err != nil {
		s.log.Printf("msgq: combined-delivery marker not written; combined pastes stay off: %v", err)
		s.queue.BatchGate = func() string { return "the daemon could not write its combined-delivery marker" }
	} else if executable, err := os.Executable(); err == nil {
		s.queue.BatchGate = s.queue.DaemonBatchCheck(executable)
	} else {
		s.queue.BatchGate = func() string { return "cannot identify the bp executable: " + err.Error() }
	}
	if executable, err := os.Executable(); err == nil {
		if resolved, resolveErr := filepath.EvalSymlinks(executable); resolveErr == nil {
			executable = resolved
		}
		supervisor := workflow.NewSupervisor(workflow.NewStore(s.config.StateDir), s.config.StateDir,
			workflow.CommandLauncher(executable, s.config.StateDir), s.log)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			if err := supervisor.Serve(ctx); err != nil && ctx.Err() == nil {
				s.log.Printf("workflow supervisor: %v", err)
			}
		}()
	} else {
		s.log.Printf("workflow supervisor disabled: resolve executable: %v", err)
	}
	s.startFederation(ctx)
	s.startLoop(ctx, "msgq", 5*time.Second, 30*time.Second, func(run context.Context, interval time.Duration) {
		s.tracked(run, "msgq", interval, func() error {
			return s.queue.Dispatch(run, s.tmux, func(message string) { s.log.Print(message) })
		})
	})
	// Spread announcements are released at their slots, not in bursts at the
	// next 30-second pass.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.queue.RunReleases(ctx, s.tmux, announceReleasePoll, func(message string) { s.log.Print(message) })
	}()
	s.startLoop(ctx, "agentbook-reconcile", 10*time.Second, time.Minute, func(run context.Context, interval time.Duration) {
		s.tracked(run, "agentbook-reconcile", interval, func() error { return s.reconcileExitedAgents(run) })
	})
	// Reopening the coordinator after it exits is the sessions module's.
	if s.module(modules.Sessions) {
		s.startLoop(ctx, "keepalive", 30*time.Second, 2*time.Minute, func(run context.Context, interval time.Duration) {
			s.tracked(run, "keepalive", interval, func() error { return s.keepalive(run) })
		})
	}
	// Legacy usage-policy can type /model and /effort directly into tmux.
	// Model changes belong to the operator; bp policy status remains available.

	monitor := s.module(modules.Monitor)
	if path, ok := s.usageBinary("usage-pulse"); ok && monitor {
		s.startLoop(ctx, "usage-pulse-chain", 90*time.Second, 5*time.Minute, func(run context.Context, interval time.Duration) {
			steps := []struct {
				name string
				args []string
			}{
				{"usage-pulse", []string{path}},
				{"dashboard-gen", []string{"/usr/bin/python3", "/srv/monitor/site/gen.py"}},
			}
			for _, step := range steps {
				if run.Err() != nil {
					return
				}
				// Dashboard generation must still run when the pulse command fails.
				_ = s.tracked(run, step.name, interval, func() error { return command(run, step.args...) })
			}
		})
	}
	if path, ok := s.usageBinary("usage-watch"); ok && monitor {
		s.startLoop(ctx, "usage-watch", 2*time.Minute, 10*time.Minute, func(run context.Context, interval time.Duration) {
			s.tracked(run, "usage-watch", interval, func() error { return command(run, path) })
		})
	}
	s.startLoop(ctx, "tokens-collect", 2*time.Minute, 5*time.Minute, func(run context.Context, interval time.Duration) {
		s.tracked(run, "tokens-collect", interval, func() error {
			config := tokens.DefaultConfig(s.config.StateDir, s.config.TokenAgentbooks)
			config.Log = s.log.Writer()
			_, err := tokens.Collect(config)
			return err
		})
	})
	// A Claude choice screen (an account switch brings the autocompact notice
	// to every Claude agent on the default login) stops delivery to that
	// agent until it is answered; see claudechoice.go.
	s.startLoop(ctx, claudeChoiceJob, time.Minute, 2*time.Minute, func(run context.Context, interval time.Duration) {
		s.tracked(run, claudeChoiceJob, interval, func() error { return s.claudeChoicePass(run) })
	})
	// One hourly sweep carries four watchdogs. The blocked-queue watchdog is
	// delivery integrity and runs on every install; the busy-detector,
	// merge and pane-recognition alarms are the monitor module's.
	s.startLoop(ctx, "busy-sanity", 5*time.Minute, time.Hour, func(run context.Context, interval time.Duration) {
		s.tracked(run, "busy-sanity", interval, func() error { return s.busySanity(run, monitor) })
	})
	// The owner server's monitoring scripts are the monitor module's.
	if monitor && s.watchRadarOn() {
		s.startLoop(ctx, "watch-radar-chain", 3*time.Minute, 30*time.Minute, func(run context.Context, interval time.Duration) {
			steps := []struct {
				name string
				args []string
			}{
				{"watch-radar", []string{"/usr/bin/python3", "/srv/monitor/watch/model_watch.py"}},
				{"watch-reactions", []string{"/usr/bin/python3", "/srv/monitor/watch/reactions.py"}},
			}
			for _, step := range steps {
				if run.Err() != nil {
					return
				}
				if err := s.tracked(run, step.name, interval, func() error {
					return commandDirEnv(run, "/srv/monitor/watch", []string{"AGENT=blueprint"}, step.args...)
				}); err != nil {
					return
				}
			}
		})
	} else if monitor {
		s.log.Print("watch-radar-chain: off (config watchRadar false or BP_WATCH_RADAR=0); the model radar runs elsewhere")
	}
	if monitor {
		// hermes-usage writes one line an hour into state/hermes-usage.jsonl.
		//
		// It exists because half of Hermes' cost is measured by a counter that
		// forgets: OpenRouter's usage_daily resets at midnight UTC, so a day's real
		// spend is only readable ON that day. The 2026-08-22 figure survives only
		// because it was queried by hand that evening, and the budget page built on
		// it carries "N=1" as its largest caveat — one day, one workload. An hourly
		// reader is the cheapest way to stop that from being true, and it matters
		// now: Ox Alpha may close around 27 Aug and the decision that follows wants
		// more than one day of evidence.
		//
		// The script is a pure reader (state.db opened read-only, no tmux, no
		// config writes) and swallows its own errors into the snapshot line, so a
		// failing measurement can never disturb delivery.
		s.startLoop(ctx, "hermes-usage", time.Minute, time.Hour, func(run context.Context, interval time.Duration) {
			s.tracked(run, "hermes-usage", interval, func() error {
				return commandDirEnv(run, "/srv/blueprint", []string{"AGENT=blueprint"},
					"/usr/bin/python3", "/srv/blueprint/scripts/hermes-usage-snapshot.py")
			})
		})
		s.startLoop(ctx, "watch-reset", 150*time.Second, 10*time.Minute, func(run context.Context, interval time.Duration) {
			s.tracked(run, "watch-reset", interval, func() error {
				return commandDirEnv(run, "/srv/monitor/watch", []string{"AGENT=blueprint"}, "/usr/bin/python3", "/srv/monitor/watch/reset_watch.py")
			})
		})
	}
	// Opt-in (claudeAccounts.autoSwitch): moves Claude Code to another stored
	// account when the active one nears its limit.
	if s.module(modules.Accounts) {
		s.startClaudeAccountAuto(ctx)
	}
	// Serve the owner's dashboard on loopback so nginx can proxy monitor.tunapro.xyz to it.
	if s.module(modules.UI) {
		s.startDashboard(ctx)
	}
	bridgePath := ""
	if s.config.WABridge && s.config.WAOutbox != "" && s.module(modules.WA) {
		candidate := filepath.Join(filepath.Dir(s.config.WAOutbox), "bridge.js")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			bridgePath = candidate
		}
	}
	if bridgePath == "" {
		s.log.Print("skipping wa-bridge: not configured")
	} else {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for ctx.Err() == nil {
				panicked := false
				func() {
					defer func() {
						if recovered := recover(); recovered != nil {
							panicked = true
							s.setState("wa-bridge", JobState{LastRun: time.Now().Format(time.RFC3339), Status: "failed", Error: fmt.Sprintf("panic: %v", recovered), NextRun: time.Now().Add(5 * time.Second).Format(time.RFC3339)})
							s.log.Printf("wa-bridge panic: %v", recovered)
						}
					}()
					s.superviseWA(ctx, bridgePath)
				}()
				if !panicked || !wait(ctx, 5*time.Second) {
					return
				}
			}
		}()
	}
	<-ctx.Done()
	s.wg.Wait()
}

func (s *Service) module(name string) bool {
	return modules.EnabledIn(s.config, name)
}

// coordinator is who the watchdogs report to: the first book's orchestrator,
// when a book lists it as an agent. A fresh install's book names the
// installer's placeholder "local" until onboarding picks a coordinator; an
// alarm queued to an agent that does not exist would never be read, so then
// it goes to the log alone.
func (s *Service) coordinator() string {
	fleet, err := book.LoadFleet(book.Paths(s.config.Agentbooks))
	if err != nil {
		return ""
	}
	// LoadFleet always adds the root as a bare entry; only a root some book
	// lists is an agent that can read the alarm.
	if len(fleet.Sources[fleet.Root]) == 0 {
		return ""
	}
	return fleet.Root
}

// alarm logs one watchdog finding and queues it to the coordinator.
func (s *Service) alarm(job, message string) {
	s.log.Print(message)
	s.enqueueAlarm(job, message)
}

// alarmBatchMaxLines and alarmBatchMaxBytes bound the one message a sweep's
// findings are folded into: each finding is a long line (a blocked-queue
// finding runs to some 450 characters), and the message is pasted into the
// coordinator's composer. The log keeps every finding regardless.
const (
	alarmBatchMaxLines = 40
	alarmBatchMaxBytes = 16 << 10
)

// alarmFindings sends one sweep's due findings of a watchdog as ONE message to
// the coordinator, so a sweep that finds a hundred panes queues one message,
// not a hundred. A single finding goes out exactly as alarm sends it. Every
// finding is logged on its own line either way. findings must already be in
// a stable order (dueFindingsWithin sorts them).
func (s *Service) alarmFindings(job string, findings []string) {
	switch len(findings) {
	case 0:
		return
	case 1:
		s.alarm(job, findings[0])
		return
	}
	for _, finding := range findings {
		s.log.Print(finding)
	}
	s.enqueueAlarm(job, alarmBatchText(job, findings))
}

// alarmBatchText is the folded message: a count line, then one finding per
// line up to alarmBatchMaxLines lines or alarmBatchMaxBytes bytes, then how
// many were left out and where to read them.
func alarmBatchText(job string, findings []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d findings in this sweep", job, len(findings))
	shown := 0
	for _, finding := range findings {
		line := strings.ReplaceAll(finding, "\n", " ")
		if shown == alarmBatchMaxLines || b.Len()+1+len(line) > alarmBatchMaxBytes {
			break
		}
		b.WriteString("\n")
		b.WriteString(line)
		shown++
	}
	if rest := len(findings) - shown; rest > 0 {
		fmt.Fprintf(&b, "\n... and %d more, see the daemon log (journalctl -u blueprint.service)", rest)
	}
	return b.String()
}

// enqueueAlarm queues message for the coordinator without logging it.
func (s *Service) enqueueAlarm(job, message string) {
	if s.queue == nil {
		return
	}
	to := s.coordinator()
	if to == "" {
		return
	}
	if _, err := s.queue.Enqueue(to, "bp", message); err != nil {
		s.log.Printf("%s: alarm could not be queued: %v", job, err)
	}
}

func (s *Service) startDashboard(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for ctx.Err() == nil {
			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						s.setState("dash-server", JobState{LastRun: time.Now().Format(time.RFC3339), Status: "failed", Error: fmt.Sprintf("panic: %v", recovered)})
					}
				}()
				s.setState("dash-server", JobState{LastRun: time.Now().Format(time.RFC3339), Status: "running"})
				if err := dashboard.Serve(ctx, dashboard.Options{Port: 8787, UsageBin: s.config.UsageBin, Open: func(string) {}}); err != nil && ctx.Err() == nil {
					s.setState("dash-server", JobState{LastRun: time.Now().Format(time.RFC3339), Status: "failed", Error: err.Error()})
					s.log.Printf("dash-server: %v", err)
				}
			}()
			if !wait(ctx, 5*time.Second) {
				return
			}
		}
	}()
}

// reconcileExitedAgents is the authoritative reconcile: the daemon's listing
// runs in the environment agents are opened under, so a reached server's
// listing closes what it lacks. When no server answers at the socket, the
// fleet is closed only if no tmux server process of this user is alive (a
// reboot, a crashed or exited server). A live server process behind a socket
// that does not answer is a removed socket file — a /tmp cleaner, a manual
// cleanup — with every session still running (tmux recreates the socket on
// SIGUSR1), so the pass changes nothing and logs that once. A listing that
// fails or cannot be parsed changes nothing.
func (s *Service) reconcileExitedAgents(ctx context.Context) error {
	listing, err := s.tmux.ListSessions(ctx)
	if err != nil {
		return err
	}
	if !listing.Reached {
		alive := s.serverProcessAlive
		if alive == nil {
			alive = func() bool { return tmuxServerProcessAlive("/proc", os.Geteuid()) }
		}
		if alive() {
			if !s.reconcileHeld {
				s.reconcileHeld = true
				s.log.Print("agentbook-reconcile: held: the tmux socket does not answer but a tmux server process of this user is running (socket file removed?); no agent is closed until it answers (SIGUSR1 to the tmux server recreates the socket)")
			}
			return nil
		}
	}
	if s.reconcileHeld {
		s.reconcileHeld = false
		s.log.Print("agentbook-reconcile: resumed: the tmux socket answers again or no tmux server process is left")
	}
	paths := book.Paths(s.config.Agentbooks)
	_, _, err = book.ReconcileFromListing(paths, listing, book.ReconcileDaemon, func(pid int) bool {
		if pid <= 1 {
			return false
		}
		err := syscall.Kill(pid, 0)
		return err == nil || err == syscall.EPERM
	}, time.Now())
	if err != nil || !s.config.Lifecycle.ArchiveOnClose {
		return err
	}
	results, err := book.ArchiveClosedEphemerals(paths, func(agent book.Agent) error {
		return s.archiveGuard(ctx, agent)
	})
	for _, result := range results {
		s.log.Print(result)
	}
	return err
}

// tmuxServerProcessAlive reports whether procRoot lists a process whose comm
// is "tmux: server" (the name the tmux server gives itself) with effective
// uid euid. Without a readable procRoot (no /proc, e.g. macOS) it reports
// false, which leaves the reconcile as it was before this check.
func tmuxServerProcessAlive(procRoot string, euid int) bool {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		dir := filepath.Join(procRoot, entry.Name())
		comm, err := os.ReadFile(filepath.Join(dir, "comm"))
		if err != nil || strings.TrimSpace(string(comm)) != "tmux: server" {
			continue
		}
		status, err := os.ReadFile(filepath.Join(dir, "status"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(status), "\n") {
			fields := strings.Fields(line)
			// Uid: real effective saved filesystem
			if len(fields) >= 3 && fields[0] == "Uid:" && fields[2] == strconv.Itoa(euid) {
				return true
			}
		}
	}
	return false
}

func (s *Service) archiveGuard(ctx context.Context, agent book.Agent) error {
	if s.tmux == nil {
		return fmt.Errorf("cannot verify closed session: tmux is unavailable")
	}
	sessions, err := s.tmux.Sessions(ctx)
	if err != nil {
		return fmt.Errorf("cannot verify closed session: %w", err)
	}
	for _, session := range sessions {
		if session == agent.Name {
			return fmt.Errorf("%s has a tmux session; exit its CLI before archive (no process was stopped)", agent.Name)
		}
	}

	if agent.Launch != nil && agent.Launch.Remote != "" {
		id := agent.IdentityThreadID
		if id == "" {
			id = agent.Launch.ResumeID
		}
		if !archiveThreadIDPattern.MatchString(id) {
			return fmt.Errorf("%s has no valid remote thread binding; inspect bp doctor --agent %s", agent.Name, agent.Name)
		}
		home := bptmux.CodexProcessInfo(0).Home
		if agent.Local != nil && agent.Local.Home != "" {
			home = agent.Local.Home
		}
		socket := bptmux.CodexSocket(home, agent.Launch.Remote)
		if socket == "" {
			return fmt.Errorf("%s remote thread state cannot be verified; no record changed", agent.Name)
		}
		remoteCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		rpc, err := codexrpc.DialUnix(remoteCtx, socket)
		if err != nil {
			return fmt.Errorf("cannot verify remote thread is unloaded: %w", err)
		}
		defer rpc.Close()
		thread, err := rpc.ThreadRead(remoteCtx, id)
		if err != nil || thread.ID != id || thread.Status.Type != "notLoaded" {
			return fmt.Errorf("%s remote thread is loaded or unverified; no record changed", agent.Name)
		}
	}

	if s.queue != nil {
		messages, err := s.queue.List()
		if err != nil {
			return err
		}
		for _, message := range messages {
			if message.To == agent.Name || strings.TrimSuffix(message.From, "?") == agent.Name {
				return fmt.Errorf("%s has pending channel %s; inspect bp qstat %s first", agent.Name, message.ID, message.ID)
			}
		}
	}
	if s.config.StateDir != "" {
		status, err := pending.Stat(s.config.StateDir, agent.Name)
		if err != nil {
			return err
		}
		if status.Items+status.Dropped > 0 || len(status.Held) > 0 {
			return fmt.Errorf("%s has pending announcements (%d deliverable, %d held); preserve and resolve them before archive", agent.Name, status.Items, len(status.Held))
		}
	}
	return nil
}

func (s *Service) startFederation(ctx context.Context) {
	if s.config.InvalidConfig != "" {
		err := fmt.Errorf("federation disabled because config.json is invalid: %s", s.config.InvalidConfig)
		s.setState("fed-server", JobState{LastRun: time.Now().Format(time.RFC3339), Status: "failed", Error: err.Error()})
		s.log.Printf("fed-server: %v", err)
		return
	}
	if s.config.Fed == nil {
		return
	}
	switch s.config.Fed.Mode {
	case "hub":
		hub, err := fed.NewHub(s.config.StateDir, s.config.Fed.PeerName, s.queue)
		if err != nil {
			s.setState("fed-server", JobState{LastRun: time.Now().Format(time.RFC3339), Status: "failed", Error: err.Error()})
			s.log.Printf("fed-server: %v", err)
			return
		}
		hub.Log = s.log.Writer()
		hub.Outbox.Log = s.log.Writer()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			started := time.Now()
			s.setState("fed-server", JobState{LastRun: started.Format(time.RFC3339), Status: "running"})
			if err := hub.Serve(ctx, s.config.Fed.Listen); err != nil && ctx.Err() == nil {
				s.setState("fed-server", JobState{LastRun: started.Format(time.RFC3339), Status: "failed", Error: err.Error(), Duration: time.Since(started).Round(time.Millisecond).String()})
				s.log.Printf("fed-server: %v", err)
				return
			}
			s.setState("fed-server", JobState{LastRun: started.Format(time.RFC3339), Status: "stopped", Duration: time.Since(started).Round(time.Millisecond).String()})
		}()
	case "client":
		client := fed.NewClient(s.config.Fed.Hub, s.config.Fed.Token)
		client.Log = s.log.Writer()
		client.Expose = s.config.Fed.Expose
		failures := 0
		reported := false
		s.startLoop(ctx, "fed-poll", 5*time.Second, 5*time.Second, func(run context.Context, interval time.Duration) {
			started := time.Now()
			count, err := client.PollAndEnqueue(run, s.config.StateDir, s.queue)
			state := JobState{LastRun: started.Format(time.RFC3339), Status: "ok", NextRun: started.Add(interval).Format(time.RFC3339), Duration: time.Since(started).Round(time.Millisecond).String()}
			if err != nil {
				failures++
				state.Status = "failed"
				state.Error = err.Error()
				if failures >= 5 && !reported {
					s.log.Printf("fed-poll: %d consecutive failures: %v", failures, err)
					reported = true
				}
			} else {
				if count > 0 {
					s.log.Printf("fed-poll: queued %d message(s)", count)
				}
				failures = 0
				reported = false
			}
			if run.Err() != nil {
				state.Status = "stopped"
				state.Error = ""
			}
			s.setState("fed-poll", state)
		})
	}
}

func (s *Service) usageBinary(name string) (string, bool) {
	if s.config.UsageBin != "" {
		path := filepath.Join(s.config.UsageBin, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return path, true
		}
	}
	s.log.Printf("skipping %s: not configured", name)
	return "", false
}

// startLoop uses a buffered work channel and one worker, so ticks never overlap.
func (s *Service) startLoop(ctx context.Context, name string, initialDelay, interval time.Duration, work func(context.Context, time.Duration)) {
	trigger := make(chan struct{}, 1)
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		if !wait(ctx, initialDelay) {
			return
		}
		trigger <- struct{}{}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				select {
				case trigger <- struct{}{}:
				default:
				}
			}
		}
	}()
	go func() {
		defer s.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-trigger:
				func() {
					defer func() {
						if recovered := recover(); recovered != nil {
							s.setState(name, JobState{LastRun: time.Now().Format(time.RFC3339), Status: "failed", Error: fmt.Sprintf("panic: %v", recovered), NextRun: time.Now().Add(interval).Format(time.RFC3339)})
							s.log.Printf("%s panic: %v", name, recovered)
						}
					}()
					work(ctx, interval)
				}()
			}
		}
	}()
}

func (s *Service) tracked(ctx context.Context, name string, interval time.Duration, work func() error) error {
	started := time.Now()
	next := started.Add(interval).Format(time.RFC3339)
	s.setState(name, JobState{LastRun: started.Format(time.RFC3339), Status: "running", NextRun: next})
	err := work()
	state := JobState{LastRun: started.Format(time.RFC3339), Status: "ok", NextRun: next, Duration: time.Since(started).Round(time.Millisecond).String()}
	if err != nil {
		state.Status = "failed"
		state.Error = err.Error()
		s.log.Printf("%s: %v", name, err)
	}
	if ctx.Err() != nil {
		state.Status = "stopped"
		state.Error = ""
	}
	s.setState(name, state)
	return err
}

func (s *Service) setState(name string, state JobState) {
	if err := s.state.update(name, state); err != nil {
		s.log.Printf("could not write jobs state (%s): %v", name, err)
	}
}

func command(ctx context.Context, args ...string) error {
	return commandDir(ctx, "", args...)
}

func commandDir(ctx context.Context, dir string, args ...string) error {
	return commandDirEnv(ctx, dir, nil, args...)
}

func commandDirEnv(ctx context.Context, dir string, extraEnv []string, args ...string) error {
	if len(args) == 0 {
		return fmt.Errorf("empty command")
	}
	// Periodic jobs yield the CPU to agents and interactive work.
	cmd := lowprio.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), "TMUX_TMPDIR=/tmp")
	cmd.Env = append(cmd.Env, extraEnv...)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", args[0], err)
	}
	return nil
}

func (s *Service) keepalive(ctx context.Context) error {
	fleet, err := book.LoadFleet(book.Paths(s.config.Agentbooks))
	if err != nil {
		return err
	}
	name := fleet.Root
	if s.tmux.HasSession(ctx, name) {
		return nil
	}
	agent := fleet.Agents[name]
	// No guessed cwd, harness, permissions or fresh conversation after a crash.
	if agent.Launch == nil {
		return fmt.Errorf("keepalive: %s has no recorded launch; manual recovery required", name)
	}
	opts := *agent.Launch
	opts.NoPrompt, opts.Legacy, opts.Resume = true, s.config.Legacy, true
	opts.RemoteControl = s.config.RemoteControlOnOpen
	if opts.Codex && s.config.CodexDisabled() {
		// Refusing would leave the coordinator down; the record is the
		// operator's to change (bp doctor lists it).
		s.log.Printf("keepalive: %s is relaunched as Codex from its recorded launch although codex.disabled is set", name)
	}
	if opts.Codex {
		if opts.ResumeID == "" {
			return fmt.Errorf("keepalive: %s has no recorded Codex thread", name)
		}
		opts.Resume = true
	}
	dir := book.FirstPath(agent.Folder)
	if dir == "" {
		return fmt.Errorf("keepalive: %s has no workspace", name)
	}
	s.keepaliveAccount(fleet, name, &opts)
	if err := s.tmux.Open(ctx, name, dir, opts, func(message string) { s.log.Print(message) }); err != nil {
		return err
	}
	return book.SetStatus(s.config.Agentbooks, name, "open", dir, book.Registration{})
}

// --- busy-sanity: a watchdog for the busy DETECTOR, not for the agents --------
//
// On 2026-08-15 Claude Code 2.1.233 stopped printing "esc to interrupt" in a
// working pane, and tmux.Busy — which required that phrase before looking at
// anything else — began returning false for every Claude pane on the machine.
// Nothing failed loudly: `bp status` showed an idle fleet, and every guard built
// on Busy (compact, the queue's refusal to type into a working pane, the send
// path's pre-flight check) quietly stopped guarding. The signature had drifted
// once before, and it will drift again; what was missing was not a better regex
// but a way to NOTICE.
//
// So this loop watches the detector against a fact that no UI change can take
// away: panes whose content keeps changing are panes where turns are running. If
// agent panes have been moving for a whole day while Busy never once said "yes",
// the detector — not the fleet — is what stopped working, and the operator hears
// about it in one message rather than after weeks of paper guarantees.
//
// Deliberately dull about everything else: it presses nothing, touches no pane,
// and its verdict is one message per day at most.
//
// WHAT IT MEASURES, and why that changed on 2026-08-18. The first version judged
// Busy against pane CONTENT CHANGE: "agent panes moved for a whole day while Busy
// never said yes" raised the alarm. That rule fired on 2026-08-18 with the screen
// signature perfectly intact — a live capture that day read
// "* Zigzagging… (37s · ↓ 1.3k tokens)" (plain ASCII star, a two-line Tip block
// wedged between it and the composer) and Busy returned true on it inside the
// 8-row window. Three structural reasons, none of them drift:
//
//   - an hourly sweep is POINT sampling. Short turns on a quiet night are simply
//     not there at the second the sweep looks, so LastBusySeen ages out;
//   - the activity side has no such problem — hashes differ if the pane moved at
//     ANY point BETWEEN two sweeps, so it keeps filling from turns the busy side
//     could never have caught. The two observations are not sampled alike, and
//     comparing them compares sampling rates as much as detectors;
//   - the screen is blind for a whole phase by design (a streaming answer draws no
//     indicator at all — see book.TurnOpen), so a stream-heavy day makes an
//     entirely healthy screen gate look mute.
//
// So "activity without busy" is structurally open to false alarms, and a watchdog
// that cries wolf is one nobody reads. What replaces it is CROSS-GATE COHERENCE.
// There are two independent busy gates — the screen (bptmux.Busy) and the
// transcript (book.TurnOpen) — and in a healthy fleet they largely overlap. Every
// sweep in which some pane reads TurnOpen=true is a sample of "this agent is
// mid-turn", i.e. evidence that the SCREEN should have been showing something too
// at some point; the loop counts those samples and waits for a sweep in which one
// pane satisfies BOTH gates at once. When that agreement stops happening while the
// samples pile up, the screen signature has drifted — and this is provable in
// hours rather than assumed from a day of silence.
//
// The counter is what makes the two failure modes separable. A genuinely quiet
// fleet accumulates no TurnOpen samples at all, so there is no evidence, and no
// alarm: exactly the false-alarm class above, gone. The streaming blind window
// explains single samples but cannot explain twelve — tool and thinking phases are
// the bulk of every turn and both draw the spinner, so twelve independent mid-turn
// samples without one agreement is a signature change, not a statistic.
//
// The screen gate remains the detector UNDER TEST: TurnOpen is read only as the
// witness that work existed, never as an answer to "is Busy working". LastBusySeen
// and LastActivitySeen are still recorded because they are worth having in hand
// during an incident, but nothing alarms on them any more.
const (
	// busySanityFile lives under StateDir next to jobs.json.
	busySanityFile = "busy-sanity.json"
	// busySanityWindow is the alarm's cooldown: say it once a day, not hourly.
	busySanityWindow = 24 * time.Hour
	// busySanityGateSamples is how much mid-turn evidence must go unmatched by the
	// screen before the loop calls it drift. Twelve is chosen against the one thing
	// that innocently produces unmatched samples — the streaming blind window —
	// where a single sample is unremarkable and twelve in a row is not: streaming is
	// a minority of a turn's wall clock, and these samples come from different
	// sweeps and usually different panes.
	busySanityGateSamples = 12
	// busySanityGateSweepCap is the most one sweep may contribute to that count, and
	// it is what makes the samples INDEPENDENT rather than merely numerous. A sweep
	// reads every pane in one instant, so a twenty-agent fleet could in principle
	// hand over twelve samples in a single frame — and a single frame is exactly what
	// the streaming blind window can cover. A quarter of the threshold means at least
	// four sweeps must speak before the count is full. It costs nothing in practice
	// (a healthy hourly loop cannot reach twelve inside the silence clause anyway,
	// and a drifted fleet keeps producing samples every hour) and it covers the two
	// cases where sweeps are not an hour apart: repeated daemon restarts, and the
	// first sweeps after this measure ships onto a state file that already carries an
	// old observation start and no agreement.
	busySanityGateSweepCap = busySanityGateSamples / 4
	// busySanityGateSilence is how long the agreement must have been missing on top
	// of that. It is the second, independent axis: the counter can fill quickly on a
	// busy fleet, and this keeps a burst of samples inside one working hour from
	// standing in for a lasting divergence. It also covers the fresh install, where
	// there is no agreement yet and the observation start is measured from instead.
	busySanityGateSilence = 6 * time.Hour
)

// busySanityMessage is written for a human, so it names the suspicion, the thing
// that is now untrustworthy, where to look — and, just as important during an
// incident, what still works: the queue and `bp status` OR both gates, so the
// transcript gate is holding the fleet's busy verdicts up while the screen one is
// suspect.
func busySanityMessage(samples int) string {
	// The wording names BOTH gates on purpose. The first version accused the
	// screen ("the signature may have drifted") and server-main spent a measurement round
	// proving it innocent on 2026-08-28 — the samples were phantoms from
	// TurnOpen's freshness window, not screen misses. An alarm that names one
	// suspect sends its reader there first.
	return fmt.Sprintf("bp: the screen busy signature and transcript gate have disagreed for %d samples. BOTH SIDES ARE SUSPECT: (a) the screen signature may have drifted — internal/tmux Busy(); (b) TurnOpen may count non-turn writes as turns — internal/book/turnopen.go. To distinguish them, compare the screen via Busy() with the transcript via tailTurnPhase at the same time in a live pane. bp status delivery gates remain conservative in both cases (uncertain = busy).", samples)
}

// busySanityState is the whole memory of the loop. Timestamps are RFC3339 so the
// file can be read by a human during an incident.
type busySanityState struct {
	// Since is when observation started (first run, or the run after an
	// unreadable file). It stands in for LastGateAgree until the two gates have
	// agreed once, so a fresh install cannot alarm out of its first hour.
	Since string `json:"since,omitempty"`
	// TurnOpenSamples counts, since the last screen agreement, the panes seen
	// mid-turn by the transcript gate. It is one running total for the fleet
	// rather than a tally per pane: what is being counted is evidence that the
	// screen had something to show, and any pane's turn is that evidence.
	TurnOpenSamples int `json:"turn_open_samples,omitempty"`
	// LastGateAgree: the last time ONE pane satisfied BOTH gates in ONE sweep.
	// This is the fact whose absence is the alarm, and seeing it resets the count.
	LastGateAgree string `json:"last_gate_agree,omitempty"`
	// LastBusySeen: the last time ANY agent pane read as busy. Diagnostic only
	// since 2026-08-18 — kept because it is the first thing worth knowing when the
	// alarm does fire, but no longer able to raise one.
	LastBusySeen string `json:"last_busy_seen,omitempty"`
	// LastActivitySeen: the last time an agent pane's content DIFFERED from the
	// previous sweep. Also diagnostic only: it is sampled between sweeps while the
	// busy side is sampled at them, which is what made the old rule fire on a
	// healthy detector.
	LastActivitySeen string `json:"last_activity_seen,omitempty"`
	// LastAlarm enforces the one-per-window cooldown.
	LastAlarm string `json:"last_alarm,omitempty"`
	// PaneHashes carries the previous sweep's fingerprints, per session.
	PaneHashes map[string]string `json:"pane_hashes,omitempty"`
	// MergeSeen holds the "<agent>@<record timestamp>" keys of the damaged
	// deliveries already reported (see merge.go). It shares this file because it
	// shares the loop, and because both are answers to the same question: is the
	// machinery under bp still doing what it says.
	MergeSeen []string `json:"merge_seen,omitempty"`
	// MergeWatermark is the moment up to which transcripts have already been
	// examined for damaged deliveries. Only records NEWER than it are ever
	// reported, so the detector's silence means "clean since the last sweep" —
	// not "clean, or drowning you in history". See merge.go for why it exists.
	MergeWatermark string `json:"merge_watermark,omitempty"`
	// PaneSanityReported maps an agent to the moment its recognition
	// contradiction was last reported (see panesanity.go). An entry is dropped
	// as soon as the contradiction clears, so a relapse alarms again.
	PaneSanityReported map[string]string `json:"pane_sanity_reported,omitempty"`
	// PaneSanityPending debounces the session-file class of pane-sanity finding
	// (see panesanity.go): it holds an agent seen with an unresolvable transcript
	// on one sweep but not yet confirmed on the next. A live Claude pane's 96 MB+
	// transcript can be momentarily unreadable (compaction, a concurrent write,
	// fd pressure under load) and resolve on the very next sweep, so one bad
	// sample must not alarm. Dropped as soon as the transcript resolves again.
	PaneSanityPending map[string]string `json:"pane_sanity_pending,omitempty"`
	// BlockedQueueReported maps an agent to the moment its stuck-queue block was
	// last reported (see blockedqueue.go). Dropped as soon as the queue drains, so
	// a new block alarms again.
	BlockedQueueReported map[string]string `json:"blocked_queue_reported,omitempty"`
}

// busySanity runs one sweep. Errors from a single pane are never fatal: a session
// that closed between the listing and the capture proves nothing either way, and
// the loop must keep its own state file current regardless. monitor reports
// whether the monitor module's alarms run; the blocked-queue watchdog always does.
// claudeSessionResolvable reports whether bp can locate a live Claude session
// file for this pane the SAME way the status reader does (internal/book
// observedRuntimeState -> claudeRuntimeBound): first the process binding —
// pane PID -> child claude PID -> ~/.claude/sessions/<pid>.json sessionId,
// which is title-independent and follows /resume — and only if that fails the
// newest-transcript-by-title fallback.
//
// The class-B watchdog must ask the same question the reader answers, or it
// cries wolf. It keyed on the title alone (ResumeSessionPath) and so alarmed on
// server-main, whose orchestration name ("server-main") no longer equals the
// customTitle its transcript carries ("server-main-claude", renamed 2026-10-07):
// the reader binds by process session and never looked at that title, so the
// agent's context/model/turn were never actually blank. Any renamed or
// shared-cwd Claude agent hits the same divergence; the fix is generic.
func claudeSessionResolvable(projects, dir string, panePID int, agent string) bool {
	if id, err := bptmux.ClaudeProcessSession(panePID, dir); err == nil && id != "" {
		if _, err := bptmux.ClaudeSessionPathForID(projects, dir, id); err == nil {
			return true
		}
	}
	_, ok := bptmux.ResumeSessionPath(projects, dir, agent)
	return ok
}

func (s *Service) busySanity(ctx context.Context, monitor bool) error {
	path := filepath.Join(s.config.StateDir, busySanityFile)
	state := readBusySanity(path)
	sessions, err := s.tmux.Sessions(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	// The transcript gate needs each agent's folder, and the fleet changes under a
	// long-running daemon, so the agentbooks are re-read every sweep — the same
	// reason book.TurnOpenProbe re-reads them per call. TurnOpen is called directly
	// instead of through the probe so one load serves the whole sweep. An
	// unreadable book leaves an empty fleet, which resolves no folder, which yields
	// no samples: the loop goes quiet rather than guessing, which is the only safe
	// direction for a watchdog.
	fleet, _ := book.LoadFleet(book.Paths(s.config.Agentbooks))
	hashes := make(map[string]string, len(sessions))
	observations := make([]paneObservation, 0, len(sessions))
	// busyBy carries each agent pane's busy verdict out of the sweep for the
	// blocked-queue watchdog, which only alarms on an IDLE agent.
	busyBy := make(map[string]bool, len(sessions))
	busy, moved, agreed := false, false, false
	samples := 0
	for _, session := range sessions {
		// Only agent panes count, on every signal. A plain shell tailing a log
		// changes every second and can never be busy, and letting it feed the
		// activity side would eventually raise an alarm about nothing — which is
		// the one way a watchdog like this gets ignored.
		process, err := s.tmux.PaneProcess(ctx, session)
		if err != nil {
			continue
		}
		pane, err := s.tmux.Capture(ctx, session)
		if err != nil {
			continue
		}
		// The capture is taken BEFORE the agent test rather than after it, because
		// the test now needs it: a Hermes pane reports "python" and is only an agent
		// pane when its screen says so (2026-08-22). The order change costs one
		// capture per non-agent session in a sweep that already captures every agent
		// one, and buys the watchdog its Hermes samples — a signature that drifts on
		// a pane type nobody is sampling is a signature nobody finds out about.
		// Every session feeds the recognition watchdog, including the ones this
		// loop is about to skip: a pane bp does NOT count as an agent is exactly
		// the case that watchdog exists for (panesanity.go).
		isAgent := bptmux.IsAgentPane(process.Command, pane)
		observation := paneObservation{
			Session:    session,
			Open:       fleet.Agents[session].Status == "open",
			IsAgent:    isAgent,
			ClaudePane: process.Command == "claude",
			Command:    process.Command,
			Shell:      bptmux.IsShellCommand(process.Command),
			Folder:     fleet.Agents[session].Folder,
		}
		if !isAgent {
			observation.Binary = paneAgentBinary(process.PID)
		} else if observation.ClaudePane {
			observation.SessionFound = claudeSessionResolvable(bptmux.ClaudeProjectsRootFor(process.PID), cache.FolderPath(observation.Folder), process.PID, session)
		}
		observations = append(observations, observation)
		if !isAgent {
			continue
		}
		hash := paneHash(pane)
		hashes[session] = hash
		screen := bptmux.Busy(pane)
		busyBy[session] = screen
		if screen {
			busy = true
		}
		// The two gates are read on the SAME pane in the SAME sweep, which is what
		// makes agreement mean anything: a Codex pane (no session file) or an agent
		// missing from the book answers false here and simply contributes nothing
		// in either direction.
		runtime := book.RuntimeFor(ctx, s.tmux, fleet, session)
		if runtime.Activity != nil && runtime.Activity.TurnBusy != nil && *runtime.Activity.TurnBusy && runtime.Activity.State != "unknown" {
			observations[len(observations)-1].TurnBusy = true
			samples++
			if screen {
				agreed = true
			}
		}
		if previous, seen := state.PaneHashes[session]; seen && previous != hash {
			moved = true
		}
	}
	state.PaneHashes = hashes
	if state.Since == "" {
		state.Since = now.Format(time.RFC3339)
	}
	if busy {
		state.LastBusySeen = now.Format(time.RFC3339)
	}
	if moved {
		state.LastActivitySeen = now.Format(time.RFC3339)
	}
	state.observeGates(now, samples, agreed)
	if monitor && state.alarmDue(now) {
		state.LastAlarm = now.Format(time.RFC3339)
		s.alarm("busy-sanity", busySanityMessage(state.TurnOpenSamples))
	}
	// The second watchdog on the same hourly beat, and on the same principle: this
	// one reads what the agents RECEIVED and asks whether it still looks like one
	// message per delivery. It shares the state file, never fails the sweep, and is
	// run last so a failure in it cannot cost the busy verdict its bookkeeping.
	if monitor {
		s.mergeScan(sessions, &state, now)
	}
	// The third watchdog on the same beat: whether bp still RECOGNISES the agents
	// it is supposed to be talking to. Run after the others for the same reason —
	// a failure here must not cost the sweep its bookkeeping.
	if monitor {
		s.paneSanityScan(observations, &state, now)
	}
	// The fourth watchdog on the same beat: whether a message is stuck in the
	// queue at an idle agent because the composer is not free. Run last, after the
	// bookkeeping the busy verdict needs, for the same reason as the others — a
	// failure here must not cost the sweep its state.
	s.blockedQueueScan(observations, busyBy, &state, now)
	return writeBusySanity(path, state)
}

// observeGates folds one sweep's readings into the running measure, and is kept
// apart from the sweep for the same reason alarmDue is: it can then be read, and
// tested, without tmux.
//
// One agreement anywhere in the fleet clears the whole count, including samples
// taken from other panes in the same sweep. The question the counter asks is
// whether the screen signature still matches ANY live turn, and one match answers
// it — carrying a remainder forward would only make the next alarm fire early on
// evidence that has already been contradicted.
func (b *busySanityState) observeGates(now time.Time, samples int, agreed bool) {
	if agreed {
		b.LastGateAgree = now.Format(time.RFC3339)
		b.TurnOpenSamples = 0
		return
	}
	if samples > busySanityGateSweepCap {
		samples = busySanityGateSweepCap
	}
	b.TurnOpenSamples += samples
}

// alarmDue is the whole decision, kept apart from the sweep so it can be read —
// and tested — without tmux. Three clauses, all of them required:
//
//   - enough unmatched mid-turn evidence has piled up (there was something for
//     the screen to show, repeatedly, and it never showed it);
//   - the gates have not agreed for busySanityGateSilence — measured from the last
//     agreement, or from the start of observation when there has never been one;
//   - no alarm was raised within the cooldown (say it once a day, not hourly).
//
// The counter alone is not the verdict and neither is the elapsed time: samples
// say the evidence exists, hours say the divergence has lasted. A quiet fleet
// fails the first clause, a busy morning of one drifted hour fails the second.
//
// An unparsable or missing timestamp reads as "cannot tell", and cannot-tell never
// alarms: with no observation start and no agreement on record there is nothing to
// measure the silence against. A stamp in the FUTURE (a clock step) only delays.
func (b busySanityState) alarmDue(now time.Time) bool {
	if b.TurnOpenSamples < busySanityGateSamples || recentStamp(b.LastAlarm, now) {
		return false
	}
	// Since is the fallback rather than a separate clause: before the first
	// agreement it IS the moment from which the gates have been out of step.
	agreed := b.LastGateAgree
	if agreed == "" {
		agreed = b.Since
	}
	when, err := time.Parse(time.RFC3339, agreed)
	if err != nil {
		return false
	}
	return now.Sub(when) >= busySanityGateSilence
}

// recentStamp reports whether an RFC3339 stamp lies within the cooldown window
// before now. A stamp in the FUTURE (a clock step) counts as recent: that
// direction only ever delays an alarm, never invents one.
func recentStamp(value string, now time.Time) bool {
	when, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return false
	}
	return now.Sub(when) < busySanityWindow
}

// paneHash fingerprints a capture. FNV-1a is chosen for being cheap and
// dependency-free: the only question asked of it is "did this screen change",
// where a collision costs one missed sweep and nothing else.
func paneHash(pane string) string {
	sum := fnv.New64a()
	_, _ = sum.Write([]byte(pane))
	return fmt.Sprintf("%016x", sum.Sum64())
}

// readBusySanity returns the previous sweep's state, or a zero state whenever the
// file is missing or unreadable. A zero state restarts the observation window
// rather than alarming on partial evidence.
func readBusySanity(path string) busySanityState {
	data, err := os.ReadFile(path)
	if err != nil {
		return busySanityState{}
	}
	var state busySanityState
	if err := json.Unmarshal(data, &state); err != nil {
		return busySanityState{}
	}
	return state
}

// writeBusySanity replaces the file atomically, so a sweep interrupted mid-write
// leaves the previous state rather than a truncated one.
func writeBusySanity(path string, state busySanityState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, append(data, '\n'), 0644); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

// superviseWA runs the WhatsApp bridge and restarts it when it exits. Before
// every start — the first and each restart — it removes any other live
// process that is this bridge (removeLeftoverBridges): when this loop starts a
// bridge, its previous child has already been waited for, so whatever is
// found is an orphan of an earlier daemon (SIGKILLed or crashed) or of a
// panicked supervisor, and a second connection on one WhatsApp session must
// never exist. A leftover that cannot be removed blocks the start: the job is
// marked failed, the coordinator is alarmed once, and the check is retried
// every 5 seconds.
func (s *Service) superviseWA(ctx context.Context, bridgePath string) {
	const name = "wa-bridge"
	ops := s.bridgeOps()
	leftoverAlarmed := false
	for ctx.Err() == nil {
		started := time.Now()
		if err := s.removeLeftoverBridges(ctx, bridgePath); err != nil {
			if ctx.Err() != nil {
				return
			}
			s.setState(name, JobState{LastRun: started.Format(time.RFC3339), Status: "failed", Error: err.Error(), NextRun: time.Now().Add(ops.retry).Format(time.RFC3339)})
			if !leftoverAlarmed {
				leftoverAlarmed = true
				s.alarm(name, "bp: wa-bridge not started: "+err.Error()+". Retrying every 5s; inspect the process before killing it by hand.")
			} else {
				s.log.Printf("%s: %v", name, err)
			}
			if !wait(ctx, ops.retry) {
				return
			}
			continue
		}
		leftoverAlarmed = false
		cmd := ops.command(bridgePath)
		cmd.Stdout = io.Discard
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			s.setState(name, JobState{LastRun: started.Format(time.RFC3339), Status: "failed", Error: err.Error(), NextRun: time.Now().Add(ops.retry).Format(time.RFC3339)})
			if !wait(ctx, ops.retry) {
				return
			}
			continue
		}
		s.setState(name, JobState{LastRun: started.Format(time.RFC3339), Status: "running"})
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if ctx.Err() != nil {
				s.setState(name, JobState{LastRun: started.Format(time.RFC3339), Status: "stopped", Duration: time.Since(started).Round(time.Millisecond).String()})
				return
			}
			state := JobState{LastRun: started.Format(time.RFC3339), Status: "failed", Duration: time.Since(started).Round(time.Millisecond).String(), NextRun: time.Now().Add(ops.retry).Format(time.RFC3339)}
			if err != nil {
				state.Error = err.Error()
			} else {
				state.Error = "unexpected exit"
			}
			s.setState(name, state)
			if !wait(ctx, ops.retry) {
				return
			}
		case <-ctx.Done():
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
			s.setState(name, JobState{LastRun: started.Format(time.RFC3339), Status: "stopped", Duration: time.Since(started).Round(time.Millisecond).String()})
			return
		}
	}
}

func wait(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// watchRadarOn says whether the daemon runs the owner server's radar chain
// (model_watch.py, reactions.py). On by default; config watchRadar false or
// BP_WATCH_RADAR=0 turns it off once an external service runs the radar.
func (s *Service) watchRadarOn() bool {
	if v := strings.TrimSpace(os.Getenv("BP_WATCH_RADAR")); v != "" {
		return v != "0" && !strings.EqualFold(v, "false") && !strings.EqualFold(v, "off")
	}
	return s.config.WatchRadar == nil || *s.config.WatchRadar
}
