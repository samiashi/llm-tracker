package sources

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samiashi/llm-tracker/agent/internal/store"
	"github.com/samiashi/llm-tracker/schema"
)

// openCodeCtx builds a collector pointed at a fake home holding an opencode
// database with the given assistant messages, all in one root session.
func openCodeCtx(t *testing.T, messages ...string) *Ctx {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, ddl := range []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT)`,
		`CREATE TABLE message (
			id TEXT PRIMARY KEY, session_id TEXT NOT NULL,
			time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			data TEXT NOT NULL)`,
		`INSERT INTO session (id) VALUES ('ses_1')`,
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	for i, m := range messages {
		if _, err := db.Exec(
			`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?,?,?,?,?)`,
			fmt.Sprintf("msg_%d", i), "ses_1", 1_780_000_000_000, 1_780_000_000_000, m); err != nil {
			t.Fatal(err)
		}
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &Ctx{Store: st, MachineID: "m", Home: home}
}

// collected runs the adapter and reads back what it stored.
func collected(t *testing.T, c *Ctx) []schema.Event {
	t.Helper()
	if _, err := (OpenCode{}).Collect(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	_, payloads, err := c.Store.Unsent(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]schema.Event, 0, len(payloads))
	for _, p := range payloads {
		var e schema.Event
		if err := json.Unmarshal(p, &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

// Passed through unchanged, every reasoning token opencode reports would be
// missing from the total.
func TestOpenCodeReasoningIsAddedNotAssumedToBeInsideOutput(t *testing.T) {
	c := openCodeCtx(t, `{
		"role":"assistant","modelID":"deepseek-flash","providerID":"deepseek",
		"variant":"max","agent":"build","path":{"cwd":"/tmp/p"},"cost":0.5,
		"tokens":{"input":100,"output":20,"reasoning":300,
		          "cache":{"read":1000,"write":50}},
		"time":{"created":1780000000000}}`)

	got := collected(t, c)
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	u := got[0].Usage

	if u.ReasoningTokens != 300 {
		t.Fatalf("reasoning = %d, want 300 kept for reporting", u.ReasoningTokens)
	}
	if u.OutputTokens != 320 {
		t.Fatalf("output = %d, want 320 -- reasoning belongs inside output, "+
			"which is the shape the total assumes", u.OutputTokens)
	}
	// 100 + (20+300) + 1000 + 50, matching what opencode calls the total.
	if got := u.TotalTokens(); got != 1470 {
		t.Fatalf("total = %d, want 1470", got)
	}
	if u.ReasoningTokens > u.OutputTokens {
		t.Fatal("reasoning exceeds output, so it cannot be the subset the total treats it as")
	}
}

func TestOpenCodeReadsEachResponseSeparately(t *testing.T) {
	c := openCodeCtx(t,
		`{"role":"assistant","modelID":"gpt-5.6-sol","providerID":"openai","variant":"high",
		  "agent":"build","cost":1,"tokens":{"input":10,"output":1,"reasoning":0,"cache":{"read":0,"write":0}},
		  "time":{"created":1780000000000}}`,
		`{"role":"assistant","modelID":"deepseek-flash","providerID":"deepseek","variant":"max",
		  "agent":"build","cost":2,"tokens":{"input":20,"output":2,"reasoning":0,"cache":{"read":0,"write":0}},
		  "time":{"created":1780000600000}}`,
		// A user turn carries no usage and is not an event.
		`{"role":"user","tokens":{"input":0,"output":0}}`,
	)

	got := collected(t, c)
	if len(got) != 2 {
		t.Fatalf("got %d events, want one per assistant response", len(got))
	}

	models := map[string]string{}
	for _, e := range got {
		models[e.Model] = e.Effort
		if e.SessionID != "ses_1" {
			t.Errorf("session_id = %q, want the conversation they share", e.SessionID)
		}
		if e.NativeID == e.SessionID {
			t.Error("native_id equals session_id, which is how the superseded " +
				"session rollups are identified -- these must not look like them")
		}
	}
	if models["gpt-5.6-sol"] != "high" || models["deepseek-flash"] != "max" {
		t.Fatalf("model/effort pairs = %v; each response keeps its own, not the "+
			"session's last", models)
	}
	if got[0].TS.Equal(got[1].TS) {
		t.Fatal("both events share a timestamp; a session's whole life landing " +
			"on one instant is what this replaced")
	}
}

// A message opencode recorded no cost for is priced from the table; a zero it
// did record is kept, since only opencode knows a free model was free.
func TestOpenCodeKeepsAZeroCostButNotAMissingOne(t *testing.T) {
	c := openCodeCtx(t,
		`{"role":"assistant","time":{"created":1790000000000},"modelID":"m","providerID":"p",
		  "agent":"build","cost":0,"tokens":{"input":10,"output":1,"reasoning":0,"cache":{"read":0,"write":0}}}`,
		`{"role":"assistant","time":{"created":1790000001000},"modelID":"m","providerID":"p",
		  "agent":"build","tokens":{"input":20,"output":2,"reasoning":0,"cache":{"read":0,"write":0}}}`)
	events := collected(t, c)
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	byInput := map[int64]*float64{}
	for _, e := range events {
		byInput[e.Usage.InputTokens] = e.NativeCostUSD
	}
	if v := byInput[10]; v == nil || *v != 0 {
		t.Errorf("recorded zero cost = %v, want an explicit 0", v)
	}
	if v := byInput[20]; v != nil {
		t.Errorf("missing cost = %v, want none so the table prices it", *v)
	}
}

// A subagent runs in a child session. Its agent's name does not say so:
// opencode's primary agents include plan and the hidden compaction, title and
// summary, which run in the root session.
func TestOpenCodeMarksSubagentsByTheirChildSession(t *testing.T) {
	msg := func(agent string) string {
		return `{"role":"assistant","modelID":"m","providerID":"p","agent":"` + agent + `",` +
			`"tokens":{"input":10,"output":1,"reasoning":0,"cache":{"read":0,"write":0}},` +
			`"time":{"created":1780000000000}}`
	}
	c := openCodeCtx(t, msg("build"), msg("plan"), msg("compaction"))
	db, err := sql.Open("sqlite", filepath.Join(c.Home, ".local", "share", "opencode", "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO session (id, parent_id) VALUES ('ses_2', 'ses_1')`); err != nil {
		t.Fatal(err)
	}
	for i, agent := range []string{"general", "explore"} {
		if _, err := db.Exec(
			`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?,?,?,?,?)`,
			fmt.Sprintf("child_%d", i), "ses_2", 1_780_000_000_000, 1_780_000_000_000, msg(agent)); err != nil {
			t.Fatal(err)
		}
	}

	got := collected(t, c)
	if len(got) != 5 {
		t.Fatalf("got %d events, want 5", len(got))
	}
	for _, e := range got {
		if want := e.SessionID == "ses_2"; e.IsSubagent != want {
			t.Errorf("%s in %s: subagent = %v, want %v", e.NativeID, e.SessionID, e.IsSubagent, want)
		}
	}
}

