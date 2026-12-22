package store

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// projectionLength counts the segments a request rendered from epoch sends. A fork's epoch replays its parent's projection up to inherit_through and then its own segments, the same way epochSegments assembles them, without reading any replay bytes.
func projectionLength(ctx context.Context, querier reader, epoch int64) (int64, error) {
	var parent, through sql.NullInt64
	var own int64
	if err := querier.QueryRowContext(ctx, `SELECT e.inherit_epoch_id,e.inherit_through,(SELECT count(*) FROM request_segments s WHERE s.epoch_id=e.id) FROM projection_epochs e WHERE e.id=?`, epoch).Scan(&parent, &through, &own); err != nil {
		return 0, err
	}
	if !parent.Valid {
		return own, nil
	}
	return through.Int64 + 1 + own, nil
}

// cacheMiss derives why the request recorded for run read less of its input from the prompt cache than it could have. The run's cache policy supplies the provider's minimum and lifetime; the stored requests supply the earlier prefix and the time since it was used.
func cacheMiss(ctx context.Context, connection *sql.Conn, run core.Run, usage core.Usage) (reason, cause string, err error) {
	if run.RequestID == 0 || run.Epoch == 0 {
		return core.MissUnknown, "", nil
	}
	var started int64
	var outputSchema sql.NullString
	if err = connection.QueryRowContext(ctx, `SELECT started_at_ms,output_schema FROM provider_requests WHERE id=?`, run.RequestID).Scan(&started, &outputSchema); err != nil {
		return "", "", err
	}
	previous, err := previousRequest(ctx, connection, run.Epoch, run.RequestID, started, &outputSchema)
	if err != nil {
		return "", "", err
	}
	if previous != nil {
		return core.MissReason(usage, run.Cache, previous, false), "", nil
	}
	// An earlier request of the same history sent another schema field, or none, so nothing it cached starts like this request.
	if other, err := previousRequest(ctx, connection, run.Epoch, run.RequestID, started, nil); err != nil || other != nil {
		if reason = core.MissReason(usage, run.Cache, nil, false); reason == core.MissFirst {
			reason = core.MissSchema
		}
		return reason, "", err
	}
	var resetCause, resetKind sql.NullString
	var reset sql.NullInt64
	if err = connection.QueryRowContext(ctx, `SELECT p.reset_event_id,json_extract(e.payload_json,'$.cause'),e.kind FROM projection_epochs p LEFT JOIN events e ON e.id=p.reset_event_id WHERE p.id=?`, run.Epoch).Scan(&reset, &resetCause, &resetKind); err != nil {
		return "", "", err
	}
	if resetKind.String == string(core.EventContextCompacted) {
		// A compaction records what triggered it as its cause; the replay contract changed because the history was compacted.
		resetCause.String = core.RebuildCompacted
	}
	if reset.Valid {
		if previous, err = replacedRequest(ctx, connection, run, started); err != nil {
			return "", "", err
		}
	}
	reason = core.MissReason(usage, run.Cache, previous, reset.Valid)
	if reason == core.MissRebuilt {
		cause = resetCause.String
	}
	return reason, cause, nil
}

