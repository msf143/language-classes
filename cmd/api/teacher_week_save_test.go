package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// planWeek: which blocks to withdraw, which spans to insert. Times are UTC
// on a fixed week (Mon 7 - Mon 14 December 2026); "d h:m" = day d, h:m.
func TestPlanWeek(t *testing.T) {
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, time.UTC) }
	week := span{at(7, 0, 0), at(14, 0, 0)}
	fromNow := span{at(8, 10, 30), at(14, 0, 0)} // "now" is Tuesday 10:30
	tue9to12 := openBlock{"b1", span{at(8, 9, 0), at(8, 12, 0)}}
	tue12to13 := openBlock{"b2", span{at(8, 12, 0), at(8, 13, 0)}}
	sunNight := openBlock{"b3", span{at(13, 22, 0), at(14, 1, 0)}} // into next week
	sp := func(d1, h1, m1, d2, h2, m2 int) span { return span{at(d1, h1, m1), at(d2, h2, m2)} }

	tests := []struct {
		name         string
		existing     []openBlock
		wanted       []span
		window       span
		wantWithdraw []string
		wantInsert   []span
	}{
		{"unchanged: nothing to do", []openBlock{tue9to12}, []span{tue9to12.span}, week, nil, nil},
		{"pieces that touch count as one", []openBlock{tue9to12}, []span{sp(8, 9, 0, 8, 10, 0), sp(8, 10, 0, 8, 12, 0)}, week, nil, nil},
		{"all cleared", []openBlock{tue9to12}, nil, week, []string{"b1"}, nil},
		{"a new stretch elsewhere: only it is added", []openBlock{tue9to12}, []span{tue9to12.span, sp(9, 18, 0, 9, 19, 0)}, week,
			nil, []span{sp(9, 18, 0, 9, 19, 0)}},
		{"a half hour more: one longer block", []openBlock{tue9to12}, []span{sp(8, 9, 0, 8, 12, 30)}, week,
			[]string{"b1"}, []span{sp(8, 9, 0, 8, 12, 30)}},
		{"a half hour out of the middle: two blocks", []openBlock{tue9to12}, []span{sp(8, 9, 0, 8, 10, 0), sp(8, 10, 30, 8, 12, 0)}, week,
			[]string{"b1"}, []span{sp(8, 9, 0, 8, 10, 0), sp(8, 10, 30, 8, 12, 0)}},
		{"two touching blocks become one", []openBlock{tue9to12, tue12to13}, []span{sp(8, 9, 0, 8, 13, 0)}, week,
			[]string{"b1", "b2"}, []span{sp(8, 9, 0, 8, 13, 0)}},
		{"next week's part is written back", []openBlock{sunNight}, nil, week,
			[]string{"b3"}, []span{sp(14, 0, 0, 14, 1, 0)}},
		{"next week's part is kept when this week's is unchanged", []openBlock{sunNight}, []span{sp(13, 22, 0, 14, 0, 0)}, week, nil, nil},
		{"the past: unchanged from now on, kept", []openBlock{tue9to12}, []span{sp(8, 10, 30, 8, 12, 0)}, fromNow, nil, nil},
		{"the past: cleared from now on, the past part written back", []openBlock{tue9to12}, nil, fromNow,
			[]string{"b1"}, []span{sp(8, 9, 0, 8, 10, 30)}},
		{"the past: wanted times already gone are ignored", nil, []span{sp(8, 8, 0, 8, 9, 0)}, fromNow, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withdraw, insert := planWeek(tt.existing, tt.wanted, tt.window)
			if !slices.Equal(withdraw, tt.wantWithdraw) {
				t.Errorf("withdraw %v, want %v", withdraw, tt.wantWithdraw)
			}
			if !slices.EqualFunc(insert, tt.wantInsert, func(a, b span) bool { return a.start.Equal(b.start) && a.end.Equal(b.end) }) {
				t.Errorf("insert %v, want %v", insert, tt.wantInsert)
			}
		})
	}
}

// weekBody: {"start", "open": [...]} from "2026-12-08 09:00-12:00" strings.
func weekBody(start string, open ...string) string {
	var parts []string
	for _, o := range open {
		parts = append(parts, fmt.Sprintf(`{"date": %q, "from": %q, "to": %q}`, o[:10], o[11:16], o[17:]))
	}
	return fmt.Sprintf(`{"start": %q, "open": [%s]}`, start, strings.Join(parts, ", "))
}

