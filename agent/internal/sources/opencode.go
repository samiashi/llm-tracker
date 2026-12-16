package sources

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // opencode.db is SQLite; registered here, not inherited from store

	"github.com/samiashi/llm-tracker/schema"
)

func init() { Register(OpenCode{}) }

// OpenCode reads opencode.db, the SQLite database opencode keeps its history
// in; the JSON tree beside it is a legacy layout it no longer writes. Like
// Cline, opencode computes its own cost, which the server prefers over the
// price table.
//
// Its history does not outlive our archive (no KeepsHistory): deleting a
// session deletes its messages with it (message.session_id is ON DELETE
// CASCADE), and a message can be removed on its own.
type OpenCode struct{}

func (OpenCode) Name() schema.Source { return schema.SourceOpenCode }
func (OpenCode) Roots() []string     { return []string{".local/share/opencode"} }

// An upgrade can copy history into session_message while leaving message
// intact. The two tables advance independently. Keep the original message
// ID in both layouts so the archive merges copies and retains the larger reading.
const (
	openCodeWatermarkKey   = "opencode:message_watermark"
	openCodeV2WatermarkKey = "opencode:session_message_watermark"
)

// Select only usage metadata. The rest of data can include message content
// and entire provider error bodies. A subagent runs in a child session.
// The agent name alone would mislabel primary agents like plan and the
// hidden title, summary and compaction agents.
const openCodeUsageColumns = `
	       COALESCE(s.parent_id, '') <> '',
	       json_extract(m.data,'$.cost'),
	       json_extract(m.data,'$.tokens.input'),
	       json_extract(m.data,'$.tokens.output'),
	       json_extract(m.data,'$.tokens.reasoning'),
	       json_extract(m.data,'$.tokens.cache.read'),
	       json_extract(m.data,'$.tokens.cache.write')`

const openCodeMessages = `
	SELECT m.id, m.session_id, m.time_updated,
	       json_extract(m.data,'$.modelID'),
	       json_extract(m.data,'$.providerID'),
	       json_extract(m.data,'$.variant'),` + openCodeUsageColumns + `,
	       json_extract(m.data,'$.time.created')
	FROM message m LEFT JOIN session s ON s.id = m.session_id
	WHERE m.time_updated > ? AND json_extract(m.data,'$.role') = 'assistant'`

// In 2.x a context compaction is a separate model call. Both types can
// exist before their usage arrives, and a migrated compaction marker may
// never have tokens of its own.
const openCodeV2Messages = `
	SELECT m.id, m.session_id, m.time_updated,
	       json_extract(m.data,'$.model.id'),
	       json_extract(m.data,'$.model.providerID'),
	       json_extract(m.data,'$.model.variant'),` + openCodeUsageColumns + `,
	       m.time_created
	FROM session_message m LEFT JOIN session_v2 s ON s.id = m.session_id
	WHERE m.time_updated > ? AND m.type IN ('assistant', 'compaction')`

func (a OpenCode) dbPath(c *Ctx) string {
	return filepath.Join(c.Home, a.Roots()[0], "opencode.db")
}

