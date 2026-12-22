package gmail

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// journal is the append-only list of message ids already handled.
type journal struct {
	file      *os.File
	processed map[string]bool
}

func openJournal(path string) (*journal, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read journal: %w", err)
	}
	// A crash mid-append leaves a torn last line: drop it, or the next id
	// would be glued onto it. Its message is simply handled again.
	complete := data[:bytes.LastIndexByte(data, '\n')+1]
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open journal: %w", err)
	}
	if len(complete) < len(data) {
		if err := file.Truncate(int64(len(complete))); err != nil {
			return nil, errors.Join(fmt.Errorf("repair journal: %w", err), file.Close())
		}
	}
	j := &journal{file: file, processed: map[string]bool{}}
	for _, id := range strings.Fields(string(complete)) {
		j.processed[id] = true
	}
	return j, nil
}

func (j *journal) add(id string) error {
	if _, err := j.file.WriteString(id + "\n"); err != nil {
		return fmt.Errorf("write journal: %w", err)
	}
	if err := j.file.Sync(); err != nil {
		return fmt.Errorf("sync journal: %w", err)
	}
	j.processed[id] = true
	return nil
}
