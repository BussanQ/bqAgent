package session

import (
	"bytes"
	"io"
	"os"

	"bqagent/internal/privatefile"
)

func (session *Session) OpenOutputFile() (*os.File, error) {
	if err := privatefile.MkdirAll(session.Dir()); err != nil {
		return nil, err
	}
	return privatefile.OpenFile(session.OutputPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND)
}

func (session *Session) TrimOutputLog() error {
	limit := session.store.options.OutputMaxBytes
	if limit <= 0 {
		return nil
	}
	file, err := os.Open(session.OutputPath())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	if info.Size() <= limit {
		return file.Close()
	}
	if _, err := file.Seek(info.Size()-limit, io.SeekStart); err != nil {
		_ = file.Close()
		return err
	}
	tail, err := io.ReadAll(file)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if index := bytes.IndexByte(tail, '\n'); index >= 0 && index+1 < len(tail) {
		tail = tail[index+1:]
	}
	return writeFileAtomic(session.OutputPath(), tail, privatefile.FileMode)
}
