package gmail

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"strings"
)

// journal is the append-only list of message ids already handled.
type journal struct {
	file      *os.File
	processed map[string]bool
}

func openJournal(path string) (*journal, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, stateError("read journal", err)
	}
	// A crash mid-append leaves a torn last line: drop it, or the next id
	// would be glued onto it. Its message is simply handled again.
	complete := data[:bytes.LastIndexByte(data, '\n')+1]
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, stateError("open journal", err)
	}
	if len(complete) < len(data) {
		if err := file.Truncate(int64(len(complete))); err != nil {
			return nil, errors.Join(stateError("repair journal", err), file.Close())
		}
	}
	j := &journal{file: file, processed: map[string]bool{}}
	for id := range strings.FieldsSeq(string(complete)) {
		j.processed[id] = true
	}
	return j, nil
}

func (j *journal) add(id string) error {
	if _, err := j.file.WriteString(id + "\n"); err != nil {
		return stateError("write journal", err)
	}
	if err := j.file.Sync(); err != nil {
		return stateError("sync journal", err)
	}
	j.processed[id] = true
	return nil
}
