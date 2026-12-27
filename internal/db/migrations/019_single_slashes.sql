-- Rotowire's feed has links such as https://www.rotowire.com//football/player/….
-- New articles get single slashes, and an article whose feed changes its ids is
-- found by the hash of its link. The slashes of an address inside the path stay.
UPDATE news_item SET
  url = regexp_replace(substring(url FROM '^[^?#]*'), '([^:/])/{2,}', '\1/', 'g')
        || COALESCE(substring(url FROM '[?#].*$'), '')
WHERE url ~ '^[^?#]*[^:/?#]//';

WITH clean AS (
  SELECT id, regexp_replace(substring(canonical_url FROM '^[^?#]*'), '([^:/])/{2,}', '\1/', 'g')
             || COALESCE(substring(canonical_url FROM '[?#].*$'), '') AS link
  FROM news_item
  WHERE canonical_url ~ '^[^?#]*[^:/?#]//'
)
UPDATE news_item ni
SET canonical_url = clean.link, canonical_url_hash = encode(sha256(convert_to(clean.link, 'UTF8')), 'hex')
FROM clean
WHERE ni.id = clean.id;
