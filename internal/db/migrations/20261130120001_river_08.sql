-- +goose Up
-- +goose StatementBegin
SELECT 'up SQL query';

-- River main migration 008 [up]
-- No-op. Postgres sequences already prevent automatically generated job IDs
-- from being reused.
SELECT 1;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SELECT 'down SQL query';

-- River main migration 008 [down]
-- No-op.
SELECT 1;

-- +goose StatementEnd