func addOpenCodeV2(t *testing.T, c *Ctx) func(string) {
	t.Helper()
	db, err := sql.Open("sqlite", (OpenCode{}).dbPath(c))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, parent_id TEXT);
	      CREATE TABLE session_message (
	           id TEXT PRIMARY KEY, session_id TEXT NOT NULL, type TEXT NOT NULL,
	           time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL);
	      INSERT INTO session_v2 VALUES ('ses_1', NULL), ('child', 'ses_1')`)
	return exec
}

func TestOpenCodeV2CollectsUsagePerCall(t *testing.T) {
	c := openCodeCtx(t)
	exec := addOpenCodeV2(t, c)
	exec(`DROP TABLE message; DROP TABLE session;
	      INSERT INTO session_message VALUES
	        ('reply','ses_1','assistant',1797430643806,1797430674828,
	          '{"model":{"id":"deepseek-v4.1-flash-free","providerID":"opencode","variant":"max"},
	            "cost":0,"tokens":{"input":337,"output":319,"reasoning":2296,"cache":{"read":129024,"write":0}},
	            "time":{"created":1797430643806}}'),
	        ('compact','child','compaction',1797430680000,1797430680001,
	          '{"model":{"id":"m","providerID":"p"},"tokens":{"input":1,"cache":{"write":10}},"cost":0.25}'),
	        ('ignored','ses_1','user',1,2,'{"tokens":{"input":999}}'),
	        ('pending','ses_1','assistant',3,4,'{"model":{"id":"m"}}')`)
	got := collected(t, c)
	if len(got) != 2 {
		t.Fatalf("got %d events, want a reply and a compaction", len(got))
	}
	for _, e := range got {
		switch e.NativeID {
		case "reply":
			if e.Model != "deepseek-v4.1-flash-free" || e.Endpoint != "opencode" || e.Provider != e.Endpoint ||
				e.Effort != "max" || e.SessionID != "ses_1" || e.IsSubagent || e.TS.UnixMilli() != 1797430643806 ||
				e.Usage.InputTokens != 337 || e.Usage.OutputTokens != 2615 || e.Usage.ReasoningTokens != 2296 ||
				e.Usage.CacheReadTokens != 129024 || e.Usage.TotalTokens() != 131976 ||
				e.CostBasis != schema.CostBilled || e.NativeCostUSD == nil || *e.NativeCostUSD != 0 {
				t.Errorf("wrong DeepSeek reading: %+v", e)
			}
		case "compact":
			if !e.IsSubagent || e.SessionID != "child" || e.TS.UnixMilli() != 1797430680000 ||
				e.Usage.CacheWrite5mTokens != 10 || e.NativeCostUSD == nil || *e.NativeCostUSD != 0.25 {
				t.Errorf("wrong compaction reading: %+v", e)
			}
		default:
			t.Errorf("unexpected event %q", e.NativeID)
		}
	}
}

func TestOpenCodeMigrationAndStreaming(t *testing.T) {
	c := openCodeCtx(t, `{"role":"assistant","modelID":"m","tokens":{"input":100}}`)
	if got := collected(t, c); len(got) != 1 {
		t.Fatal("missing legacy event")
	}
	// An upgrade can copy old messages and leave the original tables in place.
	// The new table also has rows older than the legacy watermark.
	exec := addOpenCodeV2(t, c)
	exec(`INSERT INTO session_message VALUES
	      ('msg_0','ses_1','assistant',1,2,'{"model":{"id":"m"},"tokens":{"input":100}}'),
	      ('live','ses_1','assistant',2,3,'{"model":{"id":"m"}}'),
	      ('backfill','ses_1','assistant',2,3,'{"model":{"id":"m"},"tokens":{"input":5}}')`)
	if got := collected(t, c); len(got) != 2 {
		t.Fatalf("got %d events after migration, want original and backfill", len(got))
	}
	exec(`UPDATE session_message SET time_updated=4,
	      data='{"model":{"id":"m"},"tokens":{"input":20}}' WHERE id='live'`)
	if got := collected(t, c); len(got) != 3 {
		t.Fatalf("got %d events after completion, want 3", len(got))
	}
	exec(`UPDATE session_message SET time_updated=5,
	      data='{"model":{"id":"m"},"tokens":{"input":30}}' WHERE id='live'`)
	got := collected(t, c)
	var total int64
	for _, e := range got {
		total += e.Usage.TotalTokens()
		if e.ID != schema.MakeID(schema.SourceOpenCode, e.NativeID) || e.NativeCostUSD != nil {
			t.Errorf("wrong identity or missing cost handling: %+v", e)
		}
	}
	if len(got) != 3 || total != 135 {
		t.Fatalf("got %d events, %d tokens, want 3 and 135", len(got), total)
	}
	if res, err := (OpenCode{}).Collect(t.Context(), c); err != nil || res.Stored != 0 || res.Scanned != 0 {
		t.Fatalf("unchanged pass: %+v, %v", res, err)
	}
}

func TestOpenCodeRetriesInvalidUsageWithoutBlockingOtherCalls(t *testing.T) {
	c := openCodeCtx(t, `{"role":"assistant","tokens":{"input":7}}`)
	exec := addOpenCodeV2(t, c)
	exec(`INSERT INTO session_message VALUES
	      ('broken','ses_1','assistant',1,2,'{"tokens":{"input":"invalid-input-marker"}}'),
	      ('invalid','ses_1','assistant',2,3,'{"tokens":{"output":"invalid-output-marker"}}'),
	      ('good','ses_1','assistant',3,4,'{"tokens":{"input":5}}')`)
	res, err := (OpenCode{}).Collect(t.Context(), c)
	if err != nil || res.Stored != 2 || len(res.Errors) != 2 {
		t.Fatalf("want both good calls and two row errors, got %+v, %v", res, err)
	}
	for _, rowErr := range res.Errors {
		if strings.Contains(rowErr.Error(), "invalid-input-marker") || strings.Contains(rowErr.Error(), "invalid-output-marker") {
			t.Fatal("raw field value in a scan error")
		}
	}
	exec(`UPDATE session_message SET data='{"tokens":{"input":10}}' WHERE id IN ('broken','invalid')`)
	if res, err := (OpenCode{}).Collect(t.Context(), c); err != nil || res.Scanned != 3 || res.Stored != 2 || len(res.Errors) != 0 {
		t.Fatalf("want only the failed table retried and two new calls, got %+v, %v", res, err)
	}
}

func TestOpenCodeRecentWritesCanShareATimestamp(t *testing.T) {
	c := openCodeCtx(t)
	exec := addOpenCodeV2(t, c)
	// Put the writer ahead of the collector so the test cannot age out of the overlap.
	exec(`INSERT INTO session_message VALUES ('a','ses_1','assistant',1,unixepoch()*1000+60000,'{"tokens":{"input":1}}')`)
	collected(t, c)
	exec(`INSERT INTO session_message SELECT 'b',session_id,type,time_created,time_updated,data FROM session_message`)
	if got := collected(t, c); len(got) != 2 {
		t.Fatalf("got %d calls, want both writes in the same millisecond", len(got))
	}
}

func TestOpenCodeLegacyQueryFailureDoesNotBlockV2(t *testing.T) {
	c := openCodeCtx(t)
	exec := addOpenCodeV2(t, c)
	exec(`DROP TABLE session; INSERT INTO session_message VALUES ('a','ses_1','assistant',1,2,'{"tokens":{"input":1}}')`)
	res, err := (OpenCode{}).Collect(t.Context(), c)
	mark, metaErr := c.Store.Meta(t.Context(), openCodeV2WatermarkKey)
	if err == nil || res.Stored != 1 || metaErr != nil || mark != "2" {
		t.Fatalf("want legacy error and committed v2 call, got %+v, %v, marker %q (%v)", res, err, mark, metaErr)
	}
}
