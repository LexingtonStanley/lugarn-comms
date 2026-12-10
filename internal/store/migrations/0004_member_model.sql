-- members.model: the spec's optional model selector, passed to the harness at
-- launch (FlareTerminal #331). NULL is the harness's own default. The broker
-- checks the ModelSelector pattern before writing; SQLite only bounds its size.
ALTER TABLE members ADD COLUMN model TEXT CHECK (model IS NULL OR length(model) BETWEEN 1 AND 128);
INSERT INTO schema_migrations (version, name) VALUES (4, '0004_member_model');
