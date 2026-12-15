-- Optional per-task run budget (tokens/turns), set at task creation, mirroring
-- the per-task timeout. NULL / 0 means "use the process-wide ARTEX_*_BUDGET_* env
-- default for that component". Existing tasks keep NULL, so nothing changes for
-- them: the ledger is still built purely from the env.
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS task_budget_tokens   BIGINT;
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS task_budget_turns    BIGINT;
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS intent_budget_tokens BIGINT;
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS intent_budget_turns  BIGINT;
