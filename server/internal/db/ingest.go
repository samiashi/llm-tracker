package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/samiashi/llm-tracker/schema"
)

// IngestResult reports what one upload changed. It is the wire reply itself,
// so the agent decodes the type the server fills; the handler adds the
// rejected count and the server version.
type IngestResult = schema.IngestAck

// longerReading is true when an incoming event saw more of the response than
// the stored row.
const longerReading = `excluded.total_tokens > event.total_tokens`

// newerReading is true when a newer collector read at least as much of the
// response. Its reading replaces an older collector's, which is how a
// corrected adapter reaches rows already uploaded. Old agents send 0, so they
// never override a newer reading.
const newerReading = `(excluded.collector > event.collector
		AND excluded.total_tokens >= event.total_tokens)`

// nativeCost is true when the incoming reading carries the harness's own cost
// and saw at least as much as the stored row.
const nativeCost = `(excluded.cost_source = 'native'
		AND excluded.total_tokens >= event.total_tokens)`

// exactAccount is true when the incoming reading names the account that served
// the request (schema.Event.AccountExact).
const exactAccount = `(excluded.account_exact = 1 AND excluded.account_ref != '')`

// upsertEvent stores one reading of a response, merging it into any earlier
// reading of the same one. Each column moves only on the condition that makes
// the incoming value better information, and every SET needs an arm in the
// WHERE, or it can never fire.
//
// An id in pruned_event is already counted inside a rollup, so it is neither
// inserted nor merged: it changes nothing, like an equal or poorer reading.
const upsertEvent = `
	INSERT INTO event (
		id, native_id, source, surface, ts, day, machine_id, account_ref,
		provider, model, endpoint,
		input_tokens, output_tokens, cache_read_tokens, cache_write_5m,
		cache_write_1h, reasoning_tokens, web_search_calls, web_fetch_calls,
		total_tokens, cost_basis, cost_usd, cost_source,
		session_id, is_subagent, received_at,
		speed, effort, inference_geo, agent_version, collector, account_exact
	) SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?
	  WHERE NOT EXISTS (SELECT 1 FROM pruned_event WHERE id = ?)
	ON CONFLICT(id) DO UPDATE SET
		-- A stored total never falls, and the split is always one reading's.
		input_tokens      = CASE WHEN ` + longerReading + ` OR ` + newerReading + ` THEN excluded.input_tokens      ELSE event.input_tokens      END,
		output_tokens     = CASE WHEN ` + longerReading + ` OR ` + newerReading + ` THEN excluded.output_tokens     ELSE event.output_tokens     END,
		cache_read_tokens = CASE WHEN ` + longerReading + ` OR ` + newerReading + ` THEN excluded.cache_read_tokens ELSE event.cache_read_tokens END,
		cache_write_5m    = CASE WHEN ` + longerReading + ` OR ` + newerReading + ` THEN excluded.cache_write_5m    ELSE event.cache_write_5m    END,
		cache_write_1h    = CASE WHEN ` + longerReading + ` OR ` + newerReading + ` THEN excluded.cache_write_1h    ELSE event.cache_write_1h    END,
		total_tokens      = MAX(excluded.total_tokens, event.total_tokens),

		-- Outside total_tokens, so no reading's total vouches for them. Within
		-- one response each only grows, and web search is billed per call.
		reasoning_tokens  = MAX(excluded.reasoning_tokens, event.reasoning_tokens),
		web_search_calls  = MAX(excluded.web_search_calls, event.web_search_calls),
		web_fetch_calls   = MAX(excluded.web_fetch_calls,  event.web_fetch_calls),

		-- What a newer collector read replaces what an older one did.
		native_id    = CASE WHEN ` + newerReading + ` THEN excluded.native_id    ELSE event.native_id    END,
		surface      = CASE WHEN ` + newerReading + ` THEN excluded.surface      ELSE event.surface      END,
		ts           = CASE WHEN ` + newerReading + ` THEN excluded.ts           ELSE event.ts           END,
		day          = CASE WHEN ` + newerReading + ` THEN excluded.day          ELSE event.day          END,
		provider     = CASE WHEN ` + newerReading + ` THEN excluded.provider     ELSE event.provider     END,
		model        = CASE WHEN ` + newerReading + ` THEN excluded.model        ELSE event.model        END,
		endpoint     = CASE WHEN ` + newerReading + ` THEN excluded.endpoint     ELSE event.endpoint     END,
		session_id   = CASE WHEN ` + newerReading + ` THEN excluded.session_id   ELSE event.session_id   END,
		is_subagent  = CASE WHEN ` + newerReading + ` THEN excluded.is_subagent  ELSE event.is_subagent  END,
		collector    = CASE WHEN ` + newerReading + ` THEN excluded.collector    ELSE event.collector    END,

		-- Also filled in where we had none, by any reading.
		effort        = CASE WHEN ` + newerReading + ` OR event.effort        = '' THEN excluded.effort        ELSE event.effort        END,
		speed         = CASE WHEN ` + newerReading + ` OR event.speed         = '' THEN excluded.speed         ELSE event.speed         END,
		inference_geo = CASE WHEN ` + newerReading + ` OR event.inference_geo = '' THEN excluded.inference_geo ELSE event.inference_geo END,
		agent_version = CASE WHEN ` + newerReading + ` OR event.agent_version = '' THEN excluded.agent_version ELSE event.agent_version END,

		-- An inferred account is stamped from whoever is signed in when a file
		-- is read, so it only ever fills in: a re-read after a login switch
		-- must not move history. An exact one names the account that served
		-- the request, and replaces whatever is stored. A known basis is never
		-- replaced by 'unknown', which is the absence of one.
		account_ref   = CASE WHEN ` + exactAccount + ` OR event.account_ref = ''
		                     THEN excluded.account_ref ELSE event.account_ref END,
		account_exact = CASE WHEN ` + exactAccount + ` THEN 1 ELSE event.account_exact END,
		cost_basis  = CASE WHEN excluded.cost_basis IN ` + knownBasis + `
		                    AND (` + newerReading + ` OR event.cost_basis NOT IN ` + knownBasis + `)
		                   THEN excluded.cost_basis ELSE event.cost_basis END,

		-- A native figure is taken only from a reading at least as long, and
		-- never gives way to a table price. Otherwise the reading's own price
		-- stands in until priceMerged prices the merged row; usually it already
		-- is that price, and no second write is needed.
		cost_usd    = CASE WHEN ` + nativeCost + ` THEN excluded.cost_usd
		                   WHEN event.cost_source = 'native' OR excluded.cost_source = 'native'
		                   THEN event.cost_usd ELSE excluded.cost_usd END,
		cost_source = CASE WHEN ` + nativeCost + ` THEN 'native'
		                   WHEN event.cost_source = 'native' OR excluded.cost_source = 'native'
		                   THEN event.cost_source ELSE excluded.cost_source END,

		received_at = excluded.received_at
	-- Only the machine that stored a row can move it. An id derives from the
	-- harness's own record key, which a colleague can often reconstruct, so a
	-- reading merged in from another machine would let any enrolled token
	-- rewrite someone else's usage.
	WHERE event.machine_id = excluded.machine_id AND (` + longerReading + ` OR ` + newerReading + `
	   OR excluded.reasoning_tokens > event.reasoning_tokens
	   OR excluded.web_search_calls > event.web_search_calls
	   OR excluded.web_fetch_calls  > event.web_fetch_calls
	   OR (` + nativeCost + ` AND (event.cost_source != 'native' OR excluded.cost_usd != event.cost_usd))
	   OR (excluded.effort        != '' AND event.effort        = '')
	   OR (excluded.speed         != '' AND event.speed         = '')
	   OR (excluded.inference_geo != '' AND event.inference_geo = '')
	   OR (excluded.agent_version != '' AND event.agent_version = '')
	   OR (excluded.account_ref   != '' AND event.account_ref   = '')
	   OR (` + exactAccount + ` AND (event.account_exact = 0 OR excluded.account_ref != event.account_ref))
	   OR (excluded.cost_basis IN ` + knownBasis + ` AND event.cost_basis NOT IN ` + knownBasis + `))`