// replacedRequest finds the request that bounds what the first request of a rebuilt epoch could still read from the cache: the conversation's last completed request before it, in whichever earlier epoch sent it. A fork that rebuilds before sending a request of its own has none, so it falls back to the request its first epoch inherits, the parent's request at the fork point, which is what its first request would have repeated had it not rebuilt.
func replacedRequest(ctx context.Context, connection *sql.Conn, run core.Run, started int64) (*core.PreviousRequest, error) {
	var usage usageRow
	err := connection.QueryRowContext(ctx, `SELECT `+usageSelection+` FROM provider_requests p
		JOIN projection_epochs e ON e.id=p.epoch_id
		JOIN provider_attempts a ON a.request_id=p.id AND a.status='completed'
		WHERE e.conversation_id=? AND p.id<? AND p.status='completed'
		ORDER BY p.id DESC LIMIT 1`, run.Conversation, run.RequestID).Scan(usage.targets()...)
	if err == nil {
		return &core.PreviousRequest{Usage: usage.usage()}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var first int64
	if err = connection.QueryRowContext(ctx, `SELECT min(id) FROM projection_epochs WHERE conversation_id=?`, run.Conversation).Scan(&first); err != nil {
		return nil, err
	}
	return previousRequest(ctx, connection, first, run.RequestID, started, nil)
}

// previousRequest finds the latest completed request, sent before request, whose whole input is a prefix of the requests rendered from epoch. Requests of the same epoch always qualify, because an epoch only appends. With outputSchema set, only requests that sent the same structured output field qualify, NULL matching NULL, because the provider caches that field as part of the prefix. A fork has no requests of its own at first, so the search continues in the epoch it inherits, limited to requests that sent no more segments than the fork shares. The gap is measured from started, the start of request.
func previousRequest(ctx context.Context, connection *sql.Conn, epoch, request, started int64, outputSchema *sql.NullString) (*core.PreviousRequest, error) {
	anySchema, schemaValue := outputSchema == nil, any(nil)
	if outputSchema != nil && outputSchema.Valid {
		schemaValue = outputSchema.String
	}
	limit := int64(math.MaxInt64)
	for {
		var usage usageRow
		var earlier int64
		err := connection.QueryRowContext(ctx, `SELECT `+usageSelection+`,p.started_at_ms
			FROM provider_requests p
			JOIN provider_attempts a ON a.request_id=p.id AND a.status='completed'
			WHERE p.epoch_id=? AND p.id<? AND p.status='completed' AND p.segments<=? AND (? OR p.output_schema IS ?)
			ORDER BY p.id DESC LIMIT 1`, epoch, request, limit, anySchema, schemaValue).Scan(append(usage.targets(), &earlier)...)
		if err == nil {
			return &core.PreviousRequest{GapMS: started - earlier, Usage: usage.usage()}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		var parent, through sql.NullInt64
		if err = connection.QueryRowContext(ctx, `SELECT inherit_epoch_id,inherit_through FROM projection_epochs WHERE id=?`, epoch).Scan(&parent, &through); err != nil {
			return nil, err
		}
		if !parent.Valid {
			return nil, nil
		}
		limit = min(limit, through.Int64+1)
		epoch = parent.Int64
	}
}

// WarmHistory is the latest completed turn request that the next request of a conversation would repeat, as far as the prompt cache is concerned.
type WarmHistory struct {
	// Input is the request's whole input, which the provider may still hold in its cache.
	Input int64
	// StartedAtMS is when the request started; providers measure the cache lifetime from there.
	StartedAtMS int64
	// OutputSchema is the hash of the structured output field the request sent, or empty when it sent none.
	OutputSchema string
}

// WarmHistory finds the latest completed turn request of conversation whose input the next request of admission would start with, or nil when there is none: the conversation has no request yet, the request reported no input, or admission's model or endpoint differs from the latest epoch's, which rebuilds the history and reads none of the cache anyway. A fork without requests of its own continues in the epoch it inherits, as previousRequest does.
func (store *Store) WarmHistory(ctx context.Context, conversation string, admission core.Admission) (*WarmHistory, error) {
	epoch, contract, err := latestEpoch(ctx, store.DB, conversation)
	if err != nil || epoch == 0 || contract != admissionContract(admission) {
		return nil, err
	}
	limit := int64(math.MaxInt64)
	for {
		var input sql.NullInt64
		var warm WarmHistory
		err := store.DB.QueryRowContext(ctx, `SELECT a.input_tokens,p.started_at_ms,coalesce(p.output_schema,'')
			FROM provider_requests p
			JOIN provider_attempts a ON a.request_id=p.id AND a.status='completed'
			WHERE p.epoch_id=? AND p.status='completed' AND p.intent='turn' AND p.segments<=?
			ORDER BY p.id DESC LIMIT 1`, epoch, limit).Scan(&input, &warm.StartedAtMS, &warm.OutputSchema)
		if err == nil {
			if !input.Valid {
				return nil, nil
			}
			warm.Input = input.Int64
			return &warm, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		var parent, through sql.NullInt64
		if err = store.DB.QueryRowContext(ctx, `SELECT inherit_epoch_id,inherit_through FROM projection_epochs WHERE id=?`, epoch).Scan(&parent, &through); err != nil || !parent.Valid {
			return nil, err
		}
		limit = min(limit, through.Int64+1)
		epoch = parent.Int64
	}
}

// AllRequests lists every settled request of the request journal, or with completed only the completed ones, in every conversation including subagents, deleted conversations and purged ones. Each request belongs to the conversation that sent it, so none is counted twice.
func (store *Store) AllRequests(ctx context.Context, completed bool) ([]LedgerRequest, error) {
	condition := `1`
	if completed {
		condition = `p.status='completed'`
	}
	return queryAll(ctx, store.DB, ledgerQuery(condition), scanLedger)
}
