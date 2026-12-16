package main

import (
	"blueprint/internal/modules"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"blueprint/internal/book"
	"blueprint/internal/cache"
	bpconfig "blueprint/internal/config"
	"blueprint/internal/pending"
	bptmux "blueprint/internal/tmux"
	"blueprint/internal/usagecli"
	"blueprint/internal/userhome"
)

// bar renders one tmux status-right line for a single agent. It is called by
// every pane's status bar on every status-interval tick, so it must stay cheap:
// a short-lived cache file absorbs the repeats and the measurement itself only
// reads the tail of one session file.
//
// The blueprint palette: accent #7ea6ff (111), dim #7c8aa5 (103), ink (189).
// Colour carries the warning, not shouting — only the segment that is off
// changes hue, so a healthy bar stays grey-blue.
// Each segment is a filled block: readable at a glance from across the room,
// which fading foreground colour is not. Quiet segments keep the bar's own dark
// blue; only a segment that wants attention lights up.
// Every metric is a filled chip in its own colour, and the gaps between chips
// are grey so neighbouring chips never bleed into one another. The name plate
// is grey too: it carries the agent's accent as text, so it stays legible
// against the accent-coloured bar without competing with the metrics.
const (
	barGap = "colour236" // grey between chips, and behind the name plate

	barQuiet = "colour240" // resting: a chip that says nothing is wrong
	barCalm  = "colour31"  // steady blue: warm cache, good news
	barWarn  = "colour136" // amber: worth knowing
	barAlert = "colour131" // red: act before the next long task

	// tmux 3.4 reruns #() jobs on any status redraw, not only status-interval.
	// The daemon renders attached bars itself (@bp-bar/@bp-name), so this cache
	// only guards the #() fallback and direct CLI calls. Matching the daemon's
	// two-second scan bounds a fallback's compute rate to what the daemon pays,
	// while a native /rename or new usage still shows up within seconds.
	barCacheTTL = 2 * time.Second

	// barDefaultAccent is Claude Code's own default plate colour, so an agent
	// that never ran /color is left unrecorded rather than pinned to the default.
	barDefaultAccent = "37"
)

func (a *app) bar(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: bp bar <agent>")
	}
	agent := args[0]
	if line, ok := a.barCached(agent); ok {
		fmt.Fprintln(a.out, line)
		return nil
	}
	line := a.cachedBarOutput(agent, ".txt", func() string { return a.barLine(agent) })
	fmt.Fprintln(a.out, line)
	return nil
}

// barName renders the agent's name plate, and sets the whole bar to that
// agent's Claude Code accent colour so the tmux bar and the pane above it read
// as one surface. The metrics panel keeps its own grey slab on top of it.
func (a *app) barName(agent string) string {
	return a.cachedBarOutput(agent, ".name", func() string {
		label := a.liveName(agent)
		accent := a.barAccentWithLabel(agent, label)
		a.barApplyStyle(agent, accent)
		return barNamePlate(label, accent)
	})
}

func barNamePlate(label, accent string) string {
	return "#[bg=" + barGap + ",fg=colour" + accent + ",bold] " + label + " #[default]"
}

func barStatusStyle(accent string) string {
	return "bg=colour" + accent + ",fg=" + readableOn(accent)
}

// barApplyStyle keeps the session's status-style in step with the accent. It
// writes only on a real change: tmux redraws the bar when an option is set, and
// a redraw re-runs this command.
func (a *app) barApplyStyle(agent, accent string) {
	if !a.moduleEnabled(modules.Bar) {
		return
	}
	want := barStatusStyle(accent)
	if current, err := a.tmux.Option(a.ctx, agent, "status-style"); err == nil && current == want {
		return
	}
	_ = a.tmux.SetOption(a.ctx, agent, "status-style", want)
}

// agentChip matches the name plate Claude Code paints at the bottom of its
// composer, e.g. "\x1b[48;5;178m server-main ". The background index is the
// accent colour the agent was given with /color, which is not persisted
// anywhere on disk — the rendered pane is the only place it can be read.
var agentChip = regexp.MustCompile(`48;5;(\d+)m ([A-Za-z0-9._-]+) `)