// PUT /teacher/week against the database: unchanged blocks keep their row,
// changed ones are withdrawn (still there), bad input is refused.
func TestPutTeacherWeek(t *testing.T) {
	pool := testPool(t)
	cookie, teacher := newSignedInTeacher(t, pool) // Bogotá
	bogota := mustZone("America/Bogota")
	now := time.Now().In(bogota)
	monday := time.Date(now.Year(), now.Month(), now.Day()+7-(int(now.Weekday())+6)%7, 0, 0, 0, 0, bogota) // next week's
	day := func(i int) string { return monday.AddDate(0, 0, i).Format("2006-01-02") }
	start := day(0)
	addBlock(t, pool, teacher, monday.AddDate(0, 0, 1).Add(9*time.Hour), monday.AddDate(0, 0, 1).Add(12*time.Hour))
	var keptID string
	pool.QueryRow(t.Context(), `SELECT id::text FROM availability_block WHERE teacher_id = $1`, teacher).Scan(&keptID)

	put := func(body string) (int, weekDTO, string) {
		rec := send(pool, putTeacherWeek(pool), "PUT", "/teacher/week", body, "", cookie)
		var w weekDTO
		json.Unmarshal(rec.Body.Bytes(), &w)
		return rec.Code, w, rec.Body.String()
	}
	openText := func(w weekDTO) string {
		var s []string
		for _, d := range w.Days {
			for _, o := range d.Open {
				s = append(s, d.Date[8:]+" "+o.From+"-"+o.To)
			}
		}
		return strings.Join(s, ", ")
	}

	code, w, raw := put(weekBody(start, day(1)+" 09:00-12:00", day(2)+" 18:00-20:00", day(6)+" 22:00-24:00"))
	want := fmt.Sprintf("%s 09:00-12:00, %s 18:00-20:00, %s 22:00-24:00", day(1)[8:], day(2)[8:], day(6)[8:])
	if code != 200 || openText(w) != want {
		t.Fatalf("%d %s\ngot  %s\nwant %s", code, raw, openText(w), want)
	}
	if n := count(t, pool, `SELECT count(*) FROM availability_block WHERE id = $1 AND status = 'open'`, keptID); n != 1 {
		t.Error("the unchanged Tuesday block was replaced; it should keep its row")
	}

	code, w, raw = put(weekBody(start))
	if code != 200 || openText(w) != "" {
		t.Fatalf("clear: %d %s", code, raw)
	}
	if n := count(t, pool, `SELECT count(*) FROM availability_block WHERE teacher_id = $1 AND status = 'withdrawn'`, teacher); n != 3 {
		t.Errorf("%d withdrawn blocks, want 3 (kept as history, never deleted)", n)
	}

	for name, body := range map[string]string{
		"a day of another week": weekBody(start, day(7)+" 09:00-10:00"),
		"not on the half hour":  weekBody(start, day(1)+" 09:15-10:00"),
		"from after to":         weekBody(start, day(1)+" 11:00-10:00"),
		"from 24:00":            weekBody(start, day(1)+" 24:00-24:00"),
		"not a date":            `{"start": "next week", "open": []}`,
		"no list":               `{"start": "` + start + `"}`,
		"an unknown field":      `{"start": "` + start + `", "open": [], "closed": []}`,
	} {
		if code, _, raw := put(body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}

	t.Run("the past stays as it was", func(t *testing.T) {
		// A block from an hour ago to two hours ahead, cleared this week: the
		// part before now (rounded up to the half hour) is written back.
		nowGrid := ceilTo(time.Now(), slotGrid)
		from := nowGrid.Add(-90 * time.Minute)
		addBlock(t, pool, teacher, from, nowGrid.Add(2*time.Hour))
		thisMonday := from.In(bogota)
		thisMonday = time.Date(thisMonday.Year(), thisMonday.Month(), thisMonday.Day()-(int(thisMonday.Weekday())+6)%7, 0, 0, 0, 0, bogota)
		if code, _, raw := put(weekBody(thisMonday.Format("2006-01-02"))); code != 200 {
			t.Fatalf("%d %s", code, raw)
		}
		if n := count(t, pool, `
			SELECT count(*) FROM availability_block WHERE teacher_id = $1 AND status = 'open'
			  AND lower(period) = $2 AND upper(period) = $3`, teacher, from, nowGrid); n != 1 {
			t.Error("the past part wasn't kept")
		}
	})
}

// Two saves of the same week at once take turns on the teacher row, so the
// second plans from what the first left. The gate is the first save, held
// open: it has added Tuesday 9-12. The request wants Tuesday 9-12 and
// Wednesday 9-10; once the gate commits, it must see Tuesday as already there
// and add only Wednesday. Without the FOR UPDATE it plans from the old state,
// adds Tuesday again, and the no-overlap constraint refuses it (409).
func TestPutTeacherWeekRace(t *testing.T) {
	pool := migratedSchemaPool(t, 4)
	ctx := t.Context()
	cookie, teacher := newSignedInTeacher(t, pool)
	bogota := mustZone("America/Bogota")
	now := time.Now().In(bogota)
	monday := time.Date(now.Year(), now.Month(), now.Day()+7-(int(now.Weekday())+6)%7, 0, 0, 0, 0, bogota)
	day := func(i int) string { return monday.AddDate(0, 0, i).Format("2006-01-02") }

	gate, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback(ctx)
	tue := monday.AddDate(0, 0, 1)
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`SELECT 1 FROM teacher WHERE id = $1 FOR UPDATE`, []any{teacher}},
		{`INSERT INTO availability_block (id, teacher_id, period) VALUES ($1, $2, tstzrange($3, $4))`,
			[]any{newUUIDv7(), teacher, tue.Add(9 * time.Hour), tue.Add(12 * time.Hour)}},
	} {
		if _, err := gate.Exec(ctx, step.sql, step.args...); err != nil {
			t.Fatal(err)
		}
	}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- send(pool, putTeacherWeek(pool), "PUT", "/teacher/week",
			weekBody(day(0), day(1)+" 09:00-12:00", day(2)+" 09:00-10:00"), "", cookie)
	}()
	waitForLockWaiters(t, pool, 1)
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if rec := <-done; rec.Code != 200 {
		t.Errorf("the second save: %d %s, want 200", rec.Code, rec.Body)
	}
	if n := count(t, pool, `SELECT count(*) FROM availability_block WHERE teacher_id = $1 AND status = 'open'`, teacher); n != 2 {
		t.Errorf("%d open blocks, want 2 (Tuesday from the first save, Wednesday from the second)", n)
	}
}

