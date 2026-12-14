package trace

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Store struct {
	root string
}

func NewStore(workspaceRoot string) *Store {
	return &Store{root: filepath.Join(workspaceRoot, ".agent", "runs")}
}

func (s *Store) Create(sessionID, turnID, parentRunID, kind, model, prompt string) (*Recorder, error) {
	if strings.TrimSpace(sessionID) == "" {
		sessionID = NewID("session")
	}
	if strings.TrimSpace(turnID) == "" {
		turnID = NewID("turn")
	}
	meta := RunTrace{
		SchemaVersion: 1,
		RunID:         NewID("run"),
		ParentRunID:   strings.TrimSpace(parentRunID),
		SessionID:     sessionID,
		TurnID:        turnID,
		Kind:          firstNonEmpty(kind, "agent"),
		Status:        StatusRunning,
		Model:         model,
		PromptVersion: HashText(normalizeText(prompt)),
		StartedAt:     time.Now().UTC(),
	}
	recorder := &Recorder{store: s, meta: meta}
	if err := recorder.persistMeta(); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(recorder.dir(), "output.log"), nil, 0o644); err != nil {
		return nil, err
	}
	_ = recorder.Event("run_started", map[string]any{"kind": meta.Kind})
	return recorder, nil
}

func (s *Store) Load(runID string) (RunTrace, error) {
	var meta RunTrace
	content, err := os.ReadFile(filepath.Join(s.root, safeID(runID), "meta.json"))
	if err != nil {
		return meta, err
	}
	err = json.Unmarshal(content, &meta)
	return meta, err
}

func (s *Store) AddFeedback(runID, rating, comment, source string) (Feedback, error) {
	rating = strings.ToLower(strings.TrimSpace(rating))
	if rating != "up" && rating != "down" {
		return Feedback{}, fmt.Errorf("rating must be up or down")
	}
	if _, err := s.Load(runID); err != nil {
		return Feedback{}, err
	}
	feedback := Feedback{RunID: safeID(runID), Rating: rating, Comment: strings.TrimSpace(comment), Source: source, CreatedAt: time.Now().UTC()}
	if err := appendJSONL(filepath.Join(s.root, safeID(runID), "feedback.jsonl"), feedback); err != nil {
		return Feedback{}, err
	}
	return feedback, nil
}

func writeJSONAtomic(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	content = append(content, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func appendJSONL(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = file.Write(append(content, '\n'))
	return err
}

func normalizeText(value string) string { return strings.Join(strings.Fields(value), " ") }
func safeID(value string) string        { return filepath.Base(strings.TrimSpace(value)) }
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
