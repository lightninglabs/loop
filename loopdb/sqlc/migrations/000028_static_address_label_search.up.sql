CREATE INDEX IF NOT EXISTS static_addresses_label_idx ON static_addresses(label, id);
CREATE INDEX IF NOT EXISTS deposits_static_address_id_idx ON deposits(static_address_id);
