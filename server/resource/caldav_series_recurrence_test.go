package resource

import (
	"context"
	"strings"
	"testing"

	"github.com/emersion/go-ical"
)

func TestCalendarSplitPreservesEarlierRecurrenceIdentities(t *testing.T) {
	const before = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Daptin//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:old\r\nDTSTAMP:20260101T000000Z\r\nSEQUENCE:2\r\n" +
		"DTSTART;TZID=America/New_York:20260301T090000\r\nRRULE:FREQ=WEEKLY;COUNT=6\r\n" +
		"RDATE;TZID=America/New_York:20260303T090000,20260318T090000\r\n" +
		"EXDATE;TZID=America/New_York:20260301T090000,20260322T090000\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:old\r\nDTSTAMP:20260101T000000Z\r\n" +
		"RECURRENCE-ID;TZID=America/New_York:20260308T090000\r\n" +
		"DTSTART;TZID=America/New_York:20260316T090000\r\nSUMMARY:Moved earlier instance\r\nEND:VEVENT\r\n" +
		"BEGIN:VTIMEZONE\r\nTZID:America/New_York\r\n" +
		"BEGIN:STANDARD\r\nDTSTART:20071104T020000\r\nRRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=1SU\r\n" +
		"TZOFFSETFROM:-0400\r\nTZOFFSETTO:-0500\r\nEND:STANDARD\r\n" +
		"BEGIN:DAYLIGHT\r\nDTSTART:20070311T020000\r\nRRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=2SU\r\n" +
		"TZOFFSETFROM:-0500\r\nTZOFFSETTO:-0400\r\nEND:DAYLIGHT\r\nEND:VTIMEZONE\r\nEND:VCALENDAR\r\n"
	const next = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Daptin//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:next\r\nDTSTAMP:20260101T000000Z\r\n" +
		"DTSTART;TZID=America/New_York:20260315T090000\r\nRRULE:FREQ=DAILY;COUNT=3\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	got, following, err := prepareCalendarSplit(context.Background(), []byte(before), calendarSplitRequest{Slot: "20260315T090000", Successor: next})
	if err != nil {
		t.Fatal(err)
	}
	master := got.Children[0]
	if value := master.Props.Get(ical.PropRecurrenceRule).Value; value != "FREQ=WEEKLY;UNTIL=20260315T125959Z" {
		t.Errorf("predecessor RRULE = %q", value)
	}
	if value := master.Props.Get(ical.PropRecurrenceDates).Value; value != "20260303T090000" {
		t.Errorf("predecessor RDATE = %q", value)
	}
	if value := master.Props.Get(ical.PropExceptionDates).Value; value != "20260301T090000" {
		t.Errorf("predecessor EXDATE = %q", value)
	}
	if value := master.Props.Get("SEQUENCE").Value; value != "3" {
		t.Errorf("predecessor SEQUENCE = %q", value)
	}
	override := got.Children[1]
	if recurrence := override.Props.Get(ical.PropRecurrenceID).Value; recurrence != "20260308T090000" {
		t.Fatalf("moved override lost its original identity: %q", recurrence)
	}
	if moved := override.Props.Get(ical.PropDateTimeStart).Value; moved != "20260316T090000" {
		t.Fatalf("moved override changed its start: %q", moved)
	}
	if len(following.Children) != 2 || following.Children[1].Name != ical.CompTimezone {
		t.Fatal("successor did not inherit the source VTIMEZONE")
	}

	withSelectedOverride := strings.Replace(before, "RECURRENCE-ID;TZID=America/New_York:20260308T090000",
		"RECURRENCE-ID;TZID=America/New_York:20260315T090000", 1)
	got, _, err = prepareCalendarSplit(context.Background(), []byte(withSelectedOverride),
		calendarSplitRequest{Slot: "20260315T090000", Successor: next})
	if err != nil || len(got.Children) != 2 {
		t.Fatalf("the predecessor retained the selected override: %v, %v", got, err)
	}

	withFutureOverride := strings.Replace(before, "RECURRENCE-ID;TZID=America/New_York:20260308T090000",
		"RECURRENCE-ID;TZID=America/New_York:20260322T090000", 1)
	if _, _, err := prepareCalendarSplit(context.Background(), []byte(withFutureOverride),
		calendarSplitRequest{Slot: "20260315T090000", Successor: next}); err == nil || !strings.Contains(err.Error(), "detached occurrences") {
		t.Fatalf("future override must not be dropped: %v", err)
	}
}

func TestCalendarSplitAllDayKeepsExhaustedCount(t *testing.T) {
	before := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Daptin//EN\r\nBEGIN:VEVENT\r\n" +
		"UID:old\r\nDTSTAMP:20260101T000000Z\r\nDTSTART;VALUE=DATE:20260401\r\n" +
		"RRULE:FREQ=DAILY;COUNT=2\r\nRDATE;VALUE=DATE:20260405,20260408\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	next := strings.Replace(strings.Replace(before, "UID:old", "UID:next", 1), "20260401", "20260405", 1)
	next = strings.Replace(next, "RDATE;VALUE=DATE:20260405,20260408\r\n", "", 1)
	got, _, err := prepareCalendarSplit(context.Background(), []byte(before), calendarSplitRequest{Slot: "20260405", Successor: next})
	if err != nil {
		t.Fatal(err)
	}
	if value := got.Children[0].Props.Get(ical.PropRecurrenceRule).Value; value != "FREQ=DAILY;COUNT=2" {
		t.Fatalf("a split on RDATE extended the already exhausted rule: %q", value)
	}
	if got.Children[0].Props.Get(ical.PropRecurrenceDates) != nil {
		t.Fatal("predecessor still has its later RDATEs")
	}
	if _, _, err := prepareCalendarSplit(context.Background(), []byte(before), calendarSplitRequest{Slot: "20260403", Successor: next}); err == nil {
		t.Fatal("accepted a split point that is not in the recurrence")
	}
}
