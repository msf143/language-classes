package main

// GET /teacher/week: one week of the teacher's own time, for the weekly chart
// on his page (step 3, 2026-12-05). Each day lists when he's open for private
// classes and when he already has a class (its gap after included), all in his
// own time zone as "09:00"-style clock times, so the page only draws cells.
// Like the students' slots, nothing here is stored: it's derived from the
// availability_block and session rows on every request.

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// clockSpan is part of one day, as wall-clock times in the teacher's zone.
// To is "24:00" when it runs to midnight (the next day starts again at "00:00").
type clockSpan struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type busySpan struct {
	clockSpan
	SessionID string  `json:"session_id"`
	Kind      string  `json:"kind"`  // "group" or "private"
	Title     *string `json:"title"` // group classes only
}

type weekDayDTO struct {
	Date string      `json:"date"` // "2026-12-07"
	Open []clockSpan `json:"open"` // his open blocks, touching ones joined
	Busy []busySpan  `json:"busy"` // his classes (not cancelled), class + gap
}

type weekDTO struct {
	Start    string       `json:"start"`
	TimeZone string       `json:"time_zone"`
	Now      weekMoment   `json:"now"` // so the page can grey out what's past
	Days     []weekDayDTO `json:"days"`
}

type weekMoment struct {
	Date string `json:"date"`
	Time string `json:"time"`
}

// weekDays returns the 7 midnights from start (in loc) and the one after.
// time.Date, not start + 24 h: on a daylight-saving change a day is 23 or 25
// hours long (not in Bogotá, but a teacher could live anywhere).
func weekDays(start time.Time, loc *time.Location) []time.Time {
	y, m, d := start.In(loc).Date()
	days := make([]time.Time, 8)
	for i := range days {
		days[i] = time.Date(y, m, d+i, 0, 0, 0, 0, loc)
	}
	return days
}

// splitByDay cuts spans at the midnights in days (from weekDays) and returns,
// for each of the 7 days, the parts inside it as clock times. A span from
// 22:00 to 02:00 shows as 22:00-24:00 on one day and 00:00-02:00 on the next.
// Pure: no database, no clock.
func splitByDay(spans []span, days []time.Time) [][]clockSpan {
	out := make([][]clockSpan, len(days)-1)
	for i := range out {
		out[i] = []clockSpan{}
		dayStart, dayEnd := days[i], days[i+1]
		for _, s := range spans {
			from, to := maxTime(s.start, dayStart), minTime(s.end, dayEnd)
			if !from.Before(to) {
				continue // not on this day
			}
			out[i] = append(out[i], clockSpan{wallClock(from, dayStart), wallClock(to, dayStart)})
		}
	}
	return out
}

// wallClock formats t as "15:04" in dayStart's zone; the next midnight is "24:00".
func wallClock(t, dayStart time.Time) string {
	if !t.Before(dayStart.AddDate(0, 0, 1)) {
		return "24:00"
	}
	return t.In(dayStart.Location()).Format("15:04")
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// getTeacherWeek handles GET /teacher/week?start=2026-12-07 (wrapped in
// requireTeacher). start is a date in the teacher's zone; without it, this
// week's Monday.
func getTeacherWeek(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		me, _ := accountFrom(r)
		loc := zone(me.Timezone)
		now := time.Now().In(loc)
		var start time.Time
		if v := r.URL.Query().Get("start"); v != "" {
			var err error
			if start, err = time.ParseInLocation("2006-01-02", v, loc); err != nil {
				writeError(w, r, http.StatusBadRequest, "start must be a date like 2026-12-07")
				return
			}
		} else {
			// Monday of this week: Go's Weekday has Sunday = 0, so Sunday goes back 6.
			start = now.AddDate(0, 0, -(int(now.Weekday())+6)%7)
		}
		writeWeek(w, r, pool, teacherFrom(r), weekDays(start, loc), loc)
	}
}

// writeWeek answers with the week as it is now (GET, and after a PUT).
func writeWeek(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool, teacherID string, days []time.Time, loc *time.Location) {
	week, err := loadWeek(r.Context(), pool, teacherID, days)
	if err != nil {
		logFrom(r).Error("teacher week: query failed", "err", err)
		writeError(w, r, http.StatusInternalServerError, "could not load your week")
		return
	}
	now := time.Now().In(loc)
	week.Start, week.TimeZone = days[0].Format("2006-01-02"), loc.String()
	week.Now = weekMoment{now.Format("2006-01-02"), now.Format("15:04")}
	writeJSON(w, http.StatusOK, week)
}

// loadWeek reads the teacher's open blocks and classes overlapping the week and
// lays them out day by day.
func loadWeek(ctx context.Context, pool *pgxpool.Pool, teacherID string, days []time.Time) (weekDTO, error) {
	from, to := days[0], days[len(days)-1]
	blocks, err := spans(ctx, pool, `
		SELECT lower(period), upper(period) FROM availability_block
		WHERE teacher_id = $1 AND status = 'open' AND period && tstzrange($2, $3)`, teacherID, from, to)
	if err != nil {
		return weekDTO{}, err
	}
	open := splitByDay(mergeTouching(blocks), days)

	rows, err := pool.Query(ctx, `
		SELECT id::text, kind, title, lower(occupied), upper(occupied) FROM session
		WHERE teacher_id = $1 AND status <> 'cancelled' AND occupied && tstzrange($2, $3)
		ORDER BY lower(occupied)`, teacherID, from, to)
	if err != nil {
		return weekDTO{}, err
	}
	defer rows.Close()
	busy := make([][]busySpan, len(days)-1)
	for i := range busy {
		busy[i] = []busySpan{}
	}
	for rows.Next() {
		var b busySpan
		var s span
		if err := rows.Scan(&b.SessionID, &b.Kind, &b.Title, &s.start, &s.end); err != nil {
			return weekDTO{}, err
		}
		// One class can cross midnight: it shows on each day it touches.
		for i, parts := range splitByDay([]span{s}, days) {
			for _, p := range parts {
				part := b
				part.clockSpan = p
				busy[i] = append(busy[i], part)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return weekDTO{}, err
	}

	var week weekDTO
	for i := range open {
		week.Days = append(week.Days, weekDayDTO{Date: days[i].Format("2006-01-02"), Open: open[i], Busy: busy[i]})
	}
	return week, nil
}
