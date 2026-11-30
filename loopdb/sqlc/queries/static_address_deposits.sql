-- name: CreateDeposit :exec
INSERT INTO deposits (
    deposit_id,
    tx_hash,
    out_index,
    amount,
    confirmation_height,
    timeout_sweep_pk_script,
    expiry_sweep_txid,
    finalized_withdrawal_tx,
    onchain_cost,
    onchain_cost_known,
    static_address_id
) VALUES (
             $1,
             $2,
             $3,
             $4,
             $5,
             $6,
             $7,
             $8,
             $9,
             $10,
             $11
         );

-- name: UpdateDeposit :exec
UPDATE deposits
SET
    tx_hash = $2,
    out_index = $3,
    confirmation_height = $4,
    expiry_sweep_txid = $5,
    finalized_withdrawal_tx = $6
WHERE
    deposits.deposit_id = $1;

-- name: InsertDepositUpdate :exec
INSERT INTO deposit_updates (
    deposit_id,
    update_state,
    update_timestamp
) VALUES (
             $1,
             $2,
             $3
         );

-- name: GetDeposit :one
SELECT
    d.*,
    sa.client_pubkey     client_pubkey,
    sa.server_pubkey     server_pubkey,
    sa.expiry            expiry,
    sa.client_key_family client_key_family,
    sa.client_key_index  client_key_index,
    sa.pkscript          pkscript,
    sa.protocol_version  protocol_version,
    sa.initiation_height initiation_height,
    sa.label             AS label
FROM
    deposits d
        LEFT JOIN static_addresses sa ON sa.id = d.static_address_id
WHERE
    deposit_id = $1;

-- name: DepositForOutpoint :one
SELECT
    d.*,
    sa.client_pubkey     client_pubkey,
    sa.server_pubkey     server_pubkey,
    sa.expiry            expiry,
    sa.client_key_family client_key_family,
    sa.client_key_index  client_key_index,
    sa.pkscript          pkscript,
    sa.protocol_version  protocol_version,
    sa.initiation_height initiation_height,
    sa.label             AS label
FROM
    deposits d
        LEFT JOIN static_addresses sa ON sa.id = d.static_address_id
WHERE
    tx_hash = $1
AND
    out_index = $2;

-- name: AllDeposits :many
SELECT
    d.*,
    sa.client_pubkey     client_pubkey,
    sa.server_pubkey     server_pubkey,
    sa.expiry            expiry,
    sa.client_key_family client_key_family,
    sa.client_key_index  client_key_index,
    sa.pkscript          pkscript,
    sa.protocol_version  protocol_version,
    sa.initiation_height initiation_height,
    sa.label             AS label
FROM
    deposits d
        LEFT JOIN static_addresses sa ON sa.id = d.static_address_id
ORDER BY
    d.id ASC;

-- name: GetLatestDepositUpdate :one
SELECT
    *
FROM
    deposit_updates
WHERE
    deposit_id = $1
ORDER BY
    update_timestamp DESC, id DESC
LIMIT 1;

-- name: DepositsForAddressPage :many
SELECT sqlc.embed(d), u.update_state
FROM deposits d
LEFT JOIN deposit_updates u ON u.id = (
    SELECT latest.id FROM deposit_updates latest
    WHERE latest.deposit_id = d.deposit_id
    ORDER BY latest.update_timestamp DESC, latest.id DESC LIMIT 1
)
WHERE d.static_address_id IN (
    SELECT CAST(key AS INTEGER)
    FROM json_each(json(CAST(sqlc.arg(address_ids) AS TEXT)))
    -- Use the size of this page as the cardinality estimate for json_each.
    LIMIT sqlc.arg(address_count)
)
ORDER BY d.static_address_id, d.id;

-- name: SetDepositOnchainCost :exec
UPDATE deposits
SET
    onchain_cost = $2,
    onchain_cost_known = $3
WHERE
    deposit_id = $1
AND
    onchain_cost_known IS NULL;