// ErrNoMachine is a batch carrying events or unknown sources but no machine to
// store them under.
var ErrNoMachine = errors.New("a batch with events or unknown sources must name its machine")

// MachineClaimedError refuses a batch for a machine another login uploads from.
type MachineClaimedError struct{ Machine, Owner string }

func (e *MachineClaimedError) Error() string {
	return fmt.Sprintf("machine %s is registered to %s", e.Machine, e.Owner)
}

// Ingest stores one agent batch for login, the GitHub login its ingest token
// was enrolled by.
//
// The login is the one thing about a batch the server did not take on the
// agent's word, so whose each row is follows from it: a machine is claimed by
// the first login to upload from it and refused to any other, every row is
// stored under the batch's machine, and an account is claimed by the first
// login to report it. Otherwise any colleague's token could book usage to
// another person, re-point their email, or fire a re-key trigger (00016) that
// deletes their machine's rows.
func (d *DB) Ingest(ctx context.Context, login string, b *schema.Batch) (*IngestResult, error) {
	if b.MachineID == "" && (len(b.Events) > 0 || len(b.UnknownSource) > 0) {
		return nil, ErrNoMachine
	}
	now := time.Now().Unix()

	tx, err := d.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if err := claimMachineTx(ctx, tx, login, b, now); err != nil {
		return nil, err
	}
	accounts, err := claimAccountsTx(ctx, tx, login, b.Accounts, now)
	if err != nil {
		return nil, err
	}
	res, err := d.storeEventsTx(ctx, tx, login, b, accounts, now)
	if err != nil {
		return nil, err
	}
	if err := storeUnknownTx(ctx, tx, b, now); err != nil {
		return nil, err
	}
	return res, tx.Commit()
}

