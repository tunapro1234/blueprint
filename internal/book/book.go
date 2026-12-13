package book

import (
	"blueprint/internal/cache"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	bptmux "blueprint/internal/tmux"
)

type Agent struct {
	ArchivedAt       string              `json:"archivedAt,omitempty"`
	Lifetime         string              `json:"lifetime,omitempty"`
	LifecycleNote    string              `json:"lifecycleNote,omitempty"`
	Local            *cache.LocalBinding `json:"localRuntime,omitempty"`
	IdentityThreadID string              `json:"identityThreadId,omitempty"`
	StatusAt         time.Time           `json:"statusAt,omitempty"`
	Name             string              `json:"name"`
	Launch           *bptmux.OpenOptions `json:"launch,omitempty"`
	Folder           string              `json:"folder,omitempty"`
	Parent           string              `json:"parent,omitempty"`
	Class            string              `json:"class,omitempty"`
	Role             string              `json:"role,omitempty"`
	Status           string              `json:"status,omitempty"`
	Nickname         string              `json:"nickname,omitempty"`
	Color            string              `json:"color,omitempty"`
	ColorOverride    string              `json:"colorOverride,omitempty"`
	NativeTitle      *NativeTitle        `json:"nativeTitle,omitempty"`
	FleetUpdate      *FleetUpdate        `json:"fleetUpdate,omitempty"`
	// ClaudeAccount binds the agent and its descendants to a stored Claude
	// account (an email, or "default" to stop a parent's binding).
	ClaudeAccount string `json:"claudeAccount,omitempty"`
}

// FleetUpdate keeps a requested model migration with the durable agent record.
// Closed agents apply it on their next explicit resume; deferred live agents
// retain the reason for an operator instead of being retried behind their back.
type FleetUpdate struct {
	Models         map[string]string `json:"models,omitempty"`
	Model          string            `json:"model,omitempty"`
	Effort         string            `json:"effort,omitempty"`
	DeferredReason string            `json:"deferredReason,omitempty"`
	RecordedAt     time.Time         `json:"recordedAt"`
}

type File struct {
	Updated      string  `json:"updated,omitempty"`
	Orchestrator string  `json:"orchestrator,omitempty"`
	Parent       string  `json:"parent,omitempty"`
	Agents       []Agent `json:"agents"`
}

func Paths(configured []string) []string {
	if path := os.Getenv("AGENTBOOK"); path != "" {
		return []string{path}
	}
	return append([]string(nil), configured...)
}

func Load(path string) (File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return File{}, err
	}
	var file File
	if err := json.Unmarshal(data, &file); err != nil {
		return File{}, fmt.Errorf("%s: %w", path, err)
	}
	return file, nil
}

type Fleet struct {
	Agents  map[string]Agent
	Order   []string
	Parents map[string]string
	Sources map[string][]string
	Root    string
}

// Record is an agentbook registration together with the source file that owns
// it. Unlike Fleet, Records includes archived rows and preserves duplicates so
// commands that enforce namespace or binding uniqueness can reason about the
// whole configured book set.
type Record struct {
	Agent Agent
	Path  string
}

