-- teams.runner_version: the broker version of the runner that is or was last up,
-- written by the runner itself (v0.1.5 and later). Older runners never write it,
-- so start-team clears it before a new runner starts; NULL while a runner is up
-- means a runner older than v0.1.5.
ALTER TABLE teams ADD COLUMN runner_version TEXT CHECK (runner_version IS NULL OR length(runner_version) BETWEEN 1 AND 128);
INSERT INTO schema_migrations (version, name) VALUES (5, '0005_runner_version');
