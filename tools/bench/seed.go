package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
)

// mergeLog copies the write-ahead log that the last invocation left into the database file, so the file alone holds everything.
func mergeLog(path string) error {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	database, err := sql.Open("sqlite3", path)
	if err != nil {
		return err
	}
	_, err = database.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return errors.Join(err, database.Close())
}

// inspectClosedSeed reports the storage state of a seed and checks its foreign keys, recording the write-ahead log and shared-memory sizes before the check opens the database. Closed seeds must be independently replayable, rather than relying on a live owner's unfinished work.
func inspectClosedSeed(path string) (storageInfo, error) {
	var walBefore, shmBefore int64
	for _, file := range []struct {
		suffix string
		target *int64
	}{{"-wal", &walBefore}, {"-shm", &shmBefore}} {
		stat, err := os.Stat(path + file.suffix)
		if err == nil {
			*file.target = stat.Size()
		} else if !os.IsNotExist(err) {
			return storageInfo{}, err
		}
	}
	info, err := inspectSeed(path)
	if err != nil {
		return info, err
	}
	// Opening the verifier can create a shared-memory file; retain the untouched closed state separately.
	info.WALBeforeVerification, info.SHMBeforeVerification = walBefore, shmBefore
	database, err := sql.Open("sqlite3", path)
	if err != nil {
		return info, err
	}
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)
	rows, err := database.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return info, err
	}
	broken := rows.Next()
	rowErr := rows.Err()
	_ = rows.Close()
	if rowErr != nil {
		return info, fmt.Errorf("seed foreign keys check: %w", rowErr)
	}
	if broken {
		return info, errors.New("seed foreign keys failed")
	}
	checks := []struct{ name, query string }{
		{"live leases", `SELECT count(*) FROM leases`},
		{"unfinished runs", `SELECT count(*) FROM runs r WHERE finished_at_ms IS NULL OR NOT EXISTS (SELECT 1 FROM events e WHERE e.run_id=r.id AND e.kind='run_finished') OR NOT EXISTS (SELECT 1 FROM events e WHERE e.run_id=r.id AND e.kind='run_started')`},
		{"unresolved tool calls", `SELECT count(*) FROM tool_calls t WHERE NOT EXISTS (SELECT 1 FROM events e WHERE e.run_id=t.run_id AND e.call_id=t.call_id AND e.kind='tool_result')`},
		{"invalid event JSON", `SELECT count(*) FROM events WHERE NOT json_valid(payload_json)`},
		{"invalid replay JSON", `SELECT count(*) FROM request_segments WHERE replay_json<>'' AND NOT json_valid(replay_json)`},
		{"segment ordinal gaps", `SELECT count(*) FROM (SELECT epoch_id FROM request_segments GROUP BY epoch_id HAVING min(ordinal)<>0 OR count(*)<>max(ordinal)+1)`},
	}
	for _, check := range checks {
		var count int64
		if err := database.QueryRow(check.query).Scan(&count); err != nil {
			return info, err
		}
		if count != 0 {
			return info, fmt.Errorf("seed has %d %s", count, check.name)
		}
	}
	counts := []struct {
		query  string
		target *int64
	}{
		{`SELECT count(*) FROM runs`, &info.Runs},
		{`SELECT count(*) FROM projection_epochs`, &info.Epochs},
		{`SELECT count(*) FROM tool_calls`, &info.ToolCalls},
		{`SELECT coalesce(sum(length(CAST(system_text AS BLOB))+length(CAST(tools_json AS BLOB))),0) FROM prompts`, &info.PromptBytes},
		{`SELECT coalesce(sum(length(CAST(coalesce(json_extract(payload_json,'$.result.output'),'')||coalesce(json_extract(payload_json,'$.result.model_output'),'') AS BLOB))),0) FROM events WHERE kind='tool_result'`, &info.ToolOutputBytes},
		{`SELECT coalesce(sum(length(CAST(payload_json AS BLOB))),0) FROM events WHERE kind IN ('run_started','run_finished','projection_reset') OR (kind='notice' AND json_extract(payload_json,'$.reason')='run_recovered')`, &info.DiagnosticEventBytes},
	}
	for _, count := range counts {
		if err := database.QueryRow(count.query).Scan(count.target); err != nil {
			return info, err
		}
	}
	if file, err := os.Stat(path); err == nil {
		info.DatabaseBytes = int(file.Size())
	} else {
		return info, err
	}
	for _, file := range []struct {
		suffix string
		target *int64
	}{{"-wal", &info.WALBytes}, {"-shm", &info.SHMBytes}} {
		stat, err := os.Stat(path + file.suffix)
		if err == nil {
			*file.target = stat.Size()
		} else if !os.IsNotExist(err) {
			return info, err
		}
	}
	return info, nil
}
