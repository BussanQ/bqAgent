package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type WorkspaceFactory func(context.Context, string) (*Service, io.Closer, error)

type WorkspaceRootInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

type WorkspaceInfo struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Path         string `json:"path"`
	RootID       string `json:"root_id"`
	RelativePath string `json:"relative_path"`
}

type WorkspaceRegistryOptions struct {
	DefaultRoot    string
	DefaultService *Service
	DefaultCloser  io.Closer
	AllowedRoots   []string
	Factory        WorkspaceFactory
}

type workspaceRegistryEntry struct {
	refs    int
	touched time.Time
	info    WorkspaceInfo
	service *Service
	closer  io.Closer
}

type workspaceRegistryPending struct {
	done   chan struct{}
	cancel context.CancelFunc
	entry  *workspaceRegistryEntry
	err    error
}

type WorkspaceRegistry struct {
	idleTimer *time.Timer
	dormant   map[string]WorkspaceInfo

	mu        sync.Mutex
	defaultID string
	roots     map[string]WorkspaceRootInfo
	entries   map[string]*workspaceRegistryEntry
	pending   map[string]*workspaceRegistryPending
	factory   WorkspaceFactory
	closed    bool
}

func NewWorkspaceRegistry(options WorkspaceRegistryOptions) (*WorkspaceRegistry, error) {
	if options.DefaultService == nil {
		return nil, fmt.Errorf("default workspace service is required")
	}
	defaultRoot, err := canonicalWorkspaceDirectory(options.DefaultRoot)
	if err != nil {
		return nil, fmt.Errorf("default workspace: %w", err)
	}

	allowed := append([]string{}, options.AllowedRoots...)
	allowed = append(allowed, defaultRoot)
	roots := make(map[string]WorkspaceRootInfo)
	for _, candidate := range allowed {
		root, rootErr := canonicalWorkspaceDirectory(candidate)
		if rootErr != nil {
			continue
		}
		id := workspacePathID("root", root)
		roots[id] = WorkspaceRootInfo{ID: id, Name: workspaceDisplayName(root), Path: root}
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("no valid workspace roots")
	}

	defaultInfo, err := workspaceInfoForPath(defaultRoot, roots)
	if err != nil {
		return nil, err
	}
	registry := &WorkspaceRegistry{
		defaultID: defaultInfo.ID,
		dormant:   make(map[string]WorkspaceInfo),
		roots:     roots,
		entries:   make(map[string]*workspaceRegistryEntry),
		pending:   make(map[string]*workspaceRegistryPending),
		factory:   options.Factory,
	}
	registry.entries[defaultInfo.ID] = &workspaceRegistryEntry{
		info: defaultInfo, service: options.DefaultService, closer: options.DefaultCloser,
	}
	return registry, nil
}

func DefaultWorkspaceAllowedRoots(defaultRoot string, configured []string) []string {
	values := make([]string, 0, len(configured)+2)
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		values = append(values, home)
	}
	values = append(values, defaultRoot)
	values = append(values, configured...)
	return values
}

func SplitWorkspaceRoots(raw string) []string {
	parts := filepath.SplitList(strings.TrimSpace(raw))
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if value := strings.TrimSpace(part); value != "" {
			result = append(result, value)
		}
	}
	return result
}

func (registry *WorkspaceRegistry) DefaultInfo() WorkspaceInfo {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if entry := registry.entries[registry.defaultID]; entry != nil {
		return entry.info
	}
	return WorkspaceInfo{}
}

func (registry *WorkspaceRegistry) Roots() []WorkspaceRootInfo {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	result := make([]WorkspaceRootInfo, 0, len(registry.roots))
	for _, root := range registry.roots {
		result = append(result, root)
	}
	sort.Slice(result, func(i, j int) bool {
		leftName, rightName := strings.ToLower(result[i].Name), strings.ToLower(result[j].Name)
		if leftName != rightName {
			return leftName < rightName
		}
		if result[i].Name != result[j].Name {
			return result[i].Name < result[j].Name
		}
		return result[i].Path < result[j].Path
	})
	return result
}

func (registry *WorkspaceRegistry) Root(id string) (WorkspaceRootInfo, bool) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	root, ok := registry.roots[strings.TrimSpace(id)]
	return root, ok
}

// Resolve is a short-lived lookup. Handlers must acquire a reference for
// their full lifetime, including streaming the final replay bytes.
func (registry *WorkspaceRegistry) Resolve(id string) (*Service, WorkspaceInfo, error) {
	svc, info, release, err := registry.Acquire(context.Background(), id)
	if err == nil {
		release()
	}
	return svc, info, err
}

