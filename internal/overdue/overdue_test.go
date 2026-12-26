package overdue

import (
	"strings"
	"testing"
)

const hour, day = 3600, 24 * 3600

func TestDue(t *testing.T) {
	for name, c := range map[string]struct {
		items []Item
		want  bool
	}{
		"nothing hangs":            {nil, false},
		"all reported":             {[]Item{{ReportAt: 101}, {ReportAt: 200}}, false},
		"one is new or a day over": {[]Item{{ReportAt: 200}, {ReportAt: 100}}, true},
	} {
		if got := Due(c.items, 100); got != c.want {
			t.Errorf("%s: Due = %v", name, got)
		}
	}
}

func TestText(t *testing.T) {
	const now = 100 * day
	for want, items := range map[string][]Item{
		"no removal hangs":                                                     nil,
		"1 removal hangs (user 3; for 2 hours)":                                {{ID: 3, Since: now - 2*hour - 59}},
		"1 removal hangs (user 3; for 1 day)":                                  {{ID: 3, Since: now - 26*hour}},
		"2 removals hang (users 17, 3; the oldest for 2 days)":                 {{ID: 3, Since: now - 50*hour}, {ID: 17, Since: now - 2*hour}},
		"5 removals hang (users 9, 8, 7, 6 and more; the oldest for 23 hours)": {{ID: 5, Since: now - 23*hour}, {ID: 6}, {ID: 7}, {ID: 8}, {ID: 9}},
	} {
		for i := range items {
			if items[i].Since == 0 {
				items[i].Since = now - 2*hour
			}
		}
		if got := Text("removal", "user", items, now); got != want {
			t.Errorf("Text = %q, want %q", got, want)
		}
	}
}

// What makes a text new is within the 100 characters GlitchTip groups by, and one more that hangs
// changes it even when it is not the only thing that changed.
func TestTextIsNew(t *testing.T) {
	const now = 400 * day
	var many []Item
	for i := range int64(998) {
		many = append(many, Item{ID: 9_000_000 + i, Since: now - 365*day + i})
	}
	was := Text("removal", "user", many, now)
	joined := Text("removal", "user", append(many[1:], Item{ID: 9_999_999, Since: now - 2*hour}), now)
	if len(was) >= 99 || len(joined) >= 99 {
		t.Errorf("%d and %d characters: %q", len(was), len(joined), joined)
	}
	if was == joined || !strings.Contains(joined, "9999999") {
		t.Errorf("one left and one joined: %q, then %q", was, joined)
	}
}