// barAccent returns the agent's own Claude Code accent colour. The rendered
// pane is the live source of truth — /color changes it at any moment and writes
// it nowhere on disk — so an open agent is always read from its pane and the
// answer is mirrored into the agentbook. The book is what a CLOSED agent falls
// back to, since there is no pane left to read.
func (a *app) barAccent(agent string) string {
	return a.barAccentWithLabel(agent, "")
}

func (a *app) barAccentWithLabel(agent, label string) string {
	return a.barAccentWithFleet(agent, label, nil)
}

func (a *app) barAccentWithFleet(agent, label string, fleet *book.Fleet) string {
	return a.barAccentFrom(agent, label, fleet, func() (string, error) { return a.tmux.CaptureAnsi(a.ctx, agent) })
}

// barAccentFrom takes the pane from the caller so a renderer that already
// captured it does not capture it again.
func (a *app) barAccentFrom(agent, label string, fleet *book.Fleet, capture func() (string, error)) string {
	stored := ""
	if fleet == nil {
		loaded, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
		if err == nil {
			fleet = &loaded
		}
	}
	if fleet != nil {
		if entry, ok := fleet.Agents[agent]; ok {
			if entry.ColorOverride != "" {
				return entry.ColorOverride
			}
			stored = entry.Color
		}
	}
	if a.config.Bar.DefaultColor != "" {
		if index, err := bpconfig.ColorIndex(a.config.Bar.DefaultColor); err == nil {
			return index
		}
	}
	live, ok := a.paneAccentIn(capture, agent, label)
	if !ok {
		if stored != "" {
			return stored
		}
		return barDefaultAccent
	}
	// Only record a real change, and never create an entry just to say an agent
	// still has the colour it was born with.
	if live != stored && !(stored == "" && live == barDefaultAccent) {
		_ = book.SetColor(a.config.Agentbooks, agent, live)
	}
	return live
}

func (a *app) paneAccent(agent, label string) (string, bool) {
	return a.paneAccentIn(func() (string, error) { return a.tmux.CaptureAnsi(a.ctx, agent) }, agent, label)
}

func (a *app) paneAccentIn(capture func() (string, error), agent, label string) (string, bool) {
	pane, err := capture()
	if err != nil {
		return "", false
	}
	matches := agentChip.FindAllStringSubmatch(pane, -1)
	if len(matches) == 0 {
		return "", false
	}
	if label == "" {
		label = a.liveName(agent)
	}
	for _, match := range matches {
		if match[2] == agent || match[2] == label {
			return match[1], true
		}
	}
	return "", false
}

func (a *app) barLine(agent string) string {
	var folder string
	folderRead := false
	readFolder := func() string {
		if !folderRead {
			folder = a.barFolder(agent)
			folderRead = true
		}
		return folder
	}
	var process bptmux.PaneProcess
	processRead := false
	readProcess := func() bptmux.PaneProcess {
		if !processRead {
			if a.tmux != nil {
				if value, err := a.tmux.PaneProcess(a.ctx, agent); err == nil {
					process = value
				}
			}
			processRead = true
		}
		return process
	}
	var state cache.State
	stateRead := false
	readState := func() cache.State {
		if !stateRead {
			state = a.readCache(map[string]string{agent: readFolder()})[agent]
			stateRead = true
		}
		return state
	}
	return a.barLineWith(agent, readFolder, readProcess, readState, nil)
}

func (a *app) barLineForScan(agent, folder string, process bptmux.PaneProcess, state cache.State, models *barModelCache) string {
	return a.barLineWith(agent, func() string { return folder }, func() bptmux.PaneProcess { return process }, func() cache.State { return state }, models)
}

