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

-- name: GetAssetReservationSnapshot :one
SELECT sqlc.embed(r), u.update_state, u.update_timestamp
FROM asset_reservations r
LEFT JOIN asset_reservation_updates u ON u.id = (
    SELECT id FROM asset_reservation_updates
    WHERE reservation_id = r.reservation_id
    ORDER BY id DESC LIMIT 1
)
WHERE r.reservation_id = sqlc.arg('reservation_id');

-- name: GetAssetReservations :many
SELECT sqlc.embed(r), u.update_state, u.update_timestamp
FROM asset_reservations r
LEFT JOIN asset_reservation_updates u ON u.id = (
    SELECT id FROM asset_reservation_updates
    WHERE reservation_id = r.reservation_id
    ORDER BY id DESC LIMIT 1
)
WHERE (CAST(sqlc.narg('state') AS TEXT) IS NULL
       OR u.update_state = sqlc.narg('state'))
  AND (NOT CAST(sqlc.arg('active_only') AS BOOLEAN)
       OR u.update_state IS NULL
       OR u.update_state NOT IN (
           sqlc.arg('canceled_state'), sqlc.arg('expired_state'),
           sqlc.arg('rejected_state'), sqlc.arg('failed_state')
       ))
ORDER BY r.id;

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

-- name: UpdateAssetReservationPurchase :execrows
UPDATE asset_reservations SET
    fee = sqlc.arg('fee'),
    csv_delay = sqlc.arg('csv_delay'),
    required_confirmations = sqlc.arg('required_confirmations'),
    execution_delta = sqlc.arg('execution_delta'),
    quote = sqlc.narg('quote'),
    max_route_fee_msat = sqlc.arg('max_route_fee_msat'),
    main_probe = sqlc.arg('main_probe'),
    probes_checked_at = sqlc.narg('probes_checked_at'),
    prepay_route_fee_msat = sqlc.arg('prepay_route_fee_msat'),
    main_route_fee_msat = sqlc.arg('main_route_fee_msat'),
    payment_hash = sqlc.narg('payment_hash'),
    paying_node_key = sqlc.narg('paying_node_key'),
    payment_request = sqlc.narg('payment_request'),
    payment_result = sqlc.narg('payment_result'),
    funding_outpoint = sqlc.narg('funding_outpoint'),
    confirmation_height = sqlc.arg('confirmation_height'),
    prepay_credit = sqlc.arg('prepay_credit'),
    deposit_proof = sqlc.narg('deposit_proof'),
    skip_probe = sqlc.arg('skip_probe'),
    probe_node_key = sqlc.narg('probe_node_key'),
    probe_request = sqlc.narg('probe_request'),
    probe_result = sqlc.narg('probe_result'),
    probe_deadline = sqlc.narg('probe_deadline'),
    probe_fee_known = sqlc.arg('probe_fee_known')
WHERE reservation_id = sqlc.arg('reservation_id');
