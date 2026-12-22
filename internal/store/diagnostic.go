package store

import (
	"errors"
	"syscall"

	sqlite3 "github.com/mattn/go-sqlite3"
)

// Fault classifies a storage failure so the caller can explain recovery without knowing SQLite error codes.
type Fault int

const (
	// FaultNone means the error is not a storage failure the store knows how to classify.
	FaultNone Fault = iota
	// FaultCorrupt means the file is damaged or is not a SQLite database.
	FaultCorrupt
	// FaultFull means SQLite reported that the storage is full.
	FaultFull
	// FaultIO means a read or write failed in the filesystem.
	FaultIO
	// FaultQuota means the operating system refused a write for lack of space or quota.
	FaultQuota
)

// Classify maps an error to the storage failure it reports, looking at both SQLite result codes and the operating system errors for a full disk or an exhausted quota.
func Classify(err error) Fault {
	var sqliteError sqlite3.Error
	if errors.As(err, &sqliteError) {
		switch sqliteError.Code {
		case sqlite3.ErrCorrupt, sqlite3.ErrNotADB:
			return FaultCorrupt
		case sqlite3.ErrFull:
			return FaultFull
		case sqlite3.ErrIoErr:
			return FaultIO
		}
	}
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return FaultQuota
	}
	return FaultNone
}
