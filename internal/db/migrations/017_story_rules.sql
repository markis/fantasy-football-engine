-- A story had no end: every similar section of a page added an article to it, and
-- it stayed open as long as it got one a week. Websites repeat menus, advertising
-- and links on all their pages, so there was soon one story per website.
--
-- Articles are now compared by headline and description. This is the vector.
ALTER TABLE news_item ADD COLUMN IF NOT EXISTS lead_embedding vector(768);

-- The pipeline groups all articles again, the newest first.
UPDATE news_item SET cluster_id = NULL WHERE cluster_id IS NOT NULL;
DELETE FROM story_cluster;

-- Titles, dates and scores of stories come from their articles when they are
-- read. The columns for them stay until no release before this one has to run.
