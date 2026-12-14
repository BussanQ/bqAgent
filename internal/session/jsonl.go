package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"

	"bqagent/internal/atomicfile"
	"bqagent/internal/privatefile"
	"bqagent/internal/transcript"
)

// Recovery and append must not race: a repaired prefix must never replace an
// append which succeeded after the damaged tail was read.
// Striped locks bound bookkeeping and let independent sessions proceed in parallel.
var jsonlLocks [64]sync.Mutex

func jsonlMutex(path string) *sync.Mutex {
	absolute, err := filepath.Abs(path)
	if err == nil {
		path = absolute
	}
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(filepath.Clean(path)))
	return &jsonlLocks[hash.Sum32()%uint32(len(jsonlLocks))]
}

func appendJSONL(path string, entries ...any) error {
	if len(entries) == 0 {
		return nil
	}
	var pending bytes.Buffer
	encoder := json.NewEncoder(&pending)
	for _, entry := range entries {
		if err := encoder.Encode(entry); err != nil {
			return err
		}
	}
	mu := jsonlMutex(path)
	mu.Lock()
	defer mu.Unlock()
	file, err := privatefile.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	if info.Size() > 0 {
		var last [1]byte
		if _, err := file.ReadAt(last[:], info.Size()-1); err != nil {
			file.Close()
			return err
		}
		if last[0] != '\n' {
			file.Close()
			if _, err := readMessagesJSONLUnlocked(path); err != nil {
				return err
			}
			file, err = privatefile.OpenFile(path, os.O_WRONLY|os.O_APPEND)
			if err != nil {
				return err
			}
			// A complete final JSON value is valid without a newline. Separate
			// it from the next record; a recovered prefix already ends in one.
			content, readErr := os.ReadFile(path)
			if readErr != nil {
				file.Close()
				return readErr
			}
			if len(content) > 0 && content[len(content)-1] != '\n' {
				if _, err := file.Write([]byte{'\n'}); err != nil {
					file.Close()
					return err
				}
			}
		}
	}
	_, writeErr := file.Write(pending.Bytes())
	return errors.Join(writeErr, file.Close())
}

func writeMessagesJSONL(path string, entries []map[string]any) error {
	mu := jsonlMutex(path)
	mu.Lock()
	defer mu.Unlock()
	return atomicfile.WriteFunc(path, privatefile.FileMode, func(file io.Writer) error {
		encoder := json.NewEncoder(file)
		for _, entry := range entries {
			if err := encoder.Encode(entry); err != nil {
				return err
			}
		}
		return nil
	})
}

func writeFileAtomic(path string, content []byte, mode os.FileMode) error {
	return atomicfile.Write(path, content, mode)
}

func readMessagesJSONL(path string) ([]map[string]any, error) {
	mu := jsonlMutex(path)
	mu.Lock()
	defer mu.Unlock()
	return readMessagesJSONLUnlocked(path)
}

func readMessagesJSONLUnlocked(path string) ([]map[string]any, error) {
	return readMessagesWithOffsets(path, nil, true)
}

// A history reader may observe another process halfway through an append.
// Only a writer resuming or appending a journal can repair its final record.
func readMessagesWithOffsets(path string, offsets *[]int64, repair bool) ([]map[string]any, error) {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	version, err := file.Stat()
	if err != nil {
		return nil, err
	}
	reader := bufio.NewReader(io.LimitReader(file, version.Size()))
	var records transcript.Records
	var offset int64
	for line := 1; offset < version.Size(); line++ {
		raw, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return nil, readErr
		}
		if len(raw) == 0 {
			return nil, io.ErrUnexpectedEOF
		}
		var message map[string]any
		if err := json.Unmarshal(raw, &message); err != nil {
			var partial any
			decodeErr := json.NewDecoder(bytes.NewReader(raw)).Decode(&partial)
			if readErr == io.EOF && len(bytes.TrimSpace(raw)) > 0 && errors.Is(decodeErr, io.ErrUnexpectedEOF) {
				if repair {
					// Recheck the file before recovering the prefix. A stale
					// reader must never publish over an intervening replacement.
					current, err := os.Stat(path)
					if err != nil {
						return nil, err
					}
					if !sameTranscriptVersion(version, current) {
						return nil, ErrContextBusy
					}
					content, err := os.ReadFile(path)
					if err != nil {
						return nil, err
					}
					if int64(len(content)) != version.Size() || !bytes.Equal(content[offset:], raw) {
						return nil, ErrContextBusy
					}
					// Windows may deny replacing a file with an open read handle.
					if err := file.Close(); err != nil {
						return nil, err
					}
					if err := preserveIncompleteTail(path, content, int(offset)); err != nil {
						return nil, err
					}
				}
				break
			}
			return nil, fmt.Errorf("read %s record %d: %w", path, line, err)
		}
		position := int64(-1)
		if offsets != nil {
			position = offset
		}
		records.Add(message, position)
		offset += int64(len(raw))
	}
	messages, positions := records.Messages()
	if offsets != nil {
		*offsets = positions
	}
	return messages, nil
}