func (a *app) barLineWith(agent string, readFolder func() string, readProcess func() bptmux.PaneProcess, readState func() cache.State, models *barModelCache) string {
	var segments []string
	if a.tmux != nil || a.loadCache != nil {
		if activity := readState().Activity; activity != nil {
			symbol, colour := "?", barWarn
			switch activity.State {
			case "idle":
				symbol, colour = "·", barQuiet
			case "working":
				frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
				symbol, colour = string(frames[(time.Now().Unix()/2)%int64(len(frames))]), barCalm
			case "blocked":
				symbol = "!"
			case "dead":
				symbol, colour = "×", barAlert
			}
			segments = append(segments, style(colour, symbol))
		}
	}
	for _, widget := range a.config.Bar.Widgets {
		switch widget {
		case "ctx":
			state := readState()
			if !state.Known {
				if state.Runtime != "" {
					segments = append(segments, style(barQuiet, "ctx —"))
				}
				continue
			}
			text := humanTokens(state.CtxTokens)
			if a.config.Bar.Context == "remaining" && state.Window <= 0 {
				text += "/?"
			}
			if a.config.Bar.Context == "remaining" && state.Window > 0 {
				remaining := state.Window - state.CtxTokens
				if remaining < 0 {
					remaining = 0
				}
				text = humanTokens(remaining) + " left"
			}
			colour := barQuiet
			// Claude never reports its window, so those keep the absolute
			// thresholds; a session that does report one is judged by how
			// full it actually is.
			limitWarn, limitAlert := 200_000, 300_000
			if state.Window > 0 {
				limitWarn, limitAlert = state.Window*3/4, state.Window*9/10
			}
			switch {
			case state.CtxTokens > limitAlert:
				colour = barAlert
				text += " !"
			case state.CtxTokens > limitWarn:
				colour = barWarn
			}
			segments = append(segments, style(colour, text))
		case "temp":
			state := readState()
			if !state.Known {
				continue
			}
			temperature, elapsed := state.CacheHint()
			colour := barQuiet
			if temperature == "warm~" {
				colour = barCalm
			}
			segments = append(segments, style(colour, temperature+" "+formatAge(elapsed)))
		case "talk":
			state := readState()
			if state.LastHumanAge < 0 {
				continue
			}
			colour := barQuiet
			if state.LastHumanAge > 24*time.Hour {
				colour = barWarn
			}
			segments = append(segments, style(colour, "talk "+formatAge(state.LastHumanAge)))
		case "queue":
			// Stat, not Load: the bar refreshes on every tick and needs only the
			// deliverable count. StateDir is the root — pending appends "pending/".
			if status, err := pending.Stat(a.config.StateDir, agent); err == nil && status.Items > 0 {
				segments = append(segments, style(barCalm, "queue "+strconv.Itoa(status.Items)))
			}
		case "model":
			var model string
			if models == nil {
				model = a.barModel(agent, readProcess(), readFolder(), readState)
			} else {
				model = a.barModelWithCache(agent, readProcess(), readFolder(), readState, models)
			}
			if model != "" {
				segments = append(segments, style(barQuiet, model))
			}
		case "quota":
			runtime := readState().Runtime
			if runtime == "claude" || runtime == "codex" || runtime == "codex-remote" {
				if quota := a.barQuotaFor(strings.HasPrefix(runtime, "codex")); quota != "" {
					segments = append(segments, quota)
				}
			}
		case "clock":
			segments = append(segments, style(barQuiet, time.Now().Format("15:04")))
		}
	}

	gap := "#[bg=" + barGap + "] "
	return gap + strings.Join(segments, gap) + gap + "#[default]"
}

func (a *app) barModel(agent string, process bptmux.PaneProcess, folder string, state func() cache.State) string {
	return a.barModelWithCache(agent, process, folder, state, nil)
}

func (a *app) barModelWithCache(agent string, process bptmux.PaneProcess, folder string, state func() cache.State, models *barModelCache) string {
	if live := state(); live.Runtime == "agy" {
		return agyBarModelLabel(live.Model, live.Effort)
	} else if live.Activity != nil {
		if live.Runtime == "claude" {
			return claudeBarModel(live, claudeLaunchOf(process.PID), folder, models)
		}
		model, effort := live.Model, live.Effort
		if models != nil && live.Activity.TranscriptPath != "" && strings.HasPrefix(live.Runtime, "codex") {
			model, effort = models.remember(live.Activity.TranscriptPath, model, effort)
		}
		if model == "" {
			return ""
		}
		return modelLabel(model, effort)
	}
	var model, effort string
	if a.codexPane(agent, process) {
		live := state()
		if live.Model != "" {
			return modelLabel(live.Model, live.Effort)
		}
		if live.Runtime == "codex-remote" {
			return "" // the client's config cannot describe an unknown server model
		}
		root := codexHome(process.PID)
		if root == "" {
			return ""
		}
		configPath := filepath.Join(root, "config.toml")
		if models == nil {
			model, effort = readCodexModel(configPath)
		} else {
			model, effort = models.read(configPath, readCodexModel)
		}
		pinPath := filepath.Join(folder, ".codex", "config.toml")
		var pinModel, pinEffort string
		if models == nil {
			pinModel, pinEffort = readCodexModel(pinPath)
		} else {
			pinModel, pinEffort = models.read(pinPath, readCodexModel)
		}
		if pinModel != "" || pinEffort != "" {
			if pinModel != "" {
				model = pinModel
			}
			if pinEffort != "" {
				effort = pinEffort
			}
		}
		// The launch line beats the config file, for the same reason the session
		// record beats a Claude pin: `codex -c model_reasoning_effort=medium`
		// changes what this pane actually runs and touches no file. Measured
		// 2026-08-25 — both codex agents were launched with -c overrides while
		// config.toml still said xhigh, so the bar advertised an effort the fleet
		// has banned on a pane that was not using it.
		if liveModel, liveEffort := codexLaunchModel(process.PID); liveModel != "" || liveEffort != "" {
			if liveModel != "" {
				model = liveModel
			}
			if liveEffort != "" {
				effort = liveEffort
			}
		}
		return modelLabel(model, effort)
	}
	if process.Command == "claude" {
		return claudeBarModel(state(), claudeLaunchOf(process.PID), folder, models)
	}
	return ""
}