// claimMachineTx records the batch's machine for login, claiming it if no
// login has, and refuses the batch if another login has.
func claimMachineTx(ctx context.Context, tx *sql.Tx, login string, b *schema.Batch, now int64) error {
	if b.MachineID == "" {
		return nil
	}
	r, err := tx.ExecContext(ctx, `
		INSERT INTO machine (id, hostname, agent_version, first_seen, last_seen, login)
		VALUES (?, ?, ?, ?, ?, ?)
		-- An agent that could not read its hostname sends none; that must
		-- not blank the name the agents table shows.
		ON CONFLICT(id) DO UPDATE SET
		  hostname = CASE WHEN excluded.hostname != '' THEN excluded.hostname
		                  ELSE machine.hostname END,
		  agent_version = excluded.agent_version, last_seen = excluded.last_seen,
		  login = excluded.login
		WHERE machine.login IS NULL OR machine.login = excluded.login`,
		b.MachineID, b.Hostname, b.AgentVersion, now, now, login)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n > 0 {
		return nil
	}
	claimed := &MachineClaimedError{Machine: b.MachineID}
	if err := tx.QueryRowContext(ctx,
		`SELECT login FROM machine WHERE id = ?`, b.MachineID).Scan(&claimed.Owner); err != nil {
		return err
	}
	return claimed
}

// claimAccountsTx records the batch's accounts for login and returns the refs
// among them that login holds. An account is claimed by the first login to
// report it, and an entry for one another login holds changes nothing.
func claimAccountsTx(ctx context.Context, tx *sql.Tx, login string, accounts []schema.Account, now int64) ([]string, error) {
	var held []string
	for _, a := range accounts {
		if a.Ref == "" {
			continue
		}
		r, err := tx.ExecContext(ctx, `
			INSERT INTO account (ref, provider, email, plan_type, first_seen, last_seen, login)
			-- An email another login's account carries is not taken: the
			-- dashboard's person is the email, so it would move usage onto
			-- that colleague.
			VALUES (?1, ?2, CASE WHEN EXISTS (SELECT 1 FROM account
			                                   WHERE lower(email) = lower(?3) AND login != ?5)
			                     THEN '' ELSE ?3 END,
			        ?4, ?6, ?6, ?5)
			-- Never blanked. The agent sends a bare ref whenever it cannot
			-- decode the login -- an expired token, an API key -- and a blanked
			-- email splits one colleague's history into two people.
			ON CONFLICT(ref) DO UPDATE SET
			  provider  = CASE WHEN excluded.provider != '' THEN excluded.provider
			                   ELSE account.provider END,
			  email     = CASE WHEN excluded.email != '' THEN excluded.email
			                   ELSE account.email END,
			  plan_type = CASE WHEN excluded.plan_type != '' THEN excluded.plan_type
			                   ELSE account.plan_type END,
			  last_seen = excluded.last_seen,
			  login     = excluded.login
			WHERE account.login IS NULL OR account.login = excluded.login`,
			a.Ref, a.Provider, a.Email, a.PlanType, login, now)
		if err != nil {
			return nil, err
		}
		if n, _ := r.RowsAffected(); n > 0 {
			held = append(held, a.Ref)
		}
	}
	return held, nil
}

