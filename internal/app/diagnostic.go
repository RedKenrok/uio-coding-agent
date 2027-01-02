package app

import "github.com/RedKenrok/uio-coding-agent/internal/store"

// diagnostic explains recovery without deleting files that may be the only copy of a conversation.
func diagnostic(err error) string {
	switch store.Classify(err) {
	case store.FaultCorrupt:
		return "database is corrupt or is not a SQLite database. Stop uio, preserve uio.db and its -wal, -shm and -journal files, and restore a verified backup. See docs/data-and-recovery.md. " + err.Error()
	case store.FaultFull:
		return "database write failed: storage is full. Free space in the data directory, then retry; unfinished runs recover on the next invocation. Do not delete the database or WAL. " + err.Error()
	case store.FaultIO:
		return "database I/O failed. Check free space and filesystem health before retrying; preserve the database and WAL. " + err.Error()
	case store.FaultQuota:
		return "storage is full or its quota is exhausted. Free space, then retry; preserve the database and WAL. " + err.Error()
	}
	return err.Error()
}
