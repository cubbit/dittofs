package example

import (
	"errors"
	"fmt"
	"maps"
	"slices"
)

// A record is three bytes: its kind, the key and the value. A torn record is
// always shorter than that, so recovery needs no length and no checksum.
const recordSize = 3

// The record kinds.
const (
	kindPut    byte = 1
	kindDelete byte = 2
)

// The log's file, and the file a compaction writes before it replaces the log.
const (
	logName     = "log"
	compactName = "log.tmp"
)

// Option sets how Open builds a log.
type Option func(*Log)

// withRecoveryBug makes recovery stop one record early: the planted bug the
// fuzz target must find.
func withRecoveryBug() Option {
	return func(l *Log) {
		l.recoveryBug = true
	}
}

// Log is a key-value log: every Put and Delete appends a record to one file,
// and an index in memory holds each key's value. Sync makes the records
// durable; Open replays them.
type Log struct {
	fs    *FS
	file  *File
	end   int64 // where the next record goes
	index map[byte]byte

	recoveryBug bool
}

// Open replays the log's file, up to the short record a torn write may leave
// at its end, which the next record then overwrites.
func Open(fs *FS, opts ...Option) (*Log, error) {
	l := &Log{
		fs:    fs,
		index: map[byte]byte{},
	}
	for _, opt := range opts {
		opt(l)
	}

	data, err := fs.ReadFile(logName)
	if err != nil {
		return nil, fmt.Errorf("open log: %w", err)
	}

	records := len(data) / recordSize

	if l.recoveryBug {
		records = max(records-1, 0)
	}

	for i := range records {
		l.apply(data[i*recordSize : (i+1)*recordSize])
	}

	l.end = int64(records * recordSize)

	l.file, err = fs.Open(logName)
	if err != nil {
		return nil, fmt.Errorf("open log: %w", err)
	}

	return l, nil
}

func (l *Log) apply(record []byte) {
	if record[0] == kindPut {
		l.index[record[1]] = record[2]

		return
	}

	delete(l.index, record[1])
}

// Put sets key to value. When the write fails the log is unchanged.
func (l *Log) Put(key, value byte) error {
	return l.append([]byte{kindPut, key, value})
}

// Delete removes key. When the write fails the log is unchanged.
func (l *Log) Delete(key byte) error {
	return l.append([]byte{kindDelete, key, 0})
}

func (l *Log) append(record []byte) error {
	if err := l.file.WriteAt(record, l.end); err != nil {
		return fmt.Errorf("append to the log: %w", err)
	}

	l.end += recordSize
	l.apply(record)

	return nil
}

// Get returns key's value, and false when the key has none.
func (l *Log) Get(key byte) (byte, bool) {
	value, ok := l.index[key]

	return value, ok
}

// Sync makes every record appended so far durable.
func (l *Log) Sync() error {
	if err := l.file.Sync(); err != nil {
		return fmt.Errorf("sync the log: %w", err)
	}

	return nil
}

// Compact rewrites the log with one record per key, durable, in place of the
// old one. When it fails the old log stays as it was.
func (l *Log) Compact() error {
	var data []byte
	for _, key := range slices.Sorted(maps.Keys(l.index)) {
		data = append(data, kindPut, key, l.index[key])
	}

	if err := l.writeDurable(data); err != nil {
		return fmt.Errorf("compact the log: %w", err)
	}

	if err := l.fs.Rename(compactName, logName); err != nil {
		return fmt.Errorf("compact the log: %w", err)
	}

	file, err := l.fs.Open(logName)
	if err != nil {
		return fmt.Errorf("compact the log: %w", err)
	}

	old := l.file
	l.file, l.end = file, int64(len(data))

	return old.Close()
}

// writeDurable writes data to the compaction file and syncs it.
func (l *Log) writeDurable(data []byte) error {
	file, err := l.fs.Create(compactName)
	if err != nil {
		return err
	}

	err = file.WriteAt(data, 0)
	if err == nil {
		err = file.Sync()
	}

	return errors.Join(err, file.Close())
}

// Close closes the log's file without a sync: what no sync covered stays
// volatile, as after a process restart.
func (l *Log) Close() error {
	return l.file.Close()
}
