-- +goose Up
-- +goose StatementBegin
SELECT 'up SQL query';

-- The DIMO wallet that verified the VIN. Until a vehicle is minted for the VIN, only
-- this wallet may move its onboarding forward. Rows from before this column are
-- unbound, and the next wallet to verify the VIN takes them over.
alter table oracle_example.vins
    add owner_address varchar(42);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SELECT 'down SQL query';

alter table oracle_example.vins
    drop column owner_address;

-- +goose StatementEnd
