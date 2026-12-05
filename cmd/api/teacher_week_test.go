package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// splitByDay: spans cut at midnight, as clock times, in the days' own zone.
func TestSplitByDay(t *testing.T) {
	bogota := mustZone("America/Bogota")
	days := weekDays(time.Date(2026, 12, 7, 0, 0, 0, 0, bogota), bogota) // Mon 7 .. Sun 13
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, bogota) }
	tests := []struct {
		name  string
		spans []span
		want  map[int]string // day index → its parts; days not listed are empty
	}{
		{"nothing", nil, nil},
		{"one morning", []span{{at(8, 9, 0), at(8, 12, 0)}}, map[int]string{1: "09:00-12:00"}},
		{"two on a day", []span{{at(8, 9, 0), at(8, 12, 0)}, {at(8, 18, 0), at(8, 21, 30)}}, map[int]string{1: "09:00-12:00 18:00-21:30"}},
		{"across midnight", []span{{at(9, 22, 0), at(10, 2, 0)}}, map[int]string{2: "22:00-24:00", 3: "00:00-02:00"}},
		{"a whole day", []span{{at(11, 0, 0), at(12, 0, 0)}}, map[int]string{4: "00:00-24:00"}},
		{"started the week before", []span{{at(6, 20, 0), at(7, 1, 0)}}, map[int]string{0: "00:00-01:00"}},
		{"runs into the next week", []span{{at(13, 23, 0), at(14, 3, 0)}}, map[int]string{6: "23:00-24:00"}},
		{"outside the week", []span{{at(14, 9, 0), at(14, 10, 0)}}, nil},
		{"given in UTC, shown in Bogotá", []span{{time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC), time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)}},
			map[int]string{1: "09:00-12:00"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitByDay(tt.spans, days)
			for i := range 7 {
				if s := partsText(got[i]); s != tt.want[i] {
					t.Errorf("day %d: %q, want %q", i, s, tt.want[i])
				}
			}
		})
	}

	// A daylight-saving day is 23 hours long: the days still start at midnight.
	ny := mustZone("America/New_York")
	dst := weekDays(time.Date(2027, 3, 8, 0, 0, 0, 0, ny), ny) // the clocks go forward on Sunday 14 March
	if h := dst[7].Sub(dst[6]).Hours(); h != 23 || dst[7].Hour() != 0 {
		t.Errorf("Sunday 14 March 2027 in New York: %v hours, ends at %v", h, dst[7])
	}
}

func partsText(parts []clockSpan) string {
	s := ""
	for i, p := range parts {
		if i > 0 {
			s += " "
		}
		s += p.From + "-" + p.To
	}
	return s
}

// GET /teacher/week: his open blocks (touching ones joined, withdrawn ones
// left out) and his classes (cancelled ones left out), in his zone.
func TestGetTeacherWeek(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cookie, teacher := newSignedInTeacher(t, pool) // Bogotá
	bogota := mustZone("America/Bogota")
	now := time.Now().In(bogota)
	monday := time.Date(now.Year(), now.Month(), now.Day()+7-(int(now.Weekday())+6)%7, 0, 0, 0, 0, bogota) // next week's
	at := func(day, h int) time.Time { return monday.AddDate(0, 0, day).Add(time.Duration(h) * time.Hour) }

	addBlock(t, pool, teacher, at(1, 9), at(1, 12))
	addBlock(t, pool, teacher, at(1, 12), at(1, 13)) // touches the first: shown as one
	addBlock(t, pool, teacher, at(6, 22), at(7, 1))  // Sunday night into next week
	addBlock(t, pool, teacher, at(3, 9), at(3, 10))
	pool.Exec(ctx, `UPDATE availability_block SET status = 'withdrawn' WHERE teacher_id = $1 AND lower(period) = $2`, teacher, at(3, 9))
	addSession := func(h int, status string) string {
		t.Helper()
		id := newUUIDv7()
		if _, err := pool.Exec(ctx, `
			INSERT INTO session (id, teacher_id, kind, target_language, starts_at, ends_at, occupied, status, cancel_reason)
			VALUES ($1, $2, 'private', 'es', $3::timestamptz, $3::timestamptz + interval '45 minutes', tstzrange($3::timestamptz, $3::timestamptz + interval '1 hour'), $4,
			        CASE WHEN $4 = 'cancelled' THEN 'teacher_cancelled' END)`,
			id, teacher, at(1, h), status); err != nil {
			t.Fatal(err)
		}
		cancelWhenDone(t, pool, id)
		return id
	}
	booked := addSession(10, "scheduled")
	addSession(15, "cancelled")

	get := func(query string) (int, weekDTO) {
		rec := send(pool, getTeacherWeek(pool), "GET", "/teacher/week"+query, "", "", cookie)
		var w weekDTO
		json.Unmarshal(rec.Body.Bytes(), &w)
		return rec.Code, w
	}
	code, w := get("?start=" + monday.Format("2006-01-02"))
	if code != 200 || len(w.Days) != 7 || w.Start != monday.Format("2006-01-02") || w.TimeZone != "America/Bogota" {
		t.Fatalf("%d %+v", code, w)
	}
	got := map[string]string{}
	for i, d := range w.Days {
		busy := ""
		for _, b := range d.Busy {
			busy += fmt.Sprintf("%s-%s %s %v ", b.From, b.To, b.Kind, b.SessionID == booked)
		}
		got[fmt.Sprint(i)] = partsText(d.Open) + " | " + busy
	}
	want := map[string]string{
		"0": " | ", "1": "09:00-13:00 | 10:00-11:00 private true ", "2": " | ", "3": " | ",
		"4": " | ", "5": " | ", "6": "22:00-24:00 | ",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("day %s: %q, want %q", k, got[k], v)
		}
	}

	t.Run("without a start: this week's Monday, and now", func(t *testing.T) {
		code, w := get("")
		start, _ := time.ParseInLocation("2006-01-02", w.Start, bogota)
		if code != 200 || start.Weekday() != time.Monday || start.After(now) || now.Sub(start) > 7*24*time.Hour ||
			w.Now.Date != now.Format("2006-01-02") {
			t.Errorf("%d start %s now %+v", code, w.Start, w.Now)
		}
	})
	t.Run("a bad start", func(t *testing.T) {
		if code, _ := get("?start=next-week"); code != http.StatusBadRequest {
			t.Errorf("%d, want 400", code)
		}
	})
}
