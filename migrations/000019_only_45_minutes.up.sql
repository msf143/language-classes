-- Every class is 45 minutes (decided 2026-12-05 with the teacher). The app only
-- offers and accepts 45 (allowedLengths in cmd/api/teacher_profile.go); this
-- brings existing data in line:
-- * teachers who offer private classes now offer 45 only ('{}' = group classes
--   only, left as it is);
-- * prices for any other length are closed as of now, never deleted, the same as a
--   teacher removing a price: they stay in the history, and bookings keep the price
--   they were charged. Classes already booked at other lengths still run.
UPDATE teacher SET offered_durations = '{45}'
WHERE offered_durations <> '{}' AND offered_durations <> '{45}';
ALTER TABLE teacher ALTER COLUMN offered_durations SET DEFAULT '{45}';

UPDATE price_tier SET valid = tstzrange(lower(valid), now())
WHERE duration_minutes <> 45 AND valid @> now() AND lower(valid) < now();