// claudeLaunch is what the Claude process under a pane was started with.
type claudeLaunch struct {
	model, effort string
	// started is zero when the process could not be found.
	started time.Time
}

// claudeLaunchOf finds the Claude process of a pane: the pane's own process
// or, as bp launches it, a direct child of the pane's shell.
var claudeLaunchOf = func(panePID int) claudeLaunch {
	if panePID <= 0 {
		return claudeLaunch{}
	}
	for _, pid := range append([]int{panePID}, childPIDs(panePID)...) {
		comm, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
		if err != nil || strings.TrimSpace(string(comm)) != "claude" {
			continue
		}
		launch := claudeLaunch{}
		launch.model, launch.effort = claudeArgsModel(procArgs(pid))
		launch.started, _ = book.ProcessStartedAt(pid)
		return launch
	}
	return claudeLaunch{}
}

// claudeArgsModel reads --model and --effort from a Claude launch line.
func claudeArgsModel(argv []string) (model, effort string) {
	for i := 1; i < len(argv); i++ {
		name, value, joined := strings.Cut(argv[i], "=")
		if name != "--model" && name != "--effort" {
			continue
		}
		if !joined {
			if i+1 >= len(argv) {
				break
			}
			i++
			value = argv[i]
		}
		if name == "--model" {
			model = value
		} else {
			effort = value
		}
	}
	return model, effort
}

// claudeBarModel names the model and effort a Claude pane is on.
//
// The session record is the best witness, read in the order the session wrote
// it: a /model or /effort choice, then the request that left with it, then the
// reply. That record only speaks for the process that wrote it. After a
// restart nothing has run yet, and what will run is what the new process was
// started with: its launch line, then the folder pin, then the user default,
// each filling only what the one before left open. The same holds for a
// session that has not sent a request at all.
func claudeBarModel(live cache.State, launch claudeLaunch, folder string, models *barModelCache) string {
	recorded := live.Model != "" || live.PickedModel != "" || live.PickedEffort != ""
	current := recorded && (launch.started.IsZero() || live.ModelAt.IsZero() || !live.ModelAt.Before(launch.started))
	if current {
		model, effort := live.Model, live.Effort
		if live.PickedModel != "" {
			model = live.PickedModel
		}
		if live.PickedEffort != "" {
			effort = live.PickedEffort
		}
		if model != "" {
			return modelLabel(model, effort)
		}
	}
	var paths []string
	if folder != "" {
		paths = append(paths, filepath.Join(folder, ".claude", "settings.local.json"))
	}
	if home, _ := userhome.Dir(); home != "" {
		paths = append(paths, filepath.Join(home, ".claude", "settings.json"))
	}
	model, effort := launch.model, launch.effort
	for _, path := range paths {
		if model != "" && effort != "" {
			break
		}
		var fileModel, fileEffort string
		if models == nil {
			if data, err := os.ReadFile(path); err == nil {
				fileModel, fileEffort = parseClaudeModel(data)
			}
		} else {
			fileModel, fileEffort, _ = models.readClaudeFile(path)
		}
		if model == "" {
			model = fileModel
		}
		if effort == "" {
			effort = fileEffort
		}
	}
	if current && live.PickedEffort != "" {
		// Only an /effort so far: the model is still the one it started with.
		effort = live.PickedEffort
	}
	if model == "" {
		// Nothing says what this process starts with; the last thing the
		// session ran is the best remaining answer.
		model, effort = live.Model, live.Effort
	}
	if model == "" {
		return ""
	}
	return modelLabel(model, effort)
}

