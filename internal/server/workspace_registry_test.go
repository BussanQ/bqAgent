package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bqagent/internal/globalconfig"
	"bqagent/internal/session"
	apptrace "bqagent/internal/trace"
)

type trackingCloser struct{ closed atomic.Int32 }

func (closer *trackingCloser) Close() error {
	closer.closed.Add(1)
	return nil
}

func TestWebUIWorkspaceRootsSplitUsingOSPathList(t *testing.T) {
	first := filepath.Join(string(filepath.Separator), "one")
	second := filepath.Join(string(filepath.Separator), "two")
	raw := first + string(os.PathListSeparator) + " " + second + " "
	got := SplitWorkspaceRoots(raw)
	if len(got) != 2 || got[0] != first || got[1] != second {
		t.Fatalf("SplitWorkspaceRoots(%q) = %#v, want [%q %q]", raw, got, first, second)
	}
}

func TestWebUIWorkspaceRegistryOpensExactRootAndCachesService(t *testing.T) {
	allowed := t.TempDir()
	defaultRoot := filepath.Join(allowed, "default")
	selectedRoot := filepath.Join(allowed, "projects", "demo")
	for _, directory := range []string{defaultRoot, selectedRoot} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	defaultService := newTestService(defaultRoot, "http://example.invalid")
	allowedCanonical, err := canonicalWorkspaceDirectory(allowed)
	if err != nil {
		t.Fatal(err)
	}
	selectedCanonical, err := canonicalWorkspaceDirectory(selectedRoot)
	if err != nil {
		t.Fatal(err)
	}
	defaultCloser := &trackingCloser{}
	var builds atomic.Int32
	createdCloser := &trackingCloser{}
	registry, err := NewWorkspaceRegistry(WorkspaceRegistryOptions{
		DefaultRoot: defaultRoot, DefaultService: defaultService, DefaultCloser: defaultCloser,
		AllowedRoots: []string{allowed},
		Factory: func(_ context.Context, root string) (*Service, io.Closer, error) {
			builds.Add(1)
			return newTestService(root, "http://example.invalid"), createdCloser, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var allowedRoot WorkspaceRootInfo
	for _, root := range registry.Roots() {
		if root.Path == allowedCanonical {
			allowedRoot = root
		}
	}
	if allowedRoot.ID == "" {
		t.Fatalf("allowed root not found: %#v", registry.Roots())
	}

	const callers = 8
	results := make(chan WorkspaceInfo, callers)
	errors := make(chan error, callers)
	var group sync.WaitGroup
	for range callers {
		group.Add(1)
		go func() {
			defer group.Done()
			info, openErr := registry.Open(context.Background(), allowedRoot.ID, "projects/demo")
			results <- info
			errors <- openErr
		}()
	}
	group.Wait()
	close(results)
	close(errors)
	for openErr := range errors {
		if openErr != nil {
			t.Fatal(openErr)
		}
	}
	var selected WorkspaceInfo
	for info := range results {
		if selected.ID == "" {
			selected = info
		}
		if info.ID != selected.ID || info.Path != selectedCanonical {
			t.Fatalf("workspace info = %#v, want root %q and stable id %q", info, selectedCanonical, selected.ID)
		}
	}
	if builds.Load() != 1 {
		t.Fatalf("factory calls = %d, want 1", builds.Load())
	}
	service, _, err := registry.Resolve(selected.ID)
	if err != nil || service.workspaceRoot != selectedCanonical {
		t.Fatalf("resolved service root = %q, err=%v", service.workspaceRoot, err)
	}
	if _, err := os.Stat(filepath.Join(selectedRoot, ".agent")); !os.IsNotExist(err) {
		t.Fatalf("opening a workspace unexpectedly initialized .agent: %v", err)
	}
	if err := registry.Close(); err != nil {
		t.Fatal(err)
	}
	if defaultCloser.closed.Load() != 1 || createdCloser.closed.Load() != 1 {
		t.Fatalf("closers called default=%d selected=%d, want once each", defaultCloser.closed.Load(), createdCloser.closed.Load())
	}
}

func TestWebUIWorkspaceRegistryRejectsTraversalAndSymlinks(t *testing.T) {
	allowed := t.TempDir()
	defaultRoot := filepath.Join(allowed, "default")
	outside := t.TempDir()
	if err := os.MkdirAll(defaultRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	registry, err := NewWorkspaceRegistry(WorkspaceRegistryOptions{
		DefaultRoot: defaultRoot, DefaultService: newTestService(defaultRoot, "http://example.invalid"),
		AllowedRoots: []string{allowed},
		Factory: func(_ context.Context, root string) (*Service, io.Closer, error) {
			return newTestService(root, "http://example.invalid"), nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var allowedRoot WorkspaceRootInfo
	for _, root := range registry.Roots() {
		if root.Path == allowed {
			allowedRoot = root
		}
	}
	if _, err := registry.Open(context.Background(), allowedRoot.ID, "../outside"); err == nil {
		t.Fatal("Open accepted parent traversal")
	}
	if err := os.Symlink(outside, filepath.Join(allowed, "link")); err == nil {
		if _, err := registry.Open(context.Background(), allowedRoot.ID, "link"); err == nil {
			t.Fatal("Open accepted symbolic link")
		}
	}
}

func TestWebUIWorkspaceSelectionRoutesFileExplorer(t *testing.T) {
	llmServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(writer, `data: {"choices":[{"delta":{"content":"selected reply"}}]}`)
		fmt.Fprint(writer, "data: [DONE]\n\n")
	}))
	defer llmServer.Close()
	allowed := t.TempDir()
	defaultRoot := filepath.Join(allowed, "default")
	selectedRoot := filepath.Join(allowed, "selected")
	for _, directory := range []string{defaultRoot, selectedRoot} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(defaultRoot, "default.txt"), []byte("default"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(selectedRoot, "selected.txt"), []byte("selected"), 0o644); err != nil {
		t.Fatal(err)
	}
	defaultService := newTestService(defaultRoot, llmServer.URL)
	allowedCanonical, err := canonicalWorkspaceDirectory(allowed)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewWorkspaceRegistry(WorkspaceRegistryOptions{
		DefaultRoot: defaultRoot, DefaultService: defaultService, AllowedRoots: []string{allowed},
		Factory: func(_ context.Context, root string) (*Service, io.Closer, error) {
			return newTestService(root, llmServer.URL), nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	channel := NewWebUIChannelWithWorkspaces(defaultService, registry, true)
	apiServer := httptest.NewServer(NewHandler(HandlerOptions{Service: defaultService, Workspaces: registry, Channels: []Channel{channel}}))
	defer apiServer.Close()

	var catalog webUIWorkspacesResponse
	getWebUIJSON(t, apiServer.URL, "/api/v1/webui/workspaces", &catalog)
	var allowedRoot WorkspaceRootInfo
	for _, root := range catalog.Roots {
		if root.Path == allowedCanonical {
			allowedRoot = root
		}
	}
	var directories webUIWorkspaceDirectoryResponse
	getWebUIJSON(t, apiServer.URL, "/api/v1/webui/workspaces/directories?root_id="+allowedRoot.ID, &directories)
	foundSelected := false
	for _, directory := range directories.Directories {
		if directory.Name == "selected" && directory.Path == "selected" {
			foundSelected = true
		}
	}
	if !foundSelected {
		t.Fatalf("directory picker response = %#v, want selected", directories.Directories)
	}
	requestBody := strings.NewReader(`{"root_id":"` + allowedRoot.ID + `","path":"selected"}`)
	response, err := http.Post(apiServer.URL+"/api/v1/webui/workspaces/open", "application/json", requestBody)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("open status=%d body=%s", response.StatusCode, body)
	}
	var selected WorkspaceInfo
	if err := json.NewDecoder(response.Body).Decode(&selected); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(selectedRoot, ".agent")); !os.IsNotExist(err) {
		t.Fatalf("switching workspace unexpectedly created .agent: %v", err)
	}
	createResponse, err := http.Post(apiServer.URL+"/api/v1/webui/workspace/config?workspace_id="+selected.ID, "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer createResponse.Body.Close()
	if createResponse.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(createResponse.Body)
		t.Fatalf("create workspace config status=%d body=%s", createResponse.StatusCode, body)
	}
	for _, path := range []string{"memory", "mcp.json", "AGENT.md", "SOUL.md", "USER.md"} {
		if _, err := os.Stat(filepath.Join(selectedRoot, ".agent", path)); err != nil {
			t.Fatalf("workspace config missing %s: %v", path, err)
		}
	}
	for _, path := range []string{"TOOLS.md", filepath.Join("memory", "MEMORY.md"), "rules", "skills"} {
		if _, err := os.Stat(filepath.Join(selectedRoot, ".agent", path)); !os.IsNotExist(err) {
			t.Fatalf("workspace config unexpectedly created %s: %v", path, err)
		}
	}
	var listing webUIWorkspaceListResponse
	getWebUIJSON(t, apiServer.URL, "/api/v1/webui/workspace?workspace_id="+selected.ID, &listing)
	seen := map[string]bool{}
	for _, entry := range listing.Entries {
		seen[entry.Name] = true
	}
	if !seen["selected.txt"] || seen["default.txt"] {
		t.Fatalf("selected workspace listing = %#v", listing.Entries)
	}
	chat := postWebUIChat(t, apiServer.URL, `{"workspace_id":"`+selected.ID+`","message":"hello selected"}`)
	if chat.done.SessionID == "" {
		t.Fatal("selected workspace chat did not return a session")
	}
	if _, err := os.Stat(filepath.Join(selectedRoot, ".agent", "sessions", session.WorkspaceDirectoryName(selectedRoot), chat.done.SessionID, "meta.json")); err != nil {
		t.Fatalf("selected workspace session missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(defaultRoot, ".agent", "sessions", session.WorkspaceDirectoryName(defaultRoot), chat.done.SessionID, "meta.json")); !os.IsNotExist(err) {
		t.Fatalf("selected session leaked into default workspace: %v", err)
	}
	selectedService, _, err := registry.Resolve(selected.ID)
	if err != nil {
		t.Fatal(err)
	}
	turnContext, cancelTurn := context.WithCancel(context.Background())
	unregister, registered := selectedService.activeTurns.Register("selected-turn", cancelTurn)
	if !registered {
		t.Fatal("failed to register selected workspace turn")
	}
	defer unregister()
	stopResponse, err := http.Post(apiServer.URL+"/api/v1/chat/stop", "application/json", strings.NewReader(`{"turn_id":"selected-turn","workspace_id":"`+selected.ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = stopResponse.Body.Close()
	select {
	case <-turnContext.Done():
	case <-time.After(time.Second):
		t.Fatal("workspace-scoped stop did not cancel selected turn")
	}
	selectedService.traceStore = apptrace.NewStore(selectedRoot)
	recorder, err := selectedService.traceStore.Create(chat.done.SessionID, "trace-turn", "", "agent", "test-model", "test prompt")
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.Finish("done", nil); err != nil {
		t.Fatal(err)
	}
	if status := webUIRequestStatus(t, http.MethodGet, apiServer.URL+"/api/v1/runs/"+recorder.RunID()+"?workspace_id="+selected.ID); status != http.StatusOK {
		t.Fatalf("workspace-scoped trace status = %d, want 200", status)
	}
	feedbackResponse, err := http.Post(apiServer.URL+"/api/v1/runs/"+recorder.RunID()+"/feedback?workspace_id="+selected.ID, "application/json", strings.NewReader(`{"rating":"up"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = feedbackResponse.Body.Close()
	if feedbackResponse.StatusCode != http.StatusOK {
		t.Fatalf("workspace-scoped feedback status = %d, want 200", feedbackResponse.StatusCode)
	}
	if status := webUIRequestStatus(t, http.MethodGet, apiServer.URL+"/api/v1/status?workspace_id=missing"); status != http.StatusNotFound {
		t.Fatalf("unknown workspace status = %d, want 404", status)
	}
}

func TestWorkspaceEvictionProtectsRequestsTurnsQueuesAndReplay(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	defaultCloser := &trackingCloser{}
	var closers []*trackingCloser
	registry, err := NewWorkspaceRegistry(WorkspaceRegistryOptions{DefaultRoot: root, DefaultService: &Service{}, DefaultCloser: defaultCloser, Factory: func(context.Context, string) (*Service, io.Closer, error) {
		closer := &trackingCloser{}
		closers = append(closers, closer)
		return &Service{activeTurns: newActiveTurnRegistry(), webTurns: &webTurnRegistry{}}, closer, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	info, err := registry.Open(t.Context(), registry.Roots()[0].ID, "child")
	if err != nil {
		t.Fatal(err)
	}
	svc, _, release, err := registry.Acquire(t.Context(), info.ID)
	if err != nil {
		t.Fatal(err)
	}
	collect := func() { registry.collectIdle(time.Now().Add(2 * workspaceIdleTimeout)) }
	collect()
	release()
	unregister, ok := svc.activeTurns.Register("turn", func() {})
	if !ok {
		t.Fatal("missing registration")
	}
	collect()
	unregister()
	svc.webTurns.queueLeases = map[string]*queueLease{"pending": {}}
	collect()
	svc.webTurns.queueLeases = nil
	job, _, ok := svc.webTurns.start(t.Context(), "job", "session")
	if !ok {
		t.Fatal("missing web job")
	}
	collect()
	if closers[0].closed.Load() != 0 {
		t.Fatal("retired while in use")
	}
	svc.webTurns.expire(job)
	collect()
	if closers[0].closed.Load() != 0 {
		t.Fatal("reclaimed immediately after busy period")
	}
	registry.collectIdle(time.Now().Add(3 * workspaceIdleTimeout))
	if closers[0].closed.Load() != 1 || defaultCloser.closed.Load() != 0 {
		t.Fatal("idle close")
	}
	other, restored, release, err := registry.Acquire(t.Context(), info.ID)
	if err != nil || other == svc || restored.ID != info.ID || len(closers) != 2 {
		t.Fatalf("reopen: %v %v", restored, err)
	}
	release()
	if err := registry.Close(); err != nil || closers[0].closed.Load() != 1 || closers[1].closed.Load() != 1 || defaultCloser.closed.Load() != 1 {
		t.Fatal("close must run once")
	}
}

func TestDormantWorkspaceBuildSurvivesFirstCancellation(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	started, finish := make(chan struct{}), make(chan struct{})
	var builds atomic.Int32
	r, err := NewWorkspaceRegistry(WorkspaceRegistryOptions{DefaultRoot: root, DefaultService: &Service{}, Factory: func(ctx context.Context, _ string) (*Service, io.Closer, error) {
		if builds.Add(1) == 2 {
			close(started)
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-finish:
			}
		}
		return &Service{}, nil, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	info, err := r.Open(t.Context(), r.Roots()[0].ID, "child")
	if err != nil {
		t.Fatal(err)
	}
	r.collectIdle(time.Now().Add(2 * workspaceIdleTimeout))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	acquire := func(ctx context.Context) error {
		_, _, release, err := r.Acquire(ctx, info.ID)
		if err == nil {
			release()
		}
		return err
	}
	first := make(chan error, 1)
	go func() { first <- acquire(ctx) }()
	<-started
	second := make(chan error, 1)
	go func() { second <- acquire(t.Context()) }()
	cancel()
	if err := <-first; err != context.Canceled {
		t.Fatal(err)
	}
	close(finish)
	if err := <-second; err != nil || builds.Load() != 2 {
		t.Fatal(err, builds.Load())
	}
}

func TestWorkspaceFailureStatus(t *testing.T) {
	for err, status := range map[error]int{os.ErrNotExist: 404, context.Canceled: 408, context.DeadlineExceeded: 408, io.ErrUnexpectedEOF: 503} {
		w := httptest.NewRecorder()
		writeWorkspaceError(w, fmt.Errorf("open: %w", err))
		if w.Code != status {
			t.Fatal(err, w.Code)
		}
	}
}

func TestProviderSelectionWaitsOutsideGlobalLock(t *testing.T) {
	svc := NewService(ServiceOptions{WorkspaceRoot: t.TempDir()})
	h := &handler{service: svc, providers: globalconfig.NewStore(t.TempDir())}
	saved, err := svc.store.Create(session.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	unlock := svc.locker.Lock(saved.ID())
	defer unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(fmt.Sprintf(`{"provider_id":"x","model":"m","session_id":%q}`, saved.ID())))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); h.handleProviderSelection(w, req) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		svc.locker.mu.Lock()
		refs := svc.locker.locks[saved.ID()].refs
		svc.locker.mu.Unlock()
		if refs > 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("did not wait for session")
		}
		time.Sleep(time.Millisecond)
	}
	if !h.providerMu.TryLock() {
		t.Fatal("session wait blocked providers")
	}
	h.providerMu.Unlock()
	cancel()
	select {
	case <-done:
		if w.Code != http.StatusRequestTimeout {
			t.Fatal(w.Code, w.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation ignored")
	}
}
