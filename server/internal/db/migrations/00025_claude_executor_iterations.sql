-- +goose Up

-- Before collector 12 a Claude advisor call also counted earlier executor
-- messages as abandoned fallback attempts. A fallback has the same key shape,
-- so only a re-read of the transcript can identify the duplicates. Ingest
-- records their ids when it stores the response containing their usage.
CREATE TABLE claude_executor_iteration (
  machine_id TEXT NOT NULL,
  id TEXT NOT NULL,
  PRIMARY KEY (machine_id, id)
) WITHOUT ROWID;

-- +goose StatementBegin
CREATE TRIGGER claude_retire_executor AFTER INSERT ON claude_executor_iteration
BEGIN
  DELETE FROM event WHERE id = NEW.id AND machine_id = NEW.machine_id
    AND source IN ('claude_code', 'cowork') AND collector < 12;
END;
-- +goose StatementEnd

-- A downgrade or an archive replay can send the old row after its parent.
-- +goose StatementBegin
CREATE TRIGGER claude_refuse_executor AFTER INSERT ON event
WHEN NEW.source IN ('claude_code', 'cowork') AND NEW.collector < 12
 AND EXISTS (SELECT 1 FROM claude_executor_iteration
             WHERE machine_id = NEW.machine_id AND id = NEW.id)
BEGIN
  DELETE FROM event WHERE id = NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER claude_refuse_executor;
DROP TRIGGER claude_retire_executor;
DROP TABLE claude_executor_iteration;
