package trace

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"bqagent/internal/turn"
)

type Recorder struct {
	store *Store
	mu    sync.Mutex
	seq   int64
	meta  RunTrace
}

func (r *Recorder) RunID() string  { return r.meta.RunID }
func (r *Recorder) TurnID() string { return r.meta.TurnID }
func (r *Recorder) OpenOutputFile() (*os.File, error) {
	return os.OpenFile(filepath.Join(r.dir(), "output.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
}

func (r *Recorder) Event(eventType string, data map[string]any) error {
	if r == nil || r.store == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	event := Event{Sequence: r.seq, Time: time.Now().UTC(), Type: eventType, Data: RedactMap(data)}
	return appendJSONL(filepath.Join(r.dir(), "events.jsonl"), event)
}

func (r *Recorder) AddArtifact(path, kind string) {
	if r == nil || strings.TrimSpace(path) == "" {
		return
	}
	artifact := Artifact{Path: path, Kind: kind}
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		artifact.Size = info.Size()
		if content, readErr := os.ReadFile(path); readErr == nil {
			artifact.SHA256 = HashBytes(content)
		}
	}
	r.mu.Lock()
	r.meta.Artifacts = append(r.meta.Artifacts, artifact)
	_ = r.persistMetaLocked()
	_ = writeJSONAtomic(filepath.Join(r.dir(), "artifacts.json"), r.meta.Artifacts)
	r.mu.Unlock()
	_ = r.Event("artifact", map[string]any{"artifact": artifact})
}

func (r *Recorder) AddVerifier(result VerifierResult) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.meta.Verifiers = append(r.meta.Verifiers, result)
	_ = r.persistMetaLocked()
	r.mu.Unlock()
	_ = r.Event("verifier", map[string]any{"name": result.Name, "passed": result.Passed, "message": result.Message})
}

func (r *Recorder) Finish(result string, err error) error {
	return r.FinishTurn(result, err, turn.Outcome{})
}

func (r *Recorder) FinishTurn(result string, err error, outcome turn.Outcome) error {
	if r == nil {
		return nil
	}
	now := time.Now().UTC()
	r.mu.Lock()
	r.meta.FinishedAt = &now
	r.meta.FinalSummary = Summarize(result, 4096)
	outcome.Resolve(err)
	if err != nil {
		r.meta.Error = &ErrorInfo{Category: ClassifyError(err), Message: Summarize(err.Error(), 2048)}
	}
	r.meta.Status = Status(outcome.Status)
	r.meta.Outcome = &outcome
	persistErr := r.persistMetaLocked()
	r.mu.Unlock()
	data := map[string]any{"status": Status(outcome.Status)}
	if err != nil {
		data["error"] = err.Error()
	}
	_ = r.Event("run_finished", data)
	return persistErr
}

func (r *Recorder) dir() string { return filepath.Join(r.store.root, r.meta.RunID) }

func (r *Recorder) persistMeta() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.persistMetaLocked()
}

func (r *Recorder) persistMetaLocked() error {
	return writeJSONAtomic(filepath.Join(r.dir(), "meta.json"), r.meta)
}