func (registry *WorkspaceRegistry) Acquire(ctx context.Context, id string) (*Service, WorkspaceInfo, func(), error) {
	if strings.TrimSpace(id) == "" {
		id = registry.defaultID
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, WorkspaceInfo{}, nil, err
		}
		registry.mu.Lock()
		if registry.closed {
			registry.mu.Unlock()
			return nil, WorkspaceInfo{}, nil, errors.New("workspace registry is closed")
		}
		if entry := registry.entries[id]; entry != nil {
			entry.refs++
			registry.mu.Unlock()
			release := sync.OnceFunc(func() {
				registry.mu.Lock()
				entry.refs--
				entry.touched = time.Now()
				registry.mu.Unlock()
			})
			return entry.service, entry.info, release, nil
		}
		info, known := registry.dormant[id]
		registry.mu.Unlock()
		if !known {
			return nil, WorkspaceInfo{}, nil, os.ErrNotExist
		}
		// Revalidate allowed roots and symlinks before rebuilding, coalescing
		// concurrent requests through the same pending build as an explicit open.
		reopened, err := registry.Open(ctx, info.RootID, info.RelativePath)
		if err != nil {
			return nil, WorkspaceInfo{}, nil, err
		}
		if reopened.ID != id {
			return nil, WorkspaceInfo{}, nil, os.ErrNotExist
		}
	}
}

const workspaceIdleTimeout = 30 * time.Minute

// TryLock avoids blocking unrelated lookups behind an active queue or turn.
func (s *Service) workspaceBusy() bool {
	if s == nil {
		return false
	}
	if a := s.activeTurns; a != nil {
		if !a.mu.TryLock() {
			return true
		}
		busy := len(a.turns) > 0
		a.mu.Unlock()
		if busy {
			return true
		}
	}
	if r := s.webTurns; r != nil {
		if !r.queueMu.TryLock() {
			return true
		}
		defer r.queueMu.Unlock()
		if len(r.queueLeases) > 0 || len(r.rewinding) > 0 || !r.mu.TryLock() {
			return true
		}
		defer r.mu.Unlock()
		// Keep completed turns for their entire replay window as well.
		return len(r.turns) > 0
	}
	return false
}

func (registry *WorkspaceRegistry) scheduleCollectionLocked() {
	if registry.idleTimer == nil && len(registry.entries) > 1 && !registry.closed {
		registry.idleTimer = time.AfterFunc(5*time.Minute, func() { registry.collectIdle(time.Now()) })
	}
}

func (registry *WorkspaceRegistry) collectIdle(now time.Time) {
	registry.mu.Lock()
	if registry.idleTimer != nil {
		registry.idleTimer.Stop()
		registry.idleTimer = nil
	}
	if registry.closed {
		registry.mu.Unlock()
		return
	}
	var retired []io.Closer
	for id, entry := range registry.entries {
		if id == registry.defaultID {
			continue
		}
		if entry.refs > 0 || entry.service.workspaceBusy() {
			entry.touched = now
			continue
		}
		if now.Sub(entry.touched) < workspaceIdleTimeout {
			continue
		}
		registry.dormant[id] = entry.info
		delete(registry.entries, id)
		if entry.closer != nil {
			retired = append(retired, entry.closer)
		}
	}
	registry.scheduleCollectionLocked()
	registry.mu.Unlock()
	for _, closer := range retired {
		if err := closer.Close(); err != nil {
			log.Printf("close idle workspace: %v", err)
		}
	}
}

func (registry *WorkspaceRegistry) Open(ctx context.Context, rootID, relative string) (WorkspaceInfo, error) {
	if err := ctx.Err(); err != nil {
		return WorkspaceInfo{}, err
	}
	root, ok := registry.Root(rootID)
	if !ok {
		return WorkspaceInfo{}, fmt.Errorf("workspace root not found: %w", os.ErrNotExist)
	}
	relative, err := normalizeWebUIWorkspacePath(relative)
	if err != nil {
		return WorkspaceInfo{}, err
	}
	allowedRoot, err := os.OpenRoot(root.Path)
	if err != nil {
		return WorkspaceInfo{}, err
	}
	symlinkErr := rejectWebUIWorkspaceSymlinks(allowedRoot, relative)
	closeErr := allowedRoot.Close()
	if symlinkErr != nil {
		return WorkspaceInfo{}, symlinkErr
	}
	if closeErr != nil {
		return WorkspaceInfo{}, closeErr
	}
	candidate := filepath.Join(root.Path, filepath.FromSlash(relative))
	canonical, err := canonicalWorkspaceDirectory(candidate)
	if err != nil {
		return WorkspaceInfo{}, err
	}
	if !pathWithinRoot(root.Path, canonical) {
		return WorkspaceInfo{}, fmt.Errorf("workspace path escapes allowed root")
	}
	info, err := workspaceInfoForPath(canonical, registry.rootsSnapshot())
	if err != nil {
		return WorkspaceInfo{}, err
	}

	registry.mu.Lock()
	if registry.closed {
		registry.mu.Unlock()
		return WorkspaceInfo{}, errors.New("workspace registry is closed")
	}
	if entry := registry.entries[info.ID]; entry != nil {
		entry.touched = time.Now()
		registry.mu.Unlock()
		return entry.info, nil
	}
	if err := ctx.Err(); err != nil {
		registry.mu.Unlock()
		return WorkspaceInfo{}, err
	}
	pending := registry.pending[info.ID]
	if pending == nil {
		// The registry owns a shared build. Each waiter may leave independently.
		buildCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		pending = &workspaceRegistryPending{done: make(chan struct{}), cancel: cancel}
		registry.pending[info.ID] = pending
		go registry.buildWorkspace(buildCtx, info, pending)
	}
	registry.mu.Unlock()
	select {
	case <-ctx.Done():
		return WorkspaceInfo{}, ctx.Err()
	case <-pending.done:
		if err := ctx.Err(); err != nil {
			return WorkspaceInfo{}, err
		}
		if pending.err != nil {
			return WorkspaceInfo{}, pending.err
		}
		return pending.entry.info, nil
	}
}

