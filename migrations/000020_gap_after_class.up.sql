-- A 15-minute gap after every class (decided 2026-12-05 with the teacher: time to
-- rest and prepare the next one), instead of a break inside the class. It's the
-- teacher's buffer_minutes, as first designed (migration 000001): a class holds
-- session.occupied = [start, end + buffer), so the exclusion constraint keeps the
-- gap free, and private times need the class and the gap inside an open block.
-- Classes already booked keep the occupied they were given.
UPDATE teacher SET buffer_minutes = 15 WHERE buffer_minutes <> 15;
ALTER TABLE teacher ALTER COLUMN buffer_minutes SET DEFAULT 15;
