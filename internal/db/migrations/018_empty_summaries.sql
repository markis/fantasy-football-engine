-- When an article gave the model nothing to write about, it said so, and that
-- text was stored as the summary: "No blurb can be written from the inputs
-- provided". Now it answers NONE instead. The next runs of generate_stories
-- write these summaries again, or find that there is nothing to write.
UPDATE news_item
SET news_story = NULL, news_story_generated_at = NULL, news_story_model = NULL
WHERE news_story ~* '\m(blurb|atomic facts?)\M';
