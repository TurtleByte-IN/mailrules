// Package overdue decides when the daemon logs an error about work that waits for an outside
// service without an end, and words it so that each error is a new one to a person.
//
// An error tracker puts errors with the same text into one issue and emails about it once
// (GlitchTip compares the first 100 characters). So a text that never changes tells of the first
// one that hangs and never again. Here it names what hangs and for how long, at its start.
package overdue

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Every is how often what still hangs is reported again.
const Every = 24 * time.Hour

// named is how many are named by id: with more, what makes the text new would no longer be
// within the characters that count.
const named = 4

// Item is one thing that hangs.
type Item struct {
	ID       int64
	Since    int64 // the unix second it began
	ReportAt int64 // the unix second from which it is to be reported (again)
}

// Due is whether an error is to be logged now: one of the items has never been reported, or not
// for Every. The error is about all of them, and each is then to be reported again after Every.
func Due(items []Item, now int64) bool {
	return slices.ContainsFunc(items, func(i Item) bool { return i.ReportAt <= now })
}

// Text says how many hang, who they are and for how long the oldest has: "2 removals hang (users
// 17, 3; the oldest for 1 day)". The newest are named first, so that one more always changes the
// text. what and who are singular nouns.
func Text(what, who string, items []Item, now int64) string {
	items = slices.Clone(items)
	slices.SortFunc(items, func(a, b Item) int {
		return cmp.Or(cmp.Compare(b.Since, a.Since), cmp.Compare(b.ID, a.ID))
	})
	if len(items) == 0 {
		return "no " + what + " hangs"
	}
	age := lasted(now - items[len(items)-1].Since)
	if len(items) == 1 {
		return fmt.Sprintf("1 %s hangs (%s %d; for %s)", what, who, items[0].ID, age)
	}
	var ids []string
	for _, i := range items[:min(named, len(items))] {
		ids = append(ids, fmt.Sprint(i.ID))
	}
	more := ""
	if len(items) > named {
		more = " and more"
	}
	return fmt.Sprintf("%d %ss hang (%ss %s%s; the oldest for %s)", len(items), what, who, strings.Join(ids, ", "), more, age)
}

// lasted is a time in whole hours, from a day on in whole days.
func lasted(seconds int64) string {
	n, unit := seconds/3600, "hour"
	if n >= 24 {
		n, unit = n/24, "day"
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", n, unit)
}
