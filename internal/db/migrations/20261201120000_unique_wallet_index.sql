-- +goose Up
-- +goose StatementBegin
SELECT 'up SQL query';

-- An SD wallet index is a mint's idempotency key: the registry mints its SD address
-- once. Two VINs holding the same index would share that address, and only one of
-- them could ever mint.
create unique index vins_wallet_index_unique
    on oracle_example.vins (wallet_index)
    where wallet_index is not null;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SELECT 'down SQL query';

drop index oracle_example.vins_wallet_index_unique;

-- +goose StatementEnd
