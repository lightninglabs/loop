-- name: CreateAssetReservation :execrows
INSERT INTO asset_reservations (
    reservation_id,
    asset_id,
    amount,
    fee,
    csv_delay,
    required_confirmations,
    execution_delta,
    client_pubkey,
    client_key_family,
    client_key_index,
    created_at,
    group_key
) VALUES (
    sqlc.arg('reservation_id'),
    sqlc.arg('asset_id'),
    sqlc.arg('amount'),
    sqlc.arg('fee'),
    sqlc.arg('csv_delay'),
    sqlc.arg('required_confirmations'),
    sqlc.arg('execution_delta'),
    sqlc.arg('client_pubkey'),
    sqlc.arg('client_key_family'),
    sqlc.arg('client_key_index'),
    sqlc.arg('created_at'),
    sqlc.narg('group_key')
) ON CONFLICT (reservation_id) DO NOTHING;

-- name: GetAssetReservation :one
SELECT * FROM asset_reservations WHERE reservation_id = sqlc.arg('reservation_id');

-- name: GetAssetReservations :many
SELECT * FROM asset_reservations ORDER BY id;

-- name: InsertAssetReservationUpdate :exec
INSERT INTO asset_reservation_updates (
    reservation_id,
    update_state,
    update_timestamp
) VALUES (
    sqlc.arg('reservation_id'),
    sqlc.arg('update_state'),
    sqlc.arg('update_timestamp')
);

-- name: GetAssetReservationUpdates :many
SELECT * FROM asset_reservation_updates
WHERE reservation_id = sqlc.arg('reservation_id')
ORDER BY id;
