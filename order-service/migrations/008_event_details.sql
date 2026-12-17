ALTER TABLE business_offers ADD COLUMN starts_at timestamptz;
ALTER TABLE business_offers ADD COLUMN venue text NOT NULL DEFAULT '';
ALTER TABLE business_offers ADD COLUMN address text NOT NULL DEFAULT '';
ALTER TABLE business_offers ADD COLUMN image_url text NOT NULL DEFAULT '';
