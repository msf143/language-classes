package main

// PUT /teacher/week: the teacher saves one week of the chart (step 3c). The page
// sends the open stretches it wants for the whole week; the server works out the
// difference with planWeek and applies it in one transaction:
//   - a stretch that hasn't changed keeps its block as it is;
//   - every other block in the way is withdrawn (never deleted, never edited);
//   - each new stretch becomes one block.
// Only the editable window changes: from now (rounded up to the half hour) to
// the end of the week. The past, and other weeks, are never touched, even when
// a block reaches into them: that part is written back as a block of its own.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// openBlock is one of the teacher's open availability_block rows.
type openBlock struct {
	id string
	span
}

// planWeek compares the open blocks touching the editable window with the
// stretches wanted in it, and says which blocks to withdraw and which spans to
// insert. Pure: no database, no clock.
//
// A block is kept when its part inside the window is exactly one of the wanted
// stretches (unchanged; any part outside the window stays with it). Every other
// block is withdrawn, and its parts outside the window are inserted again as
// they were. Then every wanted stretch not kept is inserted.
func planWeek(existing []openBlock, wanted []span, window span) (withdraw []string, insert []span) {
	var stretches []span
	for _, s := range mergeTouching(wanted) {
		if c, ok := clip(s, window); ok {
			stretches = append(stretches, c)
		}
	}
	kept := make([]bool, len(stretches))
	for _, b := range existing {
		inside, ok := clip(b.span, window)
		if !ok {
			continue // not in the window at all: not ours to change
		}
		if i := slices.IndexFunc(stretches, func(s span) bool { return s.start.Equal(inside.start) && s.end.Equal(inside.end) }); i >= 0 {
			kept[i] = true
			continue
		}
		withdraw = append(withdraw, b.id)
		if b.start.Before(window.start) {
			insert = append(insert, span{b.start, window.start}) // the part before: the past, or last week
		}
		if b.end.After(window.end) {
			insert = append(insert, span{window.end, b.end}) // the part after: next week
		}
	}
	for i, s := range stretches {
		if !kept[i] {
			insert = append(insert, s)
		}
	}
	slices.SortFunc(insert, func(a, b span) int { return a.start.Compare(b.start) })
	return withdraw, insert
}

// clip returns the part of s inside w, and whether there is one.
func clip(s, w span) (span, bool) {
	c := span{maxTime(s.start, w.start), minTime(s.end, w.end)}
	return c, c.start.Before(c.end)
}

type weekOpenDTO struct {
	Date string `json:"date"` // "2026-12-08", in the teacher's zone
	From string `json:"from"` // "09:00"
	To   string `json:"to"`   // "12:30", or "24:00" for midnight
}

// toSpan reads one stretch in loc: the date must be one of the week's days,
// the times on the half-hour grid, and from before to.
func (o weekOpenDTO) toSpan(days []time.Time, loc *time.Location) (span, string) {
	i := slices.IndexFunc(days[:7], func(d time.Time) bool { return d.Format("2006-01-02") == o.Date })
	if i < 0 {
		return span{}, fmt.Sprintf("%q is not a day of this week", o.Date)
	}
	at := func(clock string) (time.Time, bool) {
		if clock == "24:00" {
			return days[i+1], true
		}
		t, err := time.ParseInLocation("2006-01-02 15:04", o.Date+" "+clock, loc)
		return t, err == nil && t.Equal(t.Truncate(slotGrid))
	}
	from, ok1 := at(o.From)
	to, ok2 := at(o.To)
	if !ok1 || !ok2 || o.From == "24:00" || !from.Before(to) {
		return span{}, fmt.Sprintf("%s %s-%s: times are like 09:00 or 12:30 (on the hour or half hour), from before to", o.Date, o.From, o.To)
	}
	return span{from, to}, ""
}