// codexPane reports whether this pane is running Codex, by the rule the
// delivery path already follows: the COMMAND may only nominate a pane, the
// SCREEN has to confirm it.
//
// "codex" and "bwrap" are Codex-specific names and answer on their own. The
// third spelling does not: since Tuna turned the sandbox off (2026-08-25) a
// Codex pane reports "node", which is also every build watcher and bridge on
// this machine, so that one costs a read-only capture. Nothing here presses a
// key, so a capture is the whole price of being right.
func (a *app) codexPane(agent string, process bptmux.PaneProcess) bool {
	if !bptmux.IsCodexCommand(process.Command) {
		return false
	}
	if process.Command != "node" {
		return true
	}
	if a.tmux == nil {
		return false
	}
	pane, err := a.tmux.Capture(a.ctx, agent)
	if err != nil {
		return false
	}
	return bptmux.CodexPane(pane)
}

// codexHome resolves the CODEX_HOME the pane's process actually runs with,
// falling back to the default ~/.codex.
func codexHome(pid int) string {
	if home := processEnv(pid, "CODEX_HOME"); home != "" {
		return home
	}
	if user, _ := userhome.Dir(); user != "" {
		return filepath.Join(user, ".codex")
	}
	return ""
}

func parseClaudeModel(data []byte) (string, string) {
	var settings struct {
		Model       string `json:"model"`
		EffortLevel string `json:"effortLevel"`
	}
	if json.Unmarshal(data, &settings) != nil {
		return "", ""
	}
	return settings.Model, settings.EffortLevel
}

func readCodexModel(path string) (string, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var model, effort string
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			break
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		unquoted, err := strconv.Unquote(value)
		if err != nil {
			continue
		}
		switch strings.TrimSpace(key) {
		case "model":
			model = unquoted
		case "model_reasoning_effort":
			effort = unquoted
		}
	}
	return model, effort
}

