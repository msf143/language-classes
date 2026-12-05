package main

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"
)

// The teacher's gap after each class (teacher.buffer_minutes, 15): a class
// holds [start, end + gap), private times need the class and the gap inside an
// open block, and classes start on the hour or half hour.
func TestGapAfterClass(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	teacher, day := privateTeacher(t, pool) // open 19:00-22:00 UTC on day
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	if _, err := pool.Exec(ctx, `UPDATE teacher SET buffer_minutes = 15 WHERE id = $1`, teacher); err != nil {
		t.Fatal(err)
	}
	for size := 1; size <= maxPartySize; size++ {
		if _, err := pool.Exec(ctx, `
			INSERT INTO price_tier (id, teacher_id, kind, duration_minutes, party_size, price_per_person_cents)
			VALUES ($1, $2, 'private', 45, $3, 2000)`, newUUIDv7(), teacher, size); err != nil {
			t.Fatal(err)
		}
	}
	starts := func() []string {
		t.Helper()
		q := "/private-slots?duration=45&from=" + day.Format(time.RFC3339) + "&to=" + day.AddDate(0, 0, 1).Format(time.RFC3339)
		var all []teacherSlotsDTO
		json.Unmarshal(call(listPrivateSlots(pool), "GET", q, nil).Body.Bytes(), &all)
		out := []string{}
		for _, ts := range all {
			if ts.TeacherID == teacher {
				for _, s := range ts.Slots {
					out = append(out, s.StartsAt.Format("15:04")+"-"+s.EndsAt.Format("15:04"))
				}
			}
		}
		return out
	}
	book := func(h, m int) *http.Response {
		s := newStudent(t, pool, 10000, false)
		rec := bookPrivate(pool, s.cookie, newUUIDv7(), teacher, at(h, m), 45, s.learners...)
		if rec.Code == http.StatusCreated {
			cancelWhenDone(t, pool, decodeBooking(t, rec).SessionID)
		}
		return rec.Result()
	}

	// 45 + 15 = an hour on the half-hour grid: the last start is 21:00, since
	// 21:30's gap would run past 22:00. Slots show the class's own end.
	want := []string{"19:00-19:45", "19:30-20:15", "20:00-20:45", "20:30-21:15", "21:00-21:45"}
	if got := starts(); !slices.Equal(got, want) {
		t.Errorf("slots %v, want %v", got, want)
	}
	if res := book(21, 30); res.StatusCode != http.StatusConflict {
		t.Errorf("21:30 (gap past the block): %d, want 409", res.StatusCode)
	}

	res := book(19, 0)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("19:00: %d", res.StatusCode)
	}
	if n := count(t, pool, `
		SELECT count(*) FROM session WHERE teacher_id = $1 AND status <> 'cancelled'
		  AND ends_at = $2 AND occupied = tstzrange($3, $4)`, teacher, at(19, 45), at(19, 0), at(20, 0)); n != 1 {
		t.Error("the 19:00 class doesn't hold 19:00-20:00 (class + gap)")
	}
	if got := starts(); !slices.Equal(got, want[2:]) {
		t.Errorf("after booking 19:00: slots %v, want %v", got, want[2:])
	}
	// Someone with the old list asks for 19:30: the database's exclusion
	// constraint refuses it (19:30 falls in the 19:00 class's gap).
	if res := book(19, 30); res.StatusCode != http.StatusConflict {
		t.Errorf("19:30 (inside the gap): %d, want 409", res.StatusCode)
	}
	if res := book(20, 0); res.StatusCode != http.StatusCreated {
		t.Errorf("20:00 (right after the gap): %d, want 201", res.StatusCode)
	}

	t.Run("group classes hold their gap too, and start on :00 or :30", func(t *testing.T) {
		cookie, teacherID := signedInTeacherWithPrices(t, pool) // a new teacher: the default gap, 15
		rec := createClass(t, pool, cookie, classBody(96*time.Hour, nil))
		if rec.Code != http.StatusCreated {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if n := count(t, pool, `
			SELECT count(*) FROM session WHERE teacher_id = $1
			  AND occupied = tstzrange(starts_at, ends_at + interval '15 minutes')`, teacherID); n != 1 {
			t.Error("the group class doesn't hold its gap")
		}
		if rec := createClass(t, pool, cookie, classBody(120*time.Hour, map[string]any{"from": "10:15"})); rec.Code != http.StatusBadRequest {
			t.Errorf("10:15: %d %s, want 400", rec.Code, rec.Body)
		}
	})
}