// POST /teacher/week/copy: the next weeks become the same as this one (same
// weekdays, same wall-clock times), whatever was open in them before.
func TestCopyTeacherWeek(t *testing.T) {
	pool := testPool(t)
	cookie, teacher := newSignedInTeacher(t, pool) // Bogotá
	bogota := mustZone("America/Bogota")
	now := time.Now().In(bogota)
	monday := time.Date(now.Year(), now.Month(), now.Day()+7-(int(now.Weekday())+6)%7, 0, 0, 0, 0, bogota) // next week's
	day := func(week, i int) string { return monday.AddDate(0, 0, 7*week+i).Format("2006-01-02") }
	at := func(week, i, h int) time.Time { return monday.AddDate(0, 0, 7*week+i).Add(time.Duration(h) * time.Hour) }

	addBlock(t, pool, teacher, at(0, 1, 9), at(0, 1, 12))  // source: Tuesday 9-12
	addBlock(t, pool, teacher, at(0, 6, 22), at(0, 7, 0))  // and Sunday 22-24
	addBlock(t, pool, teacher, at(1, 2, 18), at(1, 2, 20)) // week 1 had Wednesday 18-20: replaced
	addBlock(t, pool, teacher, at(3, 4, 9), at(3, 4, 10))  // week 3 isn't copied to: kept

	copyWeeks := func(body string) *httptest.ResponseRecorder {
		return send(pool, copyTeacherWeek(pool), "POST", "/teacher/week/copy", body, "", cookie)
	}
	if rec := copyWeeks(`{"start": "` + day(0, 0) + `", "weeks": 2}`); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	open := func(week int) string {
		rec := send(pool, getTeacherWeek(pool), "GET", "/teacher/week?start="+day(week, 0), "", "", cookie)
		var w weekDTO
		json.Unmarshal(rec.Body.Bytes(), &w)
		var s []string
		for i, d := range w.Days {
			for _, o := range d.Open {
				s = append(s, fmt.Sprintf("%d %s-%s", i, o.From, o.To))
			}
		}
		return strings.Join(s, ", ")
	}
	for week, want := range []string{"1 09:00-12:00, 6 22:00-24:00", "1 09:00-12:00, 6 22:00-24:00", "1 09:00-12:00, 6 22:00-24:00", "4 09:00-10:00"} {
		if got := open(week); got != want {
			t.Errorf("week %d: %q, want %q", week, got, want)
		}
	}

	for name, body := range map[string]string{
		"no weeks":      `{"start": "` + day(0, 0) + `", "weeks": 0}`,
		"13 weeks":      `{"start": "` + day(0, 0) + `", "weeks": 13}`,
		"not a date":    `{"start": "soon", "weeks": 1}`,
		"unknown field": `{"start": "` + day(0, 0) + `", "weeks": 1, "overwrite": true}`,
	} {
		if rec := copyWeeks(body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}