func processEnv(pid int, key string) string {
	if pid <= 0 {
		return ""
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return ""
	}
	prefix := key + "="
	for _, entry := range strings.Split(string(data), "\x00") {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}

var codexGPTModel = regexp.MustCompile(`^gpt-(\d+(?:\.\d+)*)(?:-(.+))?$`)

func modelLabel(model, effort string) string {
	clean := func(s string) string {
		s = strings.Map(func(r rune) rune {
			if r == '#' || !unicode.IsPrint(r) {
				return ' '
			}
			return r
		}, s)
		return strings.Join(strings.Fields(s), " ")
	}
	model, effort = clean(model), clean(effort)
	if model == "" {
		return ""
	}
	lower := strings.ToLower(model)
	if m := codexGPTModel.FindStringSubmatch(lower); m != nil {
		ver, rest := m[1], m[2]
		switch {
		case rest == "":
			model = "gpt-" + ver
		default:
			matched := ""
			for _, name := range []string{"astra", "sol", "terra", "luna"} {
				if rest == name || strings.HasPrefix(rest, name+"-") || strings.HasSuffix(rest, "-"+name) || strings.Contains(rest, "-"+name+"-") {
					matched = name
					break
				}
			}
			if matched != "" {
				model = matched + " " + ver
			} else if rest == "codex" || strings.HasPrefix(rest, "codex-") {
				model = rest + " " + ver
			} else {
				model = "gpt-" + ver + "-" + rest
			}
		}
		if runes := []rune(model); len(runes) > 20 {
			model = string(runes[:20])
		}
	} else {
		for _, name := range []string{"opus", "fable", "sonnet", "haiku", "astra", "sol", "terra", "luna"} {
			if strings.Contains(lower, name) {
				model = name
				break
			}
		}
		runes := []rune(model)
		if len(runes) > 10 {
			model = string(runes[:10])
		}
	}
	switch strings.ToLower(effort) {
	case "medium":
		effort = "med"
	case "low", "high", "xhigh", "max":
		effort = strings.ToLower(effort)
	default:
		effort = ""
	}
	return strings.TrimSpace(model + " " + effort)
}

// barQuota is the legacy Claude budget helper; live bars select their provider.
func (a *app) barQuota() string { return a.barQuotaFor(false) }

func (a *app) barQuotaFor(codex bool) string {
	if a.config.UsageHistory == "" {
		return ""
	}
	sample, err := usagecli.Latest(a.config.UsageHistory)
	if err != nil {
		return ""
	}
	weekly, short := sample.Claude.Claude7, sample.Claude.Claude5
	if codex {
		weekly, short = sample.Codex.Codex7, sample.Codex.Codex5
	}
	// A plan without a weekly window (Codex prolite, Claude Team) shows its
	// only window as the headline figure.
	if weekly == nil {
		weekly = short
		short = nil
	}
	week, ok := percent(weekly)
	if !ok {
		return ""
	}
	colour := barQuiet
	switch {
	case week >= 80:
		colour = barAlert
	case week >= 60:
		colour = barWarn
	}
	provider := "cc "
	if codex {
		provider = "gpt "
	}
	text := provider + strconv.Itoa(int(week)) + "%"
	if hours, ok := percent(short); ok {
		if codex {
			text += "/" + strconv.Itoa(int(hours)) + "%"
		} else {
			text = provider + strconv.Itoa(int(hours)) + "%/" + strconv.Itoa(int(week)) + "%"
		}
	}
	return style(colour, text)
}

func percent(value any) (float64, bool) {
	switch number := value.(type) {
	case float64:
		return number, true
	case int:
		return float64(number), true
	}
	return 0, false
}

// barFolder prefers the agentbook folder over the pane's cwd: a renamed folder
// leaves the running process on the old inode, and the session log lives under
// the path the agent was opened with.
func (a *app) barFolder(agent string) string {
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err == nil {
		if entry, ok := fleet.Agents[agent]; ok && entry.Folder != "" {
			return book.FirstPath(entry.Folder)
		}
	}
	return a.barFolderFromLocations(agent)
}

func (a *app) barFolderWithFleet(agent string, fleet book.Fleet) string {
	if entry, ok := fleet.Agents[agent]; ok && entry.Folder != "" {
		return book.FirstPath(entry.Folder)
	}
	return a.barFolderFromLocations(agent)
}

func (a *app) barFolderFromLocations(agent string) string {
	locations, err := a.tmux.Locations(a.ctx)
	if err != nil {
		return ""
	}
	for _, location := range locations {
		if location.Session == agent {
			return location.CurrentDir
		}
	}
	return ""
}

// style fills one metric chip with its own colour, picking text that stays
// readable on it.
func style(colour, text string) string {
	return "#[bg=" + colour + ",fg=" + readableOn(strings.TrimPrefix(colour, "colour")) + "] " + text + " "
}

// readableOn picks black or white text for a 256-colour background, so an agent
// whose accent is pale (white, cream, light yellow) does not end up with white
// text on it. Indices decode by their three ranges: system, 6x6x6 cube, greys.
func readableOn(index string) string {
	value, err := strconv.Atoi(index)
	if err != nil {
		return "colour231"
	}
	var r, g, b int
	switch {
	case value < 8:
		r, g, b = 0, 0, 0 // dark system colours
		if value == 7 {
			r, g, b = 192, 192, 192
		}
	case value < 16:
		r, g, b = 255, 255, 255 // bright system colours
	case value < 232:
		steps := []int{0, 95, 135, 175, 215, 255}
		value -= 16
		r, g, b = steps[value/36], steps[(value/6)%6], steps[value%6]
	default:
		level := 8 + (value-232)*10
		r, g, b = level, level, level
	}
	// Rec. 601 luma: bright backgrounds take black text, dark ones white.
	if (299*r+587*g+114*b)/1000 > 140 {
		return "colour16"
	}
	return "colour231"
}

func (a *app) barCachePath(agent, suffix string) string {
	return filepath.Join(a.config.StateDir, "bar", agent+suffix)
}

func (a *app) barCached(agent string) (string, bool) {
	if a.config.StateDir == "" || !barStatusJob() {
		return "", false
	}
	line, modified, ok := readBarCache(a.barCachePath(agent, ".txt"))
	return line, ok && time.Since(modified) <= barCacheTTL
}

func (a *app) cachedBarOutput(agent, suffix string, compute func() string) string {
	if a.config.StateDir == "" {
		return compute()
	}
	path := a.barCachePath(agent, suffix)
	if !barStatusJob() {
		// A direct call is always fresh; storing it still helps the next job.
		line := compute()
		a.barStorePath(path, line)
		return line
	}
	if line, modified, ok := readBarCache(path); ok && time.Since(modified) <= barCacheTTL {
		return line
	}

	var lock *os.File
	locked := false
	if os.MkdirAll(filepath.Dir(path), 0o755) == nil {
		if file, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o644); err == nil {
			lock = file
			locked = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
		}
	}
	if locked {
		defer lock.Close()
		defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck
		if line, modified, ok := readBarCache(path); ok && time.Since(modified) <= barCacheTTL {
			return line
		}
	} else {
		if lock != nil {
			_ = lock.Close()
		}
		// While another caller recomputes, prefer any complete previous line,
		// even when it is stale. A cold miss still computes so first use works.
		if line, _, ok := readBarCache(path); ok {
			return line
		}
	}

	line := compute()
	a.barStorePath(path, line)
	return line
}

