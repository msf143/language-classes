-- Only the default comes back: each teacher's earlier break isn't kept.
ALTER TABLE teacher ALTER COLUMN buffer_minutes SET DEFAULT 5;