func sameTranscriptVersion(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// VisitMessagesFrom scans one fixed file version without retaining the prefix.
// Offsets refer to the original bytes, including when the view starts mid-file.
// A failed scan never repairs a transcript. The writer owns recovery.
func (s *Session) VisitMessagesFrom(version os.FileInfo, start int64, visit func(map[string]any, int64) error) error {
	// The descriptor pins replacements. The bounded reader and final stat
	// detect concurrent writes without holding a shard lock across callbacks.
	path := s.MessagesPath()
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	check := func() error {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if start < 0 || start > info.Size() || !sameTranscriptVersion(info, version) {
			return errors.New("transcript changed during history read")
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(file, start, version.Size()-start), 64<<10)
	for offset := start; offset < version.Size(); {
		raw, err := reader.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err
		}
		if len(raw) == 0 {
			return io.ErrUnexpectedEOF
		}
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		if err := visit(row, offset); err != nil {
			return err
		}
		offset += int64(len(raw))
	}
	return check()
}

// LoadIndexedMessages lets the WebUI load one attachment from its containing
// record on demand. A digest in the image URL detects offsets invalidated by
// transcript compaction.
func (s *Session) LoadIndexedMessages() ([]map[string]any, []int64, error) {
	path := s.MessagesPath()
	mu := jsonlMutex(path)
	mu.Lock()
	defer mu.Unlock()
	var offsets []int64
	messages, err := readMessagesWithOffsets(path, &offsets, false)
	if err != nil {
		return nil, nil, err
	}
	return messages, offsets, nil
}

func (s *Session) ReadMessageAt(offset int64, maxBytes int64) (map[string]any, error) {
	path := s.MessagesPath()
	mu := jsonlMutex(path)
	mu.Lock()
	defer mu.Unlock()
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if offset < 0 || maxBytes <= 0 {
		return nil, os.ErrNotExist
	}
	if offset > 0 {
		var prev [1]byte
		if _, err := f.ReadAt(prev[:], offset-1); err != nil || prev[0] != '\n' {
			return nil, os.ErrNotExist
		}
	}
	line, err := bufio.NewReader(io.NewSectionReader(f, offset, maxBytes+1)).ReadBytes('\n')
	if err != nil && err != io.EOF {
		return nil, err
	}
	if len(line) == 0 || int64(len(line)) > maxBytes {
		return nil, os.ErrNotExist
	}
	var message map[string]any
	if err := json.Unmarshal(line, &message); err != nil {
		return nil, err
	}
	return message, nil
}

func preserveIncompleteTail(path string, content []byte, validEnd int) error {
	backup, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".incomplete-*")
	if err != nil {
		return fmt.Errorf("preserve incomplete transcript: %w", err)
	}
	_, writeErr := backup.Write(content)
	err = errors.Join(writeErr, backup.Sync(), backup.Close())
	if err != nil {
		return fmt.Errorf("preserve incomplete transcript %s: %w", backup.Name(), err)
	}
	if err := atomicfile.Write(path, content[:validEnd], privatefile.FileMode); err != nil {
		return fmt.Errorf("recover transcript (original saved at %s): %w", backup.Name(), err)
	}
	log.Printf("session recovery: ignored incomplete final record in %s; recovered %d bytes, original preserved at %s", path, validEnd, backup.Name())
	return nil
}