// storeEventsTx stores the batch's events under its machine, and prices each
// row a reading was merged into.
func (d *DB) storeEventsTx(ctx context.Context, tx *sql.Tx, login string, b *schema.Batch,
	accounts []string, now int64) (*IngestResult, error) {
	res := &IngestResult{EventsReceived: len(b.Events)}
	floor, err := d.ingestFloorTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	// Reported on every ingest, and enforced exactly when a floor is: an
	// agent re-offers what it was refused only when told nothing is refused,
	// so any mismatch re-sends the refused backlog on every push.
	res.RetentionFloor = floor
	res.RetentionEnforced = floor != ""

	upsert, err := tx.PrepareContext(ctx, upsertEvent)
	if err != nil {
		return nil, err
	}
	defer upsert.Close()

	// A machine belongs to one person in practice, so an event whose harness
	// knows no account -- opencode authenticates per provider -- is credited
	// to the machine's first one, or its spend belongs to nobody.
	var machineAccount string
	if len(accounts) > 0 {
		machineAccount = accounts[0]
	}
	credit := accountCredit(ctx, tx, login, machineAccount)

	// merged collects the rows a reading was merged into; see priceMerged.
	// An upsert that updates leaves last_insert_rowid where it was, so a new
	// rowid means the reading was inserted as it arrived, already priced. The
	// first upsert has nothing to compare with and is always re-read.
	var merged []string
	lastRowid := int64(-1)
	for i := range b.Events {
		e := &b.Events[i]
		// The day is derived from the substituted timestamp, never the raw
		// one: a zero ts must not land on day 0001-01-01, outside every query.
		ts := e.TS
		if ts.IsZero() {
			ts = time.Unix(now, 0)
		}
		day := ts.UTC().Format("2006-01-02")
		if floor != "" && day < floor {
			res.EventsSkipped++
			continue
		}
		ref, err := credit(e.AccountRef)
		if err != nil {
			return nil, err
		}
		// Credited to the machine's account instead, the event no longer
		// carries the account that served it.
		exact := e.AccountExact && ref == e.AccountRef
		cost, source := d.priceEvent(e)
		if source == costUnpriced {
			res.Unpriced++
		}
		u := e.Usage
		r, err := upsert.ExecContext(ctx,
			e.ID, e.NativeID, string(e.Source), string(e.Surface), ts.Unix(), day,
			b.MachineID, ref, e.Provider, e.Model, e.Endpoint,
			u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWrite5mTokens,
			u.CacheWrite1hTokens, u.ReasoningTokens, u.WebSearchCalls, u.WebFetchCalls,
			u.TotalTokens(), string(e.CostBasis), cost, source,
			e.SessionID, boolInt(e.IsSubagent), now,
			e.Speed, e.Effort, e.InferenceGeo, e.AgentVersion, e.Collector, boolInt(exact), e.ID)
		if err != nil {
			return nil, err
		}
		rowid, _ := r.LastInsertId()
		inserted := lastRowid >= 0 && rowid != lastRowid
		lastRowid = rowid
		// Nothing changed: an equal or poorer reading, one from another
		// machine, or one already counted inside a rollup whatever machine,
		// account or day it arrives with now. Each is a successful duplicate,
		// neither stored nor refused.
		if n, _ := r.RowsAffected(); n > 0 {
			res.EventsStored++
			// Only a stored response can retire its duplicate executor rows.
			// The same transaction covers both, including on an upsert.
			for _, id := range e.IncludedIterationIDs() {
				if _, err := tx.ExecContext(ctx,
					`INSERT OR IGNORE INTO claude_executor_iteration(machine_id, id) VALUES (?, ?)`,
					b.MachineID, id); err != nil {
					return nil, err
				}
			}
			if !inserted {
				merged = append(merged, e.ID)
			}
		}
	}
	return res, d.priceMerged(ctx, tx, merged)
}

// accountCredit returns the account an event is credited to: its own, unless
// another login has claimed that one, and otherwise the machine's.
func accountCredit(ctx context.Context, tx *sql.Tx, login, machine string) func(ref string) (string, error) {
	usable := map[string]bool{"": false}
	return func(ref string) (string, error) {
		ok, seen := usable[ref]
		if !seen {
			err := tx.QueryRowContext(ctx,
				`SELECT login IS NULL OR login = ? FROM account WHERE ref = ?`, login, ref).Scan(&ok)
			if errors.Is(err, sql.ErrNoRows) {
				ok, err = true, nil
			}
			if err != nil {
				return "", err
			}
			usable[ref] = ok
		}
		if !ok {
			return machine, nil
		}
		return ref, nil
	}
}

// storeUnknownTx records the harnesses the batch's machine found that no
// adapter reads.
func storeUnknownTx(ctx context.Context, tx *sql.Tx, b *schema.Batch, now int64) error {
	if b.UnknownComplete && b.MachineID != "" {
		// Replace rather than merge: a harness that gained an adapter must
		// stop being reported as a gap.
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM unknown_source WHERE machine_id = ?`, b.MachineID); err != nil {
			return err
		}
	}
	for _, us := range b.UnknownSource {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO unknown_source (machine_id, path, hint, size_bytes, first_seen, last_seen, status, note)
			VALUES (?,?,?,?,?,?,?,?)
			ON CONFLICT(machine_id, path) DO UPDATE SET size_bytes=excluded.size_bytes,
			  hint=excluded.hint, status=excluded.status, note=excluded.note,
			  last_seen=excluded.last_seen`,
			b.MachineID, us.Path, us.Hint, us.SizeBytes, now, now,
			string(us.Status), us.Note); err != nil {
			return err
		}
	}
	return nil
}
