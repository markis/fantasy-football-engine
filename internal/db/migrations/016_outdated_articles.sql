-- When a feed updated an article, only its headline, link and date were stored.
-- Text, facts, rating and summary stayed those of the first version, so a weekly
-- ranking could still have the summary that was written weeks before.
--
-- An article is outdated if it was downloaded or summarized before its date. It
-- is stored again with the text of the feed, as the importer does now for a new
-- version, and the version before is hidden and loses its summary. Its facts
-- stay, because they have the date of the version that they come from.
--
-- Only the last seven days are downloaded, rated and summarized again. Older
-- articles count as done, or they would keep the LLM busy for days.

CREATE TEMPORARY TABLE outdated ON COMMIT DROP AS
SELECT id, external_id, is_relevant, quality_score,
       published_at > now() - interval '7 days' AS recent,
       regexp_replace(COALESCE(summary_short, ''), '<[^>]+>', ' ', 'g') AS feed_text
FROM news_item
WHERE COALESCE(is_news, true)
  AND LEAST(news_story_generated_at, body_fetched_at) < published_at;

DELETE FROM news_chunk USING outdated WHERE news_item_id = outdated.id;

UPDATE news_item ni
SET external_id = ni.external_id || '#' || ni.id, is_news = false, is_relevant = false,
    cluster_id = NULL, news_story = NULL
FROM outdated WHERE outdated.id = ni.id;

INSERT INTO news_item
  (source_id, source_type, external_id, raw_document_id, url, canonical_url, canonical_url_hash,
   title, author, summary_short, content_html, content_text, content_markdown, content_hash,
   published_at, published_at_inferred, fetched_at, created_at, is_news, is_relevant,
   body_fetch_status, quality_score, facts_extracted_at, news_story_generated_at, news_story_model)
SELECT ni.source_id, ni.source_type, outdated.external_id, ni.raw_document_id, ni.url, ni.canonical_url, ni.canonical_url_hash,
       ni.title, ni.author, ni.summary_short, ni.summary_short, feed_text, ni.summary_short,
       encode(sha256(convert_to(feed_text, 'UTF8')), 'hex'),
       ni.published_at, ni.published_at_inferred, ni.fetched_at, ni.published_at, true, outdated.is_relevant,
       CASE WHEN recent AND ni.url <> '' THEN 'pending' ELSE 'skipped' END,
       CASE WHEN NOT recent THEN outdated.quality_score END,
       CASE WHEN NOT recent THEN now() END,
       CASE WHEN NOT recent THEN now() END,
       CASE WHEN NOT recent THEN 'skipped:outdated' END
FROM outdated JOIN news_item ni ON ni.id = outdated.id;