// Collect reads one event per model call, each with its own time, model,
// provider and variant. Using session totals would stamp a whole conversation
// at the moment it was last touched, on whatever model it ended with.
func (a OpenCode) Collect(ctx context.Context, c *Ctx) (Result, error) {
	var res Result
	path := a.dbPath(c)

	if _, err := os.Stat(path); err != nil {
		return res, nil // opencode is not installed here
	}
	// Read-only: opencode owns this live database, and query_only makes an
	// accidental write fail loudly rather than corrupt its history.
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=query_only(true)&_pragma=busy_timeout(5000)")
	if err != nil {
		return res, err
	}
	defer db.Close()

	var legacy, v2 bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='message'),
		       EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='session_message')`).Scan(&legacy, &v2); err != nil {
		return res, err
	}
	if !legacy && !v2 {
		return res, errors.New("opencode: no recognised message table")
	}
	// A broken legacy table must not stop collection from the active one.
	var legacyErr, v2Err error
	if legacy {
		legacyErr = readOpenCodeMessages(ctx, db, c, &res, openCodeWatermarkKey, openCodeMessages)
	}
	if v2 {
		v2Err = readOpenCodeMessages(ctx, db, c, &res, openCodeV2WatermarkKey, openCodeV2Messages)
	}
	res.Stored, err = c.CommitPending(ctx)
	return res, errors.Join(legacyErr, v2Err, err)
}

func readOpenCodeMessages(ctx context.Context, db *sql.DB, c *Ctx, res *Result, key, query string) error {
	value, err := c.Store.Meta(ctx, key)
	if err != nil {
		return err
	}
	since, _ := strconv.ParseInt(value, 10, 64)
	// OpenCode rewrites streaming messages. Leave the most recent second
	// open for concurrent writes with the same millisecond timestamp.
	cutoff := time.Now().Add(-time.Second).UnixMilli()
	rows, err := db.QueryContext(ctx, query, since)
	if err != nil {
		return err
	}
	defer rows.Close()

	newWatermark := since
	previousErrors := len(res.Errors)
	for rows.Next() {
		var (
			id, sessionID                string
			updated                      int64
			model, provider, variant     sql.NullString
			subagent                     bool
			cost                         sql.NullFloat64
			tin, tout, treason, tcr, tcw sql.NullInt64
			created                      sql.NullInt64
		)
		res.Scanned++
		if err := rows.Scan(&id, &sessionID, &updated, &model, &provider, &variant,
			&subagent, &cost, &tin, &tout, &treason, &tcr, &tcw, &created); err != nil {
			// Keep collecting other rows, but retry this table next pass.
			// Scan errors can quote raw field values, so don't log them.
			res.Errors = append(res.Errors, errors.New("opencode: invalid message usage metadata"))
			continue
		}
		newWatermark = max(newWatermark, min(updated, cutoff))

		usage := schema.Usage{
			// opencode reports input net of cache, unlike Codex, so nothing
			// is subtracted.
			InputTokens: tin.Int64,
			// Reasoning is folded into output: opencode counts it apart from
			// output (its own total adds the two), while schema.Usage treats
			// reasoning as a subset of output and leaves it out of the total.
			OutputTokens:       tout.Int64 + treason.Int64,
			CacheReadTokens:    tcr.Int64,
			CacheWrite5mTokens: tcw.Int64,
			ReasoningTokens:    treason.Int64,
		}
		if usage.TotalTokens() == 0 {
			continue
		}

		// Some unfinished legacy responses have no creation time.
		at := created.Int64
		if at == 0 {
			at = updated
		}

		ev := schema.Event{
			V:         schema.Version,
			ID:        schema.MakeID(schema.SourceOpenCode, id),
			NativeID:  id,
			Source:    schema.SourceOpenCode,
			Surface:   schema.SurfaceCLI,
			TS:        time.UnixMilli(at).UTC(),
			MachineID: c.MachineID,
			Provider:  provider.String,
			Model:     model.String,
			// Endpoint carries providerID so pricing keys on the provider that
			// actually served the tokens rather than on a model name that
			// several providers resell.
			Endpoint:   provider.String,
			Effort:     variant.String,
			Usage:      usage,
			SessionID:  sessionID,
			IsSubagent: subagent,
			// opencode talks to provider APIs with real keys, so this is
			// metered spend rather than seat usage.
			CostBasis: schema.CostBilled,
		}
		// opencode's figure, zero included: that a free-tier model cost
		// nothing is a fact it knows and we do not. A missing figure is not a
		// zero, though -- carried as one, it would claim that spend was free --
		// so the price table prices those.
		if cost.Valid {
			v := cost.Float64
			ev.NativeCostUSD = &v
		}
		c.emit(ev)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Both watermarks commit with the rows they cover.
	if newWatermark > since && len(res.Errors) == previousErrors {
		c.StageMeta(key, strconv.FormatInt(newWatermark, 10))
	}
	return nil
}
