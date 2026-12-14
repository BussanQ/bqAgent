package server

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"bqagent/internal/agent"
	"bqagent/internal/session"
	"bqagent/internal/transcript"
)

const historySegmentBytes = 64 << 10
const maxIndexedSegments = 8192

// Keep offsets and projected costs only. File identity invalidates replacements
// (including compact saves). Size and modification time cover in-place writes.
type historySegment struct {
	start        int64
	bytes, count int
}
type historyIndex struct {
	version  os.FileInfo
	fallback bool
	segments []historySegment
	count    int
}
type historyIndexCache struct {
	mu      sync.Mutex
	entries map[string]*historyIndex
	total   int
}

func (c *historyIndexCache) get(path string, info os.FileInfo) *historyIndex {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := c.entries[path]
	if idx != nil && os.SameFile(idx.version, info) && idx.version.Size() == info.Size() && idx.version.ModTime().Equal(info.ModTime()) {
		return idx
	}
	return nil
}

func (c *historyIndexCache) put(path string, idx *historyIndex) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*historyIndex)
	}
	if old := c.entries[path]; old != nil {
		c.total -= len(old.segments)
		delete(c.entries, path)
	}
	for k, v := range c.entries {
		if len(c.entries) < 64 && c.total+len(idx.segments) <= maxIndexedSegments {
			break
		}
		delete(c.entries, k)
		c.total -= len(v.segments)
	}
	c.entries[path] = idx
	c.total += len(idx.segments)
}

var errCrossSegment = errors.New("history requires complete projection")

func buildHistoryIndex(saved *session.Session, info os.FileInfo) (*historyIndex, error) {
	idx := &historyIndex{version: info}
	var start int64
	var rows []map[string]any
	flush := func() error {
		if len(rows) == 0 {
			return nil
		}
		if len(idx.segments) >= maxIndexedSegments {
			return errCrossSegment
		}
		view := projectContextMessages(saved, rows, nil, false)
		for _, item := range view {
			for _, tool := range item.Tools {
				// A later wait or a runtime outcome can amend an earlier job card.
				if tool.JobID != "" || tool.Name == "bash_wait" || tool.Name == "bash_kill" || tool.Status == "" {
					return errCrossSegment
				}
			}
		}
		idx.segments = append(idx.segments, historySegment{start, historyBytes(view), len(view)})
		idx.count += len(view)
		rows = nil
		return nil
	}
	err := saved.VisitMessagesFrom(info, 0, func(row map[string]any, offset int64) error {
		if row["role"] == transcript.CandidateRole {
			return nil
		}
		if row[transcript.ExternalHistoryKey] != nil || row[transcript.ExternalPatchKey] != nil || row[transcript.ExternalInputKey] != nil || row[transcript.ExternalToolsKey] != nil {
			return errCrossSegment
		}
		if offset-start >= historySegmentBytes && (row["role"] == "assistant" || row["role"] == "user" && !agent.IsToolImagesMessage(row)) {
			if err := flush(); err != nil {
				return err
			}
			start = offset
		}
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return idx, nil
}

// Include the segment that crosses the budget. The final view applies exact
// per-message truncation, even if the newest single message exceeds the limit.
func (idx *historyIndex) window(budget int) (int64, int) {
	offset, omitted := idx.version.Size(), idx.count
	for i := len(idx.segments) - 1; i >= 0 && budget > 0; i-- {
		segment := idx.segments[i]
		omitted -= segment.count
		offset = segment.start
		budget -= segment.bytes
	}
	return offset, omitted
}

func (svc *Service) loadHistoryWindow(saved *session.Session, budget int, refs, countOnly bool) ([]map[string]any, []int64, int, error) {
	full := func() ([]map[string]any, []int64, int, error) {
		if refs {
			rows, offsets, err := saved.LoadIndexedMessages()
			return rows, offsets, 0, err
		}
		rows, err := saved.LoadMessages()
		return rows, nil, 0, err
	}
	if (!countOnly && budget <= 0) || svc.historyIndexes == nil || storedConversationType(saved.Meta().ConversationType) == ConversationTypeGroup {
		return full()
	}
	path := saved.MessagesPath()
	info, err := os.Stat(path)
	if err != nil || info.Size() <= historySegmentBytes || info.Size() <= int64(budget) {
		return full()
	}
	// Queue handoffs reference absolute projected positions.
	if _, err := os.Stat(filepath.Join(saved.ContextDir(), "webui-command-queue.json")); !os.IsNotExist(err) {
		return full()
	}
	idx := svc.historyIndexes.get(path, info)
	if idx == nil {
		idx, err = buildHistoryIndex(saved, info)
		if errors.Is(err, errCrossSegment) {
			idx = &historyIndex{version: info, fallback: true}
		} else if err != nil {
			return full()
		}
		svc.historyIndexes.put(path, idx)
	}
	if idx.fallback {
		return full()
	}
	if countOnly {
		return nil, nil, idx.count, nil
	}
	start, omitted := idx.window(budget)
	if start == info.Size() {
		return nil, nil, omitted, nil
	}
	var records transcript.Records
	err = saved.VisitMessagesFrom(info, start, func(row map[string]any, offset int64) error {
		records.Add(row, offset)
		return nil
	})
	if err != nil {
		return full()
	}
	rows, offsets := records.Messages()
	return rows, offsets, omitted, nil
}