func Records(paths []string) ([]Record, error) {
	var records []Record
	for _, path := range Paths(paths) {
		file, err := Load(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, agent := range file.Agents {
			records = append(records, Record{Agent: agent, Path: path})
		}
	}
	return records, nil
}

func IsArchived(paths []string, name string) (bool, error) {
	records, err := Records(paths)
	if err != nil {
		return false, err
	}
	for _, record := range records {
		if record.Agent.Name == name && record.Agent.ArchivedAt != "" {
			return true, nil
		}
	}
	return false, nil
}

// RecordStatus returns the visible registration's status when one exists;
// across several registrations a non-closed status wins. It
// reads archived rows too: close/reporting must be based on the stored state,
// not on Fleet's intentional archive filter.
func RecordStatus(paths []string, name string) (string, bool, error) {
	records, err := Records(paths)
	if err != nil {
		return "", false, err
	}
	status, found := "", false
	for _, record := range records {
		if record.Agent.Name != name {
			continue
		}
		// The same agent can be registered in more than one book, and
		// SetStatus only updates one of them, so a stale "closed" copy beside
		// a live one is normal. Any registration that is not closed wins: the
		// only caller (bp close) uses this to skip an already closed agent,
		// and a live registration must never be skipped or refused.
		if found && status != "closed" {
			continue
		}
		status, found = record.Agent.Status, true
	}
	return status, found, nil
}

// CheckOpenBinding enforces the identity boundary for bp open. Rebinding the
// named record requires an explicit flag. Archived rows retain their historical
// thread metadata but do not reserve a thread against a new active owner.
// codex reports which harness the caller is opening. A harness switch (a
// Claude open over a Codex record, or the reverse) necessarily names a
// different conversation, so it is not a silent rebind and is not refused.
func CheckOpenBinding(paths []string, name, folder, thread string, codex, newConversation, rebind, adopt bool) error {
	records, err := Records(paths)
	if err != nil {
		return err
	}
	folder = filepath.Clean(FirstPath(folder))
	var existing *Agent
	for index := range records {
		record := &records[index]
		if record.Agent.Name == name && record.Agent.ArchivedAt == "" {
			copy := record.Agent
			existing = &copy
			break
		}
	}
	if existing != nil && !rebind {
		boundFolder := filepath.Clean(FirstPath(existing.Folder))
		boundThreads := agentThreads(existing)
		boundThread := ""
		if len(boundThreads) > 0 {
			boundThread = boundThreads[0]
		}
		folderChanged := boundFolder != "." && folder != "." && !sameFolder(boundFolder, folder)
		harnessSwitch := existing.Launch != nil && existing.Launch.Codex != codex
		threadChanged := !harnessSwitch && len(boundThreads) > 0 && (newConversation || thread != "" && !containsString(boundThreads, thread))
		if folderChanged || threadChanged {
			requestedThread := thread
			if newConversation && requestedThread == "" {
				requestedThread = "a new thread"
			}
			requestedFolder := folder
			if requestedFolder == "." {
				requestedFolder = existing.Folder
			}
			return fmt.Errorf("%s is bound to thread %s in %s; refusing to rebind to thread %s in %s (use --rebind to force)",
				name, threadLabel(boundThread), displayFolder(existing.Folder), threadLabel(requestedThread), displayFolder(requestedFolder))
		}
	}
	if err := checkThreadBindings(bindingsFromRecords(records, thread), name, thread, adopt, nil); err != nil {
		return err
	}
	return nil
}

// CheckThreadBinding enforces thread ownership across all configured books.
// Live-session probes are supplied by the caller so archived records can stay
// historical while a real tmux owner always blocks adoption.
func CheckThreadBinding(paths []string, target, thread string, adopt bool, live func(string) bool) error {
	bindings, err := ThreadBindings(paths, thread)
	if err != nil {
		return err
	}
	return checkThreadBindings(bindings, target, thread, adopt, live)
}

func checkThreadBindings(bindings []ThreadBinding, target, thread string, adopt bool, live func(string) bool) error {
	if thread == "" {
		return nil
	}
	var holders []string
	activeHolder := false
	for _, binding := range bindings {
		if binding.Name == target && !binding.Archived {
			continue
		}
		state := binding.Status
		if state == "" {
			state = "unknown"
		}
		if binding.Archived {
			state = "archived"
		} else {
			activeHolder = true
			if live != nil && live(binding.Name) {
				return fmt.Errorf("thread %s is held by live tmux session %s; use bp attach %s", thread, binding.Name, binding.Name)
			}
		}
		holders = append(holders, fmt.Sprintf("%s (%s) in %s", binding.Name, state, binding.Path))
	}
	if activeHolder && !adopt {
		sort.Strings(holders)
		return fmt.Errorf("thread %s is already bound to %s; use --adopt to move it to %s", thread, strings.Join(holders, ", "), target)
	}
	return nil
}

func bindingsFromRecords(records []Record, thread string) []ThreadBinding {
	if thread == "" {
		return nil
	}
	var bindings []ThreadBinding
	for _, record := range records {
		if containsString(agentThreads(&record.Agent), thread) {
			bindings = append(bindings, ThreadBinding{
				Name: record.Agent.Name, Status: record.Agent.Status,
				Path: record.Path, Archived: record.Agent.ArchivedAt != "",
			})
		}
	}
	sort.Slice(bindings, func(i, j int) bool {
		if bindings[i].Name != bindings[j].Name {
			return bindings[i].Name < bindings[j].Name
		}
		return bindings[i].Path < bindings[j].Path
	})
	return bindings
}

func agentThread(agent *Agent) string {
	threads := agentThreads(agent)
	if len(threads) != 0 {
		return threads[0]
	}
	return ""
}

func agentThreads(agent *Agent) []string {
	if agent == nil {
		return nil
	}
	var threads []string
	seen := map[string]bool{}
	add := func(value string) {
		if value != "" && value != "ambiguous" && !seen[value] {
			seen[value] = true
			threads = append(threads, value)
		}
	}
	if agent.NativeTitle != nil && agent.NativeTitle.ThreadID != "" {
		add(agent.NativeTitle.ThreadID)
	}
	add(agent.IdentityThreadID)
	if agent.Launch != nil {
		add(agent.Launch.ResumeID)
		if agent.Launch.Agy {
			add(AgyConversation(*agent))
		}
	}
	return threads
}

func sameFolder(a, b string) bool {
	if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func threadLabel(thread string) string {
	if thread == "" {
		return "(unknown)"
	}
	return thread
}

func displayFolder(folder string) string {
	if value := FirstPath(folder); value != "" {
		return value
	}
	return "(unknown folder)"
}

func LoadFleet(paths []string) (Fleet, error) {
	return loadFleet(paths, false)
}

// LoadFleetAll includes archived registrations for explicit historical views
// such as status --all and tree --all. Normal operational callers use
// LoadFleet, which retains the long-standing active-only behavior.
func LoadFleetAll(paths []string) (Fleet, error) {
	return loadFleet(paths, true)
}

func loadFleet(paths []string, includeArchived bool) (Fleet, error) {
	fleet := Fleet{Agents: map[string]Agent{}, Parents: map[string]string{}, Sources: map[string][]string{}, Root: "server-main"}
	loaded := 0
	for _, path := range paths {
		file, err := Load(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Fleet{}, err
		}
		if loaded == 0 && file.Orchestrator != "" {
			fleet.Root = file.Orchestrator
		}
		defaultParent := file.Parent
		if defaultParent == "" && loaded > 0 {
			defaultParent = fleet.Root
		}
		for _, agent := range file.Agents {
			if invalidName(agent.Name) || agent.ArchivedAt != "" && !includeArchived {
				continue
			}
			fleet.Sources[agent.Name] = append(fleet.Sources[agent.Name], path)
			if existing, ok := fleet.Agents[agent.Name]; ok {
				agent = merge(existing, agent)
			} else {
				fleet.Order = append(fleet.Order, agent.Name)
			}
			fleet.Agents[agent.Name] = agent
			parent := agent.Parent
			if parent == "" {
				if agent.Name == fleet.Root {
					parent = ""
				} else if defaultParent != "" {
					parent = defaultParent
				} else {
					parent = fleet.Root
				}
			}
			fleet.Parents[agent.Name] = parent
		}
		loaded++
	}
	if _, ok := fleet.Agents[fleet.Root]; !ok {
		fleet.Agents[fleet.Root] = Agent{Name: fleet.Root}
		fleet.Order = append([]string{fleet.Root}, fleet.Order...)
	}
	fleet.Parents[fleet.Root] = ""
	return fleet, nil
}

func merge(old, next Agent) Agent {
	if next.Local != nil {
		old.Local = next.Local
	}
	if next.IdentityThreadID != "" {
		if old.IdentityThreadID != "" && old.IdentityThreadID != next.IdentityThreadID {
			old.IdentityThreadID = "ambiguous"
		} else {
			old.IdentityThreadID = next.IdentityThreadID
		}
	}
	if old.Launch != nil && next.Launch != nil && old.Launch.ResumeID != "" && next.Launch.ResumeID != "" && old.Launch.ResumeID != next.Launch.ResumeID {
		old.IdentityThreadID = "ambiguous"
	}

	if next.Launch != nil {
		old.Launch = next.Launch
	}
	if next.Folder != "" {
		old.Folder = next.Folder
	}
	if next.Parent != "" {
		old.Parent = next.Parent
	}
	if next.Class != "" {
		old.Class = next.Class
	}
	if next.Lifetime != "" {
		old.Lifetime = next.Lifetime
	}
	if next.LifecycleNote != "" {
		old.LifecycleNote = next.LifecycleNote
	}
	if next.Role != "" {
		old.Role = next.Role
	}
	if next.Status != "" {
		old.Status = next.Status
	}
	if !next.StatusAt.IsZero() {
		old.StatusAt = next.StatusAt
	}
	if next.Nickname != "" {
		old.Nickname = next.Nickname
	}
	if next.Color != "" {
		old.Color = next.Color
	}
	if next.ColorOverride != "" {
		old.ColorOverride = next.ColorOverride
	}
	if next.NativeTitle != nil {
		old.NativeTitle = next.NativeTitle
	}
	if next.FleetUpdate != nil {
		old.FleetUpdate = next.FleetUpdate
	}
	return old
}

func invalidName(name string) bool {
	return name == "" || strings.ContainsAny(name, "*?[") || strings.Contains(name, " ")
}

func (f *Fleet) AddLive(names []string) {
	known := make([]Agent, 0, len(f.Order))
	for _, name := range f.Order {
		known = append(known, f.Agents[name])
	}
	for _, name := range names {
		if _, ok := f.Agents[name]; ok {
			continue
		}
		parent, class := f.Root, ""
		if index := infer(known, name, ""); index >= 0 {
			candidate := known[index]
			parent, class = candidate.Name, candidate.Class
		}
		f.Agents[name] = Agent{Name: name, Class: class, Status: "unregistered"}
		f.Parents[name] = parent
		f.Order = append(f.Order, name)
	}
}

// FirstPath strips the annotation an agentbook folder may carry, e.g.
// "/srv (home: /srv/server-main)".
func FirstPath(folder string) string {
	fields := strings.Fields(folder)
	if len(fields) > 0 && strings.HasPrefix(fields[0], "/") {
		return fields[0]
	}
	return ""
}

// under reports whether folder sits at or below root, comparing whole path
// components so /srv/kavram-old is not read as living under /srv/kavram. Both
// arguments must already be cleaned; "." means "no path".
func under(folder, root string) bool {
	if folder == "." || root == "." {
		return false
	}
	return folder == root ||
		root == string(filepath.Separator) ||
		strings.HasPrefix(folder, root+string(filepath.Separator))
}

// FolderHint returns the one line `bp open` prints when an agent's folder does
// not sit under its parent's. The fleet wants the hierarchy visible on disk,
// but the rule is advice, never a refusal: the caller prints this and carries
// on. An empty result means "say nothing", which covers every case where the
// layout is either unknown or legitimately flat:
//   - no parent, or the parent is the fleet root (everything is below it);
//   - either folder unknown;
//   - the same folder as the parent — worker agents share their parent's repo;
//   - a git worktree path, which lives under whichever repo it was cut from;
//   - a folder already at or under the parent's.
func FolderHint(name, folder, parent, parentFolder, root string) string {
	if parent == "" || parent == root {
		return ""
	}
	child := filepath.Clean(FirstPath(folder))
	above := filepath.Clean(FirstPath(parentFolder))
	if child == "." || above == "." || child == above || isWorktree(child) || under(child, above) {
		return ""
	}
	return fmt.Sprintf("suggestion: folder %s is not under parent %s (%s vs %s) — reflect the hierarchy in the folder structure too",
		name, parent, child, above)
}

// isWorktree reports whether path holds a ".worktrees" component, the layout
// `bp worktree` creates at <repo>/.worktrees/<topic>.
func isWorktree(path string) bool {
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part == ".worktrees" {
			return true
		}
	}
	return false
}

func infer(agents []Agent, name, folder string) int {
	folder = filepath.Clean(FirstPath(folder))
	best, longest := -1, 0
	for i, agent := range agents {
		candidate := filepath.Clean(FirstPath(agent.Folder))
		if under(folder, candidate) && len(candidate) > longest {
			best, longest = i, len(candidate)
		}
	}
	if best >= 0 {
		return best
	}
	longest = 0
	for i, agent := range agents {
		for _, prefix := range []string{agent.Name, agent.Nickname} {
			if prefix != "" && strings.HasPrefix(name, prefix+"-") && len(prefix) > longest {
				best, longest = i, len(prefix)
			}
		}
	}
	return best
}

func (f Fleet) SortedNames() []string {
	names := make([]string, 0, len(f.Agents))
	for name := range f.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// IsDescendant reports whether name is below ancestor in the agentbook parent chain.
func (f Fleet) IsDescendant(name, ancestor string) bool {
	seen := map[string]bool{}
	for name != "" && !seen[name] {
		seen[name] = true
		name = f.Parents[name]
		if name == ancestor {
			return true
		}
	}
	return false
}

// SetColor records an agent's accent colour. Unlike SetStatus it never creates
// an entry: a colour is decoration, not a reason to register an agent.
func SetColor(paths []string, name, colour string) error {
	return mutate(paths, name, func(agent map[string]any) bool {
		if current, _ := agent["color"].(string); current == colour {
			return false
		}
		agent["color"] = colour
		return true
	})
}

// SetColorOverride stores an explicit bp accent without losing the native color.
// An empty value restores automatic native/cached color selection.
func SetColorOverride(paths []string, name, colour string) error {
	return mutate(paths, name, func(agent map[string]any) bool {
		if current, _ := agent["colorOverride"].(string); current == colour {
			return false
		}
		if colour == "" {
			delete(agent, "colorOverride")
		} else {
			agent["colorOverride"] = colour
		}
		return true
	})
}

// SetClaudeAccount stores the Claude account binding of an active agent. An
// empty value removes it, so the agent inherits its parent's binding again.
func SetClaudeAccount(paths []string, name, account string) error {
	return mutateActive(paths, name, func(agent map[string]any) bool {
		if current, _ := agent["claudeAccount"].(string); current == account {
			return false
		}
		if account == "" {
			delete(agent, "claudeAccount")
		} else {
			agent["claudeAccount"] = account
		}
		return true
	})
}

// EffectiveClaudeAccount is the Claude account binding that applies to name:
// its own, or else the nearest ancestor's. from names the agent that holds
// it; both are empty when no agent on the path is bound.
func (f Fleet) EffectiveClaudeAccount(name string) (account, from string) {
	seen := map[string]bool{}
	for current := name; current != "" && !seen[current]; current = f.Parents[current] {
		seen[current] = true
		if agent, ok := f.Agents[current]; ok && agent.ClaudeAccount != "" {
			return agent.ClaudeAccount, current
		}
	}
	return "", ""
}

// SetFleetUpdate stores a model migration or deferral on an existing record.
func SetFleetUpdate(paths []string, name string, update FleetUpdate) error {
	return mutate(paths, name, func(agent map[string]any) bool {
		encoded, err := json.Marshal(update)
		if err != nil {
			return false
		}
		var value map[string]any
		if json.Unmarshal(encoded, &value) != nil {
			return false
		}
		agent["fleetUpdate"] = value
		return true
	})
}

// Rename renames an agent across every configured book: its own entry, the
// `parent` of any agent below it, and mentions of the old name in role text.
// Those three can live in different books (a child under /srv/probot is written
// to the probot book while its parent sits in the main one), so every book is
// visited rather than only the one holding the entry.
//
// It returns one human-readable line per change, so `bp rename` can show what it
// touched instead of asking the reader to trust it.
func Rename(paths []string, old, name string) ([]string, error) {
	if err := RenameConflict(paths, old, name); err != nil {
		return nil, err
	}
	var changes []string
	for _, path := range Paths(paths) {
		if _, err := os.Stat(path); err != nil {
			continue // not every machine has every book
		}
		applied, err := editBook(path, func(raw map[string]any) []string {
			return renameInBook(raw, old, name, path)
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return changes, err
		}
		changes = append(changes, applied...)
	}
	return changes, nil
}

// RenameConflict reports whether name is already registered anywhere in the
// configured books. Archived rows occupy the name space just like active rows.
func RenameConflict(paths []string, old, name string) error {
	records, err := Records(paths)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.Agent.Name != name {
			continue
		}
		if record.Agent.ArchivedAt != "" {
			return fmt.Errorf("%s is taken by an archived record; restore it or choose another name (to move the archived row, run: bp rename %s <free-name> --archived)", name, name)
		}
		return fmt.Errorf("%s is already taken by an active agentbook record", name)
	}
	return nil
}

// RenameArchived moves the one archived row named old out of the way without
// changing a live row, children, role text, or tmux state. This is the recovery
// path for a name that has both an archived and an active registration.
func RenameArchived(paths []string, old, name string) ([]string, error) {
	if old == name {
		return nil, fmt.Errorf("%s is already the name", name)
	}
	if err := RenameConflict(paths, old, name); err != nil {
		return nil, err
	}
	records, err := Records(paths)
	if err != nil {
		return nil, err
	}
	var archived []Record
	for _, record := range records {
		if record.Agent.Name == old && record.Agent.ArchivedAt != "" {
			archived = append(archived, record)
		}
	}
	if len(archived) == 0 {
		return nil, fmt.Errorf("no archived registration named %s", old)
	}
	if len(archived) != 1 {
		return nil, fmt.Errorf("%s has %d archived registrations; resolve the source books manually before retrying", old, len(archived))
	}
	path := archived[0].Path
	return editBook(path, func(raw map[string]any) []string {
		agents, _ := raw["agents"].([]any)
		for _, value := range agents {
			agent, ok := value.(map[string]any)
			if !ok || agent["name"] != old {
				continue
			}
			if at, _ := agent["archivedAt"].(string); at == "" {
				continue
			}
			agent["name"] = name
			if lifetime, _ := agent["lifetime"].(string); lifetime == LifetimeEphemeral {
				agent["lifetime"] = LifetimePersistent
				delete(agent, "lifecycleNote")
			}
			return []string{filepath.Base(path) + ": archived name " + old + " -> " + name}
		}
		return nil
	})
}

// PreviewRename reports what Rename would change in an already-parsed book. The
// caller owns raw (it parsed its own copy), so mutating it here is harmless and
// keeps preview and apply on exactly the same code path — a preview that drifts
// from the real thing is worse than none.
func PreviewRename(raw map[string]any, old, name, path string) []string {
	return renameInBook(raw, old, name, path)
}

func renameInBook(raw map[string]any, old, name, path string) []string {
	var changes []string
	label := filepath.Base(path)
	if current, _ := raw["orchestrator"].(string); current == old {
		raw["orchestrator"] = name
		changes = append(changes, label+": orchestrator -> "+name)
	}
	if current, _ := raw["parent"].(string); current == old {
		raw["parent"] = name
		changes = append(changes, label+": parent -> "+name)
	}
	agents, _ := raw["agents"].([]any)
	for _, value := range agents {
		agent, ok := value.(map[string]any)
		if !ok {
			continue
		}
		who, _ := agent["name"].(string)
		if who == old {
			agent["name"] = name
			if lifetime, _ := agent["lifetime"].(string); lifetime == LifetimeEphemeral {
				agent["lifetime"] = LifetimePersistent
				delete(agent, "lifecycleNote")
				changes = append(changes, label+": "+name+" promoted to persistent")
			}
			who = name
			changes = append(changes, label+": name "+old+" -> "+name)
		}
		if parent, _ := agent["parent"].(string); parent == old {
			agent["parent"] = name
			changes = append(changes, label+": "+who+".parent -> "+name)
		}
		// Role text is prose, so only whole-word mentions are rewritten; a
		// substring rule would corrupt a longer name that contains the old one.
		if role, _ := agent["role"].(string); role != "" {
			if replaced := replaceWord(role, old, name); replaced != role {
				agent["role"] = replaced
				changes = append(changes, label+": "+who+".role mentions updated")
			}
		}
	}
	return changes
}

// replaceWord swaps whole-word occurrences of old, treating the agent-name
// characters [A-Za-z0-9._-] as word constituents so "probot-outreach-gpt" is
// never mangled while renaming "probot-outreach".
func replaceWord(text, old, name string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		if strings.HasPrefix(text[i:], old) && !nameChar(byteAt(text, i-1)) && !nameChar(byteAt(text, i+len(old))) {
			out.WriteString(name)
			i += len(old)
			continue
		}
		out.WriteByte(text[i])
		i++
	}
	return out.String()
}

func byteAt(text string, i int) byte {
	if i < 0 || i >= len(text) {
		return 0
	}
	return text[i]
}

func nameChar(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '.' || b == '_' || b == '-'
}

// editBook applies change to one book under an exclusive lock, rewriting it
// atomically only when change reports something. Returning no changes leaves the
// file untouched, so a concurrent hand edit cannot be lost to a no-op write.
func editBook(path string, change func(map[string]any) []string) ([]string, error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if err = json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	changes := change(raw)
	if len(changes) == 0 {
		return nil, nil
	}
	raw["updated"] = time.Now().Format("2006-01-02")
	return changes, writeBook(path, raw, info.Mode().Perm())
}

// mutate applies change to the named agent in whichever book holds it, under
// the same lock and atomic rewrite SetStatus uses. change reports whether it
// altered anything; when it did not, the file is left untouched so a concurrent
// hand edit cannot be lost to a no-op write.
func mutate(paths []string, name string, change func(map[string]any) bool) error {
	return mutateRegistration(paths, name, false, change)
}

func mutateActive(paths []string, name string, change func(map[string]any) bool) error {
	return mutateRegistration(paths, name, true, change)
}

func mutateRegistration(paths []string, name string, activeOnly bool, change func(map[string]any) bool) error {
	paths = Paths(paths)
	if len(paths) == 0 {
		return fmt.Errorf("agentbook is not configured")
	}
	target := ""
	for _, path := range paths {
		file, err := Load(path)
		if err != nil {
			continue
		}
		for _, agent := range file.Agents {
			if agent.Name == name && (!activeOnly || agent.ArchivedAt == "") {
				target = path
				break
			}
		}
		if target != "" {
			break
		}
	}
	if target == "" {
		return nil
	}
	lock, err := os.OpenFile(target+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck

	data, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err = json.Unmarshal(data, &raw); err != nil {
		return err
	}
	agents, _ := raw["agents"].([]any)
	changed := false
	found := false
	for _, value := range agents {
		agent, ok := value.(map[string]any)
		if ok && agent["name"] == name && (!activeOnly || agent["archivedAt"] == nil || agent["archivedAt"] == "") {
			found = true
			changed = change(agent)
			break
		}
	}
	if activeOnly && !found {
		return fmt.Errorf("unknown agent: %s", name)
	}
	if !changed {
		return nil
	}
	raw["updated"] = time.Now().Format("2006-01-02")
	return writeBook(target, raw, info.Mode().Perm())
}

func writeBook(target string, raw map[string]any, mode os.FileMode) error {
	encoded, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(target), ".agentbook-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err = tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err = tmp.Write(encoded); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmpName, target)
}

// Registration carries what a caller knows about an agent it is registering.
// Sender is only a fallback parent; Parent and Role are explicit pins (bp open
// --parent / --role) and, when set, beat anything inference would produce.
type Registration struct {
	ClearLocal bool
	// Lifetime is written for a new registration. UpdateLifetime also applies
	// it to an existing registration; this distinction keeps legacy records
	// persistent when an ordinary bp run reuses their name.
	Lifetime       string
	UpdateLifetime bool
	Local          *cache.LocalBinding
	Launch         *bptmux.OpenOptions
	Sender         string
	Parent         string
	Role           string
}

// SetStatus records an agent's status in whichever book holds it, creating the
// entry when no book does. The status is stored as written and never validated
// here: readers display whatever they find and only ever compare it, so the
// vocabulary can grow without a migration. Today it is "open", "closed" and
// "opening" — the last one meaning a `bp open` that started but has not been
// confirmed, which is why an unknown status must stay harmless to old readers
// rather than be rejected by new ones.
func SetStatus(paths []string, name, status, folder string, reg Registration) error {
	paths = Paths(paths)
	if len(paths) == 0 {
		return fmt.Errorf("agentbook is not configured")
	}
	target := paths[0]
	parent := reg.Sender
	var candidates []Agent
	var owners []string
	foundName := false
	for _, path := range paths {
		file, err := Load(path)
		if err != nil {
			continue
		}
		for _, agent := range file.Agents {
			if agent.ArchivedAt != "" && agent.Name != name {
				continue
			}
			candidates = append(candidates, agent)
			owners = append(owners, path)
			if agent.Name == name {
				target = path
				foundName = true
			}
		}
	}
	class := "other"
	if !foundName {
		if index := infer(candidates, name, folder); index >= 0 {
			candidate := candidates[index]
			target, parent = owners[index], candidate.Name
			// A book may omit class entirely (the probot book does); inheriting
			// "" would write an empty class into the new entry.
			if candidate.Class != "" {
				class = candidate.Class
			}
		}
		if reg.Parent != "" {
			parent = reg.Parent
		}
	}
	role := reg.Role
	if role == "" {
		role = "(new - add role)"
	}
	lock, err := os.OpenFile(target+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck

	data, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err = json.Unmarshal(data, &raw); err != nil {
		return err
	}
	agents, _ := raw["agents"].([]any)
	found := false
	for _, value := range agents {
		agent, ok := value.(map[string]any)
		if ok && agent["name"] == name {
			if at, _ := agent["archivedAt"].(string); at != "" {
				return fmt.Errorf("%s is archived; use bp restore %s first", name, name)
			}
			currentStatus, _ := agent["status"].(string)
			currentFolder, _ := agent["folder"].(string)
			// Explicit pins correct an existing entry in place — in its own
			// book, never as a second entry elsewhere.
			pinned := false
			if reg.UpdateLifetime {
				if current, _ := agent["lifetime"].(string); current != reg.Lifetime {
					agent["lifetime"] = reg.Lifetime
					delete(agent, "lifecycleNote")
					pinned = true
				}
			}
			if reg.Local != nil {
				agent["localRuntime"] = reg.Local
				pinned = true
			} else if reg.ClearLocal || reg.Launch != nil {
				if _, exists := agent["localRuntime"]; exists {
					delete(agent, "localRuntime")
					pinned = true
				}
			}
			if reg.Launch != nil {
				agent["launch"] = reg.Launch
				if !reg.Launch.Codex {
					delete(agent, "identityThreadId") // Codex-only binding cannot survive a harness switch.
				}
				pinned = true
			}
			if current, _ := agent["parent"].(string); reg.Parent != "" && current != reg.Parent {
				agent["parent"] = reg.Parent
				pinned = true
			}
			if current, _ := agent["role"].(string); reg.Role != "" && current != reg.Role {
				agent["role"] = reg.Role
				pinned = true
			}
			if currentStatus == status && currentFolder == folder && !pinned {
				return nil
			}
			agent["status"] = status
			agent["statusAt"] = time.Now().UTC().Format(time.RFC3339Nano)
			if folder != "" {
				agent["folder"] = folder
			}
			found = true
			break
		}
	}
	if !found {
		agent := map[string]any{"name": name, "folder": folder, "class": class, "role": role, "status": status, "statusAt": time.Now().UTC().Format(time.RFC3339Nano)}
		if reg.Lifetime != "" {
			agent["lifetime"] = reg.Lifetime
		}
		if reg.Local != nil {
			agent["localRuntime"] = reg.Local
		}
		if reg.Launch != nil {
			agent["launch"] = reg.Launch
		}
		if parent != "" {
			agent["parent"] = parent
		}
		agents = append(agents, agent)
	}
	raw["agents"] = agents
	raw["updated"] = time.Now().Format("2006-01-02")
	return writeBook(target, raw, info.Mode().Perm())
}

// ReconcileAuthority names whose observation a reconcile pass acts on, which
// decides how much a session listing is allowed to prove.
type ReconcileAuthority int

const (
	// ReconcileDaemon is the bp service. Its environment (user, TMUX_TMPDIR,
	// /tmp, locale) is fixed by its unit and is the one agents are opened
	// under, so its listing is the record of truth: a reached server's
	// listing closes every open record it lacks, and a listing with no server
	// closes them all. The daemon passes an unreached listing here only when
	// no tmux server process of its user is alive (a reboot, a crashed or
	// exited server); with one alive the socket file was removed under a
	// running server and it does not call this at all
	// (daemon.reconcileExitedAgents).
	ReconcileDaemon ReconcileAuthority = iota
	// ReconcileCLI is an interactive command such as bp status, run from
	// whatever environment the operator typed it in (env -i, sudo, cron, a
	// sandbox with a private /tmp). Its listing proves absence only when it
	// reached a tmux server that demonstrably hosts this fleet — one that
	// lists at least one open record's session. A pass that would close every
	// open record (no server found, or a server with none of them) is left to
	// the daemon: from a CLI it is indistinguishable from looking at the
	// wrong server, and on 2026-11-19 a bp status that parsed zero sessions
	// closed 103 live agents in one write.
	ReconcileCLI
)

// ReconcileFromListing applies ReconcileClosed to one tmux observation under
// the rule of authority. skipped is non-empty when the listing could not
// prove anything and no record was touched; it then explains why.
func ReconcileFromListing(paths []string, listing bptmux.SessionListing, authority ReconcileAuthority, processAlive func(int) bool, now time.Time) (changes []string, skipped string, err error) {
	live := make(map[string]bool, len(listing.Names))
	for _, name := range listing.Names {
		live[name] = true
	}
	if authority != ReconcileDaemon {
		records, err := Records(paths)
		if err != nil {
			return nil, "", err
		}
		absent, present := 0, 0
		for _, record := range records {
			agent := record.Agent
			if agent.ArchivedAt != "" || (agent.Status != "open" && agent.Status != "opening") {
				continue
			}
			if live[agent.Name] {
				present++
			} else {
				absent++
			}
		}
		switch {
		case absent == 0:
			return nil, "", nil
		case !listing.Reached:
			return nil, fmt.Sprintf("no tmux server answered from this environment; %d open record(s) left for the daemon", absent), nil
		case present == 0:
			return nil, fmt.Sprintf("the tmux server reached lists none of the open agents' sessions; %d open record(s) left for the daemon", absent), nil
		}
	}
	changes, err = ReconcileClosed(paths, live, processAlive, now)
	return changes, "", err
}

// ReconcileClosed repairs open/opening registrations whose tmux session and
// recorded local process are both gone. A fresh opening marker is given a short
// grace period because bp writes it just before creating its tmux session.
// Missing statusAt values are legacy entries and are considered stale.
func ReconcileClosed(paths []string, liveSessions map[string]bool, processAlive func(int) bool, now time.Time) ([]string, error) {
	var changes []string
	for _, path := range Paths(paths) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return changes, err
		}
		applied, err := editBook(path, func(raw map[string]any) []string {
			var changed []string
			agents, _ := raw["agents"].([]any)
			for _, value := range agents {
				agent, ok := value.(map[string]any)
				if !ok {
					continue
				}
				if archived, _ := agent["archivedAt"].(string); archived != "" {
					continue
				}
				status, _ := agent["status"].(string)
				if status != "open" && status != "opening" {
					continue
				}
				name, _ := agent["name"].(string)
				if name == "" || liveSessions[name] {
					continue
				}
				var local cache.LocalBinding
				if encoded, err := json.Marshal(agent["localRuntime"]); err == nil && string(encoded) != "null" {
					_ = json.Unmarshal(encoded, &local)
				}
				if local.PID > 0 && processAlive != nil && processAlive(local.PID) {
					continue
				}
				if status == "opening" {
					if rawAt, _ := agent["statusAt"].(string); rawAt != "" {
						if at, err := time.Parse(time.RFC3339Nano, rawAt); err == nil && now.Sub(at) < 2*time.Minute {
							continue
						}
					}
				}
				agent["status"] = "closed"
				agent["statusAt"] = now.UTC().Format(time.RFC3339Nano)
				changed = append(changed, name+": "+status+" -> closed")
			}
			return changed
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return changes, err
		}
		changes = append(changes, applied...)
	}
	return changes, nil
}

type State struct {
	Runtime *cache.State
	Alive   bool
	Busy    bool
	// ScreenBusy and TurnBusy are the two gates Busy is composed of, kept
	// separately because a composite that hides its components cannot be
	// diagnosed from outside. On 2026-08-18 an operator measured `bp status`
	// saying "working", attributed the answer to the SCREEN gate, and reported
	// the screen signature as drifted — when the answer had come from the
	// transcript gate all along. Exposing both lets anyone run the
	// distinguishing test themselves instead of measuring the composite and
	// guessing which component spoke.
	ScreenBusy bool
	TurnBusy   bool
	// Dead: the tmux session is up but its pane no longer runs an agent —
	// the CLI exited and left a bare shell behind. Not the same as idle.
	Dead bool
}

func LiveStates(ctx context.Context, client *bptmux.Client, fleet *Fleet) (map[string]State, error) {
	sessions, err := client.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	fleet.AddLive(sessions)
	states := make(map[string]State, len(sessions))
	for _, name := range sessions {
		runtime := RuntimeFor(ctx, client, *fleet, name)
		a := runtime.Activity
		st := State{Alive: true, Busy: a.DeliveryBlocked, Dead: a.State == "dead", Runtime: &runtime}
		if a.ScreenBusy != nil {
			st.ScreenBusy = *a.ScreenBusy
		}
		if a.TurnBusy != nil {
			st.TurnBusy = *a.TurnBusy
		}
		states[name] = st
	}

	return states, nil
}
