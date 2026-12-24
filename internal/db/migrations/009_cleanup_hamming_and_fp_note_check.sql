-- Fix signed-bigint bug in hamming_distance (when bit 63 differed, a # b was
-- negative and the old WHILE x > 0 loop returned 0) and drop the unused
-- fp_note_check table on databases that already ran 002_pipeline.

CREATE OR REPLACE FUNCTION hamming_distance(a bigint, b bigint)
RETURNS integer AS $$
    SELECT bit_count((a # b)::bit(64))::integer;
$$ LANGUAGE sql IMMUTABLE STRICT;

DROP TABLE IF EXISTS fp_note_check;