func readBarCache(path string) (string, time.Time, bool) {
	file, err := os.Open(path)
	if err != nil {
		return "", time.Time{}, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", time.Time{}, false
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return "", time.Time{}, false
	}
	line := strings.TrimRight(string(data), "\r\n")
	if line == "" {
		return "", time.Time{}, false
	}
	return line, info.ModTime(), true
}

func (a *app) barStorePath(path, line string) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	file, err := os.CreateTemp(dir, ".bar-cache-")
	if err != nil {
		return
	}
	name := file.Name()
	defer os.Remove(name)
	defer file.Close()
	if file.Chmod(0o644) != nil {
		return
	}
	if _, err := io.WriteString(file, line+"\n"); err != nil {
		return
	}
	// No fsync: this is a disposable cache rewritten every few seconds, and
	// rename alone already keeps readers from seeing a partial line. A flush per
	// status redraw would put disk latency back on the path this cache removes.
	if file.Close() != nil {
		return
	}
	_ = os.Rename(name, path)
}

// codexLaunchModel reads the model and reasoning effort a codex pane was
// actually started with. The pane's own process is checked first, then its
// direct children, because the pane pid is sometimes the shell that exec'd
// codex rather than codex itself.
func codexLaunchModel(pid int) (string, string) {
	if pid <= 0 {
		return "", ""
	}
	candidates := append([]int{pid}, childPIDs(pid)...)
	for _, candidate := range candidates {
		if model, effort := codexArgsModel(procArgs(candidate)); model != "" || effort != "" {
			return model, effort
		}
	}
	return "", ""
}

// codexArgsModel understands the two ways a launch line states them: the
// dedicated -m/--model flag, and -c key=value config overrides.
func codexArgsModel(argv []string) (string, string) {
	var model, effort string
	for i := 0; i < len(argv); i++ {
		switch argv[i] {
		case "-m", "--model":
			if i+1 < len(argv) {
				model = argv[i+1]
				i++
			}
		case "-c", "--config":
			if i+1 >= len(argv) {
				continue
			}
			key, value, ok := strings.Cut(argv[i+1], "=")
			i++
			if !ok {
				continue
			}
			value = strings.Trim(strings.TrimSpace(value), `"'`)
			switch strings.TrimSpace(key) {
			case "model":
				model = value
			case "model_reasoning_effort":
				effort = value
			}
		}
	}
	return model, effort
}

func procArgs(pid int) []string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil
	}
	var argv []string
	for _, field := range strings.Split(string(data), "\x00") {
		if field != "" {
			argv = append(argv, field)
		}
	}
	return argv
}

// childPIDs lists the direct children of pid, read from /proc rather than
// spawned as pgrep: the bar runs on every status tick.
func childPIDs(pid int) []int {
	entries, err := filepath.Glob(filepath.Join("/proc", strconv.Itoa(pid), "task", "*", "children"))
	if err != nil {
		return nil
	}
	var children []int
	for _, entry := range entries {
		data, err := os.ReadFile(entry)
		if err != nil {
			continue
		}
		for _, field := range strings.Fields(string(data)) {
			if child, err := strconv.Atoi(field); err == nil {
				children = append(children, child)
			}
		}
	}
	return children
}
