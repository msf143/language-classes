-- Only the default comes back: which lengths and prices teachers had is not kept.
ALTER TABLE teacher ALTER COLUMN offered_durations SET DEFAULT '{30,45,60,90}';