func (registry *WorkspaceRegistry) buildWorkspace(ctx context.Context, info WorkspaceInfo, pending *workspaceRegistryPending) {
	defer pending.cancel()
	build := func() (*workspaceRegistryEntry, error) {
		if registry.factory == nil {
			return nil, fmt.Errorf("workspace service factory is unavailable")
		}
		service, closer, err := registry.factory(ctx, info.Path)
		if err != nil {
			return nil, err
		}
		return &workspaceRegistryEntry{info: info, service: service, closer: closer}, nil
	}
	entry, buildErr := build()

	registry.mu.Lock()
	delete(registry.pending, info.ID)
	if buildErr == nil && !registry.closed {
		entry.touched = time.Now()
		registry.entries[info.ID] = entry
		delete(registry.dormant, info.ID)
		registry.scheduleCollectionLocked()
	} else if buildErr == nil {
		buildErr = errors.New("workspace registry is closed")
	}
	pending.entry = entry
	pending.err = buildErr
	close(pending.done)
	registry.mu.Unlock()
	if buildErr != nil && entry != nil && entry.closer != nil {
		_ = entry.closer.Close()
	}
}

func (registry *WorkspaceRegistry) Close() error {
	registry.mu.Lock()
	if registry.closed {
		registry.mu.Unlock()
		return nil
	}
	registry.closed = true
	for _, pending := range registry.pending {
		pending.cancel()
	}
	if registry.idleTimer != nil {
		registry.idleTimer.Stop()
	}
	entries := make([]*workspaceRegistryEntry, 0, len(registry.entries))
	for _, entry := range registry.entries {
		entries = append(entries, entry)
	}
	registry.mu.Unlock()

	var result error
	for _, entry := range entries {
		if entry.closer != nil {
			result = errors.Join(result, entry.closer.Close())
		}
	}
	return result
}

func (registry *WorkspaceRegistry) rootsSnapshot() map[string]WorkspaceRootInfo {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	result := make(map[string]WorkspaceRootInfo, len(registry.roots))
	for id, root := range registry.roots {
		result[id] = root
	}
	return result
}

func workspaceInfoForPath(root string, allowed map[string]WorkspaceRootInfo) (WorkspaceInfo, error) {
	var selected WorkspaceRootInfo
	selectedLength := -1
	for _, candidate := range allowed {
		if pathWithinRoot(candidate.Path, root) && len(candidate.Path) > selectedLength {
			selected = candidate
			selectedLength = len(candidate.Path)
		}
	}
	if selectedLength < 0 {
		return WorkspaceInfo{}, fmt.Errorf("workspace path is outside allowed roots")
	}
	relative, err := filepath.Rel(selected.Path, root)
	if err != nil {
		return WorkspaceInfo{}, err
	}
	if relative == "." {
		relative = ""
	}
	return WorkspaceInfo{
		ID:           workspacePathID("workspace", root),
		Name:         workspaceDisplayName(root),
		Path:         root,
		RootID:       selected.ID,
		RelativePath: filepath.ToSlash(relative),
	}, nil
}

func canonicalWorkspaceDirectory(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("workspace path is required")
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace path is not a directory")
	}
	return filepath.Clean(canonical), nil
}

func pathWithinRoot(root, target string) bool {
	relative, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func workspacePathID(kind, value string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + filepath.Clean(value)))
	return hex.EncodeToString(sum[:16])
}

func workspaceDisplayName(value string) string {
	name := filepath.Base(filepath.Clean(value))
	if name == "." || name == string(filepath.Separator) || name == "" {
		return value
	}
	return name
}