// putTeacherWeek handles PUT /teacher/week (wrapped in requireTeacher):
//
//	{"start": "2026-12-07", "open": [{"date": "2026-12-08", "from": "09:00", "to": "12:00"}, ...]}
//
// The answer is the week as GET /teacher/week shows it, after the save.
// Codes: invalid_week (400); week_changed (409: his availability changed
// elsewhere meanwhile, e.g. the old form in another tab; reload and redo).
func putTeacherWeek(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		me, _ := accountFrom(r)
		loc := zone(me.Timezone)
		teacherID := teacherFrom(r)
		var body struct {
			Start string        `json:"start"`
			Open  []weekOpenDTO `json:"open"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil || body.Open == nil {
			writeError(w, r, http.StatusBadRequest, `body must be JSON like {"start": "2026-12-07", "open": [{"date", "from", "to"}]}`)
			return
		}
		start, err := time.ParseInLocation("2006-01-02", body.Start, loc)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_week", "start must be a date like 2026-12-07")
			return
		}
		days := weekDays(start, loc)
		if len(body.Open) > 7*48 {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_week", "too many open stretches")
			return
		}
		var wanted []span
		for _, o := range body.Open {
			s, msg := o.toSpan(days, loc)
			if msg != "" {
				writeErrorCode(w, r, http.StatusBadRequest, "invalid_week", msg)
				return
			}
			wanted = append(wanted, s)
		}

		withdrawn, inserted, err := applyWeeks(r.Context(), pool, teacherID, []weekChange{{days, wanted}})
		var pgErr *pgconn.PgError
		switch {
		case errors.As(err, &pgErr) && pgErr.Code == exclusionViolate:
			writeErrorCode(w, r, http.StatusConflict, "week_changed", "your availability changed meanwhile; reload and try again")
			return
		case err != nil:
			logFrom(r).Error("save week failed", "err", err)
			writeError(w, r, http.StatusInternalServerError, "could not save your week")
			return
		}
		if withdrawn+inserted > 0 {
			logFrom(r).Info("week saved", "teacher_id", teacherID, "start", body.Start, "withdrawn", withdrawn, "added", inserted)
		}
		writeWeek(w, r, pool, teacherID, days, loc)
	}
}

// weekChange: one week's days (from weekDays) and the open stretches wanted in it.
type weekChange struct {
	days   []time.Time
	wanted []span
}

// applyWeeks saves one or more weeks in one transaction (PUT /teacher/week,
// and copying a week forward): each week planned by planWeek and applied, only
// from now (the next half hour) to the week's end.
func applyWeeks(ctx context.Context, pool *pgxpool.Pool, teacherID string, weeks []weekChange) (withdrawn, inserted int, err error) {
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// His row, locked: two saves take turns, so the second plans from
		// what the first left (a booking takes it FOR SHARE, so it also waits
		// and then sees the new blocks).
		if _, err := tx.Exec(ctx, `SELECT 1 FROM teacher WHERE id = $1 FOR UPDATE`, teacherID); err != nil {
			return err
		}
		nowGrid := ceilTo(time.Now(), slotGrid)
		for _, wk := range weeks {
			window := span{maxTime(wk.days[0], nowGrid), wk.days[7]}
			if !window.start.Before(window.end) {
				continue // the whole week is past
			}
			rows, err := tx.Query(ctx, `
				SELECT id::text, lower(period), upper(period) FROM availability_block
				WHERE teacher_id = $1 AND status = 'open' AND period && tstzrange($2, $3)`,
				teacherID, window.start, window.end)
			if err != nil {
				return err
			}
			existing, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (openBlock, error) {
				var b openBlock
				return b, row.Scan(&b.id, &b.start, &b.end)
			})
			if err != nil {
				return err
			}
			withdraw, insert := planWeek(existing, wk.wanted, window)
			if len(withdraw) > 0 {
				if _, err := tx.Exec(ctx, `
					UPDATE availability_block SET status = 'withdrawn' WHERE id = ANY ($1::uuid[])`, withdraw); err != nil {
					return err
				}
			}
			for _, s := range insert {
				if _, err := tx.Exec(ctx, `
					INSERT INTO availability_block (id, teacher_id, period) VALUES ($1, $2, tstzrange($3, $4))`,
					newUUIDv7(), teacherID, s.start, s.end); err != nil {
					return err
				}
			}
			withdrawn += len(withdraw)
			inserted += len(insert)
		}
		return nil
	})
	return withdrawn, inserted, err
}

// copyTeacherWeek handles POST /teacher/week/copy (wrapped in requireTeacher):
//
//	{"start": "2026-12-07", "weeks": 3}
//
// The next `weeks` weeks become the same as this one: the same open times on
// the same weekdays, by his wall clock (Tuesday 9-12 stays Tuesday 9-12 across
// a daylight-saving change). Whatever was open in those weeks is replaced;
// classes already booked are not touched. All weeks in one transaction.
// Answers {weeks, withdrawn, added}. Codes: invalid_week (400), week_changed (409).
func copyTeacherWeek(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		me, _ := accountFrom(r)
		loc := zone(me.Timezone)
		teacherID := teacherFrom(r)
		var body struct {
			Start string `json:"start"`
			Weeks int    `json:"weeks"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeError(w, r, http.StatusBadRequest, `body must be JSON like {"start": "2026-12-07", "weeks": 3}`)
			return
		}
		start, err := time.ParseInLocation("2006-01-02", body.Start, loc)
		if err != nil || body.Weeks < 1 || body.Weeks > maxRepeatWeeks {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_week", fmt.Sprintf("start is a date like 2026-12-07; weeks is 1 to %d", maxRepeatWeeks))
			return
		}

		// This week's open times, day by day, as wall-clock stretches.
		source, err := loadWeek(r.Context(), pool, teacherID, weekDays(start, loc))
		if err != nil {
			logFrom(r).Error("copy week: load failed", "err", err)
			writeError(w, r, http.StatusInternalServerError, "could not copy your week")
			return
		}
		var weeks []weekChange
		for k := 1; k <= body.Weeks; k++ {
			days := weekDays(start.AddDate(0, 0, 7*k), loc)
			wc := weekChange{days: days}
			for i, d := range source.Days {
				for _, o := range d.Open {
					o, ok := onGrid(o)
					if !ok {
						continue
					}
					s, msg := weekOpenDTO{days[i].Format("2006-01-02"), o.From, o.To}.toSpan(days, loc)
					if msg != "" {
						// Can't happen for grid times on a real day; if it does, say so.
						logFrom(r).Error("copy week: stretch refused", "msg", msg)
						writeError(w, r, http.StatusInternalServerError, "could not copy your week")
						return
					}
					wc.wanted = append(wc.wanted, s)
				}
			}
			weeks = append(weeks, wc)
		}

		withdrawn, inserted, err := applyWeeks(r.Context(), pool, teacherID, weeks)
		var pgErr *pgconn.PgError
		switch {
		case errors.As(err, &pgErr) && pgErr.Code == exclusionViolate:
			writeErrorCode(w, r, http.StatusConflict, "week_changed", "your availability changed meanwhile; reload and try again")
			return
		case err != nil:
			logFrom(r).Error("copy week failed", "err", err)
			writeError(w, r, http.StatusInternalServerError, "could not copy your week")
			return
		}
		logFrom(r).Info("week copied", "teacher_id", teacherID, "start", body.Start, "weeks", body.Weeks, "withdrawn", withdrawn, "added", inserted)
		writeJSON(w, http.StatusOK, map[string]int{"weeks": body.Weeks, "withdrawn": withdrawn, "added": inserted})
	}
}

// onGrid narrows a stretch to whole half hours (a block made before the
// half-hour grid may start or end on :15 or :45), the same as the chart shows
// it; false if nothing is left.
func onGrid(c clockSpan) (clockSpan, bool) {
	from := (toMinutes(c.From) + 29) / 30 * 30
	to := toMinutes(c.To) / 30 * 30
	return clockSpan{fmt.Sprintf("%02d:%02d", from/60, from%60), fmt.Sprintf("%02d:%02d", to/60, to%60)}, from < to
}

// toMinutes reads "09:30" (or "24:00") as minutes after midnight.
func toMinutes(clock string) int {
	var h, m int
	fmt.Sscanf(clock, "%d:%d", &h, &m)
	return h*60 + m
}
